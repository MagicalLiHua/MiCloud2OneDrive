package gallery

import (
	"bytes"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"

	"github.com/huali/m2od/internal/config"
)

// Stage is a sealed disk snapshot owned by one upload ticket. Its immutable
// Reader is independent of the input stream. Cleanup must be idempotent.
type Stage interface {
	Reader() *io.SectionReader
	Cleanup() error
}

// StageFactory must copy exactly size bytes, rejecting longer or shorter
// streams and cleaning up any partial data on error.
type StageFactory interface {
	NewStage(r io.Reader, size int64) (Stage, error)
}

type StageFactoryFunc func(io.Reader, int64) (Stage, error)

func (f StageFactoryFunc) NewStage(r io.Reader, size int64) (Stage, error) { return f(r, size) }

// JournalFactory hands out exclusive journals keyed by provider operation ID.
// A record is opaque canonical JSON; nil from Last means no intent was saved.
type JournalFactory interface {
	OpenJournal(operationID string) (Journal, error)
}

type JournalFactoryFunc func(string) (Journal, error)

func (f JournalFactoryFunc) OpenJournal(operationID string) (Journal, error) { return f(operationID) }

type Journal interface {
	Last() ([]byte, error)
	// Append must compare the previous record and fsync before returning.
	Append(previous, next []byte) error
	Remove() error
	io.Closer
}

// IntentStore holds at most one outstanding publication. Read returns
// ("", nil) on absence only. Writes are exclusive and Clear must match the key.
type IntentStore interface {
	Read() (string, error)
	Write(key string) error
	Clear(key string) error
}

// FileStore implements StageFactory, JournalFactory and IntentStore in Dir.
// Source data is never retained by the operation journal or the intent.
type FileStore struct{ Dir string }

var (
	errStage   = errors.New("gallery: invalid stage")
	errIntent  = errors.New("gallery: intent conflict")
	errJournal = errors.New("gallery: stream journal unavailable or changed")
)

