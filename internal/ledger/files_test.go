package ledger

import (
	"bytes"
	"crypto/md5"
	"crypto/sha1"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

type generated struct{ n, largest int }

func (g *generated) Read(p []byte) (int, error) {
	if g.n == 0 {
		return 0, io.EOF
	}
	g.largest = max(g.largest, len(p))
	n := min(len(p), g.n)
	for i := 0; i < n; i++ {
		p[i] = 'a'
	}
	g.n -= n
	return n, nil
}

func TestFileStage(t *testing.T) {
	dir := t.TempDir()
	const size = 16 << 20
	r := &generated{n: size}
	s, e := NewFileStage(dir, r, BlobInfo{Size: size})
	must(t, e)
	defer s.Cleanup()
	if r.largest > 65536 {
		t.Fatal("unbounded read", r.largest)
	}
	st, e := s.f.Stat()
	must(t, e)
	if st.Mode().Perm() != 0600 || st.Size() != size {
		t.Fatal(st)
	}
	chunk, e := s.Read(size-3, 100)
	must(t, e)
	if string(chunk) != "aaa" {
		t.Fatal(chunk)
	}
	eof, e := s.Read(size, 1)
	must(t, e)
	if len(eof) != 0 {
		t.Fatal(eof)
	}
	if _, e = s.Read(0, size); e == nil {
		t.Fatal("unbounded allocation")
	}
	must(t, s.Cleanup())
	must(t, s.Cleanup())
	for _, bad := range []BlobInfo{{SHA1: strings.Repeat("0", 40)}, {MD5: strings.Repeat("0", 32)}, {Size: size - 1}, {Size: size + 1}} {
		if _, e = NewFileStage(dir, &generated{n: size}, bad); e == nil {
			t.Fatal("mismatch")
		}
	}
	a, e := os.ReadDir(filepath.Join(dir, "staging"))
	must(t, e)
	if len(a) != 0 {
		t.Fatal("stage leak")
	}
}

func TestJournalChain(t *testing.T) {
	path := filepath.Join(t.TempDir(), "journal")
	j, e := OpenStreamJournal(path)
	must(t, e)
	body := JournalBody{OperationID: strings.Repeat("a", 64), Seq: 1, Stamp: strings.Repeat("b", 64), Phase: "create"}
	r := body.Seal()
	must(t, j.Fsync(r, ""))
	body.Seq = 2
	body.Phase = "chunk"
	if j.Fsync(body.Seal(), "") == nil {
		t.Fatal("stale append")
	}
	must(t, j.Fsync(body.Seal(), r.Checksum))
	must(t, j.Close())
	raw, e := os.ReadFile(path)
	must(t, e)
	j, e = OpenStreamJournal(path)
	must(t, e)
	last, e := j.Load()
	must(t, e)
	if last.Seq != 2 {
		t.Fatal(last)
	}
	for _, bad := range [][]byte{bytes.Replace(raw, []byte("create"), []byte("mutate"), 1), raw[:len(raw)-1], raw[bytes.IndexByte(raw, '\n')+1:]} {
		must(t, os.WriteFile(path, bad, 0600))
		if _, e = j.Load(); e == nil {
			t.Fatal("accepted broken chain")
		}
	}
	must(t, j.Close())
	must(t, os.Symlink(path, path+".link"))
	if _, e = OpenStreamJournal(path + ".link"); e == nil {
		t.Fatal("symlink")
	}
	must(t, os.Link(path, path+".hard"))
	if _, e = OpenStreamJournal(path); e == nil {
		t.Fatal("hardlink")
	}
	must(t, os.Remove(path+".hard"))
	must(t, os.Chmod(path, 0644))
	if _, e = OpenStreamJournal(path); e == nil {
		t.Fatal("mode")
	}
}

func TestJournalAppendCacheAndExternalChanges(t *testing.T) {
	path := filepath.Join(t.TempDir(), "journal")
	j, err := OpenStreamJournal(path)
	must(t, err)
	body := JournalBody{OperationID: strings.Repeat("a", 64), Stamp: strings.Repeat("b", 64), Phase: "chunk"}
	next := func() JournalRecord {
		body.Seq++
		return body.Seal()
	}
	var prev string
	for range 32 {
		r := next()
		must(t, j.Fsync(r, prev))
		prev = r.Checksum
	}
	if j.scans != 1 {
		t.Fatalf("full scans after open and 32 appends: %d", j.scans)
	}
	last, err := j.Load()
	must(t, err)
	last.Checksum = "" // caller must not be able to mutate the cached tail
	r := next()
	must(t, j.Fsync(r, prev))
	if j.scans != 2 {
		t.Fatalf("expected only the explicit Load scan, got %d scans", j.scans)
	}

	// Another descriptor appends a valid record. Even a stale CAS with
	// the right sequence number must fail after revalidation.
	external := next()
	line, err := WireJSON(external)
	must(t, err)
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	must(t, err)
	_, err = f.Write(append(line, '\n'))
	must(t, err)
	must(t, f.Close())
	candidate := next()
	if err := j.Fsync(candidate, r.Checksum); err == nil || err.Error() != "STREAM_CHANGED" || j.scans != 3 {
		t.Fatalf("stale CAS: err=%v scans=%d", err, j.scans)
	}
	must(t, j.Fsync(candidate, external.Checksum))

	// Corrupt only an early record without changing file length or tail.
	raw, err := os.ReadFile(path)
	must(t, err)
	raw = bytes.Replace(raw, []byte("chunk"), []byte("wrong"), 1)
	must(t, os.WriteFile(path, raw, 0600))
	past := time.Now().Add(-time.Hour)
	must(t, os.Chtimes(path, past, past))
	if err := j.Fsync(next(), candidate.Checksum); !errors.Is(err, ErrJournal) || j.scans != 4 {
		t.Fatalf("corrupt prefix: err=%v scans=%d", err, j.scans)
	}
	must(t, j.Close())
	if other, err := OpenStreamJournal(path); err == nil {
		other.Close()
		t.Fatal("opened a corrupt journal")
	} else if !errors.Is(err, ErrJournal) {
		t.Fatal(err)
	}
}

func TestJournalRejectsReplacedInode(t *testing.T) {
	path := filepath.Join(t.TempDir(), "journal")
	j, err := OpenStreamJournal(path)
	must(t, err)
	defer j.Close()
	if other, err := OpenStreamJournal(path); err == nil {
		other.Close()
		t.Fatal("second writer acquired the journal lock")
	}
	must(t, os.Rename(path, path+".old"))
	must(t, os.WriteFile(path, nil, 0600))
	r := JournalBody{OperationID: strings.Repeat("a", 64), Stamp: strings.Repeat("b", 64), Phase: "create", Seq: 1}.Seal()
	if err := j.Fsync(r, ""); !errors.Is(err, ErrJournal) {
		t.Fatalf("append after inode replacement: %v", err)
	}
}

func TestIntent(t *testing.T) {
	dir := t.TempDir()
	a, b := strings.Repeat("a", 64), strings.Repeat("b", 64)
	i := NewSteadyIntent(dir)
	if i.Write("bad") == nil {
		t.Fatal("bad key")
	}
	must(t, i.Write(a))
	if i.Write(b) == nil || i.Clear(b) == nil {
		t.Fatal("wrong owner")
	}
	k, e := i.Read()
	must(t, e)
	if k != a {
		t.Fatal(k)
	}
	must(t, i.Clear(a))
	k, e = i.Read()
	must(t, e)
	if k != "" {
		t.Fatal(k)
	}
	must(t, os.WriteFile(i.path, []byte("torn"), 0600))
	if _, e = i.Read(); e == nil {
		t.Fatal("torn")
	}
}

func TestUploadSessionLimitAndExpiry(t *testing.T) {
	b := NewBlobEngine(mem(), t.TempDir())
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		create := func() string {
			t.Helper()
			s, err := b.CreateUploadSession(ctx, UploadRequest{})
			must(t, err)
			return s.UploadID
		}
		first := create()
		for i := 1; i < maxOpenUploads; i++ {
			create()
		}
		if _, err := b.CreateUploadSession(ctx, UploadRequest{}); err == nil || err.Error() != "TOO_MANY_UPLOADS" {
			t.Fatal("capacity not enforced", err)
		}
		time.Sleep(uploadIdleTTL)
		fresh := create()
		if b.SessionCount() != 1 || b.HasUpload(first) || !b.HasUpload(fresh) {
			t.Fatal("expired tickets not reclaimed at capacity")
		}
		time.Sleep(uploadIdleTTL)
		if _, err := b.AcceptUploadStream(ctx, fresh, strings.NewReader("late")); err == nil {
			t.Fatal("expired ticket accepted")
		}
	})
}

