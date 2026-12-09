package services

// The ~v mod's decision: what its loader reads, in which order, how it is
// cached and how it fails. Postgres: VAULT_TEST_PG_DSN (see testDB).

import (
	"context"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-pg/pg/v10"
	"github.com/prometheus/client_golang/prometheus"
	log "github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
	"github.com/urfave/cli"
	cs "github.com/webtor-io/common-services"
	ts "github.com/webtor-io/torrent-store/proto"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// fakeVerdict answers Files with code after delay, or with the context's
// error when that ends first.
type fakeVerdict struct {
	ts.TorrentStoreClient
	code  codes.Code
	delay time.Duration
	mu    sync.Mutex
	calls []*ts.FilesRequest
}

func (f *fakeVerdict) Files(ctx context.Context, in *ts.FilesRequest, _ ...grpc.CallOption) (*ts.FilesReply, error) {
	f.mu.Lock()
	f.calls = append(f.calls, in)
	f.mu.Unlock()
	select {
	case <-time.After(f.delay):
	case <-ctx.Done():
		return nil, status.FromContextError(ctx.Err()).Err()
	}
	if f.code == codes.OK {
		return &ts.FilesReply{}, nil
	}
	return nil, status.Error(f.code, "test")
}

func (f *fakeVerdict) n() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

func verdictStore(cl ts.TorrentStoreClient) *TorrentStore {
	s := &TorrentStore{}
	s.once.Do(func() { s.cl = cl })
	return s
}

// tsAt is a TorrentStore built from the flags, with no TORRENT_STORE_*
// variable set: an empty _PORT would break the number's parsing.
func tsAt(t *testing.T, host string, port int) *TorrentStore {
	t.Helper()
	for _, k := range []string{"TORRENT_STORE_SERVICE_HOST", "TORRENT_STORE_HOST", "TORRENT_STORE_SERVICE_PORT", "TORRENT_STORE_PORT"} {
		t.Setenv(k, "")
		_ = os.Unsetenv(k)
	}
	app := cli.NewApp()
	app.Flags = RegisterTorrentStoreFlags(nil)
	set := flag.NewFlagSet("t", flag.ContinueOnError)
	for _, f := range app.Flags {
		f.Apply(set)
	}
	if err := set.Parse([]string{"--torrent-store-host=" + host, fmt.Sprintf("--torrent-store-port=%d", port)}); err != nil {
		t.Fatal(err)
	}
	s := NewTorrentStore(cli.NewContext(app, set, nil))
	if s != nil {
		t.Cleanup(s.Close)
	}
	return s
}

func logHook(t *testing.T) *logtest.Hook {
	t.Helper()
	hook := logtest.NewGlobal()
	t.Cleanup(func() { log.StandardLogger().ReplaceHooks(make(log.LevelHooks)) })
	return hook
}

// modWarns are the mod's Warn lines; on macOS the PG client warns of its
// own once.
func modWarns(hook *logtest.Hook) []*log.Entry {
	var out []*log.Entry
	for _, e := range hook.AllEntries() {
		if e.Level == log.WarnLevel && e.Message == "vault mod: no decision" {
			out = append(out, e)
		}
	}
	return out
}

// logLeaks fails when any log line carries one of words.
func logLeaks(t *testing.T, hook *logtest.Hook, words ...string) {
	t.Helper()
	for _, e := range hook.AllEntries() {
		parts := []string{e.Message}
		for _, v := range e.Data {
			parts = append(parts, fmt.Sprint(v))
		}
		for _, p := range parts {
			for _, w := range words {
				if strings.Contains(p, w) {
					t.Errorf("log %q carries %q", p, w)
				}
			}
		}
	}
}

func modLoads(outcome string) uint64 {
	mfs, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		panic(err)
	}
	for _, mf := range mfs {
		if mf.GetName() != "vault_mod_seconds" {
			continue
		}
		for _, m := range mf.GetMetric() {
			for _, l := range m.GetLabel() {
				if l.GetName() == "outcome" && l.GetValue() == outcome {
					return m.GetHistogram().GetSampleCount()
				}
			}
		}
	}
	return 0
}

var modTestN int

// modTestID is a fresh link id.
func modTestID() string {
	modTestN++
	return fmt.Sprintf("a71016d62482%028x", modTestN)
}

const modPath = "/b.mp4"

