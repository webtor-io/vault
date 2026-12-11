package services

// A link has no .torrent and keeps its own object: the store must not look
// for a .torrent nor key the object by the file's edges. Postgres:
// VAULT_TEST_PG_DSN (see testDB).

import (
	"bytes"
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-pg/pg/v10"
)

const (
	linkID  = "a71016d624820123456789abcdef0123456789ab"
	linkID2 = "a71016d62482fedcba9876543210fedcba987654"
)

func TestLinkObjectKeyVector(t *testing.T) {
	for _, tc := range []struct{ id, path, want string }{
		{linkID, "/b.mp4", "0ee579407208229bacb2cf1a0d40575542b764cd2a10912ee5098a9523c9e77c"},
		{linkID2, "/b.mp4", "dc9e65c8bbc75cf1fe10f575aa3b3fb7d091bed189e5915395f553fe64e3a0c5"},
		{linkID, "/t", "98eb60b0666e1e59ef89ad73bbe99e3cc67a208cdf52755d70328cbd5fe19e3b"},
	} {
		if got := linkObjectKey(tc.id, tc.path); got != tc.want {
			t.Errorf("linkObjectKey(%q, %q) = %s, want %s", tc.id, tc.path, got, tc.want)
		}
	}
}

// A link stores with verification on although the seeder has no .torrent
// for it, under its own key, without reading the file's edges.
func TestStore_LinkSkipsTorrentCheck(t *testing.T) {
	files := []testFile{{"a", pattern(7, 6*mib+5)}}
	info, _, _ := buildTestTorrent(t, mib, files)
	e := newStoreEnv(t, info, files)
	noTorrent(e)
	if err := storeAs(e, linkID); err != nil {
		t.Fatalf("store: %v", err)
	}
	key := linkObjectKey(linkID, "/t")
	if h := linksOf(e, linkID)["/t"]; h != key {
		t.Errorf("/t linked to %q, want %q", h, key)
	}
	if !bytes.Equal(e.s3.object(key), files[0].bytes) {
		t.Errorf("object %s: %d bytes, want the file's %d", key, len(e.s3.object(key)), len(files[0].bytes))
	}
	if r, _ := ResourceGetByID(context.Background(), e.db, linkID); r == nil || r.Status != StatusStored {
		t.Errorf("resource %+v, want stored", r)
	}
	if tail := fmt.Sprintf("a@%d", len(files[0].bytes)-500*1024); slices.Contains(e.src.opens, tail) {
		t.Errorf("the tail was read for an edge hash: opens=%v", e.src.opens)
	}
}

// Two link ids whose files share size and edges but differ inside get two
// objects: neither is linked to the other's stored file.
func TestStore_LinkSameEdgesTwoObjects(t *testing.T) {
	a := pattern(8, 3*mib)
	b := bytes.Clone(a)
	copy(b[mib:2*mib], pattern(9, mib))
	if contentKey(a) != contentKey(b) || bytes.Equal(a, b) {
		t.Fatal("the edges differ: the test proves nothing")
	}
	files := []testFile{{"a", a}}
	info, _, _ := buildTestTorrent(t, mib, files)
	e := newStoreEnv(t, info, files)
	if err := storeAs(e, linkID); err != nil {
		t.Fatalf("store %s: %v", linkID, err)
	}
	e.src.files[0].bytes = b
	if _, err := e.db.Exec(`INSERT INTO resource (resource_id, status) VALUES (?, ?)`, linkID2, StatusStoring); err != nil {
		t.Fatal(err)
	}
	if err := e.w.handleStore(context.Background(), e.db, linkID2); err != nil {
		t.Fatalf("store %s: %v", linkID2, err)
	}
	for _, tc := range []struct {
		id   string
		data []byte
	}{{linkID, a}, {linkID2, b}} {
		key := linkObjectKey(tc.id, "/t")
		if h := linksOf(e, tc.id)["/t"]; h != key {
			t.Errorf("%s: /t linked to %q, want %q", tc.id, h, key)
		}
		if !bytes.Equal(e.s3.object(key), tc.data) {
			t.Errorf("%s: object %s does not hold its own bytes", tc.id, key)
		}
	}
	var n int
	if _, err := e.db.QueryOne(pg.Scan(&n), `SELECT count(*) FROM file`); err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Errorf("%d file rows, want 2", n)
	}
}

