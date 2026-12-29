package ledger

import (
	"bufio"
	"bytes"
	"crypto/md5"
	"crypto/sha1"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"syscall"

	"github.com/huali/m2od/internal/config"
)

var errPrivate = errors.New("unsafe ledger file")

func private(f *os.File) error {
	st, e := f.Stat()
	if e != nil {
		return e
	}
	return privateInfo(st)
}

func privateInfo(st os.FileInfo) error {
	sys, ok := st.Sys().(*syscall.Stat_t)
	if !ok || !st.Mode().IsRegular() || sys.Mode&07777 != 0600 || sys.Nlink != 1 || int(sys.Uid) != os.Getuid() {
		return errPrivate
	}
	return nil
}

func openDir(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW, 0)
}

func openPrivate(path string, flags int) (*os.File, error) {
	f, e := os.OpenFile(path, flags|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0600)
	if e != nil {
		return nil, e
	}
	if e = private(f); e != nil {
		f.Close()
		return nil, e
	}
	return f, nil
}

type BlobInfo struct {
	Size int64  `json:"size"`
	SHA1 string `json:"sha1"`
	MD5  string `json:"md5"`
}

// FileStage owns an immutable disk snapshot. A zero expected size means
// unknown (legacy KSS); the hard file limit still applies.
type FileStage struct {
	f    *os.File
	info BlobInfo
	once sync.Once
	err  error
}

func NewFileStage(dataDir string, r io.Reader, expected BlobInfo) (*FileStage, error) {
	if dataDir == "" || r == nil {
		return nil, errPrivate
	}
	if e := normalize(&expected); e != nil {
		return nil, e
	}
	dir := filepath.Join(dataDir, "staging")
	if e := os.MkdirAll(dir, 0700); e != nil {
		return nil, e
	}
	st, e := os.Lstat(dir)
	if e != nil {
		return nil, e
	}
	if !st.IsDir() || st.Mode().Perm()&0022 != 0 || int(st.Sys().(*syscall.Stat_t).Uid) != os.Getuid() {
		return nil, errPrivate
	}
	f, e := os.CreateTemp(dir, ".upload-*")
	if e != nil {
		return nil, e
	}
	s := &FileStage{f: f}
	done := false
	defer func() {
		if !done {
			s.Cleanup()
		}
	}()
	if e = private(f); e != nil {
		return nil, e
	}
	a, m := sha1.New(), md5.New()
	limit := expected.Size
	if limit == 0 {
		limit = config.HardMaxFile
	}
	n, e := io.Copy(io.MultiWriter(f, a, m), io.LimitReader(r, limit+1))
	if e != nil {
		return nil, e
	}
	s.info = BlobInfo{n, fmt.Sprintf("%x", a.Sum(nil)), fmt.Sprintf("%x", m.Sum(nil))}
	switch {
	case n > limit || expected.Size != 0 && expected.Size != n:
		return nil, failure(422, "SIZE_MISMATCH")
	case expected.SHA1 != "" && expected.SHA1 != s.info.SHA1:
		return nil, failure(422, "SHA1_MISMATCH")
	case expected.MD5 != "" && expected.MD5 != s.info.MD5:
		return nil, failure(422, "MD5_MISMATCH")
	}
	if e = f.Sync(); e != nil {
		return nil, e
	}
	done = true
	return s, nil
}

func (s *FileStage) Info() BlobInfo            { return s.info }
func (s *FileStage) Reader() *io.SectionReader { return io.NewSectionReader(s.f, 0, s.info.Size) }
func (s *FileStage) Read(offset int64, n int) ([]byte, error) {
	if offset < 0 || offset > s.info.Size || n < 0 || n > config.MaxChunkBytes {
		return nil, errors.New("invalid stage range")
	}
	b := make([]byte, min(int64(n), s.info.Size-offset))
	_, e := s.f.ReadAt(b, offset)
	if e != nil {
		return nil, e
	}
	return b, nil
}

func (s *FileStage) Cleanup() error {
	s.once.Do(func() { s.err = errors.Join(s.f.Close(), os.Remove(s.f.Name())) })
	return s.err
}

type SteadyIntent struct{ dir, path string }

var intentMu sync.Mutex

func NewSteadyIntent(dir string) *SteadyIntent {
	return &SteadyIntent{dir, filepath.Join(dir, "gallery-steady.intent")}
}

func (i *SteadyIntent) read() (string, error) {
	f, e := openPrivate(i.path, os.O_RDONLY)
	if errors.Is(e, os.ErrNotExist) {
		return "", nil
	}
	if e != nil {
		return "", e
	}
	defer f.Close()
	b, e := io.ReadAll(io.LimitReader(f, 65))
	if e != nil || !shaPattern.Match(b) {
		return "", errPrivate
	}
	return string(b), nil
}

func (i *SteadyIntent) Read() (string, error) {
	intentMu.Lock()
	defer intentMu.Unlock()
	return i.read()
}

func (i *SteadyIntent) Write(key string) error {
	intentMu.Lock()
	defer intentMu.Unlock()
	if !shaPattern.MatchString(key) {
		return errPrivate
	}
	d, e := openDir(i.dir)
	if e != nil {
		return e
	}
	defer d.Close()
	f, e := openPrivate(i.path, os.O_CREATE|os.O_EXCL|os.O_WRONLY)
	if e != nil {
		return e
	}
	_, e = f.WriteString(key)
	if e = errors.Join(e, f.Sync(), f.Close(), d.Sync()); e != nil {
		return e
	}
	if got, e := i.read(); e != nil || got != key {
		return errPrivate
	}
	return nil
}

