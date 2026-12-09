package services

// The ~v mod's decision: what its loader reads, in which order, how it is
// cached and how it fails. Postgres: VAULT_TEST_PG_DSN (see testDB).

import (
	"context"
	"flag"
	"fmt"
	"net"
	"os"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-pg/pg/v10"
	"github.com/prometheus/client_golang/prometheus"
	log "github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
	"github.com/urfave/cli"
	ts "github.com/webtor-io/torrent-store/proto"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// fakeVerdict answers Files with code after delay and Pull with pull after
// pullDelay, or with the context's error when that ends first.
type fakeVerdict struct {
	ts.TorrentStoreClient
	code      codes.Code
	delay     time.Duration
	pull      codes.Code
	pullDelay time.Duration
	mu        sync.Mutex
	calls     []*ts.FilesRequest
	pulls     []*ts.PullRequest
}

func (f *fakeVerdict) Pull(ctx context.Context, in *ts.PullRequest, _ ...grpc.CallOption) (*ts.PullReply, error) {
	f.mu.Lock()
	f.pulls = append(f.pulls, in)
	f.mu.Unlock()
	select {
	case <-time.After(f.pullDelay):
	case <-ctx.Done():
		return nil, status.FromContextError(ctx.Err()).Err()
	}
	if f.pull == codes.OK {
		return &ts.PullReply{}, nil
	}
	return nil, status.Error(f.pull, "test")
}

func (f *fakeVerdict) np() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.pulls)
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

