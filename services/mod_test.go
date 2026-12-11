package services

// The ~v mod's HTTP answers (contract §2.3 steps in order), its listener, flag
// and start line. Postgres: VAULT_TEST_PG_DSN (see testDB).

import (
	"context"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	log "github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
	"github.com/urfave/cli"
	cs "github.com/webtor-io/common-services"
	"google.golang.org/grpc/codes"
)

const (
	modTorrent = "0123456789abcdef0123456789abcdef01234567"
	modUpload  = "9c5db5752b7c0123456789abcdef0123456789ab" // kind 0
	modUploadF = "9c5db5752b7cf123456789abcdef0123456789ab" // kind f
)

// modReq is a request as THP sends it to the mod: the file's name as the URL
// path, the client's query and THP's headers.
func modReq(method, id, xpath, query string) *http.Request {
	r := httptest.NewRequest(method, "/", nil)
	r.URL.Path = "/" + path.Base(xpath)
	r.URL.RawQuery = query
	r.Header.Set("X-Source-Url", "http://thp.test/"+id+xpath+"?token=T&"+query)
	r.Header.Set("X-Info-Hash", id)
	r.Header.Set("X-Path", xpath)
	return r
}

func withHeader(r *http.Request, k, v string) *http.Request {
	if v == "" {
		r.Header.Del(k)
	} else {
		r.Header.Set(k, v)
	}
	return r
}

// modHit serves r and checks what every answer of the mod must hold: code,
// X-Vault-Mod, one more vault_mod_total of the id's class and the outcome, no
// body, Content-Length 0 except on a HEAD's 200, Location only on a 302
// (X-Source-Url unless the copy's), Allow on a 405, the verdict headers on a
// 424 and on nothing else.
func modHit(t *testing.T, m *Mod, r *http.Request, code int, outcome string) *httptest.ResponseRecorder {
	t.Helper()
	class := modClass(r.Header.Get("X-Info-Hash"))
	before := testutil.ToFloat64(modTotal.WithLabelValues(class, outcome))
	rec := httptest.NewRecorder()
	m.ServeHTTP(rec, r)
	h := rec.Header()
	if rec.Code != code || h.Get(modHeader) != outcome {
		t.Fatalf("%s %s: %d %s %q, want %d %q", r.Method, r.Header.Get("X-Path"), rec.Code, modHeader, h.Get(modHeader), code, outcome)
	}
	if d := testutil.ToFloat64(modTotal.WithLabelValues(class, outcome)) - before; d != 1 {
		t.Errorf("vault_mod_total{%s, %s} grew by %v, want 1", class, outcome, d)
	}
	if rec.Body.Len() != 0 {
		t.Errorf("body %q, want none", rec.Body.String())
	}
	if cl := h.Get("Content-Length"); code != http.StatusOK && cl != "0" {
		t.Errorf("Content-Length %q, want 0", cl)
	}
	loc := h.Get("Location")
	switch {
	case code != http.StatusFound && loc != "":
		t.Errorf("Location on a %d", code)
	case code == http.StatusFound && outcome != "location" && loc != r.Header.Get("X-Source-Url"):
		t.Errorf("Location %q, want X-Source-Url", loc)
	}
	if code == http.StatusMethodNotAllowed && h.Get("Allow") != "GET, HEAD" {
		t.Errorf("Allow %q, want GET, HEAD", h.Get("Allow"))
	}
	if code == http.StatusFailedDependency && (h.Get("X-Link-Error") != "verdict" || h.Get("Retry-After") != "5") {
		t.Errorf("X-Link-Error %q, Retry-After %q; want verdict, 5", h.Get("X-Link-Error"), h.Get("Retry-After"))
	}
	if code != http.StatusFailedDependency && (h.Get("X-Link-Error") != "" || h.Get("Retry-After") != "") {
		t.Errorf("X-Link-Error %q, Retry-After %q on a %d", h.Get("X-Link-Error"), h.Get("Retry-After"), code)
	}
	return rec
}

// modLeaks fails when a log line carries a source address, a token, a copy's
// address or one of the request paths.
func modLeaks(t *testing.T, hook *logtest.Hook, paths ...string) {
	t.Helper()
	logLeaks(t, hook, append([]string{"thp.test", "token=T", "s3-cache.test"}, paths...)...)
}