func TestModDecisions(t *testing.T) {
	w, db, _ := storeWeb(t, "http://s3-cache.test")
	w.pg.Get()
	hook := logHook(t)
	for _, tc := range []struct {
		name    string
		seed    func(id, key string)
		code    codes.Code
		outcome string
		files   func(key string) map[string]modFile
		err     bool
		calls   int
	}{
		{name: "none", outcome: "none"},
		{name: "deleting/4", seed: func(id, key string) { seedFile(t, db, id, 4, modPath, key, 2) }, outcome: "deleting"},
		{name: "deleting/5", seed: func(id, key string) { seedFile(t, db, id, 5, modPath, key, 2) }, outcome: "deleting"},
		{name: "deleting/6", seed: func(id, key string) { seedFile(t, db, id, 6, modPath, key, 2) }, outcome: "deleting"},
		{name: "file storing", seed: func(id, key string) { seedFile(t, db, id, 2, modPath, key, 1) }, outcome: "not_stored"},
		{name: "refused", seed: func(id, key string) { seedFile(t, db, id, 2, modPath, key, 2) }, code: codes.PermissionDenied, outcome: "refused", calls: 1},
		{name: "no verdict", seed: func(id, key string) { seedFile(t, db, id, 2, modPath, key, 2) }, code: codes.NotFound, outcome: "no_verdict", calls: 1},
		{name: "verdict unavailable", seed: func(id, key string) { seedFile(t, db, id, 2, modPath, key, 2) }, code: codes.Unavailable, outcome: "verdict_error", err: true, calls: 1},
		{name: "verdict internal", seed: func(id, key string) { seedFile(t, db, id, 2, modPath, key, 2) }, code: codes.Internal, outcome: "verdict_error", err: true, calls: 1},
		{name: "location", seed: func(id, key string) { seedFile(t, db, id, 2, modPath, key, 2) }, outcome: "location", calls: 1,
			files: func(key string) map[string]modFile {
				return map[string]modFile{modPath: {key, "http://s3-cache.test/" + key}}
			}},
		{name: "storing with stored file", seed: func(id, key string) { seedFile(t, db, id, 1, modPath, key, 2) }, outcome: "location", calls: 1},
		{name: "store_error with stored file", seed: func(id, key string) { seedFile(t, db, id, 3, modPath, key, 2) }, outcome: "location", calls: 1},
		{name: "two paths, one stored", seed: func(id, key string) {
			seedFile(t, db, id, 2, modPath, key, 2)
			seedFile(t, db, id, 2, "/c.mp4", "k2", 1)
		}, outcome: "location", calls: 1,
			files: func(key string) map[string]modFile {
				return map[string]modFile{modPath: {key, "http://s3-cache.test/" + key}}
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := modTestID()
			key := linkObjectKey(id, modPath)
			if tc.seed != nil {
				tc.seed(id, key)
			}
			f := &fakeVerdict{code: tc.code}
			m := newMod(w, verdictStore(f))
			hook.Reset()
			loads := modLoads(tc.outcome)
			d, err := m.decision(id)
			if got := modOutcome(d, err); got != tc.outcome {
				t.Fatalf("outcome %q (%v), want %q", got, err, tc.outcome)
			}
			if (err != nil) != tc.err {
				t.Errorf("err = %v, want an error: %v", err, tc.err)
			}
			if tc.files != nil && !reflect.DeepEqual(d.files, tc.files(key)) {
				t.Errorf("files = %v, want %v", d.files, tc.files(key))
			}
			if n := f.n(); n != tc.calls {
				t.Errorf("Files called %d times, want %d", n, tc.calls)
			} else if n > 0 && (f.calls[0].GetInfoHash() != id || !f.calls[0].GetCaller().GetInternal()) {
				t.Errorf("Files request %v, want the id and an internal caller", f.calls[0])
			}
			if got := modLoads(tc.outcome) - loads; got != 1 {
				t.Errorf("vault_mod_seconds{%s} grew by %d, want 1", tc.outcome, got)
			}
			warns := modWarns(hook)
			wantWarns := 0
			if tc.outcome == "verdict_error" {
				wantWarns = 1
			}
			if len(warns) != wantWarns {
				t.Fatalf("%d Warn lines, want %d", len(warns), wantWarns)
			}
			if wantWarns == 1 {
				e := warns[0]
				msg := e.Data[log.ErrorKey].(error).Error()
				if e.Data["id"] != id || e.Data["outcome"] != "verdict_error" || msg != "torrent-store files: "+tc.code.String() {
					t.Errorf("Warn %v, want id, outcome verdict_error and the gRPC code", e.Data)
				}
			}
			logLeaks(t, hook, modPath, "s3-cache.test", "test")
		})
	}
}

