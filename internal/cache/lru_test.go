package cache

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestLRUBasicPermissionsAndHashing(t *testing.T) {
	dir := t.TempDir()
	c, err := NewLRU(dir, 1024)
	if err != nil {
		t.Fatal(err)
	}
	cacheDir := filepath.Join(dir, "media-cache")
	info, err := os.Stat(cacheDir)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o700 {
		t.Fatalf("expected 0700 dir perm, got %o", perm)
	}

	key := "item/../secret?variant=large"
	payload := []byte("video-bytes-0123456789")
	if err := c.Put(key, Meta{ContentType: "video/mp4", Size: int64(len(payload)), ETag: `"e1"`}, bytes.NewReader(payload), 0); err != nil {
		t.Fatal(err)
	}

	entries, err := os.ReadDir(cacheDir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("expected 1 cache file, got %v err=%v", entries, err)
	}
	name := entries[0].Name()
	if !isSHA256Hex(name) {
		t.Fatalf("expected sha256 filename, got %q", name)
	}
	finfo, err := os.Stat(filepath.Join(cacheDir, name))
	if err != nil {
		t.Fatal(err)
	}
	if perm := finfo.Mode().Perm(); perm != 0o600 {
		t.Fatalf("expected 0600 file perm, got %o", perm)
	}

	got, meta, ok := c.Get(key)
	if !ok || !bytes.Equal(got, payload) || meta.ContentType != "video/mp4" || meta.ETag != `"e1"` || meta.Size != int64(len(payload)) {
		t.Fatalf("unexpected Get result: ok=%v meta=%+v data=%q", ok, meta, got)
	}

	// Stream read via Open matches payload without buffering full file.
	rc, ometa, ok := c.Open(key)
	if !ok || ometa != meta {
		t.Fatalf("Open failed: ok=%v meta=%+v", ok, ometa)
	}
	streamed, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil || !bytes.Equal(streamed, payload) {
		t.Fatalf("stream mismatch: err=%v len=%d", err, len(streamed))
	}

	// Miss updates hit ratio cleanly.
	if _, _, ok := c.Get("missing"); ok {
		t.Fatal("expected miss")
	}
	stats := c.Stats()
	if stats.Items != 1 || stats.Bytes != int64(len(payload)) || stats.Hits != 2 || stats.Misses != 1 {
		t.Fatalf("unexpected stats: %+v", stats)
	}
	wantRatio := 2.0 / 3.0
	if diff := stats.HitRatio - wantRatio; diff < -1e-6 || diff > 1e-6 {
		t.Fatalf("unexpected hit ratio: got %v want %v", stats.HitRatio, wantRatio)
	}
}