// modLog are the messages of the mod's lines at level.
func modLog(hook *logtest.Hook, level log.Level) []*log.Entry {
	var out []*log.Entry
	for _, e := range hook.AllEntries() {
		if e.Level == level && strings.HasPrefix(e.Message, "vault mod:") {
			out = append(out, e)
		}
	}
	return out
}

// modCtx is a cli context of the web and mod flags, MOD_PORT unset.
func modCtx(t *testing.T, args ...string) *cli.Context {
	t.Helper()
	t.Setenv("MOD_PORT", "")
	_ = os.Unsetenv("MOD_PORT")
	app := cli.NewApp()
	app.Flags = RegisterWebFlags(RegisterModFlags(nil))
	set := flag.NewFlagSet("t", flag.ContinueOnError)
	for _, f := range app.Flags {
		f.Apply(set)
	}
	if err := set.Parse(args); err != nil {
		t.Fatal(err)
	}
	return cli.NewContext(app, set, nil)
}

// P3 Review Focus 5, contract P3 joint 1: word for word rest-api's
// modClassVectors (services/vault_copies_test.go), the ids For gives ~v.
// Change both or neither: an id rest-api gives ~v and the mod calls "other"
// answers 404 to the viewer.
func TestModClass(t *testing.T) {
	for _, tc := range []struct{ name, id, class string }{
		{"link", "a71016d624820123456789abcdef0123456789ab", "link"},
		{"link upper case", "A71016D624820123456789ABCDEF0123456789AB", "other"},
		{"upload kind 0", "9c5db5752b7c0123456789abcdef0123456789ab", "other"},
		{"upload kind 1", "9c5db5752b7c1123456789abcdef0123456789ab", "other"},
		{"upload kind f", "9c5db5752b7cf123456789abcdef0123456789ab", "other"},
		{"torrent", "08ada5a7a6183aae1e09d831df6748d566095a10", "torrent"},
		{"torrent upper case", "08ADA5A7A6183AAE1E09D831DF6748D566095A10", "other"},
		{"39 chars", "08ada5a7a6183aae1e09d831df6748d566095a1", "other"},
		{"v", "v", "other"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := modClass(tc.id); got != tc.class {
				t.Errorf("modClass(%s) = %q, want %q", tc.id, got, tc.class)
			}
		})
	}
}

func TestModSteps(t *testing.T) {
	hook := logHook(t)
	f := &fakeVerdict{}
	m := newMod(&Web{pg: pgAt(t, "", "")}, verdictStore(f))
	if n := testutil.CollectAndCount(modTotal); n != 42 {
		t.Fatalf("%d vault_mod_total series, want 42", n)
	}
	get := func(id, xpath, query string) *http.Request { return modReq(http.MethodGet, id, xpath, query) }
	for _, tc := range []struct {
		name    string
		r       *http.Request
		code    int
		outcome string
	}{
		{"delete", modReq(http.MethodDelete, linkID, modPath, ""), http.StatusMethodNotAllowed, "method"},
		{"put", modReq(http.MethodPut, linkID, modPath, ""), http.StatusMethodNotAllowed, "method"},
		{"no source", withHeader(get(linkID, modPath, ""), "X-Source-Url", ""), http.StatusBadRequest, "bad_request"},
		{"relative source", withHeader(get(linkID, modPath, ""), "X-Source-Url", "/x"), http.StatusBadRequest, "bad_request"},
		{"ftp source", withHeader(get(linkID, modPath, ""), "X-Source-Url", "ftp://thp.test/x"), http.StatusBadRequest, "bad_request"},
		{"upload kind f", get(modUploadF, modPath, ""), http.StatusNotFound, "class"},
		{"upload", get(modUpload, modPath, ""), http.StatusNotFound, "class"},
		{"upper case", get(strings.ToUpper(linkID), modPath, ""), http.StatusNotFound, "class"},
		{"torrent upper case", get(strings.ToUpper(modTorrent), modTorrentPath, ""), http.StatusNotFound, "class"},
		{"first segment v", withHeader(get(linkID, modPath, ""), "X-Info-Hash", "v"), http.StatusNotFound, "class"},
		{"upload with stats", get(modUpload, modPath, "stats=true"), http.StatusNotFound, "class"},
		{"torrent nested", get(modTorrent, "/d/x~v/x", ""), http.StatusBadRequest, "bad_request"},
		{"torrent with stats", get(modTorrent, modTorrentPath, "stats=true"), http.StatusFound, "query"},
		{"torrent no db", get(modTorrent, modTorrentPath, ""), http.StatusFound, "db_error"},
		{"nested", get(linkID, "/x~v/x", ""), http.StatusBadRequest, "bad_request"},
		{"nested extra", get(linkID, "/x~v:a/x", ""), http.StatusBadRequest, "bad_request"},
		{"nested tail", get(linkID, "/x~v", ""), http.StatusBadRequest, "bad_request"},
		{"stats", get(linkID, modPath, "stats=true"), http.StatusFound, "query"},
		{"warmup", get(linkID, modPath, "warmup=1"), http.StatusFound, "query"},
		{"done", get(linkID, modPath, "done=1"), http.StatusFound, "query"},
		{"no db", get(linkID, modPath, ""), http.StatusFailedDependency, "db_error"},
		{"tilde-v in a name", get(linkID, "/a~vb.mp4", ""), http.StatusFailedDependency, "db_error"},
	} {
		t.Run(tc.name, func(t *testing.T) { modHit(t, m, tc.r, tc.code, tc.outcome) })
	}
	if n, np := f.n(), f.np(); n != 0 || np != 0 {
		t.Errorf("Files called %d times, Pull %d; want 0 and 0", n, np)
	}
	modLeaks(t, hook, modPath, "/x~v", "/a~vb", "/d/")
}

