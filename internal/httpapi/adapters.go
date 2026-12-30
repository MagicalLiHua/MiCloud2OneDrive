package httpapi

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path"
	"strconv"
	"strings"
	"sync"

	"github.com/huali/m2od/internal/auth"
	"github.com/huali/m2od/internal/config"
	"github.com/huali/m2od/internal/ledger"
	"github.com/huali/m2od/internal/protocol/micloudsync/state"
	"github.com/huali/m2od/internal/provider"
	"github.com/huali/m2od/internal/provider/onedrive"
	"github.com/huali/m2od/internal/provider/webdav"
)

// Preserve the native OneDrive client for JSON, metadata, content and upload
// sessions. Adapt only the wire differences of Graph's path-based endpoints.
type graphTransport struct {
	base        http.RoundTripper
	region      config.RegionConfig
	storagePath string // escaped Graph path, shared by JSON and raw ledger operations
}

func (r *runtimeState) graph(region config.RegionConfig) graphTransport {
	g := r.cfg.Gallery
	drive := "/v1.0/me/drive"
	if g.DriveID != "" {
		drive = "/v1.0/drives/" + url.PathEscape(g.DriveID)
	}
	root := "/root"
	if g.StorageNamespace == "approot" {
		root = "/special/approot"
	}
	return graphTransport{base: r.transport, region: region, storagePath: drive + root}
}

type thumbnailRequest struct{}

var errStorage = errors.New("storage unavailable")

func (t graphTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return t.roundTrip(req, nil)
}

func (t graphTransport) roundTrip(req *http.Request, attempt func()) (*http.Response, error) {
	u := req.URL
	if u.User != nil || u.Scheme+"://"+u.Host != t.region.GraphBase {
		if req.Body != nil {
			req.Body.Close()
		}
		return nil, errStorage
	}
	// The provider owns item ID escaping and the unsigned redirect hop.
	// Request an actual preview; never substitute the original video.
	if size, thumb := req.Context().Value(thumbnailRequest{}).(string); thumb && strings.HasSuffix(u.Path, "/content") {
		size = thumbnailSize(size)
		req = req.Clone(req.Context())
		req.URL.Path = strings.TrimSuffix(u.Path, "/content") + "/thumbnails/0/" + size + "/content"
		req.URL.RawPath = strings.TrimSuffix(u.EscapedPath(), "/content") + "/thumbnails/0/" + size + "/content"
	}
	if req.Method == http.MethodGet && strings.HasSuffix(u.Path, "/content") && req.Header.Get("Range") != "" {
		req = req.Clone(req.Context())
		req.Header.Del("Range")
	}
	if attempt != nil {
		attempt()
	}
	res, err := t.base.RoundTrip(req)
	if err != nil || !strings.HasPrefix(u.EscapedPath(), t.storagePath+":/") || !strings.HasSuffix(u.Path, ":/content") {
		return res, err
	}
	// First use of a namespace or hash bucket may have no parent folders.
	// Only replay a reproducible PUT after an explicit missing-parent reply.
	if req.Method == "PUT" && res.StatusCode == 404 && req.GetBody != nil {
		drainControl(res.Body)
		if err := t.createParents(req); err != nil {
			return nil, err
		}
		retry := req.Clone(req.Context())
		retry.Body, err = req.GetBody()
		if err != nil {
			return nil, errStorage
		}
		res, err = t.base.RoundTrip(retry)
		if err != nil {
			return nil, err
		}
	}
	// PutJSONAtomic expects 200 on replacement; Graph returns 201 on creation.
	if req.Method == "PUT" && req.Header.Get("Content-Type") == "application/json" && res.StatusCode == 201 {
		res.StatusCode = 200
		res.Status = "200 OK"
	}
	// Do not consume storage redirects here: the provider must see the
	// signed location for range assembly, expiration recovery and host tracking.
	if req.Method == http.MethodGet && res.StatusCode >= 300 && res.StatusCode < 400 && res.Header.Get("Location") != "" {
		if onedrive.ValidateDownloadURL(res.Header.Get("Location"), t.region.Name, t.region.DownloadHost) != nil {
			drainControl(res.Body)
			return nil, errStorage
		}
	}
	return res, nil
}

func drainControl(body io.ReadCloser) {
	_, _ = io.Copy(io.Discard, io.LimitReader(body, 64<<10))
	_ = body.Close()
}

