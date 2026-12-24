package services

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-pg/pg/v10"
)

// These run the claim statement and the shutdown path against a real
// Postgres: VAULT_TEST_PG_DSN names an empty database the tests may wipe.
//
//	docker run --rm -d --name vault-pg -p 55432:5432 -e POSTGRES_PASSWORD=x postgres:16
//	VAULT_TEST_PG_DSN='postgres://postgres:x@localhost:55432/postgres?sslmode=disable' go test ./services/
func testDB(t *testing.T) *pg.DB {
	t.Helper()
	dsn := os.Getenv("VAULT_TEST_PG_DSN")
	if dsn == "" {
		t.Skip("VAULT_TEST_PG_DSN not set")
	}
	opt, err := pg.ParseURL(dsn)
	if err != nil {
		t.Fatal(err)
	}
	db := pg.Connect(opt)
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.Exec("DROP SCHEMA public CASCADE; CREATE SCHEMA public"); err != nil {
		t.Fatal(err)
	}
	files, _ := filepath.Glob("../migrations/*.up.sql")
	num := func(f string) int { n, _ := strconv.Atoi(strings.SplitN(filepath.Base(f), "_", 2)[0]); return n }
	sort.Slice(files, func(i, j int) bool { return num(files[i]) < num(files[j]) })
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(string(b)); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
	}
	return db
}