func TestModOff(t *testing.T) {
	hook := logHook(t)
	m := newMod(&Web{pg: pgAt(t, "", "")}, nil)
	modHit(t, m, modReq(http.MethodGet, linkID, modPath, ""), http.StatusFound, "off")
	modHit(t, m, modReq(http.MethodGet, modUpload, modPath, ""), http.StatusNotFound, "class")
	modHit(t, m, modReq(http.MethodGet, modTorrent, modTorrentPath, ""), http.StatusFound, "off")
	modLeaks(t, hook, modPath, "/d/")
}

// As in prod, S3 and S3_CACHE_URL are both set and the objects are in S3:
// s3-cache answers and S3 is never asked (contract §1.7, M6).
func TestModAnswers(t *testing.T) {
	w, db, s3 := storeWeb(t, "http://s3-cache.test")
	hook := logHook(t)
	const p2 = "/a, b+c.mp4"
	id, id2 := modTestID(), modTestID()
	key, key2 := linkObjectKey(id, modPath), linkObjectKey(id2, p2)
	seedFile(t, db, id, 2, modPath, key, 2)
	seedFile(t, db, id2, 2, p2, key2, 2)
	s3.mu.Lock()
	s3.objects[key], s3.objects[key2] = []byte("x"), []byte("x")
	s3.mu.Unlock()
	heads := s3.headCount()
	f := &fakeVerdict{}
	m := newMod(w, verdictStore(f))
	fromHeader := modReq(http.MethodGet, id2, p2, "")
	fromHeader.URL.Path = "/x"
	for _, tc := range []struct {
		name    string
		r       *http.Request
		outcome string
		loc     string
	}{
		{"get", modReq(http.MethodGet, id, modPath, ""), "location", "http://s3-cache.test/" + key},
		{"head", withHeader(modReq(http.MethodHead, id, modPath, ""), "Range", "bytes=0-0"), "location", "http://s3-cache.test/" + key},
		{"other path", modReq(http.MethodGet, id, "/c.mp4", ""), "not_stored", ""},
		{"path from header", fromHeader, "location", "http://s3-cache.test/" + key2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := modHit(t, m, tc.r, http.StatusFound, tc.outcome)
			if loc := rec.Header().Get("Location"); tc.loc != "" && loc != tc.loc {
				t.Errorf("Location %q, want %q", loc, tc.loc)
			}
		})
	}
	if n := f.n(); n != 2 {
		t.Errorf("Files called %d times, want 2: one load per id", n)
	}
	if n := s3.headCount() - heads; n != 0 {
		t.Errorf("%d HEADs in S3, want 0 in s3-cache mode", n)
	}
	modLeaks(t, hook, modPath, "b+c", "/c.mp4")
}

