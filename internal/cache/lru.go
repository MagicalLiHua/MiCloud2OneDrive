package cache

import (
	"container/list"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	mediaCacheSubdir   = "media-cache"
	maxMetaHeaderBytes = 64 << 10 // 64 KiB cap prevents corrupt headers from OOMing
	headerPadBytes     = 24       // room to patch 0 -> up to 19-digit int64 size in JSON
	copyBufBytes       = 64 << 10
)

var (
	errInvalidDir     = errors.New("cache: invalid directory")
	errSymlink        = errors.New("cache: symlink refused")
	errInvalidHeader  = errors.New("cache: invalid entry header")
	errSizeMismatch   = errors.New("cache: stream size mismatch")
	errHeaderTooLarge = errors.New("cache: header exceeds limit")
	errNegativeSize   = errors.New("cache: negative size")
)

// Meta stores lightweight HTTP metadata alongside a cached media body.
type Meta struct {
	ContentType string `json:"contentType,omitempty"`
	Size        int64  `json:"size"`
	ETag        string `json:"etag,omitempty"`
}

// LRUStats summarizes current disk usage and cache effectiveness.
type LRUStats struct {
	// DiskBytes includes framing and padded metadata, not filesystem block slack.
	DiskBytes      int64   `json:"diskBytes"`
	UnlinkFailures uint64  `json:"unlinkFailures"`
	Bytes          int64   `json:"bytes"`
	MaxBytes       int64   `json:"maxBytes"`
	Items          int     `json:"items"`
	Hits           uint64  `json:"hits"`
	Misses         uint64  `json:"misses"`
	HitRatio       float64 `json:"hitRatio"`
}

type lruEntry struct {
	diskSize    int64
	lastPersist time.Time
	hash        string
	size        int64
	lastAccess  time.Time
	elem        *list.Element
}

// LRU is a thread-safe bounded disk cache storing each entry as a single
// atomic file containing a 4-byte length-prefixed JSON header and raw bytes.
type LRU struct {
	dir string

	mu             sync.Mutex
	maxBytes       int64
	totalBytes     int64
	diskBytes      int64
	unlinkFailures uint64
	namespace      string
	entries        map[string]*lruEntry
	order          *list.List // front = most recently used, back = least recently used
	lastTouch      time.Time
	hits           uint64
	misses         uint64
}

// NewLRU opens or initializes a bounded disk LRU cache at <dir>/media-cache/.
// Existing regular cache files are indexed safely; symlinks and corrupt entries
// are rejected without being followed.
func NewLRU(dir string, maxBytes int64) (*LRU, error) {
	return NewScopedLRU(dir, maxBytes, "")
}

// NewScopedLRU namespaces lookups even if a previous account's files remain on disk.
func NewScopedLRU(dir string, maxBytes int64, namespace string) (*LRU, error) {
	cacheDir, err := ensureSafeDir(dir, mediaCacheSubdir)
	if err != nil {
		return nil, err
	}
	if maxBytes < 0 {
		maxBytes = 0
	}
	c := &LRU{
		dir: cacheDir, namespace: namespace,
		maxBytes: maxBytes,
		entries:  make(map[string]*lruEntry),
		order:    list.New(),
	}
	if err := c.scanLocked(); err != nil {
		return nil, err
	}
	c.evictLocked()
	return c, nil
}

func (c *LRU) scanLocked() error {
	dirEntries, err := os.ReadDir(c.dir)
	if err != nil {
		return err
	}
	type loaded struct {
		diskSize   int64
		hash       string
		size       int64
		lastAccess time.Time
	}
	var found []loaded
	for _, de := range dirEntries {
		name := de.Name()
		path := filepath.Join(c.dir, name)
		info, err := os.Lstat(path)
		if err != nil || !info.Mode().IsRegular() {
			// Ignore symlinks, subdirectories, and special files without following them.
			continue
		}
		if strings.HasPrefix(name, ".tmp-") {
			if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
				return err
			}
			continue
		}
		if !isSHA256Hex(name) {
			continue
		}
		meta, err := readEntryHeaderFromFile(path, info.Size())
		if err != nil {
			if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
				return err
			}
			continue
		}
		found = append(found, loaded{
			hash: name,
			size: meta.Size, diskSize: info.Size(),
			lastAccess: info.ModTime(),
		})
	}
	// Sort most-recently-accessed first so PushBack preserves LRU order (back = oldest).
	slices.SortFunc(found, func(a, b loaded) int {
		if a.lastAccess.After(b.lastAccess) {
			return -1
		}
		if a.lastAccess.Before(b.lastAccess) {
			return 1
		}
		return strings.Compare(a.hash, b.hash)
	})
	for _, item := range found {
		e := &lruEntry{
			hash: item.hash,
			size: item.size, diskSize: item.diskSize, lastPersist: item.lastAccess,
			lastAccess: item.lastAccess,
		}
		e.elem = c.order.PushBack(e)
		c.entries[item.hash] = e
		c.totalBytes += item.size
		c.diskBytes += item.diskSize
		if item.lastAccess.After(c.lastTouch) {
			c.lastTouch = item.lastAccess
		}
	}
	return nil
}