// modLoads is the number of loads of vault_mod_seconds{class, outcome}.
func modLoads(class, outcome string) uint64 {
	mfs, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		panic(err)
	}
	for _, mf := range mfs {
		if mf.GetName() != "vault_mod_seconds" {
			continue
		}
		for _, m := range mf.GetMetric() {
			got := map[string]string{}
			for _, l := range m.GetLabel() {
				got[l.GetName()] = l.GetValue()
			}
			if got["class"] == class && got["outcome"] == outcome {
				return m.GetHistogram().GetSampleCount()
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

// modTorrentID is a fresh id of the torrent class: neither a link's prefix
// nor an upload's.
func modTorrentID() string {
	modTestN++
	return fmt.Sprintf("b0%038x", modTestN)
}

const (
	modPath         = "/b.mp4"
	modTorrentPath  = "/d/a.mkv"
	modTorrentPath2 = "/d/b.mkv"
)

func TestModDecisions(t *testing.T) {
	w, db, _ := storeWeb(t, "http://s3-cache.test")
	w.pg.Get()
	hook := logHook(t)
	for _, tc := range []struct {
		name    string
		seed    func(id, key string)
		code    codes.Code
		outcome string
		files   func(key string) map[string]string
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
			files: func(key string) map[string]string {
				return map[string]string{modPath: key}
			}},
		{name: "storing with stored file", seed: func(id, key string) { seedFile(t, db, id, 1, modPath, key, 2) }, outcome: "location", calls: 1},
		{name: "store_error with stored file", seed: func(id, key string) { seedFile(t, db, id, 3, modPath, key, 2) }, outcome: "location", calls: 1},
		{name: "two paths, one stored", seed: func(id, key string) {
			seedFile(t, db, id, 2, modPath, key, 2)
			seedFile(t, db, id, 2, "/c.mp4", "k2", 1)
		}, outcome: "location", calls: 1,
			files: func(key string) map[string]string {
				return map[string]string{modPath: key}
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
			loads := modLoads("link", tc.outcome)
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
			if got := modLoads("link", tc.outcome) - loads; got != 1 {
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
	loads := modLoads("link", "location")
	for i := 0; i < 2; i++ {
		if d, err := m.decision(id); modOutcome(d, err) != "location" {
			t.Fatalf("call %d: %q %v", i, modOutcome(d, err), err)
		}
	}
	if f.n() != 1 || modLoads("link", "location")-loads != 1 {
		t.Errorf("Files called %d times, %d loads; want 1 and 1", f.n(), modLoads("link", "location")-loads)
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

// P3 Review Focus 1: a torrent's verdict is Pull's, never Files': Files sees
// a fingerprint ban only in the store's cache.
func TestModTorrentDecisions(t *testing.T) {
	w, db, _ := storeWeb(t, "http://s3-cache.test")
	w.pg.Get()
	hook := logHook(t)
	both := func(id string) {
		seedFile(t, db, id, 2, modTorrentPath, linkObjectKey(id, modTorrentPath), 2)
		seedFile(t, db, id, 2, modTorrentPath2, linkObjectKey(id, modTorrentPath2), 2)
	}
	for _, tc := range []struct {
		name    string
		seed    func(id string)
		pull    codes.Code
		outcome string
		pulls   int
	}{
		{name: "none", outcome: "none"},
		{name: "deleting", seed: func(id string) { seedFile(t, db, id, 5, modTorrentPath, linkObjectKey(id, modTorrentPath), 2) }, outcome: "deleting"},
		{name: "file storing", seed: func(id string) { seedFile(t, db, id, 2, modTorrentPath, linkObjectKey(id, modTorrentPath), 1) }, outcome: "not_stored"},
		{name: "location", seed: both, outcome: "location", pulls: 1},
		// Files answers OK here: only Pull derives the fingerprint.
		{name: "fingerprint ban", seed: both, pull: codes.PermissionDenied, outcome: "refused", pulls: 1},
		{name: "no torrent", seed: both, pull: codes.NotFound, outcome: "no_verdict", pulls: 1},
		{name: "store unavailable", seed: both, pull: codes.Unavailable, outcome: "verdict_error", pulls: 1},
		{name: "malformed", seed: both, pull: codes.FailedPrecondition, outcome: "verdict_error", pulls: 1},
		{name: "abuse-store down", seed: both, pull: codes.Unknown, outcome: "verdict_error", pulls: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := modTorrentID()
			if tc.seed != nil {
				tc.seed(id)
			}
			f := &fakeVerdict{pull: tc.pull}
			m := newMod(w, verdictStore(f))
			hook.Reset()
			loads := modLoads("torrent", tc.outcome)
			d, err := m.decision(id)
			if got := modOutcome(d, err); got != tc.outcome {
				t.Fatalf("outcome %q (%v), want %q", got, err, tc.outcome)
			}
			if (err != nil) != (tc.outcome == "verdict_error") {
				t.Errorf("err = %v with outcome %s", err, tc.outcome)
			}
			if tc.outcome == "location" {
				var paths []string
				for p := range d.files {
					paths = append(paths, p)
				}
				sort.Strings(paths)
				if !reflect.DeepEqual(paths, []string{modTorrentPath, modTorrentPath2}) {
					t.Errorf("files of %v, want both paths", paths)
				}
			}
			if n := f.n(); n != 0 {
				t.Errorf("Files called %d times for a torrent, want 0", n)
			}
			if n := f.np(); n != tc.pulls {
				t.Errorf("Pull called %d times, want %d", n, tc.pulls)
			} else if n > 0 && (f.pulls[0].GetInfoHash() != id || !f.pulls[0].GetCaller().GetInternal()) {
				t.Errorf("Pull request %v, want the id and an internal caller", f.pulls[0])
			}
			if got := modLoads("torrent", tc.outcome) - loads; got != 1 {
				t.Errorf("vault_mod_seconds{torrent, %s} grew by %d, want 1", tc.outcome, got)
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
				if e.Data["id"] != id || e.Data["outcome"] != "verdict_error" || msg != "torrent-store pull: "+tc.pull.String() {
					t.Errorf("Warn %v (%q), want id, outcome verdict_error and the gRPC code", e.Data, msg)
				}
			}
			logLeaks(t, hook, "/d/", "s3-cache.test", "test")
		})
	}
}

// P3 Review Focus 3: a silent store fails a torrent's decision at the load's
// end, not at 1 s: the store loads a hash on its first caller's context, and
// a 1 s cancel would fail the seeder's Pull joined to it.
func TestModPullDeadline(t *testing.T) {
	w, db, _ := storeWeb(t, "http://s3-cache.test")
	hook := logHook(t)
	id := modTorrentID()
	seedFile(t, db, id, 2, modTorrentPath, linkObjectKey(id, modTorrentPath), 2)
	seedFile(t, db, id, 2, modTorrentPath2, linkObjectKey(id, modTorrentPath2), 2)
	m := newMod(w, verdictStore(&fakeVerdict{pullDelay: 10 * time.Second}))
	hook.Reset()
	start := time.Now()
	got := make(chan string, 1)
	go func() {
		d, err := m.decision(id)
		got <- modOutcome(d, err)
	}()
	select {
	case o := <-got:
		if el := time.Since(start); o != "verdict_error" || el < 2500*time.Millisecond || el >= 3500*time.Millisecond {
			t.Errorf("outcome %q after %v, want verdict_error in [2.5s, 3.5s)", o, el)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no decision in 5s")
	}
	warns := modWarns(hook)
	if len(warns) != 1 {
		t.Fatalf("%d Warn lines, want 1", len(warns))
	}
	if msg := warns[0].Data[log.ErrorKey].(error).Error(); msg != "torrent-store pull: DeadlineExceeded" {
		t.Errorf("Warn error %q, want torrent-store pull: DeadlineExceeded", msg)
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
	tid := modTorrentID()
	seedFile(t, db, tid, 2, modTorrentPath, linkObjectKey(tid, modTorrentPath), 2)
	m := newMod(w, tsAt(t, "127.0.0.1", port))
	for _, id := range []string{id, tid} {
		start := time.Now()
		d, err := m.decision(id)
		if got, el := modOutcome(d, err), time.Since(start); got != "verdict_error" || el >= 1500*time.Millisecond {
			t.Fatalf("%s: outcome %q (%v) after %v, want verdict_error before 1.5s", modClass(id), got, err, el)
		}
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

// P3 Review Focus 3: a slow store holds no load slot. Six cold torrents whose
// Pull takes 1.5 s all reach location within 2 s, none waits for a slot.
func TestModSlowStore(t *testing.T) {
	w, db, _ := storeWeb(t, "http://s3-cache.test")
	ids := make([]string, 6)
	for i := range ids {
		ids[i] = modTorrentID()
		seedFile(t, db, ids[i], 2, modTorrentPath, linkObjectKey(ids[i], modTorrentPath), 2)
	}
	f := &fakeVerdict{pullDelay: 1500 * time.Millisecond}
	m := newMod(w, verdictStore(f))
	type answer struct {
		outcome string
		el      time.Duration
	}
	got := make(chan answer, len(ids))
	start := time.Now()
	for _, id := range ids {
		go func() {
			d, err := m.decision(id)
			got <- answer{modOutcome(d, err), time.Since(start)}
		}()
	}
	deadline := time.After(5 * time.Second)
	for i := range ids {
		select {
		case a := <-got:
			if a.outcome != "location" || a.el > 2*time.Second {
				t.Errorf("decision %d: %q after %v, want location within 2s", i, a.outcome, a.el)
			}
		case <-deadline:
			t.Fatalf("%d decisions in 5s, want 6", i)
		}
	}
	if n := f.np(); n != len(ids) {
		t.Errorf("Pull called %d times, want %d", n, len(ids))
	}
}

// P3 final review: a decision cache per class. Twelve cold torrents whose Pull
// takes 1.5 s take every load of their class; a link asked right after them
// answers within its verdict budget, not after the torrents' wave.
func TestModClassCaches(t *testing.T) {
	w, db, _ := storeWeb(t, "http://s3-cache.test")
	ids := make([]string, 12)
	for i := range ids {
		ids[i] = modTorrentID()
		seedFile(t, db, ids[i], 2, modTorrentPath, linkObjectKey(ids[i], modTorrentPath), 2)
	}
	link := modTestID()
	seedFile(t, db, link, 2, modPath, linkObjectKey(link, modPath), 2)
	f := &fakeVerdict{pullDelay: 1500 * time.Millisecond}
	m := newMod(w, verdictStore(f))
	got := make(chan string, len(ids))
	for _, id := range ids {
		go func() {
			d, err := m.decision(id)
			got <- modOutcome(d, err)
		}()
	}
	for end := time.Now().Add(time.Second); f.np() < modClassConcurrency; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("%d Pulls running after 1s, want %d", f.np(), modClassConcurrency)
		}
	}
	start := time.Now()
	d, err := m.decision(link)
	if o, el := modOutcome(d, err), time.Since(start); o != "location" || el >= modVerdictTimeout {
		t.Errorf("link: %q after %v, want location within %v", o, el, modVerdictTimeout)
	}
	deadline := time.After(5 * time.Second)
	for i := range ids {
		select {
		case o := <-got:
			if o != "location" {
				t.Errorf("torrent decision %d: %q, want location", i, o)
			}
		case <-deadline:
			t.Fatalf("%d torrent decisions in 5s, want %d", i, len(ids))
		}
	}
}