func TestModTorrentAnswers(t *testing.T) {
	w, db, s3 := storeWeb(t, "http://s3-cache.test")
	hook := logHook(t)
	id := modTorrentID()
	key := linkObjectKey(id, modTorrentPath)
	seedFile(t, db, id, 2, modTorrentPath, key, 2)
	s3.mu.Lock()
	s3.objects[key] = []byte("x")
	s3.mu.Unlock()
	heads := s3.headCount()
	f := &fakeVerdict{}
	m := newMod(w, verdictStore(f))
	before := testutil.ToFloat64(modTotal.WithLabelValues("torrent", "location"))
	for _, tc := range []struct {
		name    string
		r       *http.Request
		outcome string
		loc     string
	}{
		{"get", modReq(http.MethodGet, id, modTorrentPath, ""), "location", "http://s3-cache.test/" + key},
		{"head", withHeader(modReq(http.MethodHead, id, modTorrentPath, ""), "Range", "bytes=0-0"), "location", "http://s3-cache.test/" + key},
		{"other path", modReq(http.MethodGet, id, "/d/c.mkv", ""), "not_stored", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := modHit(t, m, tc.r, http.StatusFound, tc.outcome)
			if loc := rec.Header().Get("Location"); tc.loc != "" && loc != tc.loc {
				t.Errorf("Location %q, want %q", loc, tc.loc)
			}
		})
	}
	if n, np := f.n(), f.np(); n != 0 || np != 1 {
		t.Errorf("Files called %d times, Pull %d; want 0 and 1", n, np)
	}
	if d := testutil.ToFloat64(modTotal.WithLabelValues("torrent", "location")) - before; d != 2 {
		t.Errorf("vault_mod_total{torrent, location} grew by %v, want 2", d)
	}
	if n := s3.headCount() - heads; n != 0 {
		t.Errorf("%d HEADs in S3, want 0 in s3-cache mode", n)
	}
	modLeaks(t, hook, "/d/")
}

// P3 Review Focus 2, contract P3 joint 3: a failure is a 424 for a link and a
// 302 to the source (the seeder) for a torrent.
func TestModFailures(t *testing.T) {
	w, db, _ := storeWeb(t, "http://s3-cache.test")
	hook := logHook(t)
	id, tid := modTestID(), modTorrentID()
	seedFile(t, db, id, 2, modPath, linkObjectKey(id, modPath), 2)
	seedFile(t, db, tid, 2, modTorrentPath, linkObjectKey(tid, modTorrentPath), 2)
	for _, tc := range []struct {
		name    string
		m       *Mod
		r       *http.Request
		code    int
		outcome string
	}{
		{"store unavailable", newMod(w, verdictStore(&fakeVerdict{code: codes.Unavailable})), modReq(http.MethodGet, id, modPath, ""), http.StatusFailedDependency, "verdict_error"},
		{"PG not listening", newMod(&Web{pg: pgAt(t, "127.0.0.1", "1")}, verdictStore(&fakeVerdict{})), modReq(http.MethodGet, id, modPath, ""), http.StatusFailedDependency, "db_error"},
		{"torrent store unavailable", newMod(w, verdictStore(&fakeVerdict{pull: codes.Unavailable})), modReq(http.MethodGet, tid, modTorrentPath, ""), http.StatusFound, "verdict_error"},
		{"torrent PG not listening", newMod(&Web{pg: pgAt(t, "127.0.0.1", "1")}, verdictStore(&fakeVerdict{})), modReq(http.MethodGet, tid, modTorrentPath, ""), http.StatusFound, "db_error"},
		{"torrent no verdict", newMod(w, verdictStore(&fakeVerdict{pull: codes.NotFound})), modReq(http.MethodGet, tid, modTorrentPath, ""), http.StatusFound, "no_verdict"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			modHit(t, tc.m, tc.r, tc.code, tc.outcome)
		})
	}
	modLeaks(t, hook, modPath, "/d/")
}

