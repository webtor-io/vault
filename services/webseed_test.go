package services

import (
	"flag"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/go-pg/pg/v10"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/urfave/cli"
	cs "github.com/webtor-io/common-services"
)

// pgAt is a PG client on host:port, without VAULT_TEST_PG_DSN. An empty host
// gives Get() == nil; nothing listens on 127.0.0.1:1.
func pgAt(t *testing.T, host, port string) *cs.PG {
	t.Helper()
	app := cli.NewApp()
	app.Flags = cs.RegisterPGFlags(nil)
	set := flag.NewFlagSet("t", flag.ContinueOnError)
	for _, f := range app.Flags {
		f.Apply(set)
	}
	args := []string{"--postgres-host=" + host}
	if port != "" {
		args = append(args, "--postgres-port="+port)
	}
	if err := set.Parse(args); err != nil {
		t.Fatal(err)
	}
	p := cs.NewPG(cli.NewContext(app, set, nil))
	t.Cleanup(p.Close)
	return p
}

// storeWeb is a Web on the test Postgres and an in-memory S3; pgArgs add PG
// flags.
func storeWeb(t *testing.T, s3CacheURL string, pgArgs ...string) (*Web, *pg.DB, *fakeS3) {
	t.Helper()
	db := testDB(t)
	gin.SetMode(gin.TestMode)
	s3srv := newFakeS3()
	s3hs := httptest.NewServer(s3srv)
	t.Cleanup(s3hs.Close)
	c := testPGContext(t, append([]string{
		"--aws-access-key-id=k", "--aws-secret-access-key=s", "--aws-region=de",
		"--aws-endpoint=" + s3hs.URL, "--aws-no-ssl",
	}, pgArgs...)...)
	w := &Web{pg: cs.NewPG(c), s3: cs.NewS3Client(c, http.DefaultClient), bucket: "vault", s3CacheURL: s3CacheURL}
	t.Cleanup(w.pg.Close)
	return w, db, s3srv
}