func TestModDecisionCached(t *testing.T) {
	w, db, _ := storeWeb(t, "http://s3-cache.test")
	w.pg.Get()
	hook := logHook(t)

	id := modTestID()
	seedFile(t, db, id, 2, modPath, linkObjectKey(id, modPath), 2)
	f := &fakeVerdict{}
	m := newMod(w, verdictStore(f))
	loads := modLoads("location")
	for i := 0; i < 2; i++ {
		if d, err := m.decision(id); modOutcome(d, err) != "location" {
			t.Fatalf("call %d: %q %v", i, modOutcome(d, err), err)
		}
	}
	if f.n() != 1 || modLoads("location")-loads != 1 {
		t.Errorf("Files called %d times, %d loads; want 1 and 1", f.n(), modLoads("location")-loads)
	}

	id = modTestID()
	seedFile(t, db, id, 2, modPath, linkObjectKey(id, modPath), 2)
	f = &fakeVerdict{code: codes.Unavailable}
	m = newMod(w, verdictStore(f))
	hook.Reset()
	for i := 0; i < 2; i++ {
		if d, err := m.decision(id); modOutcome(d, err) != "verdict_error" {
			t.Fatalf("call %d: %q %v", i, modOutcome(d, err), err)
		}
	}
	if f.n() != 1 || len(modWarns(hook)) != 1 {
		t.Errorf("Files called %d times, %d Warn lines; want 1 and 1", f.n(), len(modWarns(hook)))
	}
}

func TestModDBDown(t *testing.T) {
	hook := logHook(t)
	for _, tc := range []struct{ name, host, port string }{
		{"not configured", "", ""},
		{"not listening", "127.0.0.1", "1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := &Web{pg: pgAt(t, tc.host, tc.port)}
			w.pg.Get()
			f := &fakeVerdict{}
			m := newMod(w, verdictStore(f))
			hook.Reset()
			d, err := m.decision(modTestID())
			if got := modOutcome(d, err); got != "db_error" {
				t.Fatalf("outcome %q (%v), want db_error", got, err)
			}
			if n := len(modWarns(hook)); n != 1 {
				t.Errorf("%d Warn lines, want 1", n)
			}
			if f.n() != 0 {
				t.Errorf("Files called %d times, want 0", f.n())
			}
		})
	}
}

func TestModPresign(t *testing.T) {
	w, db, s3 := storeWeb(t, "")
	w.pg.Get()
	hook := logHook(t)
	for _, tc := range []struct {
		name    string
		prep    func(key string)
		outcome string
		warns   int
	}{
		{"signed", func(key string) { s3.objects[key] = []byte("x") }, "location", 0},
		{"object missing", func(string) {}, "s3_error", 1},
		{"S3 down", func(string) {
			w.s3 = cs.NewS3Client(testPGContext(t, "--aws-access-key-id=k", "--aws-secret-access-key=s", "--aws-region=de", "--aws-endpoint=http://127.0.0.1:1", "--aws-no-ssl"), http.DefaultClient)
		}, "s3_error", 1},
		{"no S3", func(string) { w.s3 = nil }, "s3_error", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := modTestID()
			key := linkObjectKey(id, modPath)
			seedFile(t, db, id, 2, modPath, key, 2)
			tc.prep(key)
			m := newMod(w, verdictStore(&fakeVerdict{}))
			hook.Reset()
			d, err := m.decision(id)
			if got := modOutcome(d, err); got != tc.outcome {
				t.Fatalf("outcome %q (%v), want %q", got, err, tc.outcome)
			}
			if tc.outcome == "location" {
				loc := d.files[modPath].location
				if !strings.Contains(loc, "/vault/"+key+"?") || !strings.Contains(loc, "X-Amz-Signature=") {
					t.Errorf("location %q is not a signed address of the object", loc)
				}
			}
			warns := modWarns(hook)
			if len(warns) != tc.warns {
				t.Fatalf("%d Warn lines, want %d", len(warns), tc.warns)
			}
			if tc.warns == 1 {
				if msg := warns[0].Data[log.ErrorKey].(error).Error(); !strings.HasPrefix(msg, "presign: ") {
					t.Errorf("Warn error %q, want presign: <class>", msg)
				}
			}
			logLeaks(t, hook, "/vault/", "X-Amz", key)
		})
	}
}