func TestModHeadPresign(t *testing.T) {
	w, db, s3 := storeWeb(t, "")
	hook := logHook(t)
	id := modTestID()
	key := linkObjectKey(id, modPath)
	seedFile(t, db, id, 2, modPath, key, 2)
	s3.objects[key] = []byte("0123456789")
	m := newMod(w, verdictStore(&fakeVerdict{}))

	h := modHit(t, m, modReq(http.MethodHead, id, modPath, ""), http.StatusOK, "location").Header()
	if h.Get("Content-Length") != "10" || h.Get("Accept-Ranges") != "bytes" || h.Get("Content-Type") == "" {
		t.Errorf("HEAD: Content-Length %q, Accept-Ranges %q, Content-Type %q; want 10, bytes, a type",
			h.Get("Content-Length"), h.Get("Accept-Ranges"), h.Get("Content-Type"))
	}
	if loc := modHit(t, m, modReq(http.MethodGet, id, modPath, ""), http.StatusFound, "location").Header().Get("Location"); !strings.Contains(loc, "X-Amz-Signature=") {
		t.Errorf("GET: Location is not a signed address")
	}

	s3.mu.Lock()
	delete(s3.objects, key) // the decision stays cached
	s3.mu.Unlock()
	h = modHit(t, m, modReq(http.MethodHead, id, modPath, ""), http.StatusFailedDependency, "s3_error").Header()
	if h.Get("Content-Type") != "" || h.Get("ETag") != "" {
		t.Errorf("a failed HEAD carries the copy's headers")
	}
	warns := modLog(hook, log.WarnLevel)
	if len(warns) != 1 {
		t.Fatalf("%d Warn lines, want 1", len(warns))
	}
	e := warns[0]
	if msg := e.Data[log.ErrorKey].(error).Error(); !strings.HasPrefix(msg, "head: ") || e.Data["id"] != id || e.Data["outcome"] != "s3_error" {
		t.Errorf("Warn %q %v, want head: <code> with id and outcome s3_error", msg, e.Data)
	}
	modLeaks(t, hook, modPath, key, "X-Amz", "/vault/")

	// A torrent: the same HEAD, and a failed one passes to the seeder.
	hook.Reset()
	tid := modTorrentID()
	tkey := linkObjectKey(tid, modTorrentPath)
	seedFile(t, db, tid, 2, modTorrentPath, tkey, 2)
	s3.mu.Lock()
	s3.objects[tkey] = []byte("0123456789")
	s3.mu.Unlock()
	if h := modHit(t, m, modReq(http.MethodHead, tid, modTorrentPath, ""), http.StatusOK, "location").Header(); h.Get("Content-Length") != "10" {
		t.Errorf("torrent HEAD: Content-Length %q, want 10", h.Get("Content-Length"))
	}
	s3.mu.Lock()
	delete(s3.objects, tkey)
	s3.mu.Unlock()
	modHit(t, m, modReq(http.MethodHead, tid, modTorrentPath, ""), http.StatusFound, "s3_error")
	warns = modLog(hook, log.WarnLevel)
	if len(warns) != 1 {
		t.Fatalf("torrent: %d Warn lines, want 1", len(warns))
	}
	e = warns[0]
	if msg := e.Data[log.ErrorKey].(error).Error(); !strings.HasPrefix(msg, "head: ") || e.Data["id"] != tid || e.Data["outcome"] != "s3_error" {
		t.Errorf("torrent Warn %q %v, want head: <code> with id and outcome s3_error", msg, e.Data)
	}
	modLeaks(t, hook, "/d/", tkey, "X-Amz", "/vault/")
}