func seedClaimRows(t *testing.T, db *pg.DB) {
	t.Helper()
	for _, q := range []string{
		`INSERT INTO resource (resource_id, status) VALUES ('queued', 0), ('queued-delete', 4)`,
		// A retry past its backoff, and one still inside it.
		`INSERT INTO resource (resource_id, status, updated_at) VALUES ('retry', 3, now() - interval '1 hour'), ('retry-backoff', 3, now())`,
		// First attempts whose pod stopped (lease released, holder kept):
		// one a fresh loop ran, one a general loop ran.
		`INSERT INTO resource (resource_id, status, claimed_by) VALUES ('interrupted-fresh', 1, 'pod-a#f2'), ('interrupted-general', 1, 'pod-a#3')`,
		// Held by a live fresh loop: nobody else may take it.
		`INSERT INTO resource (resource_id, status, claimed_by, claim_expires_at) VALUES ('held', 1, 'pod-b#f0', now() + interval '1 minute')`,
		`INSERT INTO resource (resource_id, status) VALUES ('stored', 2)`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
}

func claimAll(t *testing.T, db *pg.DB, workerID string, freshOnly bool) []string {
	t.Helper()
	return claimAllWith(t, db, &Worker{}, workerID, freshOnly)
}

func claimAllWith(t *testing.T, db *pg.DB, w *Worker, workerID string, freshOnly bool) []string {
	t.Helper()
	var got []string
	for {
		res, err := w.tryClaim(context.Background(), db, workerID, freshOnly)
		if err != nil {
			t.Fatal(err)
		}
		if res == nil {
			sort.Strings(got)
			return got
		}
		got = append(got, res.ID)
	}
}

func TestTryClaimFreshOnly(t *testing.T) {
	db := testDB(t)

	t.Run("general loops take what they always took", func(t *testing.T) {
		seedClaimRows(t, db)
		t.Cleanup(func() { _, _ = db.Exec("TRUNCATE resource CASCADE") })
		got := strings.Join(claimAll(t, db, "pod-c#0", false), " ")
		if want := "interrupted-fresh interrupted-general queued queued-delete retry"; got != want {
			t.Errorf("general claimed %q, want %q", got, want)
		}
	})

	t.Run("fresh loops take only new work, retries are left over", func(t *testing.T) {
		seedClaimRows(t, db)
		t.Cleanup(func() { _, _ = db.Exec("TRUNCATE resource CASCADE") })
		got := strings.Join(claimAll(t, db, "pod-c#f0", true), " ")
		if want := "interrupted-fresh queued queued-delete"; got != want {
			t.Errorf("fresh claimed %q, want %q", got, want)
		}
		got = strings.Join(claimAll(t, db, "pod-c#0", false), " ")
		if want := "interrupted-general retry"; got != want {
			t.Errorf("general claimed after fresh %q, want %q", got, want)
		}
	})
}

// A free copy's transfer waits for a general loop and never takes more than
// lowMax of them: the fresh ones are for paid work. Deletions are not held
// back, nor is a copy raised by a plain request.
func TestTryClaimLowPriority(t *testing.T) {
	db := testDB(t)
	exec := func(q string) {
		t.Helper()
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	want := func(when string, got []string, want string) {
		t.Helper()
		if s := strings.Join(got, " "); s != want {
			t.Errorf("%s: claimed %q, want %q", when, s, want)
		}
	}
	seed := func() {
		exec(`TRUNCATE resource CASCADE`)
		exec(`INSERT INTO resource (resource_id, status, low_priority, updated_at, claimed_by) VALUES
			('paid', 0, false, now(), NULL),
			('low-a', 0, true, now() - interval '3 hours', NULL),
			('low-b', 3, true, now() - interval '2 hours', NULL),
			('low-cut', 1, true, now() - interval '1 hour', 'pod#f1'),
			('low-delete', 4, true, now(), NULL)`)
	}
	w := &Worker{lowMax: 1}
	seed()
	want("fresh loops", claimAllWith(t, db, w, "pod#f0", true), "low-delete paid")

	seed()
	want("general loops, one was cut short", claimAllWith(t, db, w, "pod#0", false), "low-cut low-delete paid")
	exec(`UPDATE resource SET claim_expires_at = now() - interval '1 second' WHERE resource_id = 'low-cut'`)
	want("its holder died", claimAllWith(t, db, w, "pod#0", false), "low-cut")
	exec(`UPDATE resource SET status = 2, claim_expires_at = NULL WHERE resource_id = 'low-cut'`)
	want("a place is free", claimAllWith(t, db, w, "pod#0", false), "low-a")
	if _, err := ResourceQueueForStoring(context.Background(), db, "low-b", nil, false); err != nil {
		t.Fatal(err)
	}
	want("raised", claimAllWith(t, db, w, "pod#0", false), "low-b")

	exec(`UPDATE resource SET status = 0, claim_expires_at = NULL, low_priority = true WHERE resource_id = 'low-b'`)
	want("no place left", claimAllWith(t, db, w, "pod#0", false), "")
	want("debug takes the one asked for", claimAllWith(t, db, &Worker{lowMax: 1, resourceID: "low-b"}, "pod#0", false), "low-b")
}

// The loops of one pod claiming together stay under the cap.
func TestTryClaimLowPriorityTogether(t *testing.T) {
	db := testDB(t)
	if _, err := db.Exec(`INSERT INTO resource (resource_id, status, low_priority) SELECT 'low-' || n, 0, true FROM generate_series(1, 40) n`); err != nil {
		t.Fatal(err)
	}
	w := &Worker{lowMax: 2}
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := w.tryClaim(context.Background(), db, "pod#"+strconv.Itoa(i), false); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if n, err := db.Model((*Resource)(nil)).Where("status = ?", StatusStoring).Count(); err != nil || n != 2 {
		t.Errorf("%d claimed (%v), want 2", n, err)
	}
}

func TestHashTimeout(t *testing.T) {
	for _, c := range []struct {
		low    bool
		stored int64
		want   time.Duration
	}{{false, 0, 20 * time.Minute}, {false, 1, 20 * time.Minute}, {true, 0, 5 * time.Minute}, {true, 1, 20 * time.Minute}} {
		if got := hashTimeout(c.low, c.stored); got != c.want {
			t.Errorf("hashTimeout(%v, %d) = %v, want %v", c.low, c.stored, got, c.want)
		}
	}
}

// A cap of 0 would leave every free copy queued for good: refused at start,
// before the database is touched.
func TestServeRefusesLowPriorityMaxBelowOne(t *testing.T) {
	err := (&Worker{}).Serve()
	if err == nil || !strings.Contains(err.Error(), "low-priority-max must be at least 1") {
		t.Fatalf("err = %v", err)
	}
}

// A job cut short by shutdown stays storing, its lease left for Close to
// hand back -- not store_error, which waited out storeErrorBackoff.
func TestProcessClaimedShutdownIsNotAFailure(t *testing.T) {
	db := testDB(t)
	if _, err := db.Exec(`INSERT INTO resource (resource_id, status, claimed_by, claim_expires_at) VALUES ('r', 1, 'pod-a#f0', now() + interval '2 minutes')`); err != nil {
		t.Fatal(err)
	}
	w := &Worker{api: &Api{
		url:            "http://127.0.0.1:1",
		cl:             http.DefaultClient,
		prepareRequest: func(r *http.Request, _ *Claims) (*http.Request, error) { return r, nil },
	}}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	w.processClaimed(ctx, db, &Resource{ID: "r", Status: StatusStoring}, "pod-a#f0")

	var res Resource
	if err := db.Model(&res).Where("resource_id = 'r'").Select(); err != nil {
		t.Fatal(err)
	}
	if res.Status != StatusStoring || res.ClaimedBy == nil || *res.ClaimedBy != "pod-a#f0" {
		t.Errorf("interrupted job must stay storing and held, got status=%s claimed_by=%v error=%v", res.Status, res.ClaimedBy, res.Error)
	}
}

// Whatever URL a failure quotes, resource.error -- served by GET /resource
// -- keeps no credential.
func TestProcessClaimedStoresRedactedError(t *testing.T) {
	db := testDB(t)
	if _, err := db.Exec(`INSERT INTO resource (resource_id, status, claimed_by, claim_expires_at) VALUES ('r', 1, 'pod-a#0', now() + interval '2 minutes')`); err != nil {
		t.Fatal(err)
	}
	w := &Worker{api: &Api{
		url:            "http://127.0.0.1:1/?api-key=SECRETKEY123&x=",
		cl:             http.DefaultClient,
		prepareRequest: func(r *http.Request, _ *Claims) (*http.Request, error) { return r, nil },
	}}
	w.processClaimed(context.Background(), db, &Resource{ID: "r", Status: StatusStoring}, "pod-a#0")

	var res Resource
	if err := db.Model(&res).Where("resource_id = 'r'").Select(); err != nil {
		t.Fatal(err)
	}
	if res.Status != StatusStoreError || res.Error == nil || strings.Contains(*res.Error, "SECRETKEY123") || !strings.Contains(*res.Error, "api-key=<redacted>") {
		t.Errorf("stored error must be redacted, got status=%s error=%v", res.Status, res.Error)
	}
	var wl WorkerLog
	if err := db.Model(&wl).Where("resource_id = 'r'").Select(); err != nil {
		t.Fatal(err)
	}
	if wl.ErrorText == nil || strings.Contains(*wl.ErrorText, "SECRETKEY123") || !strings.Contains(*wl.ErrorText, "api-key=<redacted>") {
		t.Errorf("worker log error must be redacted, got %v", wl.ErrorText)
	}
}

// Close hands the pod's leases back at once and keeps the last holder, so
// a fresh loop elsewhere resumes the first attempts its fresh loops ran.
func TestReleasePodLeases(t *testing.T) {
	db := testDB(t)
	if _, err := db.Exec(`INSERT INTO resource (resource_id, status, claimed_by, claim_expires_at) VALUES
		('fresh', 1, 'pod-a#f0', now() + interval '2 minutes'),
		('general', 1, 'pod-a#3', now() + interval '2 minutes'),
		('other-pod', 1, 'pod-b#f1', now() + interval '2 minutes')`); err != nil {
		t.Fatal(err)
	}
	n, err := releasePodLeases(context.Background(), db, "pod-a")
	if err != nil || n != 2 {
		t.Fatalf("released %d (%v), want 2", n, err)
	}
	if got := strings.Join(claimAll(t, db, "pod-c#f0", true), " "); got != "fresh" {
		t.Errorf("fresh claimed %q after pod-a stopped, want \"fresh\"", got)
	}
	if got := strings.Join(claimAll(t, db, "pod-c#0", false), " "); got != "general" {
		t.Errorf("general claimed %q after pod-a stopped, want \"general\" (pod-b's lease is live)", got)
	}
}

// A job a stopped pod cut short goes before retries: it was running, not
// failing.
func TestTryClaimInterruptedBeforeRetries(t *testing.T) {
	db := testDB(t)
	if _, err := db.Exec(`INSERT INTO resource (resource_id, status, updated_at) VALUES ('retry', 3, now() - interval '2 hours')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO resource (resource_id, status, claimed_by) VALUES ('interrupted', 1, 'pod-a#3')`); err != nil {
		t.Fatal(err)
	}
	res, err := (&Worker{}).tryClaim(context.Background(), db, "pod-c#0", false)
	if err != nil || res == nil || res.ID != "interrupted" {
		t.Errorf("first claim = %+v (%v), want the interrupted job", res, err)
	}
}

// A rolled-back image keeps claiming after a newer migration added a column.
func TestTryClaimToleratesUnknownColumns(t *testing.T) {
	db := testDB(t)
	if _, err := db.Exec(`ALTER TABLE resource ADD COLUMN later_column text`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO resource (resource_id, status, later_column) VALUES ('q', 0, 'x')`); err != nil {
		t.Fatal(err)
	}
	res, err := (&Worker{}).tryClaim(context.Background(), db, "pod-a#0", false)
	if err != nil || res == nil || res.ID != "q" {
		t.Fatalf("claim = %+v (%v), want q despite an unknown column", res, err)
	}
}

// No pledger lists: store_error with the spec's text, not wrapped.
func TestProcessClaimedNoPledgerRecord(t *testing.T) {
	db := testDB(t)
	if _, err := db.Exec(`INSERT INTO resource (resource_id, status, claimed_by, claim_expires_at, uids) VALUES ('r', 1, 'pod-a#0', now() + interval '2 minutes', ARRAY[?, ?])`, uid0, uid1); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(privateRefusal))
	}))
	defer srv.Close()
	w := &Worker{api: &Api{url: srv.URL, cl: srv.Client(), prepareRequest: func(r *http.Request, _ *Claims) (*http.Request, error) { return r, nil }}}
	w.processClaimed(context.Background(), db, &Resource{ID: "r", Status: StatusStoring}, "pod-a#0")
	var res Resource
	if err := db.Model(&res).Where("resource_id = 'r'").Select(); err != nil {
		t.Fatal(err)
	}
	if res.Status != StatusStoreError || res.Error == nil || *res.Error != "private: no pledger has a tracker record" {
		t.Fatalf("got status=%s error=%v, want store_error with the spec text", res.Status, res.Error)
	}
}
