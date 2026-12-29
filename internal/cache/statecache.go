package cache

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	stateCacheSubdir = "state-cache"
	// MaxStateBytes caps individual serialized JSON snapshots at 32 MiB.
	MaxStateBytes = int64(32 << 20)
)

var errStateTooLarge = errors.New("cache: state snapshot exceeds 32 MiB")

type stateHeader struct {
	ETag            string `json:"etag,omitempty"`
	UpdatedAtUnixMs int64  `json:"updatedAtUnixMs"`
	Size            int64  `json:"size"`
}

// StateCache persists small-to-medium JSON metadata snapshots under
// <dir>/state-cache/ using SHA-256 filenames, 0700/0600 permissions,
// symlink refusal, and atomic temp-file renames.
type StateCache struct {
	dir                       string
	mu                        sync.RWMutex
	writers                   [256]sync.Mutex
	sequence, epoch, failures uint64
	generations               map[string]uint64
	invalid                   map[string]bool
	clearFailed               bool
}

// NewStateCache opens or creates <dir>/state-cache/.
func NewStateCache(dir string) (*StateCache, error) {
	cacheDir, err := ensureSafeDir(dir, stateCacheSubdir)
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(cacheDir)
	if err != nil {
		return nil, err
	}
	for _, de := range entries {
		name := de.Name()
		if !strings.HasPrefix(name, ".tmp-") {
			continue
		}
		path := filepath.Join(cacheDir, name)
		if info, err := os.Lstat(path); err == nil && info.Mode().IsRegular() {
			_ = os.Remove(path)
		}
	}
	return &StateCache{dir: cacheDir, generations: make(map[string]uint64), invalid: make(map[string]bool)}, nil
}

// Load reads a snapshot by key, returning ok=false if missing, symlinked,
// oversized, or corrupt.
func (s *StateCache) Load(key string) ([]byte, string, time.Time, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.invalid[key] || (s.clearFailed && s.generations[key] == 0) {
		return nil, "", time.Time{}, false
	}

	path := filepath.Join(s.dir, hashKey(key))
	f, fileSize, err := openRegularNoFollow(path)
	if err != nil {
		return nil, "", time.Time{}, false
	}
	defer f.Close()

	if fileSize > MaxStateBytes+4+maxMetaHeaderBytes {
		return nil, "", time.Time{}, false
	}
	hdrBytes, hdrLen, err := readLengthPrefixedHeader(f, fileSize)
	if err != nil {
		return nil, "", time.Time{}, false
	}
	var hdr stateHeader
	if err := json.Unmarshal(hdrBytes, &hdr); err != nil {
		return nil, "", time.Time{}, false
	}
	if hdr.Size < 0 || hdr.Size > MaxStateBytes || int64(4+hdrLen)+hdr.Size != fileSize {
		return nil, "", time.Time{}, false
	}
	raw := make([]byte, hdr.Size)
	if _, err := io.ReadFull(f, raw); err != nil {
		return nil, "", time.Time{}, false
	}
	return raw, hdr.ETag, time.UnixMilli(hdr.UpdatedAtUnixMs), true
}

// LockWrite serializes a remote write and its local publication across
// wrappers sharing this cache. Bounded stripes avoid retaining arbitrary keys;
// reads and unrelated cache operations never need the remote writer's lock.
func (s *StateCache) LockWrite(key string) func() {
	stripe := &s.writers[sha256.Sum256([]byte(key))[0]]
	stripe.Lock()
	return stripe.Unlock
}

// Generation must be captured before starting a remote read. The clear epoch
// invalidates outstanding reads even for keys that have never been cached.
func (s *StateCache) Generation(key string) uint64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return max(s.epoch, s.generations[key])
}

func (s *StateCache) Failures() uint64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.failures
}

// Publish conditionally installs a remote read, including a missing document (nil).
func (s *StateCache) Publish(key string, gen uint64, raw []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if max(s.epoch, s.generations[key]) != gen {
		return nil
	}
	if raw == nil {
		return s.deleteLocked(key)
	}
	return s.replaceLocked(key, raw, "")
}

// Save atomically persists raw bytes and etag under a SHA-256 hashed filename.
func (s *StateCache) Save(key string, raw []byte, etag string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.replaceLocked(key, raw, etag)
}

func (s *StateCache) replaceLocked(key string, raw []byte, etag string) error {
	if err := s.saveLocked(key, raw, etag); err != nil {
		s.failures++
		return errors.Join(err, s.deleteLocked(key))
	}
	s.sequence++
	s.generations[key] = s.sequence
	delete(s.invalid, key)
	return nil
}

func (s *StateCache) saveLocked(key string, raw []byte, etag string) error {
	if int64(len(raw)) > MaxStateBytes {
		return errStateTooLarge
	}
	hdr := stateHeader{
		ETag:            etag,
		UpdatedAtUnixMs: time.Now().UnixMilli(),
		Size:            int64(len(raw)),
	}
	hdrBytes, err := json.Marshal(hdr)
	if err != nil {
		return err
	}
	if len(hdrBytes) > maxMetaHeaderBytes {
		return errHeaderTooLarge
	}

	finalPath := filepath.Join(s.dir, hashKey(key))
	if info, err := os.Lstat(finalPath); err == nil && !info.Mode().IsRegular() {
		return errSymlink
	}
	tmpPath, err := writeTempFile(s.dir, func(f *os.File) error {
		var lenBuf [4]byte
		binary.BigEndian.PutUint32(lenBuf[:], uint32(len(hdrBytes)))
		if _, err := f.Write(lenBuf[:]); err != nil {
			return err
		}
		if _, err := f.Write(hdrBytes); err != nil {
			return err
		}
		_, err := f.Write(raw)
		return err
	})
	if err != nil {
		return err
	}
	if err := os.Rename(tmpPath, finalPath); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}

// Delete removes the snapshot for key if present.
func (s *StateCache) Delete(key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.deleteLocked(key)
}

func (s *StateCache) deleteLocked(key string) error {
	s.sequence++
	s.generations[key] = s.sequence
	path := filepath.Join(s.dir, hashKey(key))
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		s.invalid[key] = true
		return err
	}
	return nil
}

// Clear removes all snapshots inside the state-cache directory.
func (s *StateCache) Clear() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sequence++
	s.epoch = s.sequence
	clear(s.generations)
	clear(s.invalid)
	err := removeDirContents(s.dir)
	s.clearFailed = err != nil
	return err
}
