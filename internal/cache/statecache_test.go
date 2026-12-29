package cache

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestStateCacheRoundTripOverwriteAndClear(t *testing.T) {
	dir := t.TempDir()
	sc, err := NewStateCache(dir)
	if err != nil {
		t.Fatal(err)
	}
	cacheDir := filepath.Join(dir, "state-cache")
	info, err := os.Stat(cacheDir)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o700 {
		t.Fatalf("expected 0700 dir perm, got %o", perm)
	}

	raw1 := []byte(`{"version":1,"items":["a","b"]}`)
	before := time.Now().Add(-time.Second)
	if err := sc.Save("gallery/state.json", raw1, `"etag-1"`); err != nil {
		t.Fatal(err)
	}
	got, etag, updatedAt, ok := sc.Load("gallery/state.json")
	if !ok || !bytes.Equal(got, raw1) || etag != `"etag-1"` || updatedAt.Before(before) {
		t.Fatalf("unexpected Load: ok=%v etag=%q updated=%v raw=%q", ok, etag, updatedAt, got)
	}

	entries, err := os.ReadDir(cacheDir)
	if err != nil || len(entries) != 1 || !isSHA256Hex(entries[0].Name()) {
		t.Fatalf("expected single sha256 state file, got %v err=%v", entries, err)
	}
	finfo, err := os.Stat(filepath.Join(cacheDir, entries[0].Name()))
	if err != nil || finfo.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 file perm, got %v err=%v", finfo, err)
	}

	// Atomic overwrite replaces payload and etag cleanly.
	raw2 := []byte(`{"version":2,"items":["c"]}`)
	if err := sc.Save("gallery/state.json", raw2, `"etag-2"`); err != nil {
		t.Fatal(err)
	}
	got2, etag2, _, ok := sc.Load("gallery/state.json")
	if !ok || !bytes.Equal(got2, raw2) || etag2 != `"etag-2"` {
		t.Fatalf("overwrite mismatch: ok=%v etag=%q raw=%q", ok, etag2, got2)
	}

	// Delete is idempotent.
	if err := sc.Delete("gallery/state.json"); err != nil {
		t.Fatal(err)
	}
	if err := sc.Delete("gallery/state.json"); err != nil {
		t.Fatal(err)
	}
	if _, _, _, ok := sc.Load("gallery/state.json"); ok {
		t.Fatal("expected deleted snapshot missing")
	}

	if err := sc.Save("a", []byte(`{}`), `"1"`); err != nil {
		t.Fatal(err)
	}
	if err := sc.Save("b", []byte(`[]`), `"2"`); err != nil {
		t.Fatal(err)
	}
	if err := sc.Clear(); err != nil {
		t.Fatal(err)
	}
	if _, _, _, ok := sc.Load("a"); ok {
		t.Fatal("expected empty after Clear")
	}
	entries, err = os.ReadDir(cacheDir)
	if err != nil || len(entries) != 0 {
		t.Fatalf("expected empty dir after Clear, got %v err=%v", entries, err)
	}
}

func TestStateCacheCorruptionSymlinkAndSizeLimit(t *testing.T) {
	dir := t.TempDir()
	sc, err := NewStateCache(dir)
	if err != nil {
		t.Fatal(err)
	}
	cacheDir := filepath.Join(dir, "state-cache")

	// Corrupt payload / truncated header.
	corruptKey := "corrupt"
	corruptPath := filepath.Join(cacheDir, hashKey(corruptKey))
	if err := os.WriteFile(corruptPath, []byte{0, 0, 0, 20, '{', '"'}, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, _, ok := sc.Load(corruptKey); ok {
		t.Fatal("expected corrupt snapshot rejected")
	}

	// Header claims wrong size.
	wrongPath := filepath.Join(cacheDir, hashKey("wrong-size"))
	hdr := []byte(`{"etag":"x","updatedAtUnixMs":1,"size":99}`)
	buf := make([]byte, 4+len(hdr)+2)
	buf[3] = byte(len(hdr))
	copy(buf[4:], hdr)
	copy(buf[4+len(hdr):], []byte("{}"))
	if err := os.WriteFile(wrongPath, buf, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, _, ok := sc.Load("wrong-size"); ok {
		t.Fatal("expected mismatched size snapshot rejected")
	}

	// Symlink rejected on Load and Save.
	secret := filepath.Join(dir, "secret.json")
	if err := os.WriteFile(secret, []byte(`{"secret":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	symPath := filepath.Join(cacheDir, hashKey("sym"))
	if err := os.Symlink(secret, symPath); err != nil {
		t.Fatal(err)
	}
	if _, _, _, ok := sc.Load("sym"); ok {
		t.Fatal("expected symlink refused on Load")
	}
	if err := sc.Save("sym", []byte(`{}`), ""); err == nil {
		t.Fatal("expected symlink refused on Save")
	}

	// Oversized snapshot (> 32 MiB) rejected on Save.
	big := make([]byte, MaxStateBytes+1)
	if err := sc.Save("huge", big, ""); err == nil {
		t.Fatal("expected oversized snapshot rejected")
	}
}

func TestGenerationFencesAndFailedReplacement(t *testing.T) {
	sc, err := NewStateCache(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, op := range []string{"delete", "clear", "failed replacement"} {
		if err := sc.Save("key", []byte("1"), ""); err != nil {
			t.Fatal(err)
		}
		gen := sc.Generation("key")
		unseen := sc.Generation("other")
		switch op {
		case "delete":
			err = sc.Delete("key")
		case "clear":
			err = sc.Clear()
			if sc.Generation("other") == unseen {
				t.Fatal("clear missed pending cold read")
			}
		default:
			if sc.Save("key", []byte("2"), string(bytes.Repeat([]byte("a"), maxMetaHeaderBytes))) == nil || sc.Failures() != 1 {
				t.Fatal("missing failure signal")
			}
		}
		if err != nil || sc.Generation("key") == gen {
			t.Fatal(op)
		}
		if err := sc.Publish("key", gen, []byte("1")); err != nil {
			t.Fatal(err)
		}
		if _, _, _, ok := sc.Load("key"); ok {
			t.Fatal("stale after " + op)
		}
	}
}