// Get reads a cached entry fully into memory.
func (c *LRU) Get(key string) ([]byte, Meta, bool) {
	rc, meta, ok := c.Open(key)
	if !ok {
		return nil, Meta{}, false
	}
	defer rc.Close()
	data, err := io.ReadAll(rc)
	if err != nil || int64(len(data)) != meta.Size {
		return nil, Meta{}, false
	}
	return data, meta, true
}

// Open streams a cached entry from disk without loading the payload into RAM.
func (c *LRU) Open(key string) (io.ReadCloser, Meta, bool) {
	h := hashKey(c.namespace + key)
	c.mu.Lock()
	defer c.mu.Unlock()

	e, ok := c.entries[h]
	if !ok {
		c.misses++
		return nil, Meta{}, false
	}
	path := filepath.Join(c.dir, h)
	f, meta, err := openLRUEntryFile(path)
	if err != nil {
		c.removeEntryLocked(e, !errors.Is(err, errSymlink))
		c.misses++
		return nil, Meta{}, false
	}
	now := c.nextTouchLocked()
	e.lastAccess = now
	c.totalBytes += meta.Size - e.size
	e.size = meta.Size
	c.order.MoveToFront(e.elem)
	if now.Sub(e.lastPersist) >= 30*time.Second && os.Chtimes(path, now, now) == nil {
		e.lastPersist = now
	}
	c.hits++
	return &limitedFileCloser{
		f: f, entry: e, owner: c,
		rem: meta.Size,
	}, meta, true
}

// Put writes a stream atomically into the cache. Entries exceeding maxItemBytes
// or maxBytes/2 are silently skipped. Oldest-accessed entries are evicted until
// totalBytes <= maxBytes.
func (c *LRU) Put(key string, meta Meta, r io.Reader, maxItemBytes int64) error {
	if r == nil {
		return errors.New("cache: nil reader")
	}
	if meta.Size < 0 {
		return errNegativeSize
	}

	c.mu.Lock()
	maxTotal := c.maxBytes
	c.mu.Unlock()

	limit := effectiveItemLimit(maxTotal, maxItemBytes)
	if maxTotal <= 0 || limit < 0 || meta.Size > limit {
		return nil
	}

	hdrCap, err := reserveMetaHeaderLen(meta)
	if err != nil {
		return err
	}

	h := hashKey(c.namespace + key)
	finalPath := filepath.Join(c.dir, h)
	var written int64
	skipped := false

	tmpPath, err := writeTempFile(c.dir, func(f *os.File) error {
		if _, err := f.Seek(int64(4+hdrCap), io.SeekStart); err != nil {
			return err
		}
		buf := make([]byte, copyBufBytes)
		n, err := io.CopyBuffer(f, io.LimitReader(r, limit+1), buf)
		if err != nil {
			return err
		}
		if n > limit {
			skipped = true
			return nil
		}
		if meta.Size > 0 && n != meta.Size {
			return errSizeMismatch
		}
		written = n
		finalMeta := meta
		finalMeta.Size = written
		hdrBytes, err := encodePaddedJSON(finalMeta, hdrCap)
		if err != nil {
			return err
		}
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return err
		}
		var lenBuf [4]byte
		binary.BigEndian.PutUint32(lenBuf[:], uint32(hdrCap))
		if _, err := f.Write(lenBuf[:]); err != nil {
			return err
		}
		_, err = f.Write(hdrBytes)
		return err
	})
	if err != nil {
		return err
	}
	if skipped {
		_ = os.Remove(tmpPath)
		return nil
	}

	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	c.mu.Lock()
	defer c.mu.Unlock()

	// Re-check limits under lock in case SetMaxBytes ran while streaming.
	curLimit := effectiveItemLimit(c.maxBytes, maxItemBytes)
	if c.maxBytes <= 0 || written > curLimit {
		return nil
	}
	if info, err := os.Lstat(finalPath); err == nil && !info.Mode().IsRegular() {
		return errSymlink
	}
	now := c.nextTouchLocked()
	_ = os.Chtimes(tmpPath, now, now)
	if err := os.Rename(tmpPath, finalPath); err != nil {
		return err
	}
	cleanup = false

	// A new entry pointer is also a new generation: readers may still hold
	// the old inode after the rename.
	if existing := c.entries[h]; existing != nil {
		c.removeEntryLocked(existing, false)
	}
	e := &lruEntry{hash: h, size: written, diskSize: written + int64(4+hdrCap), lastAccess: now, lastPersist: now}
	e.elem = c.order.PushFront(e)
	c.entries[h] = e
	c.diskBytes += e.diskSize
	c.totalBytes += written
	c.evictLocked()
	return nil
}