func TestLRUEvictionOrderMaxItemAndRestart(t *testing.T) {
	dir := t.TempDir()
	// Capacity 100 bytes; max item cap defaults to 50 bytes.
	c, err := NewLRU(dir, 100)
	if err != nil {
		t.Fatal(err)
	}

	b40 := func(ch byte) []byte { return bytes.Repeat([]byte{ch}, 40) }
	// Unknown size (Size: 0) exercises header-patch path too.
	if err := c.Put("k1", Meta{ContentType: "image/jpeg"}, bytes.NewReader(b40('1')), 0); err != nil {
		t.Fatal(err)
	}
	if err := c.Put("k2", Meta{ContentType: "image/jpeg", Size: 40}, bytes.NewReader(b40('2')), 0); err != nil {
		t.Fatal(err)
	}
	// Item > maxBytes/2 (51 > 50) must be skipped.
	if err := c.Put("too-big-half", Meta{Size: 51}, bytes.NewReader(bytes.Repeat([]byte{'X'}, 51)), 0); err != nil {
		t.Fatal(err)
	}
	// Item > explicit maxItemBytes (30 > 20) must be skipped.
	if err := c.Put("too-big-explicit", Meta{Size: 30}, bytes.NewReader(bytes.Repeat([]byte{'Y'}, 30)), 20); err != nil {
		t.Fatal(err)
	}
	if st := c.Stats(); st.Items != 2 || st.Bytes != 80 {
		t.Fatalf("expected 2 items / 80 bytes after skips, got %+v", st)
	}

	// Touch k1 so k2 becomes the oldest.
	if _, _, ok := c.Get("k1"); !ok {
		t.Fatal("expected k1 hit")
	}
	// Insert k3 (40 bytes) -> total 120 > 100 -> evict k2 (oldest), keep k1 and k3.
	if err := c.Put("k3", Meta{Size: 40}, bytes.NewReader(b40('3')), 0); err != nil {
		t.Fatal(err)
	}
	if _, _, ok := c.Get("k2"); ok {
		t.Fatal("expected k2 evicted")
	}
	if _, _, ok := c.Get("k1"); !ok {
		t.Fatal("expected k1 retained")
	}
	if _, _, ok := c.Get("k3"); !ok {
		t.Fatal("expected k3 retained")
	}

	// Simulate a touch outside the persistence throttle before reopening.
	c.entries[hashKey("k1")].lastPersist = time.Time{}
	if _, _, ok := c.Get("k1"); !ok {
		t.Fatal("expected k1 hit")
	}
	c2, err := NewLRU(dir, 100)
	if err != nil {
		t.Fatal(err)
	}
	if st := c2.Stats(); st.Items != 2 || st.Bytes != 80 {
		t.Fatalf("unexpected stats after reload: %+v", st)
	}
	// Shrinking maxBytes to 40 should evict k3 (older) and keep k1.
	c2.SetMaxBytes(40)
	if st := c2.Stats(); st.Items != 1 || st.Bytes != 40 {
		t.Fatalf("unexpected stats after SetMaxBytes: %+v", st)
	}
	if _, _, ok := c2.Get("k1"); !ok {
		t.Fatal("expected k1 retained after shrink")
	}
	if _, _, ok := c2.Get("k3"); ok {
		t.Fatal("expected k3 evicted after shrink")
	}

	if err := c2.Clear(); err != nil {
		t.Fatal(err)
	}
	if st := c2.Stats(); st.Items != 0 || st.Bytes != 0 {
		t.Fatalf("expected empty cache after Clear, got %+v", st)
	}
	entries, err := os.ReadDir(filepath.Join(dir, "media-cache"))
	if err != nil || len(entries) != 0 {
		t.Fatalf("expected empty dir after Clear, got %v err=%v", entries, err)
	}
}

func TestLRURefusesSymlinkAndHandlesCorruptFile(t *testing.T) {
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "media-cache")
	if err := os.MkdirAll(cacheDir, 0o700); err != nil {
		t.Fatal(err)
	}
	secret := filepath.Join(dir, "secret.txt")
	if err := os.WriteFile(secret, []byte("top-secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	symKey := "sym"
	symPath := filepath.Join(cacheDir, hashKey(symKey))
	if err := os.Symlink(secret, symPath); err != nil {
		t.Fatal(err)
	}
	// Corrupt file with valid sha256 filename should be cleaned up on scan.
	corruptPath := filepath.Join(cacheDir, hashKey("corrupt"))
	if err := os.WriteFile(corruptPath, []byte{0xFF, 0xFF, 0xFF, 0xFF, 'b', 'a', 'd'}, 0o600); err != nil {
		t.Fatal(err)
	}
	// Stale temp file should be removed on scan.
	tmpPath := filepath.Join(cacheDir, ".tmp-stale")
	if err := os.WriteFile(tmpPath, []byte("partial"), 0o600); err != nil {
		t.Fatal(err)
	}

	c, err := NewLRU(dir, 1024)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, ok := c.Get(symKey); ok {
		t.Fatal("symlink entry must not be read")
	}
	if err := c.Put(symKey, Meta{Size: 3}, bytes.NewReader([]byte("abc")), 0); err == nil {
		t.Fatal("expected Put to refuse overwriting symlink")
	}
	if _, err := os.Stat(corruptPath); !os.IsNotExist(err) {
		t.Fatalf("expected corrupt file removed, err=%v", err)
	}
	if _, err := os.Stat(tmpPath); !os.IsNotExist(err) {
		t.Fatalf("expected stale temp file removed, err=%v", err)
	}
	// Put with truncated stream vs declared Size must return error and not cache.
	if err := c.Put("short", Meta{Size: 100}, bytes.NewReader([]byte("only5")), 0); err == nil {
		t.Fatal("expected size mismatch error")
	}
	if _, _, ok := c.Get("short"); ok {
		t.Fatal("truncated entry must not be cached")
	}
}

func TestLRUConcurrentAccess(t *testing.T) {
	dir := t.TempDir()
	c, err := NewLRU(dir, 4096)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for g := range 8 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range 25 {
				key := fmt.Sprintf("k-%d-%d", id%3, i%6)
				data := bytes.Repeat([]byte{byte('a' + i%26)}, 128)
				if err := c.Put(key, Meta{ContentType: "application/octet-stream", Size: int64(len(data))}, bytes.NewReader(data), 0); err != nil {
					t.Errorf("Put failed: %v", err)
					return
				}
				if got, _, ok := c.Get(key); ok && len(got) != len(data) {
					t.Errorf("unexpected len %d", len(got))
				}
				_ = c.Stats()
			}
		}(g)
	}
	wg.Wait()
	if st := c.Stats(); st.Bytes > st.MaxBytes {
		t.Fatalf("cache exceeded maxBytes: %+v", st)
	}
}

