package services

// A link has no .torrent and keeps its own object: the store must not look
// for a .torrent nor key the object by the file's edges. Postgres:
// VAULT_TEST_PG_DSN (see testDB).

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"testing"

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