// verify-existing has nothing to verify a link against: it skips it without
// calling rest-api and without counting an error.
func TestVerifyExisting_SkipsLink(t *testing.T) {
	files := twoFiles()
	info, _, _ := buildTestTorrent(t, mib, files)
	e := newStoreEnv(t, info, files)
	noTorrent(e)
	if err := storeAs(e, linkID); err != nil {
		t.Fatalf("store: %v", err)
	}
	e.src.apiCalls = nil
	stats, err := RunVerifyExisting(context.Background(), e.w.pg, e.w.s3, e.w.api, "vault", VerifyExistingOptions{ResourceID: linkID})
	if err != nil {
		t.Fatalf("verify-existing: %v", err)
	}
	if stats.Resources != 1 || stats.Skipped != 1 || stats.Clean != 0 || stats.Errors != 0 {
		t.Errorf("stats %+v, want 1 resource, skipped, neither clean nor an error", stats)
	}
	if len(e.src.apiCalls) != 0 {
		t.Errorf("rest-api called: %v", e.src.apiCalls)
	}
}

// The link gauge counts only the link class, by status.
func TestLinkResourceCounts(t *testing.T) {
	db := testDB(t)
	for _, r := range []struct {
		id string
		st Status
	}{
		{linkID, StatusStored},
		{linkID2, StatusStored},
		{"a71016d62482aaaaaaaaaaaaaaaaaaaaaaaaaaaa", StatusStoreError},
		{"0123456789abcdef0123456789abcdef01234567", StatusStored},
		{"9c5db5752b7c0123456789abcdef0123456789ab", StatusStored},
	} {
		if _, err := db.Exec(`INSERT INTO resource (resource_id, status) VALUES (?, ?)`, r.id, r.st); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := linkResourceCounts(context.Background(), db)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]int64{}
	for _, s := range rows {
		got[Status(s.Status).String()] = s.Count
	}
	if want := map[string]int64{"stored": 2, "store_error": 1}; !maps.Equal(got, want) {
		t.Errorf("link counts %v, want %v", got, want)
	}
}

// fastRetries shortens the waits before a reconnect or a start over.
func fastRetries(t *testing.T) {
	old := downloadRetryBackoff
	downloadRetryBackoff = time.Millisecond
	t.Cleanup(func() { downloadRetryBackoff = old })
}

// A clip without a strong ETag may answer a Range request from another encode,
// and a link has no piece hashes to catch the join: a break mid-file starts the
// file over from byte 0, and the object holds one response's bytes. A pinned
// source resumes at the stored offset as before.
func TestStore_LinkBreakMidFile(t *testing.T) {
	for _, tc := range []struct {
		name      string
		link      map[string]any
		wantOpens string
	}{
		{"clip without strong ETag starts over", map[string]any{"kind": "clip", "strong": false}, "a@0 a@0"},
		{"direct resumes", map[string]any{"kind": "direct", "strong": false}, "a@0 a@5242880"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fastRetries(t)
			v1 := pattern(10, 12*mib+345)
			files := []testFile{{"a", v1}}
			info, _, _ := buildTestTorrent(t, mib, files)
			e := newStoreEnv(t, info, files)
			noTorrent(e)
			e.src.link = tc.link
			// The first response breaks after 7 MiB, past part 1 = [0,5) MiB. An
			// unpinned source answers the next request from another encode of the
			// same size; a pinned one from the same bytes.
			v2 := v1
			if tc.link["kind"] == "clip" {
				v2 = pattern(11, len(v1))
			}
			n := 0
			e.src.mutate = func(name string, start, end int64, data []byte) {
				if n++; n > 1 {
					copy(data, v2[start:])
				}
			}
			e.src.cut = func(name string, start, end int64) int {
				if n == 1 {
					return 7 * mib
				}
				return -1
			}
			if err := storeAs(e, linkID); err != nil {
				t.Fatalf("store: %v", err)
			}
			if got := strings.Join(e.src.opens, " "); got != tc.wantOpens {
				t.Errorf("streams %q, want %q", got, tc.wantOpens)
			}
			if got := e.s3.object(linkObjectKey(linkID, "/t")); !bytes.Equal(got, v2) {
				t.Errorf("object: %d bytes, equal to the second response=%v, its first 5 MiB from the first=%v",
					len(got), bytes.Equal(got, v2), len(got) > 5*mib && bytes.Equal(got[:5*mib], v1[:5*mib]))
			}
			if len(e.s3.uploads) != 0 {
				t.Errorf("uploads left in flight: %d", len(e.s3.uploads))
			}
		})
	}
}

