package ledger

import (
	"context"
	"crypto/md5"
	"crypto/rand"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/huali/m2od/internal/config"
)

const BlobIndexPath = "blobs/index.json"

// OpenBlob returns fs.ErrNotExist on a miss. PutBlob must consume the stream
// synchronously and atomically create (never overwrite) the named object.
type BlobStore interface {
	JSONStore
	OpenBlob(context.Context, string) (io.ReadCloser, error)
	PutBlob(context.Context, string, BlobInfo, io.Reader) error
}

type BlobRangeStore interface {
	OpenBlobRange(context.Context, string, int64, int64) (io.ReadCloser, error)
}

type BlobError struct {
	Code   int
	Reason string
}

func (e *BlobError) Error() string     { return e.Reason }
func failure(code int, s string) error { return &BlobError{code, s} }

type Binding struct {
	PkgName   string
	FilePath  string
	FileType  any
	UDID      string
	WorkingID string
	Scope     string
}

type UploadRequest struct {
	BlobInfo
	Binding
}

type UploadSession struct {
	UploadID     string `json:"uploadId,omitempty"`
	Deduplicated bool   `json:"deduplicated"`
	FileID       string `json:"fileId,omitempty"`
	BlobInfo
}

type UploadReceipt struct {
	UploadID string `json:"uploadId"`
	BlobInfo
	CommitMeta string `json:"commitMeta"`
}

type BlobFile struct {
	BlobInfo
	FileID    string `json:"fileId"`
	CreatedAt int64  `json:"createdAt"`
	Refs      int64  `json:"refs"`
	Binding   `json:"-"`
}

type blobIndex struct {
	Files map[string]BlobFile `json:"files"`
	SHA   map[string]string   `json:"sha1ToFileId"`
	MD    map[string]string   `json:"md5ToFileId"`
}

const (
	uploadIdleTTL  = 30 * time.Minute
	maxOpenUploads = 1024
)

type session struct {
	lastActive time.Time
	req        UploadRequest
	busy       bool
	uploaded   *BlobInfo
}

type BlobEngine struct {
	store     BlobStore
	dir       string
	mu        sync.Mutex
	sessions  map[string]*session
	nextSweep time.Time
	receipts  map[string]BlobFile
	order     []string
}

var blobCommit, blobPublish sync.Mutex

func NewBlobEngine(store BlobStore, dataDir string) *BlobEngine {
	return &BlobEngine{store: store, dir: dataDir, sessions: map[string]*session{}, receipts: map[string]BlobFile{}}
}

// SessionCount reports open KSS tickets without exposing their identifiers.
func (b *BlobEngine) SessionCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.expireIdle(time.Now())
	return len(b.sessions)
}

// Caller holds mu. Never expire a PUT or commit during storage I/O.
func (b *BlobEngine) session(id string, now time.Time) *session {
	s := b.sessions[id]
	if s != nil && !s.busy && now.Sub(s.lastActive) >= uploadIdleTTL {
		delete(b.sessions, id)
		return nil
	}
	return s
}

func (b *BlobEngine) expireIdle(now time.Time) {
	for id := range b.sessions {
		b.session(id, now)
	}
	b.nextSweep = now.Add(time.Minute)
}

// HasUpload includes retryable receipts: the blob index may have been saved
// even if publication of the caller's document failed. Polling never renews a ticket.
func (b *BlobEngine) HasUpload(id string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	_, done := b.receipts[id]
	return done || b.session(id, time.Now()) != nil
}

type uploadObserverKey struct{}

// WithUploadObserver lets a draft owner track its ticket through an adapter
// that forwards context but does not expose the engine. Notification is
// synchronous, only for new tickets, and never runs under the engine lock.
func WithUploadObserver(ctx context.Context, observe func(known func() bool)) context.Context {
	return context.WithValue(ctx, uploadObserverKey{}, observe)
}

func (b *BlobEngine) release(s *session) {
	b.mu.Lock()
	s.busy = false
	s.lastActive = time.Now()
	b.mu.Unlock()
}

func validHex(s string, n int) bool {
	if len(s) != n {
		return false
	}
	_, e := hex.DecodeString(s)
	return e == nil
}
func normalize(b *BlobInfo) error {
	if b.Size < 0 || b.Size > config.HardMaxFile {
		return failure(422, "INVALID_SIZE")
	}
	if b.SHA1 != "" && !validHex(b.SHA1, 40) {
		return failure(422, "INVALID_SHA1")
	}
	if b.MD5 != "" && !validHex(b.MD5, 32) {
		return failure(422, "INVALID_MD5")
	}
	b.SHA1 = strings.ToLower(b.SHA1)
	b.MD5 = strings.ToLower(b.MD5)
	return nil
}