func TestUploadBusyAndAwaitingCommit(t *testing.T) {
	b := NewBlobEngine(mem(), t.TempDir())
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		s, err := b.CreateUploadSession(ctx, UploadRequest{})
		must(t, err)
		r, w := io.Pipe()
		result := make(chan error, 1)
		go func() {
			_, err := b.AcceptUploadStream(ctx, s.UploadID, r)
			result <- err
		}()
		synctest.Wait()
		time.Sleep(uploadIdleTTL)
		if !b.HasUpload(s.UploadID) || b.SessionCount() != 1 || b.CancelUpload(s.UploadID) {
			t.Fatal("lost busy session")
		}
		_, err = io.WriteString(w, "data")
		must(t, err)
		must(t, w.Close())
		must(t, <-result)
		if !b.HasUpload(s.UploadID) {
			t.Fatal("PUT didn't renew session")
		}
		time.Sleep(uploadIdleTTL)
		if _, err := b.CommitUpload(ctx, s.UploadID, nil, ""); err == nil || b.SessionCount() != 0 {
			t.Fatal("expired uncommitted upload survived")
		}
	})
}

func TestBlobEngine(t *testing.T) {
	m := mem()
	b := NewBlobEngine(m, t.TempDir())
	ctx := t.Context()
	data := []byte("test-data")
	info := BlobInfo{int64(len(data)), fmt.Sprintf("%x", sha1.Sum(data)), fmt.Sprintf("%x", md5.Sum(data))}
	q := UploadRequest{info, Binding{Scope: "appbackup", PkgName: "private"}}
	s, e := b.CreateUploadSession(ctx, q)
	must(t, e)
	id := s.UploadID
	commit := func(meta any) (BlobFile, error) { return b.CommitUpload(ctx, id, meta, "appbackup") }
	if _, e = commit(nil); e == nil {
		t.Fatal("commit before PUT")
	}
	if _, e = b.AcceptUploadStream(ctx, id, strings.NewReader("bad-bytes")); e == nil || e.Error() != "SHA1_MISMATCH" {
		t.Fatal(e)
	}
	r, e := b.AcceptUploadStream(ctx, id, bytes.NewReader(data))
	must(t, e)
	if _, e = b.CommitUpload(ctx, id, nil, "else"); e == nil {
		t.Fatal("scope")
	}
	for _, v := range []any{"{", []any{}, map[string]any{"commit_metas": []any{map[string]any{"upload_id": "other"}}}, map[string]any{"sha1": "wrong"}, map[string]any{"size": "99"}} {
		if _, e = commit(v); e == nil {
			t.Fatal("metadata accepted", v)
		}
	}
	m.fail = BlobIndexPath
	if _, e = commit(r.CommitMeta); e == nil {
		t.Fatal("commit failure")
	}
	m.fail = ""
	var wg sync.WaitGroup
	for range 10 {
		wg.Go(func() {
			f, e := commit(r.CommitMeta)
			if e != nil || f.Refs != 1 || f.PkgName != "private" {
				t.Error(f, e)
			}
		})
	}
	wg.Wait()
	if bytes.Contains(m.data[BlobIndexPath], []byte("private")) {
		t.Fatal("private binding in index")
	}
	again, e := b.CreateUploadSession(ctx, q)
	must(t, e)
	if !again.Deduplicated || again.FileID != "fid_"+info.SHA1[:24] {
		t.Fatal(again)
	}
	if _, e = commit(map[string]any{"md5": "wrong"}); e == nil {
		t.Fatal("retry bypass")
	}
	for header, want := range map[string]string{"": "test-data", "bytes=1-2": "es", "bytes=-4": "data", "bytes=4-": "-data", "bytes=5-999": "data"} {
		d, e := b.OpenDownload(ctx, again.FileID, header)
		must(t, e)
		raw, e := io.ReadAll(d)
		must(t, e)
		must(t, d.Close())
		if string(raw) != want {
			t.Fatal(header, string(raw))
		}
	}
	for _, h := range []string{"bytes=0-1,3-4", "bytes=-0", "bytes=9-", "bytes=5-1"} {
		if _, e = b.OpenDownload(ctx, again.FileID, h); e == nil {
			t.Fatal(h)
		}
	}
	path, _ := BlobPath(info.SHA1)
	m.data[path] = append(data, '!')
	if _, e = b.CreateUploadSession(ctx, q); e == nil {
		t.Fatal("bad dedup")
	}
	d, e := b.OpenDownload(ctx, again.FileID, "")
	must(t, e)
	defer d.Close()
	if _, e = io.ReadAll(d); e == nil || errors.Is(e, io.EOF) {
		t.Fatal("overlong")
	}
}