// Walk the already jailed Graph path from the root. A concurrent creator
// can cause a conflict; never request replacement or automatic renaming.
func (t graphTransport) createParents(req *http.Request) error {
	escaped := strings.TrimSuffix(strings.TrimPrefix(req.URL.EscapedPath(), t.storagePath+":/"), ":/content")
	rel, err := url.PathUnescape(escaped)
	if err != nil || !fs.ValidPath(rel) || strings.ContainsAny(rel, "\\:") {
		return errStorage
	}
	parts := strings.Split(rel, "/")
	root := t.region.GraphBase + t.storagePath
	for i, name := range parts[:len(parts)-1] {
		parent := root
		if i > 0 {
			parent += ":/" + strings.Join(parts[:i], "/") + ":"
		}
		body, _ := json.Marshal(state.M{"name": name, "folder": state.M{}, "@microsoft.graph.conflictBehavior": "fail"})
		create, err := http.NewRequestWithContext(req.Context(), "POST", parent+"/children", bytes.NewReader(body))
		if err != nil {
			return errStorage
		}
		create.Header.Set("Content-Type", "application/json")
		create.Header.Set("Authorization", req.Header.Get("Authorization"))
		res, err := t.base.RoundTrip(create)
		if err != nil {
			return errStorage
		}
		drainControl(res.Body)
		if res.StatusCode != 201 && res.StatusCode != 409 {
			return errStorage
		}
		parts[i] = url.PathEscape(name)
	}
	return nil
}

// StorageProvider.PutBytes is create-only and takes a []byte. The ledger
// additionally needs bounded reads, replaceable slots and streamed creates.
type cloudStore struct {
	provider.StorageProvider
	drive  *onedrive.Client
	dav    *webdav.Client
	graph  graphTransport
	tokens auth.TokenSource
	root   string
	webdav config.WebDAVConfig
	isDAV  bool
}

func newCloudStore(r *runtimeState) *cloudStore {
	drive, _ := r.rawProvider.(*onedrive.Client)
	dav, _ := r.rawProvider.(*webdav.Client)
	return &cloudStore{
		dav:             dav,
		drive:           drive,
		StorageProvider: r.provider,
		graph:           r.graph(r.region),
		tokens:          r.auth,
		root:            r.cfg.Gallery.AppFolderRoot,
		webdav:          r.cfg.WebDAV,
		isDAV:           r.cfg.Provider == "webdav",
	}
}