func BlobPath(sha string) (string, error) {
	if !validHex(sha, 40) {
		return "", failure(422, "INVALID_SHA1")
	}
	sha = strings.ToLower(sha)
	return "blobs/" + sha[:2] + "/" + sha, nil
}

func (b *BlobEngine) index(ctx context.Context) (blobIndex, error) {
	var idx blobIndex
	ok, e := b.store.GetJSON(ctx, BlobIndexPath, &idx)
	if e != nil {
		return idx, e
	}
	if !ok {
		return blobIndex{map[string]BlobFile{}, map[string]string{}, map[string]string{}}, nil
	}
	bad := failure(502, "INVALID_BLOB_INDEX")
	if idx.Files == nil || idx.SHA == nil || idx.MD == nil {
		return idx, bad
	}
	for id, f := range idx.Files {
		info := f.BlobInfo
		if id == "" ||
			id != f.FileID ||
			info.SHA1 == "" ||
			info.MD5 == "" ||
			normalize(&info) != nil ||
			info != f.BlobInfo ||
			idx.SHA[f.SHA1] != id ||
			!safe(f.Refs) {
			return idx, bad
		}
	}
	return idx, nil
}

// FileIndex returns one detached, validated snapshot for bulk verification.
// Avoid a full index GET for every individual file in a backup.
func (b *BlobEngine) FileIndex(ctx context.Context) (map[string]BlobFile, error) {
	idx, e := b.index(ctx)
	if e != nil {
		return nil, e
	}
	return idx.Files, nil
}

func (b *BlobEngine) GetFile(ctx context.Context, id string) (*BlobFile, error) {
	idx, e := b.index(ctx)
	if e != nil {
		return nil, e
	}
	f, ok := idx.Files[id]
	if !ok {
		return nil, nil
	}
	return &f, nil
}

func (b *BlobEngine) FindByHash(ctx context.Context, sha, md string) (*BlobFile, error) {
	idx, e := b.index(ctx)
	if e != nil {
		return nil, e
	}
	sha, md = strings.ToLower(sha), strings.ToLower(md)
	id := idx.SHA[sha]
	if sha == "" {
		id = idx.MD[md]
	}
	f, ok := idx.Files[id]
	if !ok || sha == "" && md == "" || sha != "" && sha != f.SHA1 || md != "" && md != f.MD5 {
		return nil, nil
	}
	return &f, nil
}

func (b *BlobEngine) Verify(ctx context.Context, info BlobInfo) error {
	path, e := BlobPath(info.SHA1)
	if e != nil {
		return e
	}
	r, e := b.store.OpenBlob(ctx, path)
	if e != nil {
		return e
	}
	defer r.Close()
	a, m := sha1.New(), md5.New()
	n, e := io.Copy(io.MultiWriter(a, m), io.LimitReader(r, info.Size+1))
	if e != nil {
		return e
	}
	if n != info.Size || fmt.Sprintf("%x", a.Sum(nil)) != info.SHA1 || fmt.Sprintf("%x", m.Sum(nil)) != info.MD5 {
		return failure(502, "BLOB_OBJECT_MISMATCH")
	}
	return nil
}

func (b *BlobEngine) FindVerified(ctx context.Context, info BlobInfo) (*BlobFile, error) {
	f, e := b.FindByHash(ctx, info.SHA1, info.MD5)
	if e != nil || f == nil {
		return nil, e
	}
	if info.Size != 0 && info.Size != f.Size {
		return nil, nil
	}
	if e = b.Verify(ctx, f.BlobInfo); errors.Is(e, fs.ErrNotExist) {
		return nil, nil
	} else if e != nil {
		return nil, e
	}
	return f, nil
}

func (b *BlobEngine) CreateUploadSession(ctx context.Context, q UploadRequest) (UploadSession, error) {
	if e := normalize(&q.BlobInfo); e != nil {
		return UploadSession{}, e
	}
	f, e := b.FindVerified(ctx, q.BlobInfo)
	if e != nil {
		return UploadSession{}, e
	}
	if f != nil {
		return UploadSession{Deduplicated: true, FileID: f.FileID, BlobInfo: f.BlobInfo}, nil
	}
	var buf [12]byte
	rand.Read(buf[:])
	id := "upl_" + hex.EncodeToString(buf[:])
	b.mu.Lock()
	now := time.Now()
	// Reap abandoned tickets lazily, without a goroutine per engine.
	if len(b.sessions) >= maxOpenUploads || !now.Before(b.nextSweep) {
		b.expireIdle(now)
	}
	if len(b.sessions) >= maxOpenUploads {
		b.mu.Unlock()
		return UploadSession{}, failure(429, "TOO_MANY_UPLOADS")
	}
	b.sessions[id] = &session{req: q, lastActive: now}
	b.mu.Unlock()
	if observe, _ := ctx.Value(uploadObserverKey{}).(func(func() bool)); observe != nil {
		observe(func() bool { return b.HasUpload(id) })
	}
	return UploadSession{UploadID: id}, nil
}

