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
	"google.golang.org/grpc/codes"
)

const (
	modTorrent = "0123456789abcdef0123456789abcdef01234567"
	modUpload  = "9c5db5752b7c0123456789abcdef0123456789ab"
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
// X-Vault-Mod, one more vault_mod_total of the outcome, no body, Content-Length
// 0 except on a HEAD's 200, Location only on a 302 (X-Source-Url unless the
// copy's), Allow on a 405, the verdict headers on a 424.
func modHit(t *testing.T, m *Mod, r *http.Request, code int, outcome string) *httptest.ResponseRecorder {
	t.Helper()
	before := testutil.ToFloat64(modTotal.WithLabelValues(outcome))
	rec := httptest.NewRecorder()
	m.ServeHTTP(rec, r)
	h := rec.Header()
	if rec.Code != code || h.Get(modHeader) != outcome {
		t.Fatalf("%s %s: %d %s %q, want %d %q", r.Method, r.Header.Get("X-Path"), rec.Code, modHeader, h.Get(modHeader), code, outcome)
	}
	if d := testutil.ToFloat64(modTotal.WithLabelValues(outcome)) - before; d != 1 {
		t.Errorf("vault_mod_total{%s} grew by %v, want 1", outcome, d)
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

func TestModSteps(t *testing.T) {
	hook := logHook(t)
	f := &fakeVerdict{}
	m := newMod(&Web{pg: pgAt(t, "", "")}, verdictStore(f))
	if n := testutil.CollectAndCount(modTotal); n != 14 {
		t.Fatalf("%d vault_mod_total series, want 14", n)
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
		{"torrent", get(modTorrent, modPath, ""), http.StatusNotFound, "class"},
		{"upload", get(modUpload, modPath, ""), http.StatusNotFound, "class"},
		{"upper case", get(strings.ToUpper(linkID), modPath, ""), http.StatusNotFound, "class"},
		{"first segment v", withHeader(get(linkID, modPath, ""), "X-Info-Hash", "v"), http.StatusNotFound, "class"},
		{"torrent with stats", get(modTorrent, modPath, "stats=true"), http.StatusNotFound, "class"},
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
	if n := f.n(); n != 0 {
		t.Errorf("Files called %d times, want 0", n)
	}
	modLeaks(t, hook, modPath, "/x~v", "/a~vb")
}

func TestModOff(t *testing.T) {
	hook := logHook(t)
	m := newMod(&Web{pg: pgAt(t, "", "")}, nil)
	modHit(t, m, modReq(http.MethodGet, linkID, modPath, ""), http.StatusFound, "off")
	modHit(t, m, modReq(http.MethodGet, modTorrent, modPath, ""), http.StatusNotFound, "class")
	modLeaks(t, hook, modPath)
}

func TestModAnswers(t *testing.T) {
	w, db, _ := storeWeb(t, "http://s3-cache.test")
	w.s3 = nil // s3-cache mode needs no S3
	hook := logHook(t)
	const p2 = "/a, b+c.mp4"
	id, id2 := modTestID(), modTestID()
	key, key2 := linkObjectKey(id, modPath), linkObjectKey(id2, p2)
	seedFile(t, db, id, 2, modPath, key, 2)
	seedFile(t, db, id2, 2, p2, key2, 2)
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
	modLeaks(t, hook, modPath, "b+c", "/c.mp4")
}

func TestModFailures(t *testing.T) {
	w, db, _ := storeWeb(t, "http://s3-cache.test")
	hook := logHook(t)
	id := modTestID()
	seedFile(t, db, id, 2, modPath, linkObjectKey(id, modPath), 2)
	for _, tc := range []struct {
		name    string
		m       *Mod
		outcome string
	}{
		{"store unavailable", newMod(w, verdictStore(&fakeVerdict{code: codes.Unavailable})), "verdict_error"},
		{"PG not listening", newMod(&Web{pg: pgAt(t, "127.0.0.1", "1")}, verdictStore(&fakeVerdict{})), "db_error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			modHit(t, tc.m, modReq(http.MethodGet, id, modPath, ""), http.StatusFailedDependency, tc.outcome)
		})
	}
	modLeaks(t, hook, modPath)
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
}

// Contract §9, joint 14: random paths of one id cost one load.
func TestModOneLoadPerID(t *testing.T) {
	w, db, _ := storeWeb(t, "http://s3-cache.test")
	hook := logHook(t)
	id := modTestID()
	seedFile(t, db, id, 2, modPath, linkObjectKey(id, modPath), 2)
	f := &fakeVerdict{}
	m := newMod(w, verdictStore(f))
	loads := func() (n uint64) {
		for _, o := range modOutcomes {
			n += modLoads(o)
		}
		return
	}
	before := loads()
	for i := 0; i < 100; i++ {
		modHit(t, m, modReq(http.MethodGet, id, fmt.Sprintf("/r%d.mp4", i), ""), http.StatusFound, "not_stored")
	}
	if d := loads() - before; d != 1 || f.n() != 1 {
		t.Errorf("%d loads, Files called %d times; want 1 and 1", d, f.n())
	}
	modLeaks(t, hook, "/r1")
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
	id := modTestID()
	p := "/Фильм, b+c #1;x.mp4"
	seedFile(t, db, id, 2, p, linkObjectKey(id, p), 2)
	srv := httptest.NewServer(newMod(w, verdictStore(&fakeVerdict{})))
	defer srv.Close()
	cl := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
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
		t.Errorf("%d %s %q, want 302 to the object of the path", res.StatusCode, modHeader, res.Header.Get(modHeader))
	}
	modLeaks(t, hook, "Фильм")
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
	res, body := do(http.MethodGet, "/resource/"+modTorrent, modTorrent)
	if res.StatusCode != http.StatusNotFound || res.Header.Get(modHeader) != "class" || body != "" || strings.Contains(res.Header.Get("Content-Type"), "application/json") {
		t.Errorf("GET /resource/<torrent>: %d %q %q %q, want 404 class, no body, not JSON", res.StatusCode, res.Header.Get(modHeader), body, res.Header.Get("Content-Type"))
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
