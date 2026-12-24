package services

import (
	"bytes"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/json"
	"encoding/xml"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/go-pg/pg/v10"
	"github.com/urfave/cli"
	cs "github.com/webtor-io/common-services"
)

// These run handleStore end to end against a real Postgres (VAULT_TEST_PG_DSN,
// see testDB), an in-memory S3 and a fake rest-api/torrent source.

const mib = 1 << 20

// ---- in-memory S3 (path style, the subset vault uses) ----

type fakeS3 struct {
	mu      sync.Mutex
	failGet map[string]bool // GETs of these keys answer 500
	// afterDelete runs after an object DELETE is answered, outside the lock.
	afterDelete func(key string)
	// dropLastPart completes a multipart upload without its last part, as
	// uploads did on 04-05.02.2026.
	dropLastPart bool
	// noHeadLength answers HEADs without a Content-Length.
	noHeadLength bool
	failHead     map[string]bool // HEADs of these keys answer 500
	// headDelay is how long a HEAD waits before it is answered; heads counts
	// them.
	headDelay time.Duration
	heads     int
	objects   map[string][]byte
	uploads   map[string]map[int64][]byte
	n         int
}

func newFakeS3() *fakeS3 {
	return &fakeS3{objects: map[string][]byte{}, uploads: map[string]map[int64][]byte{}}
}

func (f *fakeS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	key := strings.SplitN(strings.TrimPrefix(r.URL.Path, "/"), "/", 2)[1]
	q := r.URL.Query()
	if r.Method == http.MethodDelete && !q.Has("uploadId") && f.afterDelete != nil {
		defer f.afterDelete(key)
	}
	if r.Method == http.MethodHead {
		f.mu.Lock()
		f.heads++
		d := f.headDelay
		f.mu.Unlock()
		time.Sleep(d)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	id := q.Get("uploadId")
	switch {
	case r.Method == http.MethodPost && q.Has("uploads"):
		f.n++
		id = "u" + strconv.Itoa(f.n)
		f.uploads[id] = map[int64][]byte{}
		fmt.Fprintf(w, `<InitiateMultipartUploadResult><Bucket>b</Bucket><Key>%s</Key><UploadId>%s</UploadId></InitiateMultipartUploadResult>`, key, id)
	case id != "" && f.uploads[id] == nil:
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprint(w, `<Error><Code>NoSuchUpload</Code><Message>no upload</Message></Error>`)
	case r.Method == http.MethodPut && id != "":
		n, _ := strconv.ParseInt(q.Get("partNumber"), 10, 64)
		body, _ := io.ReadAll(r.Body)
		f.uploads[id][n] = body
		w.Header().Set("ETag", fmt.Sprintf(`"%x"`, sha1.Sum(body)))
	case r.Method == http.MethodGet && id != "":
		var nums []int64
		for n := range f.uploads[id] {
			nums = append(nums, n)
		}
		sort.Slice(nums, func(i, j int) bool { return nums[i] < nums[j] })
		var b strings.Builder
		fmt.Fprintf(&b, `<ListPartsResult><Bucket>b</Bucket><Key>%s</Key><UploadId>%s</UploadId><IsTruncated>false</IsTruncated>`, key, id)
		for _, n := range nums {
			fmt.Fprintf(&b, `<Part><PartNumber>%d</PartNumber><ETag>"%x"</ETag><Size>%d</Size></Part>`, n, sha1.Sum(f.uploads[id][n]), len(f.uploads[id][n]))
		}
		b.WriteString(`</ListPartsResult>`)
		fmt.Fprint(w, b.String())
	case r.Method == http.MethodPost && id != "":
		var req struct {
			Parts []struct{ PartNumber int64 } `xml:"Part"`
		}
		_ = xml.NewDecoder(r.Body).Decode(&req)
		var obj []byte
		if f.dropLastPart && len(req.Parts) > 1 {
			req.Parts = req.Parts[:len(req.Parts)-1]
		}
		for _, p := range req.Parts {
			obj = append(obj, f.uploads[id][p.PartNumber]...)
		}
		f.objects[key] = obj
		delete(f.uploads, id)
		fmt.Fprintf(w, `<CompleteMultipartUploadResult><Bucket>b</Bucket><Key>%s</Key><ETag>"x"</ETag></CompleteMultipartUploadResult>`, key)
	case r.Method == http.MethodDelete && id != "":
		delete(f.uploads, id)
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodPut:
		body, _ := io.ReadAll(r.Body)
		f.objects[key] = body
		w.Header().Set("ETag", `"x"`)
	case r.Method == http.MethodDelete:
		delete(f.objects, key)
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodHead && f.failHead[key]:
		w.WriteHeader(http.StatusInternalServerError)
	case r.Method == http.MethodGet && f.failGet[key]:
		w.WriteHeader(http.StatusInternalServerError)
		fmt.Fprint(w, `<Error><Code>InternalError</Code><Message>try again</Message></Error>`)
	case r.Method == http.MethodHead || r.Method == http.MethodGet:
		obj, ok := f.objects[key]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		start, end := int64(0), int64(len(obj))-1
		if rg := r.Header.Get("Range"); rg != "" {
			fmt.Sscanf(rg, "bytes=%d-%d", &start, &end)
			if start >= int64(len(obj)) {
				w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
				fmt.Fprint(w, `<Error><Code>InvalidRange</Code><Message>The requested range is not satisfiable</Message></Error>`)
				return
			}
			end = min(end, int64(len(obj))-1)
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(obj)))
		}
		if r.Method == http.MethodHead && f.noHeadLength {
			return
		}
		w.Header().Set("Content-Length", strconv.FormatInt(end-start+1, 10))
		if r.Header.Get("Range") != "" {
			w.WriteHeader(http.StatusPartialContent)
		}
		if r.Method == http.MethodGet {
			_, _ = w.Write(obj[start : end+1])
		}
	default:
		w.WriteHeader(http.StatusNotImplemented)
	}
}

func (f *fakeS3) object(key string) []byte {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.objects[key]
}

func (f *fakeS3) headCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.heads
}

// ---- fake rest-api + torrent-http-proxy ----

type fakeTorrent struct {
	infohash string
	info     *metainfo.Info
	files    []testFile // real files, in torrent order
	// mutate may change the bytes served for one GET of a file; streaming
	// (open-ended) requests have end == -1.
	mutate func(name string, start, end int64, data []byte)
	// fail answers one GET of a file with 500 when it returns true.
	fail func(name string, start, end int64) bool
	// cut, run after mutate, ends one GET of a file after n bytes, as a
	// dropped connection does, when it returns n >= 0.
	cut func(name string, start, end int64) int
	// link is GET /resource/<id>'s "link" (rest-api's LinkInfo); nil omits it.
	link map[string]any
	// gate answers list and export by the token's uid; status 0 lets the
	// call through.
	gate     func(uid string) (status int, body string)
	mu       sync.Mutex
	opens    []string // "name@start" of every open-ended (streaming) request
	apiCalls []string // "list <role>/<uid>", "export <role>/<uid>" as they came
}