func (b *BlobEngine) CancelUpload(id string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	s := b.session(id, time.Now())
	if s == nil || s.busy || s.uploaded != nil {
		return false
	}
	delete(b.sessions, id)
	return true
}

func (b *BlobEngine) publish(ctx context.Context, s *FileStage) error {
	blobPublish.Lock()
	defer blobPublish.Unlock()
	info := s.Info()
	e := b.Verify(ctx, info)
	if !errors.Is(e, fs.ErrNotExist) {
		return e
	}
	path, _ := BlobPath(info.SHA1)
	if e = b.store.PutBlob(ctx, path, info, s.Reader()); e != nil {
		return e
	}
	return b.Verify(ctx, info)
}

func (b *BlobEngine) AcceptUploadStream(ctx context.Context, id string, r io.Reader) (UploadReceipt, error) {
	b.mu.Lock()
	s := b.session(id, time.Now())
	if s == nil {
		b.mu.Unlock()
		return UploadReceipt{}, failure(404, "UPLOAD_SESSION_NOT_FOUND")
	}
	if s.busy || s.uploaded != nil {
		b.mu.Unlock()
		return UploadReceipt{}, failure(409, "UPLOAD_ALREADY_STARTED")
	}
	s.busy = true
	b.mu.Unlock()
	defer b.release(s)
	stage, e := NewFileStage(b.dir, r, s.req.BlobInfo)
	if e != nil {
		return UploadReceipt{}, e
	}
	defer stage.Cleanup()
	if e = b.publish(ctx, stage); e != nil {
		return UploadReceipt{}, e
	}
	info := stage.Info()
	raw, _ := json.Marshal(struct {
		UploadID string `json:"uploadId"`
		BlobInfo
		Storage string `json:"storage"`
	}{id, info, "local_kss_v1"})
	b.mu.Lock()
	s.uploaded = &info
	b.mu.Unlock()
	return UploadReceipt{id, info, string(raw)}, nil
}

func checkMeta(v any, id string, f BlobInfo, depth int) bool {
	if v == nil {
		return true
	}
	if depth > 5 {
		return false
	}
	if s, ok := v.(string); ok {
		if json.Unmarshal([]byte(s), &v) != nil {
			return false
		}
	}
	if a, ok := v.([]any); ok {
		return len(a) == 1 && checkMeta(a[0], id, f, depth+1)
	}
	m, ok := v.(map[string]any)
	if !ok {
		return false
	}
	for k, x := range m {
		switch k {
		case "file_meta", "uploadId", "upload_id":
			if x != id {
				return false
			}
		case "sha1":
			if !strings.EqualFold(fmt.Sprint(x), f.SHA1) {
				return false
			}
		case "md5":
			if !strings.EqualFold(fmt.Sprint(x), f.MD5) {
				return false
			}
		case "size":
			if x != strconv.FormatInt(f.Size, 10) && x != float64(f.Size) {
				return false
			}
		case "commit_meta", "commit_metas":
			if !checkMeta(x, id, f, depth+1) {
				return false
			}
		}
	}
	return true
}

