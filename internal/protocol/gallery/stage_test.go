package gallery

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func streamEmpty(t *testing.T, s FileStore, subdir string) {
	t.Helper()
	files, err := os.ReadDir(filepath.Join(s.Dir, subdir))
	if err != nil || len(files) != 0 {
		t.Fatalf("%s leaked files: %v, %v", subdir, files, err)
	}
}

func TestFileStageBoundedSealedAndDisposable(t *testing.T) {
	store := FileStore{Dir: t.TempDir()}
	for _, n := range []int64{-1, 0, 4, 6} {
		if _, err := store.NewStage(strings.NewReader("hello"), n); err == nil {
			t.Errorf("accepted incorrect length %d", n)
		}
	}
	st, err := store.NewStage(strings.NewReader("hello"), 5)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Cleanup()
	streamEmpty(t, store, "staging")
	buf := make([]byte, 4)
	if n, err := st.Reader().ReadAt(buf, 1); n != 4 || err != nil || string(buf) != "ello" {
		t.Fatalf("random read = %q, %v", buf, err)
	}
	if b, err := io.ReadAll(st.Reader()); err != nil || string(b) != "hello" {
		t.Fatalf("whole read = %q, %v", b, err)
	}
	if st.Cleanup() != nil || st.Cleanup() != nil {
		t.Fatal("cleanup must be idempotent")
	}
	if _, err := st.Reader().ReadAt(buf, 0); err == nil {
		t.Fatal("descriptor still open")
	}
	link := filepath.Join(store.Dir, "staging")
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(t.TempDir(), link); err != nil {
		t.Fatal(err)
	}
	if _, err := store.NewStage(strings.NewReader("bad"), 3); err == nil {
		t.Fatal("followed staging directory symlink")
	}
}

func TestSteadyIntentExclusiveExactPrivate(t *testing.T) {
	store := FileStore{Dir: t.TempDir()}
	a, b := strings.Repeat("a", 64), strings.Repeat("b", 64)
	if v, err := store.Read(); err != nil || v != "" {
		t.Fatalf("missing intent: %q, %v", v, err)
	}
	if store.Write("invalid") == nil || store.Write(a) != nil || store.Write(a) == nil || store.Write(b) == nil {
		t.Fatal("exclusive write failed")
	}
	if store.Clear(b) == nil {
		t.Fatal("wrong clear key")
	}
	if got, err := store.Read(); err != nil || got != a {
		t.Fatalf("read back %q, %v", got, err)
	}
	name := filepath.Join(store.Dir, intentName)
	if err := os.Link(name, name+".alias"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Read(); err == nil || store.Clear(a) == nil {
		t.Fatal("hard linked intent allowed")
	}
	if err := os.Remove(name + ".alias"); err != nil {
		t.Fatal(err)
	}
	if err := store.Clear(a); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("missing", name); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Read(); err == nil || store.Write(a) == nil {
		t.Fatal("dangling symlink treated as absence")
	}
}

func TestFileJournalIntegrity(t *testing.T) {
	store := FileStore{Dir: t.TempDir()}
	op := strings.Repeat("1", 64)
	if _, err := store.OpenJournal("../bad"); err == nil {
		t.Fatal("accepted non-digest key")
	}
	j, err := store.OpenJournal(op)
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	if other, err := store.OpenJournal(op); err == nil {
		other.Close()
		t.Fatal("second writer admitted")
	}
	first := []byte(`{"a":1}`)
	if err := j.Append(nil, first); err != nil {
		t.Fatal(err)
	}
	if j.Append(nil, first) == nil || j.Append(first, []byte("torn\n")) == nil {
		t.Fatal("stale or split append allowed")
	}
	if got, err := j.Last(); err != nil || !bytes.Equal(got, first) {
		t.Fatalf("last = %q, %v", got, err)
	}
	name := filepath.Join(store.Dir, "stream-journals", op+".journal")
	if err := os.Chmod(name, 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := j.Last(); err == nil {
		t.Fatal("unsafe journal permissions")
	}
	if err := os.Chmod(name, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, []byte("broken"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := j.Last(); err == nil || j.Append(nil, first) == nil {
		t.Fatal("repaired torn tail")
	}
}