// Contract P3 §1.4: in presigned mode a GET's address is signed in the
// request; a failure is a link's 424 and a torrent's 302 to the source, and
// its Warn carries the aws code only.
func TestModPresign(t *testing.T) {
	w, db, s3 := storeWeb(t, "")
	s3cl := w.s3
	hook := logHook(t)
	for _, g := range []struct {
		class, path string
		id          func() string
		failed      int
	}{
		{"link", modPath, modTestID, http.StatusFailedDependency},
		{"torrent", modTorrentPath, modTorrentID, http.StatusFound},
	} {
		t.Run(g.class, func(t *testing.T) {
			for _, tc := range []struct {
				name string
				prep func(key string)
				warn string // the Warn's error, "" for none; "presign: " a prefix
			}{
				{"signed", func(key string) {
					s3.mu.Lock()
					s3.objects[key] = []byte("x")
					s3.mu.Unlock()
				}, ""},
				{"object missing", func(string) {}, "presign: "},
				{"S3 down", func(string) {
					w.s3 = cs.NewS3Client(testPGContext(t, "--aws-access-key-id=k", "--aws-secret-access-key=s", "--aws-region=de", "--aws-endpoint=http://127.0.0.1:1", "--aws-no-ssl"), http.DefaultClient)
				}, "presign: "},
				{"no S3", func(string) { w.s3 = nil }, "presign: S3 is not configured"},
			} {
				t.Run(tc.name, func(t *testing.T) {
					w.s3 = s3cl // S3 down and no S3 change it
					id := g.id()
					key := linkObjectKey(id, g.path)
					seedFile(t, db, id, 2, g.path, key, 2)
					tc.prep(key)
					m := newMod(w, verdictStore(&fakeVerdict{}))
					hook.Reset()
					code, outcome := http.StatusFound, "location"
					if tc.warn != "" {
						code, outcome = g.failed, "s3_error"
					}
					rec := modHit(t, m, modReq(http.MethodGet, id, g.path, ""), code, outcome)
					if loc := rec.Header().Get("Location"); tc.warn == "" && (!strings.Contains(loc, "/vault/"+key+"?") || !strings.Contains(loc, "X-Amz-Signature=")) {
						t.Errorf("Location is not a signed address of the object")
					}
					warns := modLog(hook, log.WarnLevel)
					want := 0
					if tc.warn != "" {
						want = 1
					}
					if len(warns) != want {
						t.Fatalf("%d Warn lines, want %d", len(warns), want)
					}
					if want == 1 {
						e := warns[0]
						msg := e.Data[log.ErrorKey].(error).Error()
						if !strings.HasPrefix(msg, tc.warn) || (!strings.HasSuffix(tc.warn, " ") && msg != tc.warn) || e.Data["id"] != id || e.Data["outcome"] != "s3_error" {
							t.Errorf("Warn %q %v, want %q… with id and outcome s3_error", msg, e.Data, tc.warn)
						}
					}
					modLeaks(t, hook, g.path, key, "X-Amz", "/vault/")
				})
			}
		})
	}
}

// P3 Review Focus 4: a torrent of 200 stored files in presigned mode, 50 ms a
// HEAD. A GET signs its own file, so one HEAD within a second, not 200 HEADs
// in the load's 3 s.
func TestModPresignManyFiles(t *testing.T) {
	w, db, s3 := storeWeb(t, "")
	hook := logHook(t)
	id := modTorrentID()
	for i := 0; i < 200; i++ {
		p := fmt.Sprintf("/d/%03d.mkv", i)
		key := linkObjectKey(id, p)
		seedFile(t, db, id, 2, p, key, 2)
		s3.mu.Lock()
		s3.objects[key] = []byte("x")
		s3.mu.Unlock()
	}
	s3.mu.Lock()
	s3.headDelay = 50 * time.Millisecond
	s3.mu.Unlock()
	before := s3.headCount()
	m := newMod(w, verdictStore(&fakeVerdict{}))
	start := time.Now()
	rec := modHit(t, m, modReq(http.MethodGet, id, "/d/007.mkv", ""), http.StatusFound, "location")
	if el := time.Since(start); el > time.Second {
		t.Errorf("answered in %v, want 1s at most", el)
	}
	if loc := rec.Header().Get("Location"); !strings.Contains(loc, "/vault/"+linkObjectKey(id, "/d/007.mkv")+"?") {
		t.Errorf("Location is not the signed address of the file")
	}
	if n := s3.headCount() - before; n != 1 {
		t.Errorf("%d HEADs in S3, want 1", n)
	}
	modLeaks(t, hook, "/d/", "X-Amz", "/vault/")
}

// Contract §9, joint 14: random paths of one id cost one load.
func TestModOneLoadPerID(t *testing.T) {
	w, db, _ := storeWeb(t, "http://s3-cache.test")
	hook := logHook(t)
	for _, tc := range []struct {
		class, id, path, paths string
		calls                  func(*fakeVerdict) int
	}{
		{"link", modTestID(), modPath, "/r%d.mp4", (*fakeVerdict).n},
		{"torrent", modTorrentID(), modTorrentPath, "/d/r%d.mkv", (*fakeVerdict).np},
	} {
		t.Run(tc.class, func(t *testing.T) {
			seedFile(t, db, tc.id, 2, tc.path, linkObjectKey(tc.id, tc.path), 2)
			f := &fakeVerdict{}
			m := newMod(w, verdictStore(f))
			loads := func() (n uint64) {
				for _, o := range modOutcomes {
					n += modLoads(tc.class, o)
				}
				return
			}
			before := loads()
			for i := 0; i < 100; i++ {
				modHit(t, m, modReq(http.MethodGet, tc.id, fmt.Sprintf(tc.paths, i), ""), http.StatusFound, "not_stored")
			}
			if d := loads() - before; d != 1 || tc.calls(f) != 1 {
				t.Errorf("%d loads, the store called %d times; want 1 and 1", d, tc.calls(f))
			}
		})
	}
	modLeaks(t, hook, "/r1", "/d/")
}