func (c *cloudStore) request(ctx context.Context, method, path string, body io.Reader) (*http.Request, error) {
	if !fs.ValidPath(path) || path == "." || strings.ContainsAny(path, "\\\x00?#:") {
		return nil, errStorage
	}
	parts := strings.Split(c.root+"/"+path, "/")
	for i, p := range parts {
		parts[i] = url.PathEscape(p)
	}
	endpoint := c.graph.region.GraphBase + c.graph.storagePath + ":/" + strings.Join(parts, "/") + ":/content"
	req, err := http.NewRequestWithContext(ctx, method, endpoint, body)
	if err != nil {
		return nil, errStorage
	}
	token, err := c.tokens.AccessToken(ctx)
	if err != nil {
		return nil, errStorage
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Cache-Control", "no-store")
	req.Header.Set("Accept-Encoding", "identity")
	return req, nil
}

func (c *cloudStore) open(ctx context.Context, relPath, span string) (io.ReadCloser, error) {
	if !fs.ValidPath(relPath) || relPath == "." || strings.ContainsAny(relPath, "\\\x00?#:") {
		return nil, errStorage
	}
	hdr := ""
	if span != "" {
		hdr = "bytes=" + span
	}
	var body io.ReadCloser
	var status int
	var headers map[string]string
	var pe *provider.Error
	if c.isDAV {
		itemID := "wd_" + base64.RawURLEncoding.EncodeToString([]byte(path.Clean(c.root+"/"+relPath)))
		body, status, headers, pe = c.StorageProvider.OpenContent(ctx, itemID, hdr)
	} else {
		if c.drive == nil {
			return nil, errStorage
		}
		// The store interface supplies no full size. Only content-addressed
		// blobs may probe for it. JSON, index and ledger parts stay single GETs.
		if blob, err := ledger.BlobPath(path.Base(relPath)); err != nil || blob != relPath {
			ctx = onedrive.WithSingleStream(ctx)
		}
		body, status, headers, pe = c.drive.OpenStorageContent(ctx, relPath, hdr)
	}
	if pe != nil {
		if pe.Status == 404 {
			return nil, fs.ErrNotExist
		}
		return nil, errStorage
	}
	if !identityContent(headers) {
		body.Close()
		return nil, errStorage
	}
	if span == "" && status == 200 {
		return body, nil
	}
	if span != "" && status == 206 {
		raw, ok := strings.CutPrefix(headers["Content-Range"], "bytes "+span+"/")
		total, err := strconv.ParseInt(raw, 10, 64)
		if ok && err == nil {
			start, end, e := ledger.ParseRange(hdr, total)
			if e == nil && span == fmt.Sprintf("%d-%d", start, end) && validLength(headers, end-start+1) {
				return body, nil
			}
		}
	}
	if span != "" && status == 200 {
		// OpenBlobRange always supplies explicit ledger-validated bounds, even
		// when an upstream that ignores Range sends a chunked full response.
		size := int64(config.HardMaxFile)
		var err error
		if length := headers["Content-Length"]; length != "" {
			size, err = strconv.ParseInt(length, 10, 64)
		}
		start, end, e := ledger.ParseRange(hdr, size)
		if err == nil && e == nil && span == fmt.Sprintf("%d-%d", start, end) {
			if _, e = io.CopyN(io.Discard, body, start); e == nil {
				return struct {
					io.Reader
					io.Closer
				}{io.LimitReader(body, end-start+1), body}, nil
			}
		}
	}
	_ = body.Close()
	return nil, errStorage
}

func (c *cloudStore) SupportsDeltaFolder() bool {
	if cap, ok := c.StorageProvider.(interface{ SupportsDeltaFolder() bool }); ok {
		return cap.SupportsDeltaFolder()
	}
	_, ok := c.StorageProvider.(provider.DeltaFolderLister)
	return ok
}

func (c *cloudStore) DeltaFolder(ctx context.Context, req provider.FolderRequest, deltaLink string, limit int) (provider.DeltaResult, *provider.Error) {
	dl, ok := c.StorageProvider.(provider.DeltaFolderLister)
	if !ok {
		return provider.DeltaResult{}, &provider.Error{Status: 501, Stage: "delta", Code: "unsupported"}
	}
	return dl.DeltaFolder(ctx, req, deltaLink, limit)
}

func (c *cloudStore) VerifiedPutSafe() bool {
	vp, ok := c.StorageProvider.(interface{ VerifiedPutSafe() bool })
	return ok && vp.VerifiedPutSafe()
}

func (c *cloudStore) OpenBlob(ctx context.Context, path string) (io.ReadCloser, error) {
	return c.open(ctx, path, "")
}
func (c *cloudStore) OpenBlobRange(ctx context.Context, path string, start, end int64) (io.ReadCloser, error) {
	return c.open(ctx, path, fmt.Sprintf("%d-%d", start, end))
}
func (c *cloudStore) ReadBytes(ctx context.Context, path string, limit int) ([]byte, error) {
	r, err := c.OpenBlob(ctx, path)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	data, err := io.ReadAll(io.LimitReader(r, int64(limit)+1))
	if err != nil || len(data) > limit {
		return nil, errStorage
	}
	return data, nil
}
func (c *cloudStore) ReadPart(ctx context.Context, path string) ([]byte, error) {
	data, err := c.ReadBytes(ctx, path, 1<<20)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	return data, err
}
func (c *cloudStore) put(ctx context.Context, relPath string, body io.Reader, size int64, createOnly bool, attempt func()) error {
	if c.isDAV {
		if !fs.ValidPath(relPath) || relPath == "." || strings.ContainsAny(relPath, "\\\x00?#:") {
			return errStorage
		}
		if c.dav == nil || c.dav.EnsureRootResolved(ctx) != nil {
			return errStorage
		}
		if dir := path.Dir(c.root + "/" + relPath); dir != "." && dir != "/" {
			if _, pe := c.StorageProvider.ResolveFolder(ctx, provider.FolderRequest{TargetPath: dir, Create: true}); pe != nil {
				return errStorage
			}
		}
		parts := strings.Split(c.dav.ResolvedRootPath()+"/"+c.root+"/"+relPath, "/")
		var clean []string
		for _, seg := range parts {
			if seg != "" {
				clean = append(clean, url.PathEscape(seg))
			}
		}
		u, err := url.Parse(strings.TrimRight(c.webdav.Endpoint, "/") + "/" + strings.Join(clean, "/"))
		if err != nil {
			return errStorage
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPut, u.String(), body)
		if err != nil {
			return errStorage
		}
		req.ContentLength = size
		if size == 0 {
			req.Body = http.NoBody
		}
		req.Header.Set("Content-Type", "application/octet-stream")
		if createOnly {
			req.Header.Set("If-None-Match", "*")
		}
		if c.webdav.Username != "" || c.webdav.Password != "" {
			req.SetBasicAuth(c.webdav.Username, c.webdav.Password)
		}
		if attempt != nil {
			attempt()
		}
		res, err := c.graph.base.RoundTrip(req)
		if err != nil {
			return errStorage
		}
		defer drainControl(res.Body)
		if res.StatusCode != 200 && res.StatusCode != 201 && res.StatusCode != 204 {
			return errStorage
		}
		return nil
	}
	req, err := c.request(ctx, "PUT", relPath, body)
	if err != nil {
		return err
	}
	if data, ok := body.(io.ReaderAt); ok {
		req.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(io.NewSectionReader(data, 0, size)), nil }
	}
	req.ContentLength = size
	if size == 0 {
		req.Body = http.NoBody
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	if createOnly {
		req.Header.Set("If-None-Match", "*")
		req.URL.RawQuery = url.Values{"@microsoft.graph.conflictBehavior": {"fail"}}.Encode()
	}
	res, err := c.graph.roundTrip(req, attempt)
	if err != nil {
		return errStorage
	}
	defer drainControl(res.Body)
	if res.StatusCode != 201 && (createOnly || res.StatusCode != 200) {
		return errStorage
	}
	return nil
}
func (c *cloudStore) PutBlob(ctx context.Context, path string, info ledger.BlobInfo, r io.Reader) error {
	// BlobEngine supplies a sealed FileStage reader and verifies by readback.
	expected, err := ledger.BlobPath(info.SHA1)
	if err != nil || expected != path {
		return errStorage
	}
	return c.put(ctx, path, r, info.Size, true, nil)
}
func (c *cloudStore) PutBytesAtomic(ctx context.Context, path string, data []byte, sha string) error {
	return c.PutBytesAtomicWithAttempt(ctx, path, data, sha, nil)
}

func (c *cloudStore) PutBytesAtomicWithAttempt(ctx context.Context, path string, data []byte, sha string, attempt func()) error {
	if fmt.Sprintf("%x", sha1.Sum(data)) != sha {
		return errStorage
	}
	return c.put(ctx, path, bytes.NewReader(data), int64(len(data)), false, attempt)
}

type blobAdapter struct {
	engine *ledger.BlobEngine
	// Only NoteMedia needs to recheck an owner grant at KSS PUT time.
	mediaPins sync.Map // upload ID -> state.Upload
}

func asBlob(id string, info ledger.BlobInfo) state.Blob {
	return state.Blob{FileID: id, SHA1: info.SHA1, MD5: info.MD5, Size: info.Size}
}
func (b *blobAdapter) CreateUploadSession(ctx context.Context, p state.Upload) (state.Session, error) {
	s, err := b.engine.CreateUploadSession(ctx, ledger.UploadRequest{
		BlobInfo: ledger.BlobInfo{SHA1: p.SHA1, Size: p.Size},
		Binding:  ledger.Binding{Scope: p.Scope, PkgName: p.PackageName, FilePath: p.FilePath},
	})
	if err != nil {
		return state.Session{}, err
	}
	if s.UploadID != "" && strings.HasPrefix(p.Scope, "note-media:") {
		b.mediaPins.Store(s.UploadID, p)
	}
	return state.Session{UploadID: s.UploadID, Deduplicated: s.Deduplicated, Blob: asBlob(s.FileID, s.BlobInfo)}, nil
}
func (b *blobAdapter) CommitUpload(ctx context.Context, id string, meta any, scope string) (state.Blob, error) {
	f, err := b.engine.CommitUpload(ctx, id, meta, scope)
	return asBlob(f.FileID, f.BlobInfo), err
}
func (b *blobAdapter) GetFile(ctx context.Context, id string) (state.Blob, error) {
	f, err := b.engine.GetFile(ctx, id)
	if err != nil || f == nil {
		return state.Blob{}, err
	}
	return asBlob(f.FileID, f.BlobInfo), nil
}
func (b *blobAdapter) FindVerified(ctx context.Context, sha string, size int64) (state.Blob, error) {
	f, err := b.engine.FindVerified(ctx, ledger.BlobInfo{SHA1: sha, Size: size})
	if err != nil || f == nil {
		return state.Blob{}, err
	}
	return asBlob(f.FileID, f.BlobInfo), nil
}
func (b *blobAdapter) OpenUncached(ctx context.Context, f state.Blob) (io.ReadCloser, error) {
	return b.engine.OpenDownload(ctx, f.FileID, "")
}

// For verification disallow *all* writes, including token refresh. An expired
// credential must be refreshed by serve, not by an offline inspection command.
type readOnlyTransport struct{ http.RoundTripper }

func (t readOnlyTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method != "GET" {
		if r.Body != nil {
			r.Body.Close()
		}
		return nil, errStorage
	}
	return t.RoundTripper.RoundTrip(r)
}
func VerifyLedger(ctx context.Context, cfg config.Config) (map[string]any, error) {
	if st, err := os.Stat(cfg.DataDir); err != nil || !st.IsDir() {
		return nil, errStorage
	}
	cfg.NetDial.DisableMediaCache = true
	cfg.NetDial.DisableStateCache = true
	rt, err := newRuntime(cfg, "", nil)
	if err != nil {
		return nil, err
	}
	defer rt.close()
	rt.transport.override = readOnlyTransport{rt.transport.active.Load()}
	return verifyLedger(ctx, newCloudStore(rt))
}