func (i *SteadyIntent) Clear(key string) error {
	intentMu.Lock()
	defer intentMu.Unlock()
	d, e := openDir(i.dir)
	if e != nil {
		return e
	}
	defer d.Close()
	if got, e := i.read(); e != nil || key == "" || got != key {
		return errPrivate
	}
	if e = os.Remove(i.path); e != nil {
		return e
	}
	return d.Sync()
}

type JournalBody struct {
	OperationID string  `json:"operationId"`
	Seq         int64   `json:"seq"`
	Stamp       string  `json:"stamp"`
	Phase       string  `json:"phase"`
	Start       int64   `json:"start"`
	Pin         *string `json:"pin"`
}

type JournalRecord struct {
	JournalBody
	Checksum string `json:"checksum"`
}

func (b JournalBody) Seal() JournalRecord {
	raw, _ := WireJSON(b)
	return JournalRecord{b, digest(raw)}
}

type StreamJournal struct {
	mu        sync.Mutex
	file, dir *os.File
	tail      *JournalRecord
	verified  *syscall.Stat_t
	scans     uint64
}

var ErrJournal = errors.New("STREAM_JOURNAL")

func OpenStreamJournal(path string) (*StreamJournal, error) {
	d, e := openDir(filepath.Dir(path))
	if e != nil {
		return nil, e
	}
	f, e := openPrivate(path, os.O_RDWR|os.O_APPEND|os.O_CREATE)
	if e != nil {
		d.Close()
		return nil, e
	}
	if e = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); e != nil {
		f.Close()
		d.Close()
		return nil, e
	}
	j := &StreamJournal{file: f, dir: d}
	if _, e := j.load(); e != nil {
		j.Close()
		return nil, e
	}
	return j, nil
}

func (j *StreamJournal) Close() error {
	j.mu.Lock()
	defer j.mu.Unlock()
	return errors.Join(j.file.Close(), j.dir.Close())
}

func (r JournalRecord) valid(prev *JournalRecord) bool {
	if !shaPattern.MatchString(r.OperationID) ||
		!shaPattern.MatchString(r.Stamp) ||
		!safe(r.Seq) ||
		!safe(r.Start) ||
		r.Phase == "" ||
		r.Pin != nil && !shaPattern.MatchString(*r.Pin) ||
		r.Checksum != r.Seal().Checksum {
		return false
	}
	if prev == nil {
		return r.Seq == 1
	}
	return r.Seq == prev.Seq+1 && r.OperationID == prev.OperationID && r.Stamp == prev.Stamp
}

// The flock protects the open inode, not a replacement at the same path.
func (j *StreamJournal) stat() (os.FileInfo, error) {
	st, e := j.file.Stat()
	if e != nil {
		return nil, e
	}
	if e = privateInfo(st); e != nil {
		return nil, e
	}
	current, e := os.Lstat(j.file.Name())
	if e != nil || !os.SameFile(st, current) {
		return nil, ErrJournal
	}
	return st, nil
}

// JS seals each body independently. Verify every line, sequence and binding;
// the previous checksum is the append precondition, not an extra wire field.
func (j *StreamJournal) load() (*JournalRecord, error) {
	j.verified = nil
	st, e := j.stat()
	if e != nil {
		return nil, e
	}
	j.scans++
	scan := bufio.NewReaderSize(io.NewSectionReader(j.file, 0, st.Size()), 1024)
	var last *JournalRecord
	for {
		line, e := scan.ReadSlice('\n')
		if e == io.EOF && len(line) == 0 {
			break
		}
		var r JournalRecord
		if e != nil || len(line) >= 1024 || json.Unmarshal(line, &r) != nil || !r.valid(last) {
			return nil, ErrJournal
		}
		b, _ := WireJSON(r)
		if !bytes.Equal(b, line[:len(line)-1]) {
			return nil, ErrJournal
		}
		last = &r
	}
	after, e := j.stat()
	if e != nil || !sameJournalStat(after.Sys().(*syscall.Stat_t), st.Sys().(*syscall.Stat_t)) {
		return nil, ErrJournal
	}
	j.verified = after.Sys().(*syscall.Stat_t)
	j.tail = last
	if last == nil {
		return nil, nil
	}
	// Do not expose the cached CAS fields to the caller.
	result := *last
	return &result, nil
}

func (j *StreamJournal) Load() (*JournalRecord, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.load()
}

func (j *StreamJournal) Fsync(r JournalRecord, expected string) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	st, e := j.stat()
	if e != nil {
		return e
	}
	// Compare the entire stat snapshot (including inode, size, mtime and
	// ctime) so even same-length edits invalidate the verified prefix.
	if j.verified == nil || !sameJournalStat(j.verified, st.Sys().(*syscall.Stat_t)) {
		if _, e = j.load(); e != nil {
			return e
		}
	}
	last := j.tail
	if last == nil && expected != "" || last != nil && expected != last.Checksum {
		return errors.New("STREAM_CHANGED")
	}
	b, e := WireJSON(r)
	if e != nil || len(b)+1 >= 1024 || !r.valid(last) {
		return ErrJournal
	}
	size := j.verified.Size + int64(len(b)+1)
	j.verified = nil // any write or sync failure requires revalidation
	if _, e = j.file.Write(append(b, '\n')); e != nil {
		return e
	}
	wrote, e := j.stat()
	if e != nil || wrote.Size() != size {
		return ErrJournal
	}
	if e = j.file.Sync(); e != nil {
		return e
	}
	if e = j.dir.Sync(); e != nil {
		return e
	}
	after, e := j.stat()
	if e != nil || !sameJournalStat(after.Sys().(*syscall.Stat_t), wrote.Sys().(*syscall.Stat_t)) {
		return ErrJournal
	}
	j.tail, j.verified = &r, after.Sys().(*syscall.Stat_t)
	return nil
}