// SetMaxBytes updates the cache capacity and evicts oldest entries immediately
// if current usage exceeds n.
func (c *LRU) SetMaxBytes(n int64) {
	if n < 0 {
		n = 0
	}
	c.mu.Lock()
	c.maxBytes = n
	c.evictLocked()
	c.mu.Unlock()
}

// Clear removes all files inside the media-cache directory and resets usage.
func (c *LRU) Clear() error {
	c.mu.Lock()
	defer c.mu.Unlock()

	err := removeDirContents(c.dir)
	if err != nil {
		c.unlinkFailures++
	}
	for _, e := range c.entries {
		if err == nil {
			c.removeEntryLocked(e, false)
			continue
		}
		if _, statErr := os.Lstat(filepath.Join(c.dir, e.hash)); os.IsNotExist(statErr) {
			c.removeEntryLocked(e, false)
		}
	}
	return err
}

// Stats returns a snapshot of cache size, item count, and hit metrics.
func (c *LRU) Stats() LRUStats {
	c.mu.Lock()
	defer c.mu.Unlock()

	total := c.hits + c.misses
	ratio := 0.0
	if total > 0 {
		ratio = float64(c.hits) / float64(total)
	}
	return LRUStats{
		Bytes: c.totalBytes, DiskBytes: c.diskBytes, UnlinkFailures: c.unlinkFailures,
		MaxBytes: c.maxBytes,
		Items:    len(c.entries),
		Hits:     c.hits,
		Misses:   c.misses,
		HitRatio: ratio,
	}
}

func (c *LRU) nextTouchLocked() time.Time {
	now := time.Now()
	if !now.After(c.lastTouch) {
		now = c.lastTouch.Add(time.Microsecond)
	}
	c.lastTouch = now
	return now
}

func (c *LRU) evictLocked() {
	for tail := c.order.Back(); tail != nil && c.totalBytes > c.maxBytes; {
		prev := tail.Prev()
		c.removeEntryLocked(tail.Value.(*lruEntry), true)
		tail = prev
	}
}

func (c *LRU) removeEntryLocked(e *lruEntry, unlink bool) {
	if unlink {
		if err := os.Remove(filepath.Join(c.dir, e.hash)); err != nil && !os.IsNotExist(err) {
			c.unlinkFailures++
			return
		}
	}
	delete(c.entries, e.hash)
	c.order.Remove(e.elem)
	c.totalBytes -= e.size
	c.diskBytes -= e.diskSize
}

func (c *LRU) removeIfCurrent(e *lruEntry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries[e.hash] == e {
		c.removeEntryLocked(e, true)
	}
}

type limitedFileCloser struct {
	owner *LRU
	entry *lruEntry
	f     *os.File
	rem   int64
}

func (l *limitedFileCloser) Read(p []byte) (int, error) {
	if l.rem <= 0 {
		return 0, io.EOF
	}
	if int64(len(p)) > l.rem {
		p = p[:l.rem]
	}
	n, err := l.f.Read(p)
	l.rem -= int64(n)
	if err == io.EOF && l.rem > 0 {
		err = io.ErrUnexpectedEOF
	}
	if err != nil && err != io.EOF {
		l.owner.removeIfCurrent(l.entry)
	}
	return n, err
}

func (l *limitedFileCloser) Close() error {
	return l.f.Close()
}

func effectiveItemLimit(maxBytes, maxItemBytes int64) int64 {
	half := maxBytes / 2
	if maxItemBytes <= 0 || maxItemBytes > half {
		return half
	}
	return maxItemBytes
}

func reserveMetaHeaderLen(meta Meta) (int, error) {
	m := meta
	m.Size = 0
	raw, err := json.Marshal(m)
	if err != nil {
		return 0, err
	}
	hdrCap := len(raw) + headerPadBytes
	if hdrCap > maxMetaHeaderBytes {
		return 0, errHeaderTooLarge
	}
	return hdrCap, nil
}