func TestSlowReaderCannotUnlinkReplacement(t *testing.T) {
	dir := t.TempDir()
	c, err := NewLRU(dir, 1024)
	if err != nil {
		t.Fatal(err)
	}
	put := func(data string) {
		t.Helper()
		if err := c.Put("key", Meta{Size: int64(len(data))}, bytes.NewBufferString(data), 100); err != nil {
			t.Fatal(err)
		}
	}
	put("old")
	p := filepath.Join(c.dir, hashKey("key"))
	st, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	if stats := c.Stats(); stats.Bytes != 3 || stats.DiskBytes != st.Size() {
		t.Fatal("incorrect on-disk accounting")
	}
	last := c.entries[hashKey("key")].lastPersist
	rc, _, ok := c.Open("key")
	if !ok {
		t.Fatal("missing original")
	}
	defer rc.Close()
	if c.entries[hashKey("key")].lastPersist != last {
		t.Fatal("unthrottled mtime update")
	}
	if err := os.Truncate(p, 0); err != nil {
		t.Fatal(err)
	}
	put("newer")
	if _, err := io.ReadAll(rc); err != io.ErrUnexpectedEOF {
		t.Fatalf("expected truncated read, got %v", err)
	}
	if body, _, ok := c.Get("key"); !ok || string(body) != "newer" {
		t.Fatal("old read failure evicted replacement")
	}
	reopened, err := NewLRU(dir, 1024)
	if err != nil || reopened.Stats().DiskBytes != c.Stats().DiskBytes {
		t.Fatal("restart changed accounting")
	}
}
func TestLRUFailedEvictionRemainsAccounted(t *testing.T) {
	c, err := NewLRU(t.TempDir(), 1024)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Put("key", Meta{Size: 1}, bytes.NewBufferString("a"), 64); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(c.dir, hashKey("key"))
	if os.Remove(p) != nil || os.Mkdir(p, 0700) != nil || os.WriteFile(filepath.Join(p, "child"), nil, 0600) != nil {
		t.Fatal("fixture setup")
	}
	c.SetMaxBytes(0)
	if stats := c.Stats(); stats.UnlinkFailures != 1 || stats.Bytes != 1 || stats.Items != 1 {
		t.Fatal("silently forgot failed eviction")
	}
	if err := os.RemoveAll(p); err != nil {
		t.Fatal(err)
	}
	c.SetMaxBytes(0)
	if c.Stats().DiskBytes != 0 {
		t.Fatal("did not reconcile eviction")
	}
}