// Contract §9, joint 4: a client that leaves does not cache an error for the
// others waiting on the same id.
func TestModLoaderOutlivesCaller(t *testing.T) {
	w, db, _ := storeWeb(t, "http://s3-cache.test")
	logHook(t)
	id := modTestID()
	seedFile(t, db, id, 2, modPath, linkObjectKey(id, modPath), 2)
	f := &fakeVerdict{delay: 300 * time.Millisecond}
	m := newMod(w, verdictStore(f))
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	first := make(chan struct{})
	go func() {
		defer close(first)
		m.ServeHTTP(httptest.NewRecorder(), modReq(http.MethodGet, id, modPath, "").WithContext(ctx))
	}()
	time.Sleep(100 * time.Millisecond)
	rec := httptest.NewRecorder()
	m.ServeHTTP(rec, modReq(http.MethodGet, id, modPath, ""))
	<-first
	if rec.Code != http.StatusFound || rec.Header().Get(modHeader) != "location" {
		t.Errorf("second request: %d %q, want 302 location", rec.Code, rec.Header().Get(modHeader))
	}
	if n := f.n(); n != 1 {
		t.Errorf("Files called %d times, want 1", n)
	}
}

// Review Focus 1: a name with Cyrillic, ",", "+", "#" and ";" over real HTTP,
// raw in X-Path as THP sends it.
func TestModWirePath(t *testing.T) {
	w, db, _ := storeWeb(t, "http://s3-cache.test")
	hook := logHook(t)
	srv := httptest.NewServer(newMod(w, verdictStore(&fakeVerdict{})))
	defer srv.Close()
	cl := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	for _, tc := range []struct{ id, p string }{
		{modTestID(), "/Фильм, b+c #1;x.mp4"},
		{modTorrentID(), "/Сезон 1/Фильм, b+c #1;x.mkv"},
	} {
		id, p := tc.id, tc.p
		seedFile(t, db, id, 2, p, linkObjectKey(id, p), 2)
		req, err := http.NewRequest(http.MethodGet, srv.URL+"/x", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("X-Source-Url", "http://thp.test/"+id+"/x?token=T")
		req.Header.Set("X-Info-Hash", id)
		req.Header.Set("X-Path", p)
		res, err := cl.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		if loc := res.Header.Get("Location"); res.StatusCode != http.StatusFound || !strings.HasSuffix(loc, "/"+linkObjectKey(id, p)) {
			t.Errorf("%s: %d %s %q, want 302 to the object of the path", modClass(id), res.StatusCode, modHeader, res.Header.Get(modHeader))
		}
	}
	modLeaks(t, hook, "Фильм", "Сезон")
}

// Contract §9, joint 1: the mod's port is not gin's router.
func TestModListener(t *testing.T) {
	logHook(t)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	_ = l.Close()
	m := NewMod(modCtx(t, fmt.Sprintf("--mod-port=%d", port)), &Web{host: "127.0.0.1", pg: pgAt(t, "", "")}, verdictStore(&fakeVerdict{}))
	if m == nil {
		t.Fatal("NewMod = nil with a port")
	}
	go func() { _ = m.Serve() }()
	t.Cleanup(m.Close)
	addr := fmt.Sprintf("127.0.0.1:%d", port)
	for end := time.Now().Add(2 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if c, err := net.Dial("tcp", addr); err == nil {
			_ = c.Close()
			break
		}
		if time.Now().After(end) {
			t.Fatal("the mod's port accepts nothing in 2s")
		}
	}
	do := func(method, target, id string) (*http.Response, string) {
		t.Helper()
		req, err := http.NewRequest(method, "http://"+addr+target, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("X-Source-Url", "http://thp.test/"+id+"/x?token=T")
		req.Header.Set("X-Info-Hash", id)
		req.Header.Set("X-Path", "/x")
		res, err := http.DefaultTransport.RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		body, _ := io.ReadAll(res.Body)
		return res, string(body)
	}
	if res, _ := do(http.MethodDelete, "/resource/"+linkID, linkID); res.StatusCode != http.StatusMethodNotAllowed || res.Header.Get(modHeader) != "method" {
		t.Errorf("DELETE /resource/<link>: %d %q, want 405 method", res.StatusCode, res.Header.Get(modHeader))
	}
	res, body := do(http.MethodGet, "/resource/"+modUpload, modUpload)
	if res.StatusCode != http.StatusNotFound || res.Header.Get(modHeader) != "class" || body != "" || strings.Contains(res.Header.Get("Content-Type"), "application/json") {
		t.Errorf("GET /resource/<upload>: %d %q %q %q, want 404 class, no body, not JSON", res.StatusCode, res.Header.Get(modHeader), body, res.Header.Get("Content-Type"))
	}
	if res, _ := do(http.MethodGet, "/swagger/index.html", linkID); res.StatusCode == http.StatusOK || res.Header.Get(modHeader) == "" {
		t.Errorf("GET /swagger/index.html: %d %q, want no 200 and an outcome", res.StatusCode, res.Header.Get(modHeader))
	}
}

// Contract §9, joint 3: the Service vault-mod sets VAULT_MOD_PORT=tcp://…;
// the flag must not read it.
func TestModFlags(t *testing.T) {
	hook := logHook(t)
	for _, tc := range []struct {
		name string
		env  map[string]string
		port int
		err  bool
	}{
		{"address in MOD_PORT", map[string]string{"MOD_PORT": "tcp://10.0.0.1:80"}, 0, true},
		{"service link only", map[string]string{"VAULT_MOD_PORT": "tcp://10.0.0.1:80"}, 0, false},
		{"port", map[string]string{"MOD_PORT": "8084"}, 8084, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, k := range []string{"MOD_PORT", "VAULT_MOD_PORT"} {
				t.Setenv(k, "")
				_ = os.Unsetenv(k)
			}
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			hook.Reset()
			port := -1
			var mod *Mod
			app := cli.NewApp()
			app.Flags = RegisterWebFlags(RegisterModFlags(nil))
			app.Action = func(c *cli.Context) error {
				port = c.Int(modPortFlag)
				mod = NewMod(c, &Web{}, nil)
				return nil
			}
			err := app.Run([]string{"vault"})
			if tc.err {
				if err == nil || !strings.Contains(err.Error(), "could not parse") {
					t.Fatalf("Run = %v, want a parse error", err)
				}
				return
			}
			if err != nil || port != tc.port {
				t.Fatalf("Run = %v, port %d; want no error, %d", err, port, tc.port)
			}
			if (mod == nil) != (tc.port == 0) {
				t.Errorf("NewMod = %v with port %d", mod, tc.port)
			}
			if tc.port == 0 {
				if l := modLog(hook, log.InfoLevel); len(l) != 1 || l[0].Message != "vault mod: off, MOD_PORT is not set" {
					t.Errorf("start lines %v, want vault mod: off, MOD_PORT is not set", l)
				}
			}
		})
	}
}

func TestModStartLines(t *testing.T) {
	hook := logHook(t)
	for _, tc := range []struct {
		name  string
		ts    *TorrentStore
		cache string
		line  string
	}{
		{"no store", nil, "http://s3-cache.test", "vault mod: on :8084, copies off: TORRENT_STORE_SERVICE_HOST is not set"},
		{"s3-cache", verdictStore(&fakeVerdict{}), "http://s3-cache.test", "vault mod: on :8084, copies through s3-cache"},
		{"presigned", verdictStore(&fakeVerdict{}), "", "vault mod: on :8084, copies through presigned S3"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hook.Reset()
			if m := NewMod(modCtx(t, "--mod-port=8084"), &Web{s3CacheURL: tc.cache}, tc.ts); m == nil {
				t.Fatal("NewMod = nil with a port")
			}
			var got []string
			for _, e := range modLog(hook, log.InfoLevel) {
				got = append(got, e.Message)
			}
			if !reflect.DeepEqual(got, []string{tc.line}) {
				t.Errorf("start lines %q, want %q", got, tc.line)
			}
		})
	}
}