func encodePaddedJSON(v any, width int) ([]byte, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	if len(raw) > width {
		return nil, errHeaderTooLarge
	}
	if len(raw) == width {
		return raw, nil
	}
	out := make([]byte, width)
	copy(out, raw)
	for i := len(raw); i < width; i++ {
		out[i] = ' '
	}
	return out, nil
}

func openLRUEntryFile(path string) (*os.File, Meta, error) {
	f, fileSize, err := openRegularNoFollow(path)
	if err != nil {
		return nil, Meta{}, err
	}
	hdrBytes, hdrLen, err := readLengthPrefixedHeader(f, fileSize)
	if err != nil {
		_ = f.Close()
		return nil, Meta{}, err
	}
	var meta Meta
	if err := json.Unmarshal(hdrBytes, &meta); err != nil || meta.Size < 0 {
		_ = f.Close()
		return nil, Meta{}, errInvalidHeader
	}
	if int64(4+hdrLen)+meta.Size != fileSize {
		_ = f.Close()
		return nil, Meta{}, errInvalidHeader
	}
	return f, meta, nil
}

func readEntryHeaderFromFile(path string, fileSize int64) (Meta, error) {
	f, _, err := openRegularNoFollow(path)
	if err != nil {
		return Meta{}, err
	}
	defer f.Close()
	hdrBytes, hdrLen, err := readLengthPrefixedHeader(f, fileSize)
	if err != nil {
		return Meta{}, err
	}
	var meta Meta
	if err := json.Unmarshal(hdrBytes, &meta); err != nil || meta.Size < 0 {
		return Meta{}, errInvalidHeader
	}
	if int64(4+hdrLen)+meta.Size != fileSize {
		return Meta{}, errInvalidHeader
	}
	return meta, nil
}

func openRegularNoFollow(path string) (*os.File, int64, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, 0, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return nil, 0, errSymlink
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return nil, 0, errSymlink
		}
		return nil, 0, err
	}
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		_ = f.Close()
		return nil, 0, errSymlink
	}
	return f, fi.Size(), nil
}

func readLengthPrefixedHeader(r io.Reader, fileSize int64) ([]byte, int, error) {
	if fileSize < 4 {
		return nil, 0, errInvalidHeader
	}
	var lenBuf [4]byte
	if _, err := io.ReadFull(r, lenBuf[:]); err != nil {
		return nil, 0, err
	}
	hdrLen := binary.BigEndian.Uint32(lenBuf[:])
	if hdrLen == 0 || hdrLen > maxMetaHeaderBytes || int64(4)+int64(hdrLen) > fileSize {
		return nil, 0, errInvalidHeader
	}
	hdrBytes := make([]byte, hdrLen)
	if _, err := io.ReadFull(r, hdrBytes); err != nil {
		return nil, 0, err
	}
	return hdrBytes, int(hdrLen), nil
}

func ensureSafeDir(baseDir, subdir string) (string, error) {
	if strings.TrimSpace(baseDir) == "" {
		return "", errInvalidDir
	}
	target := filepath.Join(baseDir, subdir)
	if info, err := os.Lstat(target); err == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return "", errSymlink
		}
		if err := os.Chmod(target, 0o700); err != nil {
			return "", err
		}
		return target, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	if err := os.MkdirAll(target, 0o700); err != nil {
		return "", err
	}
	if err := os.Chmod(target, 0o700); err != nil {
		return "", err
	}
	return target, nil
}

func writeTempFile(dir string, fn func(f *os.File) error) (string, error) {
	f, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return "", err
	}
	tmpPath := f.Name()
	ok := false
	defer func() {
		if !ok {
			_ = f.Close()
			_ = os.Remove(tmpPath)
		}
	}()
	if err := f.Chmod(0o600); err != nil {
		return "", err
	}
	if err := fn(f); err != nil {
		return "", err
	}
	if err := f.Close(); err != nil {
		return "", err
	}
	ok = true
	return tmpPath, nil
}

func removeDirContents(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	var firstErr error
	for _, de := range entries {
		if err := os.Remove(filepath.Join(dir, de.Name())); err != nil && !errors.Is(err, os.ErrNotExist) && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func hashKey(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])
}

func isSHA256Hex(name string) bool {
	if len(name) != 64 {
		return false
	}
	for i := range len(name) {
		ch := name[i]
		if !((ch >= '0' && ch <= '9') || (ch >= 'a' && ch <= 'f')) {
			return false
		}
	}
	return true
}
