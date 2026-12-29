package cache

import (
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
	dir string
	mu  sync.RWMutex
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
	return &StateCache{dir: cacheDir}, nil
}

// Load reads a snapshot by key, returning ok=false if missing, symlinked,
// oversized, or corrupt.
func (s *StateCache) Load(key string) ([]byte, string, time.Time, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()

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

// Save atomically persists raw bytes and etag under a SHA-256 hashed filename.
func (s *StateCache) Save(key string, raw []byte, etag string) error {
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

	s.mu.Lock()
	defer s.mu.Unlock()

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

	path := filepath.Join(s.dir, hashKey(key))
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// Clear removes all snapshots inside the state-cache directory.
func (s *StateCache) Clear() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return removeDirContents(s.dir)
}