// gated records a rest-api call and answers it when gate refuses it.
func (ft *fakeTorrent) gated(w http.ResponseWriter, r *http.Request, op string) bool {
	uid := r.Header.Get("X-Test-Uid")
	ft.mu.Lock()
	ft.apiCalls = append(ft.apiCalls, op+" "+r.Header.Get("X-Test-Role")+"/"+uid)
	ft.mu.Unlock()
	if ft.gate == nil {
		return false
	}
	status, body := ft.gate(uid)
	if status == 0 {
		return false
	}
	w.WriteHeader(status)
	_, _ = w.Write([]byte(body))
	return true
}

// refuseExcept refuses every uid but these with rest-api's private_torrent.
func refuseExcept(uids ...string) func(string) (int, string) {
	return func(uid string) (int, string) {
		if slices.Contains(uids, uid) {
			return 0, ""
		}
		return http.StatusForbidden, privateRefusal
	}
}

func setUIDs(e *storeEnv, uids ...string) {
	e.t.Helper()
	if _, err := e.db.Exec(`UPDATE resource SET uids = ? WHERE resource_id = 'ih'`, pg.Array(uids)); err != nil {
		e.t.Fatal(err)
	}
}

func (ft *fakeTorrent) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p := strings.Split(strings.TrimPrefix(r.URL.Path, "/"), "/")
	switch {
	case p[0] == "resource" && len(p) == 3 && p[2] == "list":
		if ft.gated(w, r, "list") {
			return
		}
		var items []map[string]any
		for _, f := range ft.files {
			path := "/t/" + f.name
			if len(ft.info.Files) == 0 {
				path = "/" + ft.info.Name // single-file torrent
			}
			items = append(items, map[string]any{"id": f.name, "path": path, "type": "file", "size": len(f.bytes)})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"items": items})
	case p[0] == "resource" && len(p) == 4 && p[2] == "export":
		if ft.gated(w, r, "export") {
			return
		}
		u := "http://" + r.Host + "/" + ft.infohash + "/" + p[3] + "?token=t"
		_ = json.NewEncoder(w).Encode(map[string]any{"exports": map[string]any{"download": map[string]any{"url": u}}})
	case p[0] == "resource" && len(p) == 2:
		resp := map[string]any{"id": p[1]}
		if ft.link != nil {
			resp["link"] = ft.link
		}
		_ = json.NewEncoder(w).Encode(resp)
	case len(p) == 2 && p[1] == "source.torrent":
		mi := metainfo.MetaInfo{InfoBytes: bencode.MustMarshal(ft.info)}
		_ = mi.Write(w)
	case len(p) == 2:
		name, _ := url.PathUnescape(p[1])
		var data []byte
		for _, f := range ft.files {
			if f.name == name {
				data = f.bytes
			}
		}
		start, end := int64(0), int64(-1)
		if rg := r.Header.Get("Range"); rg != "" {
			parts := strings.SplitN(strings.TrimPrefix(rg, "bytes="), "-", 2)
			start, _ = strconv.ParseInt(parts[0], 10, 64)
			if parts[1] != "" {
				end, _ = strconv.ParseInt(parts[1], 10, 64)
			}
		}
		hi := int64(len(data)) - 1
		if end >= 0 {
			hi = min(end, hi)
		}
		out := append([]byte(nil), data[start:hi+1]...)
		ft.mu.Lock()
		if ft.fail != nil && ft.fail(name, start, end) {
			ft.mu.Unlock()
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		if end < 0 {
			ft.opens = append(ft.opens, fmt.Sprintf("%s@%d", name, start))
		}
		if ft.mutate != nil {
			ft.mutate(name, start, end, out)
		}
		if ft.cut != nil {
			if n := ft.cut(name, start, end); n >= 0 && n < len(out) {
				out = out[:n]
			}
		}
		ft.mu.Unlock()
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(out)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

// ---- harness ----

type storeEnv struct {
	t   *testing.T
	db  *pg.DB
	s3  *fakeS3
	src *fakeTorrent
	w   *Worker
}

// testPGContext is a cli context whose PG flags point at VAULT_TEST_PG_DSN;
// extraArgs set the S3 flags.
func testPGContext(t *testing.T, extraArgs ...string) *cli.Context {
	t.Helper()
	dsn, _ := url.Parse(os.Getenv("VAULT_TEST_PG_DSN"))
	pass, _ := dsn.User.Password()
	app := cli.NewApp()
	app.Flags = cs.RegisterS3ClientFlags(cs.RegisterPGFlags(nil))
	set := flag.NewFlagSet("t", flag.ContinueOnError)
	for _, f := range app.Flags {
		f.Apply(set)
	}
	if err := set.Parse(append([]string{
		"--postgres-host=" + dsn.Hostname(), "--postgres-port=" + dsn.Port(),
		"--postgres-user=" + dsn.User.Username(), "--postgres-password=" + pass,
		"--postgres-database=" + strings.TrimPrefix(dsn.Path, "/"),
	}, extraArgs...)); err != nil {
		t.Fatal(err)
	}
	return cli.NewContext(app, set, nil)
}

func newStoreEnv(t *testing.T, info *metainfo.Info, files []testFile) *storeEnv {
	t.Helper()
	db := testDB(t)
	s3srv := newFakeS3()
	s3hs := httptest.NewServer(s3srv)
	t.Cleanup(s3hs.Close)
	ft := &fakeTorrent{infohash: "ih", info: info, files: files}
	apihs := httptest.NewServer(ft)
	t.Cleanup(apihs.Close)

	c := testPGContext(t,
		"--aws-access-key-id=k", "--aws-secret-access-key=s", "--aws-region=de",
		"--aws-endpoint="+s3hs.URL, "--aws-no-ssl",
	)
	// The fake reads the claims off headers instead of a signed token.
	prepare := func(r *http.Request, cl *Claims) (*http.Request, error) {
		r.Header.Set("X-Test-Role", cl.Role)
		r.Header.Set("X-Test-Uid", cl.Uid)
		return r, nil
	}
	w := &Worker{
		pg:              cs.NewPG(c),
		s3:              cs.NewS3Client(c, http.DefaultClient),
		api:             &Api{url: apihs.URL, cl: http.DefaultClient, prepareRequest: prepare},
		bucket:          "vault",
		part:            5 * mib,
		concur:          4,
		verifyIntegrity: true,
	}
	t.Cleanup(func() { w.pg.Close() })
	if _, err := db.Exec(`INSERT INTO resource (resource_id, status) VALUES ('ih', 1)`); err != nil {
		t.Fatal(err)
	}
	return &storeEnv{t: t, db: db, s3: s3srv, src: ft, w: w}
}

// store runs handleStore as the worker does: on the row a claim flipped to
// storing.
func (e *storeEnv) store() error {
	e.t.Helper()
	if _, err := e.db.Exec(`UPDATE resource SET status = ? WHERE resource_id = 'ih'`, StatusStoring); err != nil {
		e.t.Fatal(err)
	}
	return e.w.handleStore(context.Background(), e.db, "ih")
}

// contentKey is the S3 key vault derives for a file (generateFileHash).
func contentKey(data []byte) string {
	h := sha256.New()
	h.Write([]byte(strconv.Itoa(len(data))))
	if len(data) < 1000*1024 {
		h.Write(data)
	} else {
		h.Write(data[:500*1024+1]) // Range "bytes=0-512000" is inclusive
		h.Write(data[len(data)-500*1024:])
	}
	return fmt.Sprintf("%x", h.Sum(nil))
}

// assertStored checks every file's object holds exactly the torrent's bytes.
func (e *storeEnv) assertStored(files []testFile) {
	e.t.Helper()
	for _, f := range files {
		got := e.s3.object(contentKey(f.bytes))
		if !bytes.Equal(got, f.bytes) {
			e.t.Errorf("%s: stored %d bytes, equal=%v; want the torrent's %d bytes", f.name, len(got), bytes.Equal(got, f.bytes), len(f.bytes))
		}
	}
}

// pattern returns n deterministic non-repeating bytes, so a misplaced part shows.
func pattern(seed byte, n int) []byte {
	out := make([]byte, n)
	x := uint32(seed) + 1
	for i := range out {
		x = x*1664525 + 1013904223
		out[i] = byte(x >> 24)
	}
	return out
}

func twoFiles() []testFile {
	return []testFile{{"a", pattern(1, 12*mib+345)}, {"b", pattern(2, 7*mib+11)}}
}

// ---- scenarios ----

// A hybrid torrent's padded file tails hash with their BEP 47 zeros; before,
// every padded file failed verification on every retry.
func TestStore_HybridPaddedFiles(t *testing.T) {
	files := twoFiles()
	info, _, _ := buildHybridTorrent(t, mib, files)
	e := newStoreEnv(t, info, files)
	if err := e.store(); err != nil {
		t.Fatalf("store: %v", err)
	}
	e.assertStored(files)
}

// A transient bad read in a file's tail (its right-boundary piece) is caught
// before the file is stored and re-read from the part holding it, keeping the
// parts before; before, the tail was not verified at all.
func TestStore_BadTailCaughtAndReReadInPlace(t *testing.T) {
	files := twoFiles()
	info, _, _ := buildTestTorrent(t, mib, files)
	e := newStoreEnv(t, info, files)
	bad := int64(12*mib + 100) // inside a's last, boundary-crossing piece
	served := false
	e.src.mutate = func(name string, start, end int64, data []byte) {
		// The main stream only: generateFileHash also opens a's last 500 KiB.
		if name == "a" && end < 0 && !served && start <= bad && start < int64(len(files[0].bytes))-500*1024 {
			served = true
			data[bad-start] ^= 0xFF
		}
	}
	if err := e.store(); err != nil {
		t.Fatalf("store: %v", err)
	}
	e.assertStored(files)
	// a is 12 MiB in 5 MiB parts: [0,5) and the merged last part [5,12.x).
	if got := strings.Join(e.src.opens, " "); !strings.Contains(got, "a@0 a@5242880 ") {
		t.Errorf("streams %q: want a re-read from the last part at 5 MiB, not from 0", got)
	}
}

// An interrupted upload left parts 1, 2 and 4: parts upload in parallel. The
// resume must refill part 3; before, it resumed at part 4's offset as part 5.
func TestStore_ResumeAfterGapInParts(t *testing.T) {
	files := []testFile{{"a", pattern(3, 22*mib+7)}}
	info, _, _ := buildTestTorrent(t, mib, files)
	e := newStoreEnv(t, info, files)
	a := files[0].bytes
	key := contentKey(a)
	e.s3.uploads["u-old"] = map[int64][]byte{1: a[:5*mib], 2: a[5*mib : 10*mib], 4: a[15*mib : 20*mib]}
	if _, err := e.db.Exec(`INSERT INTO file (hash, status, upload_id, part_size, total_size) VALUES (?, 1, 'u-old', ?, ?)`, key, 5*mib, len(a)); err != nil {
		t.Fatal(err)
	}
	if err := e.store(); err != nil {
		t.Fatalf("store: %v", err)
	}
	e.assertStored(files)
}

// A previous file stored with a corrupt tail (before right-boundary checks)
// is found by the next file's left-boundary piece and sent back to storing;
// the next store uploads it again. Before, the next file failed forever.
func TestStore_CorruptStoredTailIsReStored(t *testing.T) {
	files := twoFiles()
	info, _, _ := buildTestTorrent(t, mib, files)
	e := newStoreEnv(t, info, files)
	a := files[0].bytes
	corrupt := append([]byte(nil), a...)
	copy(corrupt[len(a)-50:], make([]byte, 50)) // zeros in a's stored tail
	key := contentKey(a)
	e.s3.objects[key] = corrupt
	for _, q := range []string{
		`INSERT INTO file (hash, status, total_size, stored_size) VALUES ('` + key + `', 2, ` + strconv.Itoa(len(a)) + `, ` + strconv.Itoa(len(a)) + `)`,
		`INSERT INTO resource_file (resource_id, file_hash, path) VALUES ('ih', '` + key + `', '/t/a')`,
	} {
		if _, err := e.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	err := e.store()
	if err == nil || !strings.Contains(err.Error(), "queued for re-store") {
		t.Fatalf("first store: want the corrupt file queued for re-store, got %v", err)
	}
	if err := e.store(); err != nil {
		t.Fatalf("second store: %v", err)
	}
	e.assertStored(files)
}

// Another resource's file with the same path and size but other bytes is not
// reused; before, path+size alone linked it.
func TestStore_PathSizeDedupChecksContent(t *testing.T) {
	files := []testFile{{"a", pattern(4, 6*mib+3)}}
	info, _, _ := buildTestTorrent(t, mib, files)
	e := newStoreEnv(t, info, files)
	other := pattern(5, len(files[0].bytes))
	for _, q := range []string{
		`INSERT INTO resource (resource_id, status) VALUES ('other-resource', 2)`,
		`INSERT INTO file (hash, status, total_size, stored_size) VALUES ('other', 2, ` + strconv.Itoa(len(other)) + `, ` + strconv.Itoa(len(other)) + `)`,
		`INSERT INTO resource_file (resource_id, file_hash, path) VALUES ('other-resource', 'other', '/t')`, // single-file path
	} {
		if _, err := e.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	e.s3.objects["other"] = other
	if err := e.store(); err != nil {
		t.Fatalf("store: %v", err)
	}
	e.assertStored(files)
	var hashes []string
	if _, err := e.db.Query(&hashes, `SELECT file_hash FROM resource_file WHERE resource_id = 'ih'`); err != nil {
		t.Fatal(err)
	}
	if len(hashes) != 1 || hashes[0] == "other" {
		t.Errorf("resource linked to %v, want its own file", hashes)
	}
}

// A stored prefix that cuts a piece holds that piece's start unverified (the
// stream stopped before the piece completed). Resuming rewinds to the part
// holding the piece start and uploads it again; resuming at the cut, with the
// prefix seeded from the source, would keep a bad byte there.
func TestStore_ResumeReUploadsTheCutPiecesPart(t *testing.T) {
	files := []testFile{{"a", pattern(6, 22*mib+7)}}
	info, _, _ := buildTestTorrent(t, 3*mib, files) // piece 3 = [9,12) MiB, cut at 10 MiB
	e := newStoreEnv(t, info, files)
	a := files[0].bytes
	part2 := append([]byte(nil), a[5*mib:10*mib]...)
	part2[9*mib+512*1024-5*mib] ^= 0xFF // in piece 3's prefix, inside part 2
	e.s3.uploads["u-old"] = map[int64][]byte{1: a[:5*mib], 2: part2}
	if _, err := e.db.Exec(`INSERT INTO file (hash, status, upload_id, part_size, total_size) VALUES (?, 1, 'u-old', ?, ?)`, contentKey(a), 5*mib, len(a)); err != nil {
		t.Fatal(err)
	}
	if err := e.store(); err != nil {
		t.Fatalf("store: %v", err)
	}
	e.assertStored(files)
}

// seedStored stores files as an already-stored resource: rows, links, objects.
func (e *storeEnv) seedStored(files []testFile, objects map[string][]byte) {
	e.t.Helper()
	if _, err := e.db.Exec(`UPDATE resource SET status = 2 WHERE resource_id = 'ih'`); err != nil {
		e.t.Fatal(err)
	}
	for _, f := range files {
		key := contentKey(f.bytes)
		obj, ok := objects[f.name]
		if !ok {
			obj = f.bytes
		}
		e.s3.objects[key] = obj
		if _, err := e.db.Exec(`INSERT INTO file (hash, status, total_size, stored_size) VALUES (?, 2, ?, ?)`, key, len(f.bytes), len(f.bytes)); err != nil {
			e.t.Fatal(err)
		}
		if _, err := e.db.Exec(`INSERT INTO resource_file (resource_id, file_hash, path) VALUES ('ih', ?, ?)`, key, "/t/"+f.name); err != nil {
			e.t.Fatal(err)
		}
	}
}

func (e *storeEnv) verifyExisting(boundariesOnly bool) VerifyExistingStats {
	e.t.Helper()
	stats, err := RunVerifyExisting(context.Background(), e.w.pg, e.w.s3, e.w.api, "vault",
		VerifyExistingOptions{ResourceID: "ih", BoundariesOnly: boundariesOnly})
	if err != nil {
		e.t.Fatal(err)
	}
	return stats
}

func (e *storeEnv) fileRows() map[string]bool {
	var hashes []string
	if _, err := e.db.Query(&hashes, `SELECT hash FROM file`); err != nil {
		e.t.Fatal(err)
	}
	out := map[string]bool{}
	for _, h := range hashes {
		out[h] = true
	}
	return out
}

// A stored file whose tail is corrupt (its boundary piece was never verified)
// is found by verify-existing, blamed alone, and its resource re-queued.
func TestVerifyExisting_CorruptBoundaryTail(t *testing.T) {
	for _, boundariesOnly := range []bool{true, false} {
		t.Run(fmt.Sprintf("boundariesOnly=%v", boundariesOnly), func(t *testing.T) {
			files := twoFiles()
			info, _, _ := buildTestTorrent(t, mib, files)
			e := newStoreEnv(t, info, files)
			bad := append([]byte(nil), files[0].bytes...)
			copy(bad[len(bad)-50:], make([]byte, 50))
			e.seedStored(files, map[string][]byte{"a": bad})
			stats := e.verifyExisting(boundariesOnly)
			rows := e.fileRows()
			if stats.BadFiles != 1 || rows[contentKey(files[0].bytes)] || !rows[contentKey(files[1].bytes)] {
				t.Fatalf("bad_files=%d rows=%v: want a invalidated, b kept", stats.BadFiles, rows)
			}
			var status Status
			if _, err := e.db.QueryOne(pg.Scan(&status), `SELECT status FROM resource WHERE resource_id = 'ih'`); err != nil || status != StatusQueuedForStoring {
				t.Errorf("resource status %v (%v), want queued for storing", status, err)
			}
		})
	}
}

func TestVerifyExisting_CleanBoundariesUntouched(t *testing.T) {
	files := twoFiles()
	info, _, _ := buildTestTorrent(t, mib, files)
	e := newStoreEnv(t, info, files)
	e.seedStored(files, nil)
	if stats := e.verifyExisting(true); stats.BadFiles != 0 || stats.Clean != 1 || stats.BoundaryPieces == 0 {
		t.Fatalf("stats %+v: want clean with boundary pieces checked", stats)
	}
	if len(e.fileRows()) != 2 {
		t.Fatal("clean files were removed")
	}
}

// A hybrid's padded tail is checked with its padding zeros.
func TestVerifyExisting_HybridPaddedTail(t *testing.T) {
	files := twoFiles()
	info, _, _ := buildHybridTorrent(t, mib, files)
	e := newStoreEnv(t, info, files)
	bad := append([]byte(nil), files[0].bytes...)
	bad[len(bad)-1] ^= 0xFF
	e.seedStored(files, map[string][]byte{"a": bad})
	if stats := e.verifyExisting(true); stats.BadFiles != 1 {
		t.Fatalf("stats %+v: want the padded tail caught", stats)
	}
}

// With verification off, an upload whose parts are all there (the last one
// merged) is completed as is; before, it resumed short of the end and stored
// the tail twice.
func TestStore_CompletePartsWithoutVerification(t *testing.T) {
	files := []testFile{{"a", pattern(7, 12*mib+345)}}
	info, _, _ := buildTestTorrent(t, mib, files)
	e := newStoreEnv(t, info, files)
	e.w.verifyIntegrity = false
	a := files[0].bytes
	e.s3.uploads["u-old"] = map[int64][]byte{1: a[:5*mib], 2: a[5*mib:]}
	if _, err := e.db.Exec(`INSERT INTO file (hash, status, upload_id, part_size, total_size) VALUES (?, 1, 'u-old', ?, ?)`, contentKey(a), 5*mib, len(a)); err != nil {
		t.Fatal(err)
	}
	if err := e.store(); err != nil {
		t.Fatalf("store: %v", err)
	}
	e.assertStored(files)
}

// A path+size candidate whose object is gone is not a match; before, the
// failed read failed every store of the resource.
func TestStore_DedupCandidateMissingInS3(t *testing.T) {
	files := []testFile{{"a", pattern(8, 6*mib+3)}}
	info, _, _ := buildTestTorrent(t, mib, files)
	e := newStoreEnv(t, info, files)
	for _, q := range []string{
		`INSERT INTO resource (resource_id, status) VALUES ('other-resource', 2)`,
		`INSERT INTO file (hash, status, total_size, stored_size) VALUES ('gone', 2, ` + strconv.Itoa(len(files[0].bytes)) + `, ` + strconv.Itoa(len(files[0].bytes)) + `)`,
		`INSERT INTO resource_file (resource_id, file_hash, path) VALUES ('other-resource', 'gone', '/t')`,
	} {
		if _, err := e.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.store(); err != nil {
		t.Fatalf("store: %v", err)
	}
	e.assertStored(files)
}

// A source hiccup while completing a boundary piece fails the attempt but keeps
// the uploaded parts; the retry resumes instead of starting over.
func TestStore_SourceErrorKeepsParts(t *testing.T) {
	e, files := failedStore(t)
	if err := e.store(); err != nil {
		t.Fatalf("retry: %v", err)
	}
	e.assertStored(files)
	if got := strings.Join(e.src.opens, " "); strings.Count(got, "a@0") != 1 {
		t.Errorf("streams %q: the retry restarted a from 0", got)
	}
}

// When the torrent's own bytes do not hash right either, nothing is blamed:
// deleting a stored copy the source cannot replace would only lose data.
func TestVerifyExisting_UnreliableSourceBlamesNothing(t *testing.T) {
	files := twoFiles()
	info, _, _ := buildTestTorrent(t, mib, files)
	e := newStoreEnv(t, info, files)
	bad := append([]byte(nil), files[0].bytes...)
	copy(bad[len(bad)-50:], make([]byte, 50))
	e.seedStored(files, map[string][]byte{"a": bad})
	e.src.mutate = func(name string, start, end int64, data []byte) {
		if name == "a" && end >= 0 {
			data[len(data)-1] ^= 0x55 // the source's tail is wrong too, differently
		}
	}
	stats := e.verifyExisting(true)
	if stats.BadFiles != 0 || stats.Unresolved != 1 || len(e.fileRows()) != 2 {
		t.Fatalf("stats %+v rows %d: want unresolved, nothing invalidated", stats, len(e.fileRows()))
	}
}

// Independent transient bad reads on different pieces each get their re-reads;
// the limit is per piece. Before, the third one in a big file ended the attempt.
func TestStore_RewindLimitIsPerPiece(t *testing.T) {
	files := []testFile{{"a", pattern(9, 22*mib+7)}}
	info, _, _ := buildTestTorrent(t, mib, files)
	e := newStoreEnv(t, info, files)
	bad := []int64{3*mib + 10, 8*mib + 10, 13*mib + 10}
	n := 0
	e.src.mutate = func(name string, start, end int64, data []byte) {
		if end >= 0 || start >= int64(len(files[0].bytes))-500*1024 || n >= len(bad) {
			return // only the main stream, once per bad offset
		}
		if b := bad[n]; start <= b && b-start < int64(len(data)) {
			data[b-start] ^= 0xFF
			n++
		}
	}
	if err := e.store(); err != nil {
		t.Fatalf("store: %v", err)
	}
	e.assertStored(files)
	if n != len(bad) {
		t.Fatalf("injected %d bad reads, want %d", n, len(bad))
	}
}

// An object shorter than its file (a multipart upload completed without its
// last part, 04-05.02.2026) is corruption: invalidated, not an error. Before,
// reading its boundary piece answered 416 and aborted the resource's check.
func TestVerifyExisting_TruncatedObject(t *testing.T) {
	for _, boundariesOnly := range []bool{true, false} {
		t.Run(fmt.Sprintf("boundariesOnly=%v", boundariesOnly), func(t *testing.T) {
			files := twoFiles()
			info, _, _ := buildTestTorrent(t, mib, files)
			e := newStoreEnv(t, info, files)
			e.seedStored(files, map[string][]byte{"a": files[0].bytes[:10*mib]})
			stats := e.verifyExisting(boundariesOnly)
			rows := e.fileRows()
			if stats.BadFiles != 1 || stats.Errors != 0 || stats.BoundaryPieces != 1 || rows[contentKey(files[0].bytes)] || !rows[contentKey(files[1].bytes)] {
				t.Fatalf("stats %+v rows %v: want a invalidated, b kept and its boundary checked, no errors", stats, rows)
			}
			if e.s3.object(contentKey(files[0].bytes)) != nil {
				t.Error("truncated object still in S3")
			}
		})
	}
}

// A resource's corrupt files are invalidated in one transaction holding its
// row: no worker claims it halfway and reuses a corrupt file verify-existing
// has not reached yet. Before, the first invalidation re-queued the resource,
// a worker reused the rest, and it ended stored with files missing.
func TestVerifyExisting_InvalidationIsAtomic(t *testing.T) {
	files := []testFile{{"a", pattern(1, 6*mib)}, {"b", pattern(2, 6*mib)}, {"c", pattern(3, 6*mib)}}
	info, _, _ := buildTestTorrent(t, mib, files)
	e := newStoreEnv(t, info, files)
	e.seedStored(files, map[string][]byte{"a": files[0].bytes[:5*mib], "b": files[1].bytes[:5*mib], "c": files[2].bytes[:5*mib]})
	var claimed []string
	e.s3.afterDelete = func(string) {
		res, err := e.w.tryClaim(context.Background(), e.db, "w#1", false)
		if err != nil {
			t.Errorf("claim: %v", err)
		}
		if res != nil {
			claimed = append(claimed, res.ID)
		}
	}
	stats := e.verifyExisting(true)
	e.s3.afterDelete = nil
	if len(claimed) != 0 {
		t.Fatalf("a worker claimed %v while its corrupt files were being invalidated", claimed)
	}
	if stats.BadFiles != 3 || stats.S3Deleted != 3 || stats.Requeued != 1 || len(e.fileRows()) != 0 {
		t.Fatalf("stats %+v rows %d: want 3 files invalidated, one resource re-queued", stats, len(e.fileRows()))
	}
	if err := e.store(); err != nil {
		t.Fatalf("re-store: %v", err)
	}
	e.assertStored(files)
}

// An owner in the middle of a store may already have linked the corrupt file:
// deleting it under that owner left it stored without the file. The file is
// left for a later sweep instead, counted as an error.
func TestVerifyExisting_BusyOwnerBlocksInvalidation(t *testing.T) {
	files := twoFiles()
	info, _, _ := buildTestTorrent(t, mib, files)
	e := newStoreEnv(t, info, files)
	e.seedStored(files, map[string][]byte{"a": files[0].bytes[:10*mib]})
	keyA := contentKey(files[0].bytes)
	if _, err := e.db.Exec(`INSERT INTO resource (resource_id, status) VALUES ('r2', ?)`, StatusStoring); err != nil {
		t.Fatal(err)
	}
	if _, err := e.db.Exec(`INSERT INTO resource_file (resource_id, file_hash, path) VALUES ('r2', ?, '/t/a')`, keyA); err != nil {
		t.Fatal(err)
	}
	stats := e.verifyExisting(true)
	var links int
	if _, err := e.db.QueryOne(pg.Scan(&links), `SELECT count(*) FROM resource_file WHERE file_hash = ?`, keyA); err != nil {
		t.Fatal(err)
	}
	var status Status
	if _, err := e.db.QueryOne(pg.Scan(&status), `SELECT status FROM resource WHERE resource_id = 'ih'`); err != nil {
		t.Fatal(err)
	}
	if stats.BadFiles != 1 || stats.S3Deleted != 0 || stats.Errors == 0 || links != 2 || e.s3.object(keyA) == nil || status != StatusStored {
		t.Fatalf("stats %+v links %d ih %v: want a detected but kept for both owners, ih untouched", stats, links, status)
	}
}

// A HEAD without a Content-Length gives no size; it is an error, not a size
// of 0 that makes every good file look truncated and deletes it.
func TestVerifyExisting_UnknownSizeIsNotCorruption(t *testing.T) {
	files := twoFiles()
	info, _, _ := buildTestTorrent(t, mib, files)
	e := newStoreEnv(t, info, files)
	e.seedStored(files, nil)
	e.s3.noHeadLength = true
	stats := e.verifyExisting(true)
	if stats.BadFiles != 0 || stats.Errors == 0 || len(e.fileRows()) != 2 {
		t.Fatalf("stats %+v rows %d: want errors and both files kept", stats, len(e.fileRows()))
	}
}

// An owner nobody is working on (failed, queued) does not block: it loses the
// link and stores the file again when it runs. Blocking on it left the file
// corrupt for good, and two such owners refused each other forever.
func TestVerifyExisting_IdleCoOwnerDoesNotBlock(t *testing.T) {
	files := twoFiles()
	info, _, _ := buildTestTorrent(t, mib, files)
	e := newStoreEnv(t, info, files)
	e.seedStored(files, map[string][]byte{"a": files[0].bytes[:10*mib]})
	keyA := contentKey(files[0].bytes)
	if _, err := e.db.Exec(`INSERT INTO resource (resource_id, status) VALUES ('r2', ?)`, StatusStoreError); err != nil {
		t.Fatal(err)
	}
	if _, err := e.db.Exec(`INSERT INTO resource_file (resource_id, file_hash, path) VALUES ('r2', ?, '/t/a')`, keyA); err != nil {
		t.Fatal(err)
	}
	stats := e.verifyExisting(true)
	var r2 Status
	if _, err := e.db.QueryOne(pg.Scan(&r2), `SELECT status FROM resource WHERE resource_id = 'r2'`); err != nil {
		t.Fatal(err)
	}
	if stats.S3Deleted != 1 || stats.Requeued != 1 || e.fileRows()[keyA] || r2 != StatusStoreError {
		t.Fatalf("stats %+v r2 %v: want a invalidated, ih re-queued, r2 left to its retry", stats, r2)
	}
}

// A file row a worker is re-uploading (it found the object bad) is left to
// that upload, which fixes the object for every owner.
func TestVerifyExisting_FileBeingReuploadedLeftAlone(t *testing.T) {
	files := twoFiles()
	info, _, _ := buildTestTorrent(t, mib, files)
	e := newStoreEnv(t, info, files)
	e.seedStored(files, map[string][]byte{"a": files[0].bytes[:10*mib]})
	keyA := contentKey(files[0].bytes)
	if _, err := e.db.Exec(`UPDATE file SET status = ? WHERE hash = ?`, StatusStoring, keyA); err != nil {
		t.Fatal(err)
	}
	stats := e.verifyExisting(true)
	if stats.S3Deleted != 0 || stats.Errors == 0 || !e.fileRows()[keyA] {
		t.Fatalf("stats %+v: want a left to its re-upload", stats)
	}
}

// A link committed while verify-existing runs is not cascaded away unseen:
// the file rows are locked first, so the owner set is read after it.
func TestVerifyExisting_FileRowLockKeepsInFlightLink(t *testing.T) {
	files := twoFiles()
	info, _, _ := buildTestTorrent(t, mib, files)
	e := newStoreEnv(t, info, files)
	e.seedStored(files, map[string][]byte{"a": files[0].bytes[:10*mib]})
	keyA := contentKey(files[0].bytes)
	if _, err := e.db.Exec(`INSERT INTO resource (resource_id, status) VALUES ('r2', ?)`, StatusStoring); err != nil {
		t.Fatal(err)
	}
	// r2's worker finalizing a: UPDATE file, then INSERT the link, one tx.
	tx, err := e.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`UPDATE file SET status = ? WHERE hash = ?`, StatusStored, keyA); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`INSERT INTO resource_file (resource_id, file_hash, path) VALUES ('r2', ?, '/t/a')`, keyA); err != nil {
		t.Fatal(err)
	}
	done := make(chan VerifyExistingStats)
	go func() { done <- e.verifyExisting(true) }()
	time.Sleep(300 * time.Millisecond)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	<-done
	var links int
	if _, err := e.db.QueryOne(pg.Scan(&links), `SELECT count(*) FROM resource_file WHERE resource_id = 'r2'`); err != nil {
		t.Fatal(err)
	}
	if links != 1 {
		t.Fatal("storing r2's committed link to a was cascaded away")
	}
}

// A stored file whose object is gone is corruption: its owners serve a 404,
// and it is what an invalidation leaves when its commit fails after the
// deletes.
func TestVerifyExisting_MissingObjectIsCorrupt(t *testing.T) {
	files := twoFiles()
	info, _, _ := buildTestTorrent(t, mib, files)
	e := newStoreEnv(t, info, files)
	e.seedStored(files, nil)
	delete(e.s3.objects, contentKey(files[0].bytes))
	if stats := e.verifyExisting(true); stats.BadFiles != 1 || stats.Requeued != 1 || len(e.fileRows()) != 1 {
		t.Fatalf("stats %+v: want a invalidated and ih re-queued", stats)
	}
}

// A HEAD that fails is an error, not corruption: a transient S3 error must not
// delete good files.
func TestVerifyExisting_HeadErrorIsNotCorruption(t *testing.T) {
	files := twoFiles()
	info, _, _ := buildTestTorrent(t, mib, files)
	e := newStoreEnv(t, info, files)
	e.seedStored(files, nil)
	e.s3.failHead = map[string]bool{contentKey(files[0].bytes): true}
	if stats := e.verifyExisting(true); stats.BadFiles != 0 || stats.Errors == 0 || stats.Clean != 0 || len(e.fileRows()) != 2 {
		t.Fatalf("stats %+v: want an error, nothing invalidated, not clean", stats)
	}
}

// An S3 read error is not corruption: the object stays. Before, any error from
// the interior check deleted the object and re-queued its resources.
func TestVerifyExisting_ReadErrorIsNotCorruption(t *testing.T) {
	files := twoFiles()
	info, _, _ := buildTestTorrent(t, mib, files)
	e := newStoreEnv(t, info, files)
	e.seedStored(files, nil)
	e.s3.failGet = map[string]bool{contentKey(files[0].bytes): true}
	stats := e.verifyExisting(false)
	if stats.BadFiles != 0 || stats.Errors == 0 || stats.Clean != 0 || len(e.fileRows()) != 2 {
		t.Fatalf("stats %+v rows %d: want an error counted, nothing invalidated, not clean", stats, len(e.fileRows()))
	}
}

// A truncated object is not reused when its resource is stored again: dedup
// compares the object's size, not only that it exists.
func TestStore_TruncatedObjectNotReused(t *testing.T) {
	files := twoFiles()
	info, _, _ := buildTestTorrent(t, mib, files)
	e := newStoreEnv(t, info, files)
	e.seedStored(files, map[string][]byte{"a": files[0].bytes[:10*mib]})
	if err := e.store(); err != nil {
		t.Fatalf("store: %v", err)
	}
	e.assertStored(files)
}

// The content-hash dedup checks the object's size too: a stored row reached
// by hash alone (no path match) with a truncated object is uploaded again.
func TestStore_HashDedupChecksSize(t *testing.T) {
	files := twoFiles()
	info, _, _ := buildTestTorrent(t, mib, files)
	e := newStoreEnv(t, info, files)
	keyA := contentKey(files[0].bytes)
	e.s3.objects[keyA] = files[0].bytes[:10*mib]
	if _, err := e.db.Exec(`INSERT INTO file (hash, status, total_size, stored_size) VALUES (?, ?, ?, ?)`, keyA, StatusStored, len(files[0].bytes), len(files[0].bytes)); err != nil {
		t.Fatal(err)
	}
	if err := e.store(); err != nil {
		t.Fatalf("store: %v", err)
	}
	e.assertStored(files)
}

// A HEAD failing after the upload completed does not fail the store: the
// retry would upload the whole file again.
func TestStore_StatErrorAfterCompleteKeepsUpload(t *testing.T) {
	files := twoFiles()
	info, _, _ := buildTestTorrent(t, mib, files)
	e := newStoreEnv(t, info, files)
	e.s3.failHead = map[string]bool{contentKey(files[0].bytes): true}
	if err := e.store(); err != nil {
		t.Fatalf("store: %v", err)
	}
	e.assertStored(files)
}

// A multipart upload that completes into an object shorter than the file
// fails the store; before, such objects were recorded stored.
func TestStore_ShortCompletedObjectFails(t *testing.T) {
	files := twoFiles()
	info, _, _ := buildTestTorrent(t, mib, files)
	e := newStoreEnv(t, info, files)
	e.s3.dropLastPart = true
	if err := e.store(); err == nil {
		t.Fatal("store succeeded although S3 holds a short object")
	}
	var linked int
	if _, err := e.db.QueryOne(pg.Scan(&linked), `SELECT count(*) FROM resource_file`); err != nil {
		t.Fatal(err)
	}
	if linked != 0 {
		t.Fatalf("%d files linked after a short upload", linked)
	}
	e.s3.dropLastPart = false
	if err := e.store(); err != nil {
		t.Fatalf("retry: %v", err)
	}
	e.assertStored(files)
}

// A pure v2 torrent has no v1 piece hashes to verify against; it is stored
// unverified (as before verification existed) instead of failing every retry.
func TestStore_PureV2StoredUnverified(t *testing.T) {
	data := pattern(10, 6*mib+5)
	info := &metainfo.Info{Name: "t", PieceLength: mib, MetaVersion: 2,
		FileTree: metainfo.FileTree{File: metainfo.FileTreeFile{Length: int64(len(data)), PiecesRoot: string(make([]byte, 32))}}}
	files := []testFile{{"t", data}}
	e := newStoreEnv(t, info, files)
	if err := e.store(); err != nil {
		t.Fatalf("store: %v", err)
	}
	e.assertStored(files)
}

// A deletion queued while the files upload (a ban mid-store) wins: the store
// does not mark the resource stored, and the deletion that follows removes
// every object it uploaded. Before, the final UPDATE turned
// queued_for_deletion back into stored and the copy stayed.
func TestStore_DeletionQueuedDuringUploadWins(t *testing.T) {
	files := twoFiles()
	info, _, _ := buildTestTorrent(t, mib, files)
	e := newStoreEnv(t, info, files)
	queued := false
	e.src.mutate = func(name string, start, end int64, data []byte) {
		if name == "b" && !queued {
			queued = true
			if _, err := ResourceQueueForDeletion(context.Background(), e.db, "ih"); err != nil {
				t.Error(err)
			}
		}
	}
	if err := e.store(); err == nil || !strings.Contains(err.Error(), "queued_for_deletion") {
		t.Fatalf("store: want it to leave the queued deletion alone, got %v", err)
	}
	e.assertStored(files)
	res, err := e.w.tryClaim(context.Background(), e.db, "pod-a#0", false)
	if err != nil || res == nil || res.Status != StatusDeleting {
		t.Fatalf("claim after the store = %+v (%v), want the deletion", res, err)
	}
	if err := e.w.handleDelete(context.Background(), e.db, "ih"); err != nil {
		t.Fatalf("delete: %v", err)
	}
	for _, f := range files {
		if e.s3.object(contentKey(f.bytes)) != nil {
			t.Errorf("%s: object left in S3 after the deletion", f.name)
		}
	}
}

// A store queued while the resource is being deleted (PUT /resource during
// it) wins: the deletion keeps the row and the worker stores it again.
// Before, the deletion removed the row and the request with it.
func TestDelete_StoreQueuedDuringDeletionWins(t *testing.T) {
	files := twoFiles()
	info, _, _ := buildTestTorrent(t, mib, files)
	e := newStoreEnv(t, info, files)
	e.seedStored(files, nil)
	if _, err := e.db.Exec(`UPDATE resource SET status = ? WHERE resource_id = 'ih'`, StatusDeleting); err != nil {
		t.Fatal(err)
	}
	queued := false
	e.s3.afterDelete = func(string) {
		if !queued {
			queued = true
			if _, err := ResourceQueueForStoring(context.Background(), e.db, "ih", nil, false); err != nil {
				t.Error(err)
			}
		}
	}
	if err := e.w.handleDelete(context.Background(), e.db, "ih"); err == nil || !strings.Contains(err.Error(), "queued_for_storing") {
		t.Fatalf("delete: want it to keep the queued store, got %v", err)
	}
	e.s3.afterDelete = nil
	res, err := e.w.tryClaim(context.Background(), e.db, "pod-a#0", false)
	if err != nil || res == nil || res.Status != StatusStoring {
		t.Fatalf("claim after the deletion = %+v (%v), want the store", res, err)
	}
	if err := e.store(); err != nil {
		t.Fatalf("store: %v", err)
	}
	e.assertStored(files)
}

// A row gone by the end of the deletion (PUT then DELETE /resource during it,
// or another worker that took the lease and finished) is a finished
// deletion, not a failure.
func TestDelete_RowGoneMeanwhileIsDone(t *testing.T) {
	files := twoFiles()
	info, _, _ := buildTestTorrent(t, mib, files)
	e := newStoreEnv(t, info, files)
	e.seedStored(files, nil)
	if _, err := e.db.Exec(`UPDATE resource SET status = ? WHERE resource_id = 'ih'`, StatusDeleting); err != nil {
		t.Fatal(err)
	}
	gone := false
	e.s3.afterDelete = func(string) {
		if !gone {
			gone = true
			if _, err := ResourceQueueForStoring(context.Background(), e.db, "ih", nil, false); err != nil {
				t.Error(err)
			}
			if _, err := ResourceQueueForDeletion(context.Background(), e.db, "ih"); err != nil {
				t.Error(err)
			}
		}
	}
	if err := e.w.handleDelete(context.Background(), e.db, "ih"); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if cur, err := ResourceGetByID(context.Background(), e.db, "ih"); err != nil || cur != nil {
		t.Fatalf("resource after the deletion = %+v (%v), want it gone", cur, err)
	}
	for _, f := range files {
		if e.s3.object(contentKey(f.bytes)) != nil {
			t.Errorf("%s: object left in S3 after the deletion", f.name)
		}
	}
}

// ---- private torrents: the pledgers' uids ----

// A pledger without a tracker record is skipped; the run is signed with the
// first one that lists.
func TestStore_PrivateTriesNextUid(t *testing.T) {
	files := twoFiles()
	info, _, _ := buildTestTorrent(t, mib, files)
	e := newStoreEnv(t, info, files)
	setUIDs(e, uid0, uid1, uid2)
	e.src.gate = refuseExcept(uid1)
	if err := e.store(); err != nil {
		t.Fatalf("store: %v", err)
	}
	e.assertStored(files)
	calls := e.src.apiCalls
	if calls[0] != "list vault/"+uid0 || calls[1] != "list vault/"+uid1 {
		t.Fatalf("calls %v: want uid0 refused, then uid1", calls)
	}
	for _, c := range calls[1:] {
		if !strings.HasSuffix(c, "vault/"+uid1) {
			t.Fatalf("call %q: the whole run must use uid1", c)
		}
	}
}

func TestStore_PrivateNoPledgerRecord(t *testing.T) {
	files := twoFiles()
	info, _, _ := buildTestTorrent(t, mib, files)
	e := newStoreEnv(t, info, files)
	setUIDs(e, uid0, uid1)
	e.src.gate = refuseExcept()
	err := e.store()
	if err != ErrNoPledgerRecord || err.Error() != "private: no pledger has a tracker record" {
		t.Fatalf("store: %v, want ErrNoPledgerRecord as is", err)
	}
	if want := []string{"list vault/" + uid0, "list vault/" + uid1}; !slices.Equal(e.src.apiCalls, want) {
		t.Fatalf("calls %v, want %v", e.src.apiCalls, want)
	}
}

// No uids: one attempt without a uid, refused like any other.
func TestStore_PrivateNoUidsTriesWithoutUid(t *testing.T) {
	files := twoFiles()
	info, _, _ := buildTestTorrent(t, mib, files)
	e := newStoreEnv(t, info, files)
	e.src.gate = refuseExcept()
	if err := e.store(); err != ErrNoPledgerRecord {
		t.Fatalf("store: %v, want ErrNoPledgerRecord", err)
	}
	if want := []string{"list vault/"}; !slices.Equal(e.src.apiCalls, want) {
		t.Fatalf("calls %v, want %v", e.src.apiCalls, want)
	}
}

// A public resource (no uids) is stored as before: one listing, no uid.
func TestStore_NoUidsSignsWithoutUid(t *testing.T) {
	files := twoFiles()
	info, _, _ := buildTestTorrent(t, mib, files)
	e := newStoreEnv(t, info, files)
	if err := e.store(); err != nil {
		t.Fatalf("store: %v", err)
	}
	e.assertStored(files)
	lists := 0
	for _, c := range e.src.apiCalls {
		if !strings.HasSuffix(c, "vault/") {
			t.Fatalf("call %q: want no uid", c)
		}
		if strings.HasPrefix(c, "list ") {
			lists++
		}
	}
	if lists != 1 {
		t.Fatalf("calls %v: want exactly one listing", e.src.apiCalls)
	}
}

// Only private_torrent moves on to the next pledger: an outage or another
// refusal must not burn every pledger and record a false reason.
func TestStore_UidFallbackOnlyOnPrivateTorrent(t *testing.T) {
	for _, tc := range []struct {
		status int
		body   string
	}{
		{http.StatusServiceUnavailable, `{"error":"x","code":"store_outdated"}`},
		{http.StatusForbidden, `{"error":"x","code":"private_unavailable"}`},
		{http.StatusForbidden, `{"error":"forbidden"}`},
	} {
		t.Run(fmt.Sprintf("%d %s", tc.status, tc.body), func(t *testing.T) {
			files := twoFiles()
			info, _, _ := buildTestTorrent(t, mib, files)
			e := newStoreEnv(t, info, files)
			setUIDs(e, uid0, uid1)
			e.src.gate = func(uid string) (int, string) {
				if uid == uid0 {
					return tc.status, tc.body
				}
				return 0, ""
			}
			err := e.store()
			if err == nil || errors.Is(err, ErrNoPledgerRecord) {
				t.Fatalf("store: %v, want the failure itself", err)
			}
			for _, c := range e.src.apiCalls {
				if strings.Contains(c, uid1) {
					t.Fatalf("calls %v: uid1 tried after a failure that is not private_torrent", e.src.apiCalls)
				}
			}
		})
	}
}

func TestVerifyExisting_SignsWithPledgerUid(t *testing.T) {
	files := twoFiles()
	info, _, _ := buildTestTorrent(t, mib, files)
	e := newStoreEnv(t, info, files)
	e.seedStored(files, nil)
	setUIDs(e, uid0, uid1)
	e.src.gate = refuseExcept(uid1)
	if stats := e.verifyExisting(true); stats.Errors != 0 || stats.Clean != 1 {
		t.Fatalf("stats %+v: want clean", stats)
	}
	calls := e.src.apiCalls
	if len(calls) < 2 || calls[0] != "list vault/"+uid0 || calls[1] != "list vault/"+uid1 {
		t.Fatalf("calls %v: want uid0 refused, then uid1", calls)
	}
	exports := 0
	for _, c := range calls {
		if strings.HasPrefix(c, "export ") {
			exports++
			if c != "export vault/"+uid1 {
				t.Fatalf("call %q: exports must use uid1", c)
			}
		}
	}
	if exports == 0 {
		t.Fatalf("calls %v: no export", calls)
	}
}

// No pledger lists: the resource is skipped, nothing invalidated.
func TestVerifyExisting_NoPledgerRecordSkipsResource(t *testing.T) {
	files := twoFiles()
	info, _, _ := buildTestTorrent(t, mib, files)
	e := newStoreEnv(t, info, files)
	e.seedStored(files, nil)
	setUIDs(e, uid0)
	e.src.gate = refuseExcept()
	if stats := e.verifyExisting(true); stats.Errors != 1 {
		t.Fatalf("stats %+v: want one error", stats)
	}
	if len(e.fileRows()) != 2 {
		t.Fatal("files were removed")
	}
	if r, err := ResourceGetByID(context.Background(), e.db, "ih"); err != nil || r.Status != StatusStored {
		t.Fatalf("resource %+v (%v), want it left stored", r, err)
	}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// How long a transfer may hold its loop while the torrent gives nothing: a
// low-priority one waits less for its first file's edges and reconnects once.
func TestStore_LowPriorityHoldsItsLoopLess(t *testing.T) {
	fastRetries(t)
	for _, tc := range []struct {
		low          bool
		first, later time.Duration // the wait for the edges of a file
		opens        int           // of a file whose edges come and body does not
	}{{false, 20 * time.Minute, 20 * time.Minute, 4}, {true, 5 * time.Minute, 20 * time.Minute, 2}} {
		t.Run(fmt.Sprintf("low=%v", tc.low), func(t *testing.T) {
			files := twoFiles()
			info, _, _ := buildTestTorrent(t, mib, files)
			e := newStoreEnv(t, info, files)
			if _, err := e.db.Exec(`UPDATE resource SET low_priority = ? WHERE resource_id = 'ih'`, tc.low); err != nil {
				t.Fatal(err)
			}
			waits := map[string]time.Duration{}
			e.w.api.cl = &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
				if at, ok := r.Context().Deadline(); ok && strings.HasPrefix(r.Header.Get("Range"), "bytes=0-5") {
					waits[r.URL.Path] = time.Until(at).Round(time.Minute)
				}
				return http.DefaultTransport.RoundTrip(r)
			})}
			edge := map[string]int64{"a": int64(len(files[0].bytes)) - 500*1024, "b": int64(len(files[1].bytes)) - 500*1024}
			e.src.cut = func(name string, start, end int64) int {
				if name == "b" && end < 0 && start < edge["b"] {
					return 0
				}
				return -1
			}
			if err := e.store(); err == nil {
				t.Fatal("stored a file whose body never came")
			}
			if waits["/ih/a"] != tc.first || waits["/ih/b"] != tc.later {
				t.Errorf("edges waited for %v, want %v for a and %v for b", waits, tc.first, tc.later)
			}
			opens := 0
			for _, o := range e.src.opens {
				if o == "b@0" {
					opens++
				}
			}
			if opens != tc.opens {
				t.Errorf("b opened %d times, want %d: %v", opens, tc.opens, e.src.opens)
			}
		})
	}
}