func streamDigest(s string) bool {
	if len(s) != 64 || s != strings.ToLower(s) {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

// Use private subdirectories and never accept a symlink at the data or
// staging/journal directory. The caller supplies a trusted data root.
func (s FileStore) directory(child string) (string, error) {
	dir := s.Dir
	if dir == "" || os.MkdirAll(dir, 0700) != nil {
		return "", errStage
	}
	if fi, err := os.Lstat(dir); err != nil || !fi.IsDir() {
		return "", errStage
	}
	if child != "" {
		dir = filepath.Join(dir, child)
		if err := os.Mkdir(dir, 0700); err != nil && !os.IsExist(err) {
			return "", errStage
		}
		fi, err := os.Lstat(dir)
		if err != nil || !fi.IsDir() || fi.Mode().Perm() != 0700 || int(fi.Sys().(*syscall.Stat_t).Uid) != os.Getuid() {
			return "", errStage
		}
	}
	return dir, nil
}

func syncStreamDir(dir string) error {
	f, err := os.OpenFile(dir, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}

func privateStreamFile(f *os.File) (int64, error) {
	info, err := f.Stat()
	if err != nil || info.Mode() != 0600 {
		return 0, errStage
	}
	st := info.Sys().(*syscall.Stat_t)
	if int(st.Uid) != os.Getuid() || st.Nlink != 1 {
		return 0, errStage
	}
	link, err := os.Lstat(f.Name())
	if err != nil || !os.SameFile(info, link) {
		return 0, errStage
	}
	return info.Size(), nil
}

type fileStage struct {
	file    *os.File
	size    int64
	cleanup func() error
}

func (s FileStore) NewStage(r io.Reader, size int64) (Stage, error) {
	if r == nil || size <= 0 || size > config.HardMaxFile {
		return nil, errStage
	}
	dir, err := s.directory("staging")
	if err != nil {
		return nil, errStage
	}
	f, err := os.CreateTemp(dir, ".gallery-*.tmp")
	if err != nil {
		return nil, errStage
	}
	// Unlink before writing. There is no pathname to swap between validation
	// and publication; even a crash cannot leave media staged on disk.
	_, check := privateStreamFile(f)
	if err := os.Remove(f.Name()); err != nil || check != nil {
		f.Close()
		return nil, errStage
	}
	n, err := io.Copy(f, io.LimitReader(r, size+1))
	if err != nil || n != size || f.Sync() != nil {
		f.Close()
		return nil, errStage
	}
	return &fileStage{file: f, size: size, cleanup: sync.OnceValue(f.Close)}, nil
}

func (s *fileStage) Reader() *io.SectionReader {
	return io.NewSectionReader(s.file, 0, s.size)
}

func (s *fileStage) Cleanup() error { return s.cleanup() }

const intentName = "gallery-steady.intent"

// IntentPresent is advisory only. Never open, create, or lock the publication
// file for status sampling. An unreadable path cannot establish absence.
func (s FileStore) IntentPresent() bool {
	_, err := os.Lstat(filepath.Join(s.Dir, intentName))
	return !errors.Is(err, os.ErrNotExist)
}

// Refuse to read or clear a file replaced after opening, and serialize clears
// with writers. Only O_EXCL can introduce a new intent.
func (s FileStore) intent(write, clear string) (string, error) {
	dir, err := s.directory("")
	if err != nil {
		return "", errIntent
	}
	flags := os.O_RDONLY
	if write != "" {
		flags = os.O_RDWR | os.O_CREATE | os.O_EXCL
	}
	f, err := os.OpenFile(filepath.Join(dir, intentName), flags|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0600)
	if write == "" && clear == "" && os.IsNotExist(err) {
		return "", nil
	}
	if err != nil {
		return "", errIntent
	}
	defer f.Close()
	if syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
		return "", errIntent
	}
	if write != "" {
		if _, err := io.WriteString(f, write); err != nil || f.Sync() != nil || syncStreamDir(dir) != nil {
			return "", errIntent
		}
	}
	if size, err := privateStreamFile(f); err != nil || size != 64 {
		return "", errIntent
	}
	var b [64]byte
	if _, err := f.ReadAt(b[:], 0); err != nil {
		return "", errIntent
	}
	key := string(b[:])
	if !streamDigest(key) || write != "" && key != write {
		return "", errIntent
	}
	if clear != "" && (clear != key || os.Remove(f.Name()) != nil || syncStreamDir(dir) != nil) {
		return "", errIntent
	}
	return key, nil
}

func (s FileStore) Read() (string, error) { return s.intent("", "") }
func (s FileStore) Write(key string) error {
	if !streamDigest(key) {
		return errIntent
	}
	_, err := s.intent(key, "")
	return err
}
func (s FileStore) Clear(key string) error {
	if !streamDigest(key) {
		return errIntent
	}
	_, err := s.intent("", key)
	return err
}

type fileJournal struct{ file *os.File }

func (s FileStore) OpenJournal(operationID string) (Journal, error) {
	if !streamDigest(operationID) {
		return nil, errJournal
	}
	dir, err := s.directory("stream-journals")
	if err != nil {
		return nil, errJournal
	}
	f, err := os.OpenFile(filepath.Join(dir, operationID+".journal"),
		os.O_RDWR|os.O_CREATE|os.O_APPEND|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0600)
	if err != nil {
		return nil, errJournal
	}
	if _, err := privateStreamFile(f); err != nil || syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil || syncStreamDir(dir) != nil {
		f.Close()
		return nil, errJournal
	}
	return &fileJournal{file: f}, nil
}

const streamLineLimit = 1024

// Inspect only the last record, refusing torn tails rather than truncating.
func (j *fileJournal) Last() ([]byte, error) {
	size, err := privateStreamFile(j.file)
	if err != nil {
		return nil, errJournal
	}
	if size == 0 {
		return nil, nil
	}
	tail := make([]byte, min(size, streamLineLimit+1))
	if _, err = j.file.ReadAt(tail, size-int64(len(tail))); err != nil || tail[len(tail)-1] != '\n' {
		return nil, errJournal
	}
	tail = tail[:len(tail)-1]
	line := tail[bytes.LastIndexByte(tail, '\n')+1:]
	if len(line) == 0 || len(line) >= streamLineLimit {
		return nil, errJournal
	}
	return line, nil
}

func (j *fileJournal) Append(previous, next []byte) error {
	if len(next) == 0 || len(next) >= streamLineLimit || bytes.ContainsAny(next, "\r\n") {
		return errJournal
	}
	last, err := j.Last()
	if err != nil || !bytes.Equal(previous, last) {
		return errJournal
	}
	line := append(bytes.Clone(next), '\n')
	if n, err := j.file.Write(line); err != nil || n != len(line) || j.file.Sync() != nil {
		return errJournal
	}
	return nil
}

func (j *fileJournal) Remove() error {
	name := j.file.Name()
	if _, err := privateStreamFile(j.file); err != nil || os.Remove(name) != nil || syncStreamDir(filepath.Dir(name)) != nil {
		return errJournal
	}
	return nil
}
func (j *fileJournal) Close() error { return j.file.Close() }