func (b *BlobEngine) CommitUpload(ctx context.Context, id string, meta any, scope string) (BlobFile, error) {
	blobCommit.Lock()
	defer blobCommit.Unlock()
	b.mu.Lock()
	s := b.session(id, time.Now())
	f, done := b.receipts[id]
	if !done {
		if s == nil || s.busy || s.uploaded == nil {
			b.mu.Unlock()
			return BlobFile{}, failure(409, "UPLOAD_NOT_READY")
		}
		s.busy = true
		defer b.release(s)
		f = BlobFile{BlobInfo: *s.uploaded, Binding: s.req.Binding}
	}
	b.mu.Unlock()
	if f.Scope != scope {
		return BlobFile{}, failure(409, "UPLOAD_SCOPE_MISMATCH")
	}
	raw, err := json.Marshal(meta)
	if err != nil || json.Unmarshal(raw, &meta) != nil || !checkMeta(meta, id, f.BlobInfo, 0) {
		return BlobFile{}, failure(409, "COMMIT_META_MISMATCH")
	}
	if done {
		return f, nil
	}
	idx, e := b.index(ctx)
	if e != nil {
		return BlobFile{}, e
	}
	fid := idx.SHA[f.SHA1]
	if fid == "" {
		fid = "fid_" + f.SHA1[:24]
	}
	old, exists := idx.Files[fid]
	if exists && old.BlobInfo != f.BlobInfo || old.Refs >= MaxSafeInteger {
		return BlobFile{}, failure(502, "BLOB_INDEX_MISMATCH")
	}
	f.FileID = fid
	f.CreatedAt = old.CreatedAt
	if !exists {
		f.CreatedAt = time.Now().UnixMilli()
	}
	f.Refs = old.Refs + 1
	public := f
	public.Binding = Binding{}
	idx.Files[fid] = public
	idx.SHA[f.SHA1] = fid
	idx.MD[f.MD5] = fid
	if e := b.store.PutJSONAtomic(ctx, BlobIndexPath, idx); e != nil {
		return BlobFile{}, e
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.sessions, id)
	b.receipts[id] = f
	b.order = append(b.order, id)
	if len(b.order) > 256 {
		delete(b.receipts, b.order[0])
		b.order = b.order[1:]
	}
	return f, nil
}

var rangeRE = regexp.MustCompile(`(?i)^bytes=([0-9]*)-([0-9]*)$`)

func ParseRange(header string, size int64) (start, end int64, err error) {
	bad := failure(416, "INVALID_RANGE")
	m := rangeRE.FindStringSubmatch(strings.TrimSpace(header))
	if size <= 0 || m == nil {
		return 0, 0, bad
	}
	end = size - 1
	if m[1] == "" {
		n, e := strconv.ParseInt(m[2], 10, 64)
		if e != nil || n == 0 {
			return 0, 0, bad
		}
		return max(0, size-n), end, nil
	}
	start, err = strconv.ParseInt(m[1], 10, 64)
	if err != nil {
		return 0, 0, bad
	}
	if m[2] != "" {
		n, e := strconv.ParseInt(m[2], 10, 64)
		if e != nil {
			return 0, 0, bad
		}
		end = min(n, end)
	}
	if start > end {
		return 0, 0, bad
	}
	return start, end, nil
}

type Download struct {
	io.ReadCloser
	Meta       BlobFile
	Start, End int64
	Partial    bool
}

type spanReader struct {
	io.ReadCloser
	left  int64
	exact bool
}

func (s *spanReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if s.left == 0 && !s.exact {
		return 0, io.EOF
	}
	if s.left <= 1 && s.exact {
		var tail [2]byte
		n, e := io.ReadFull(s.ReadCloser, tail[:s.left+1])
		if int64(n) != s.left || e != io.EOF && e != io.ErrUnexpectedEOF {
			return 0, failure(502, "BLOB_SIZE_MISMATCH")
		}
		s.exact = false
		s.left = 0
		copy(p, tail[:n])
		return n, io.EOF
	}
	limit := s.left
	if s.exact {
		limit--
	}
	n, e := s.ReadCloser.Read(p[:min(int64(len(p)), limit)])
	s.left -= int64(n)
	if e == io.EOF && s.left != 0 {
		e = io.ErrUnexpectedEOF
	}
	return n, e
}

func (b *BlobEngine) OpenDownload(ctx context.Context, id, header string) (*Download, error) {
	f, e := b.GetFile(ctx, id)
	if e != nil {
		return nil, e
	}
	if f == nil {
		return nil, fs.ErrNotExist
	}
	start, end := int64(0), f.Size-1
	if header != "" {
		start, end, e = ParseRange(header, f.Size)
		if e != nil {
			return nil, e
		}
	}
	path, _ := BlobPath(f.SHA1)
	var r io.ReadCloser
	exact := header == ""
	if rs, ok := b.store.(BlobRangeStore); ok && !exact {
		r, e = rs.OpenBlobRange(ctx, path, start, end)
		exact = true
	} else {
		r, e = b.store.OpenBlob(ctx, path)
		if e == nil && start > 0 {
			if _, e = io.CopyN(io.Discard, r, start); e != nil {
				r.Close()
			}
		}
	}
	if e != nil {
		return nil, e
	}
	return &Download{&spanReader{r, end - start + 1, exact}, *f, start, end, header != ""}, nil
}