func TestModVerdictDeadline(t *testing.T) {
	w, db, _ := storeWeb(t, "http://s3-cache.test")
	id := modTestID()
	seedFile(t, db, id, 2, modPath, linkObjectKey(id, modPath), 2)
	m := newMod(w, verdictStore(&fakeVerdict{delay: 3 * time.Second}))
	start := time.Now()
	d, err := m.decision(id)
	if got, el := modOutcome(d, err), time.Since(start); got != "verdict_error" || el >= 1500*time.Millisecond {
		t.Fatalf("outcome %q after %v, want verdict_error before 1.5s", got, el)
	}
}

// Review Focus 2: torrent-store configured but not listening.
func TestModStoreDown(t *testing.T) {
	w, db, _ := storeWeb(t, "http://s3-cache.test")
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	_ = l.Close()
	id := modTestID()
	seedFile(t, db, id, 2, modPath, linkObjectKey(id, modPath), 2)
	m := newMod(w, tsAt(t, "127.0.0.1", port))
	start := time.Now()
	d, err := m.decision(id)
	if got, el := modOutcome(d, err), time.Since(start); got != "verdict_error" || el >= 1500*time.Millisecond {
		t.Fatalf("outcome %q (%v) after %v, want verdict_error before 1.5s", got, err, el)
	}
	if s := tsAt(t, "", 50051); s != nil {
		t.Errorf("TorrentStore without a host = %v, want nil", s)
	}
}

// Review Focus 3: the PG pool is taken; the mod gives up within its load
// timeout, not PoolTimeout, and the pool counts no timeout.
func TestModPoolBusy(t *testing.T) {
	w, db, _ := storeWeb(t, "http://s3-cache.test", "--postgres-pool-size=1")
	id := modTestID()
	seedFile(t, db, id, 2, modPath, linkObjectKey(id, modPath), 2)
	tx, err := w.pg.Get().Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	m := newMod(w, verdictStore(&fakeVerdict{}))
	start := time.Now()
	got := make(chan string, 1)
	go func() {
		d, err := m.decision(id)
		got <- modOutcome(d, err)
	}()
	select {
	case o := <-got:
		if el := time.Since(start); o != "db_error" || el < 2500*time.Millisecond || el >= 3500*time.Millisecond {
			t.Errorf("outcome %q after %v, want db_error in [2.5s, 3.5s)", o, el)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no decision in 5s")
	}
	if n := w.pg.Get().PoolStats().Timeouts; n != 0 {
		t.Errorf("pool timeouts %d, want 0", n)
	}
}

// Review Focus 3, section 0.1: whatever the number of cold ids, the mod holds
// at most modConcurrency PG connections.
func TestModLoadSlots(t *testing.T) {
	w, db, _ := storeWeb(t, "http://s3-cache.test", "--postgres-pool-size=10")
	m := newMod(w, verdictStore(&fakeVerdict{}))
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec("LOCK TABLE resource IN ACCESS EXCLUSIVE MODE"); err != nil {
		t.Fatal(err)
	}
	got := make(chan string, 4)
	for i := 0; i < 4; i++ {
		id := modTestID()
		go func() {
			d, err := m.decision(id)
			got <- modOutcome(d, err)
		}()
	}
	most := 0
	for end := time.Now().Add(time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		var n int
		if _, err := db.QueryOne(pg.Scan(&n), "SELECT count(*) FROM pg_stat_activity WHERE wait_event_type = 'Lock' AND datname = current_database()"); err != nil {
			t.Fatal(err)
		}
		most = max(most, n)
	}
	_ = tx.Rollback()
	deadline := time.After(4 * time.Second)
	for i := 0; i < 4; i++ {
		select {
		case o := <-got:
			if o != "none" {
				t.Errorf("decision %d: %q, want none", i, o)
			}
		case <-deadline:
			t.Fatalf("%d decisions in 4s, want 4", i)
		}
	}
	if most != 2 {
		t.Errorf("at most %d loads waited on PG at once, want 2", most)
	}
}