// A retry, or a pod restarted mid-file, finds the parts of an earlier attempt:
// a link not pinned to a version drops them and starts over from byte 0, a
// pinned one resumes after them.
func TestStore_LinkRetryWithStoredParts(t *testing.T) {
	for _, tc := range []struct {
		name      string
		link      map[string]any
		wantOpens string
	}{
		{"clip without strong ETag starts over", map[string]any{"kind": "clip", "strong": false}, "a@0"},
		{"lookup without link starts over", nil, "a@0"},
		{"clip with strong ETag resumes", map[string]any{"kind": "clip", "strong": true}, "a@5242880"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v1 := pattern(12, 12*mib+345)
			v2 := v1 // what the source serves now
			if tc.wantOpens == "a@0" {
				v2 = pattern(13, len(v1))
			}
			files := []testFile{{"a", v2}}
			info, _, _ := buildTestTorrent(t, mib, files)
			e := newStoreEnv(t, info, files)
			noTorrent(e)
			e.src.link = tc.link
			key := linkObjectKey(linkID, "/t")
			e.s3.uploads["u-old"] = map[int64][]byte{1: v1[:5*mib]}
			if _, err := e.db.Exec(`INSERT INTO file (hash, status, upload_id, part_size, total_size, stored_size) VALUES (?, 1, 'u-old', ?, ?, ?)`, key, 5*mib, len(v1), 5*mib); err != nil {
				t.Fatal(err)
			}
			if err := storeAs(e, linkID); err != nil {
				t.Fatalf("store: %v", err)
			}
			if got := strings.Join(e.src.opens, " "); got != tc.wantOpens {
				t.Errorf("streams %q, want %q", got, tc.wantOpens)
			}
			// Starting over aborts the earlier upload: left open, its row's
			// upload_id is overwritten and no sweep finds it again.
			if tc.wantOpens == "a@0" && e.s3.uploads["u-old"] != nil {
				t.Errorf("the earlier attempt's upload u-old was not aborted")
			}
			if got := e.s3.object(key); !bytes.Equal(got, v2) {
				t.Errorf("object: %d bytes, not the source's %d (its first 5 MiB from the earlier attempt=%v)",
					len(got), len(v2), len(got) > 5*mib && bytes.Equal(got[:5*mib], v1[:5*mib]))
			}
		})
	}
}

// A source that breaks every response is given up after three starts over: the
// store fails and nothing is completed.
func TestStore_LinkStartOverGivesUp(t *testing.T) {
	fastRetries(t)
	files := []testFile{{"a", pattern(14, 12*mib+345)}}
	info, _, _ := buildTestTorrent(t, mib, files)
	e := newStoreEnv(t, info, files)
	noTorrent(e)
	e.src.link = map[string]any{"kind": "clip", "strong": false}
	e.src.cut = func(string, int64, int64) int { return 7 * mib }
	if err := storeAs(e, linkID); err == nil {
		t.Fatal("store succeeded")
	}
	if got := strings.Join(e.src.opens, " "); got != "a@0 a@0 a@0 a@0" {
		t.Errorf("streams %q, want the first and three starts over", got)
	}
	if obj := e.s3.object(linkObjectKey(linkID, "/t")); obj != nil {
		t.Errorf("an object of %d bytes was completed", len(obj))
	}
}

// A reopen that fails after a start over counts as one more start over, as a
// failed reconnect counts as one more attempt; it does not fail the store.
func TestStore_LinkFailedReopenStartsOverAgain(t *testing.T) {
	fastRetries(t)
	v := pattern(15, 12*mib+345)
	files := []testFile{{"a", v}}
	info, _, _ := buildTestTorrent(t, mib, files)
	e := newStoreEnv(t, info, files)
	noTorrent(e)
	e.src.link = map[string]any{"kind": "clip", "strong": false}
	gets := 0
	e.src.fail = func(string, int64, int64) bool { gets++; return gets == 2 }
	e.src.cut = func(string, int64, int64) int {
		if gets == 1 {
			return 7 * mib
		}
		return -1
	}
	if err := storeAs(e, linkID); err != nil {
		t.Fatalf("store: %v", err)
	}
	if gets != 3 {
		t.Errorf("%d GETs, want 3: broken, failed, whole", gets)
	}
	if !bytes.Equal(e.s3.object(linkObjectKey(linkID, "/t")), v) {
		t.Error("object differs from the file")
	}
}