// seedFile links a file in fileSt at path to a resource in resSt; both rows
// are created if missing.
func seedFile(t *testing.T, db *pg.DB, id string, resSt Status, path, hash string, fileSt Status) {
	t.Helper()
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO resource (resource_id, status, total_size, stored_size) VALUES (?, ?, 10, 10) ON CONFLICT DO NOTHING`, []any{id, resSt}},
		{`INSERT INTO file (hash, status, total_size, stored_size) VALUES (?, ?, 10, 10) ON CONFLICT DO NOTHING`, []any{hash, fileSt}},
		{`INSERT INTO resource_file (resource_id, file_hash, path) VALUES (?, ?, ?) ON CONFLICT DO NOTHING`, []any{id, hash, path}},
	} {
		if _, err := db.Exec(q.sql, q.args...); err != nil {
			t.Fatal(err)
		}
	}
}

func hit(t *testing.T, h http.Handler, method, target string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(method, target, nil))
	return rec
}

func TestWebseedDeletionWindow(t *testing.T) {
	w, db, s3 := storeWeb(t, "http://s3-cache.test")
	for st := StatusQueuedForStoring; st <= StatusDeleteError; st++ {
		seedFile(t, db, fmt.Sprintf("r%d", st), st, "/N/a", fmt.Sprintf("h%d", st), StatusStored)
	}
	s3.objects["h2"] = []byte("0123456789")
	h := w.router()
	for st := StatusQueuedForStoring; st <= StatusDeleteError; st++ {
		wantFile, wantRoot := http.StatusFound, http.StatusNotFound
		switch st {
		case StatusStored:
			wantRoot = http.StatusOK
		case StatusQueuedForDeletion, StatusDeleting, StatusDeleteError:
			wantFile = http.StatusNotFound
		}
		f := hit(t, h, http.MethodGet, fmt.Sprintf("/webseed/r%d/N/a", st))
		if f.Code != wantFile {
			t.Errorf("%v: file GET = %d, want %d", st, f.Code, wantFile)
		}
		if loc := fmt.Sprintf("http://s3-cache.test/h%d", st); wantFile == http.StatusFound && f.Header().Get("Location") != loc {
			t.Errorf("%v: Location = %q, want %q", st, f.Header().Get("Location"), loc)
		}
		if r := hit(t, h, http.MethodGet, fmt.Sprintf("/webseed/r%d/", st)); r.Code != wantRoot {
			t.Errorf("%v: root GET = %d, want %d", st, r.Code, wantRoot)
		}
	}
	head := hit(t, h, http.MethodHead, "/webseed/r2/N/a")
	if head.Code != http.StatusOK || head.Header().Get("Content-Length") != "10" {
		t.Errorf("HEAD = %d, Content-Length %q; want 200, 10", head.Code, head.Header().Get("Content-Length"))
	}
}

func TestWebseedRequestsCounted(t *testing.T) {
	w, db, s3 := storeWeb(t, "http://s3-cache.test")
	for _, st := range []Status{StatusStored, StatusStoreError, StatusQueuedForDeletion} {
		seedFile(t, db, fmt.Sprintf("r%d", st), st, "/N/a", fmt.Sprintf("h%d", st), StatusStored)
	}
	s3.objects["h2"] = []byte("0123456789")
	h := w.router()
	for _, c := range []struct{ method, target, label, outcome string }{
		{http.MethodGet, "/webseed/r2/N/a", "GET", "found"},
		{http.MethodHead, "/webseed/r2/N/a", "HEAD", "found"},
		{http.MethodGet, "/webseed/missing/N/a", "GET", "not_found"},
		{http.MethodGet, "/webseed/r4/N/a", "GET", "deleting"},
		{http.MethodHead, "/webseed/r3/N/a", "HEAD", "error"},
		{http.MethodPut, "/webseed/r2/N/a", "other", "found"},
	} {
		m := webseedRequests.WithLabelValues(c.label, c.outcome)
		before := testutil.ToFloat64(m)
		hit(t, h, c.method, c.target)
		if d := testutil.ToFloat64(m) - before; d != 1 {
			t.Errorf("%s %s: {%s,%s} grew by %v, want 1", c.method, c.target, c.label, c.outcome, d)
		}
	}
}

// Owner decision 09.12: the root's 404 names a resource that is in Vault, is
// not being deleted and is not wholly stored, so a client asks for its file
// next. Codes and bodies stay as they were.
func TestWebseedPartial(t *testing.T) {
	w, db, _ := storeWeb(t, "http://s3-cache.test")
	for st := StatusQueuedForStoring; st <= StatusDeleteError; st++ {
		seedFile(t, db, fmt.Sprintf("r%d", st), st, "/N/a", fmt.Sprintf("h%d", st), StatusStored)
	}
	seedFile(t, db, "none-stored", StatusStoring, "/N/a", "hn", StatusStoring)
	h := w.router()
	for _, c := range []struct {
		id      string
		code    int
		partial string
	}{
		{"missing", http.StatusNotFound, ""},
		{"r0", http.StatusNotFound, "1"}, // queued_for_storing
		{"r1", http.StatusNotFound, "1"}, // storing
		{"none-stored", http.StatusNotFound, "1"},
		{"r3", http.StatusNotFound, "1"}, // store_error
		{"r2", http.StatusOK, ""},        // stored
		{"r4", http.StatusNotFound, ""},  // queued_for_deletion
		{"r5", http.StatusNotFound, ""},  // deleting
		{"r6", http.StatusNotFound, ""},  // delete_error
	} {
		for _, method := range []string{http.MethodGet, http.MethodHead} {
			r := hit(t, h, method, "/webseed/"+c.id+"/")
			if r.Code != c.code || r.Body.Len() != 0 {
				t.Errorf("%s %s: %d, body %q; want %d, no body", method, c.id, r.Code, r.Body, c.code)
			}
			if got := r.Header().Get("X-Vault-Partial"); got != c.partial {
				t.Errorf("%s %s: X-Vault-Partial %q, want %q", method, c.id, got, c.partial)
			}
		}
	}
}
