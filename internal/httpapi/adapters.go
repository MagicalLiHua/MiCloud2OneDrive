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
		switch size {
		case "small", "medium", "large":
		default:
			size = "medium"
		}
		req = req.Clone(req.Context())
		req.URL.Path = strings.TrimSuffix(u.Path, "/content") + "/thumbnails/0/" + size + "/content"
		req.URL.RawPath = strings.TrimSuffix(u.EscapedPath(), "/content") + "/thumbnails/0/" + size + "/content"
	}
	res, err := t.base.RoundTrip(req)
	if err != nil || !strings.HasPrefix(u.EscapedPath(), t.storagePath+":/") || !strings.HasSuffix(u.Path, ":/content") {
		return res, err
	}
	// First use of a namespace or hash bucket may have no parent folders.
	// Only replay a reproducible PUT after an explicit missing-parent reply.
	if req.Method == "PUT" && res.StatusCode == 404 && req.GetBody != nil {
		res.Body.Close()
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
	if req.Method != "GET" || (res.StatusCode != 302 && res.StatusCode != 307) {
		return res, nil
	}
	res.Body.Close()
	loc, err := url.Parse(res.Header.Get("Location"))
	host := t.region.DownloadHost
	if err != nil || loc.Scheme != "https" || loc.User != nil || loc.Fragment != "" || loc.Path == "" || (loc.Host != host && !strings.HasSuffix(loc.Host, "."+host)) {
		return nil, errStorage
	}
	// New request, not a clone: signed download URLs receive no credentials.
	download, err := http.NewRequestWithContext(req.Context(), "GET", loc.String(), nil)
	if err != nil {
		return nil, errStorage
	}
	download.Header.Set("Cache-Control", "no-store")
	download.Header.Set("Accept-Encoding", "identity")
	if h := req.Header.Get("Range"); h != "" {
		download.Header.Set("Range", h)
	}
	res, err = t.base.RoundTrip(download)
	// An expired signed link isn't proof that the ledger is absent.
	if err == nil && res.StatusCode == 404 {
		res.Body.Close()
		return nil, errStorage
	}
	return res, err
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
		res.Body.Close()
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
	graph  graphTransport
	tokens auth.TokenSource
	root   string
	webdav config.WebDAVConfig
	isDAV  bool
}

func newCloudStore(r *runtimeState) *cloudStore {
	return &cloudStore{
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
	if c.isDAV {
		if !fs.ValidPath(relPath) || relPath == "." || strings.ContainsAny(relPath, "\\\x00?#:") {
			return nil, errStorage
		}
		itemID := "wd_" + base64.RawURLEncoding.EncodeToString([]byte(path.Clean(c.root+"/"+relPath)))
		hdr := ""
		if span != "" {
			hdr = "bytes=" + span
		}
		body, status, headers, pe := c.StorageProvider.OpenContent(ctx, itemID, hdr)
		if pe != nil {
			if pe.Status == 404 {
				return nil, fs.ErrNotExist
			}
			return nil, errStorage
		}
		if span == "" && status == 200 {
			return body, nil
		}
		if span != "" && status == 206 && strings.HasPrefix(headers["Content-Range"], "bytes "+span+"/") {
			return body, nil
		}
		if span != "" && status == 200 {
			if clen, cerr := strconv.ParseInt(headers["Content-Length"], 10, 64); cerr == nil && clen > 0 {
				if start, end, e := ledger.ParseRange("bytes="+span, clen); e == nil {
					if _, e = io.CopyN(io.Discard, body, start); e == nil {
						return struct {
							io.Reader
							io.Closer
						}{io.LimitReader(body, end-start+1), body}, nil
					}
				}
			}
		}
		_ = body.Close()
		return nil, errStorage
	}
	req, err := c.request(ctx, "GET", relPath, nil)
	if err != nil {
		return nil, err
	}
	if span != "" {
		req.Header.Set("Range", "bytes="+span)
	}
	res, err := c.graph.RoundTrip(req)
	if err != nil {
		return nil, errStorage
	}
	if span == "" && res.StatusCode == 200 {
		return res.Body, nil
	}
	if span != "" && res.StatusCode == 200 {
		// Some signed download endpoints ignore Range. Slice the stream in
		// constant space instead of returning the wrong bytes as a 206.
		start, end, e := ledger.ParseRange("bytes="+span, res.ContentLength)
		if e == nil {
			if _, e = io.CopyN(io.Discard, res.Body, start); e == nil {
				return struct {
					io.Reader
					io.Closer
				}{io.LimitReader(res.Body, end-start+1), res.Body}, nil
			}
		}
	}
	if span != "" && res.StatusCode == 206 && strings.HasPrefix(res.Header.Get("Content-Range"), "bytes "+span+"/") {
		return res.Body, nil
	}
	res.Body.Close()
	if res.StatusCode == 404 {
		return nil, fs.ErrNotExist
	}
	return nil, errStorage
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
func (c *cloudStore) put(ctx context.Context, relPath string, body io.Reader, size int64, createOnly bool) error {
	if c.isDAV {
		if !fs.ValidPath(relPath) || relPath == "." || strings.ContainsAny(relPath, "\\\x00?#:") {
			return errStorage
		}
		if dir := path.Dir(c.root + "/" + relPath); dir != "." && dir != "/" {
			if _, pe := c.StorageProvider.ResolveFolder(ctx, provider.FolderRequest{TargetPath: dir, Create: true}); pe != nil {
				return errStorage
			}
		}
		parts := strings.Split(strings.Trim(c.webdav.RootPath, "/")+"/"+c.root+"/"+relPath, "/")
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
		res, err := c.graph.base.RoundTrip(req)
		if err != nil {
			return errStorage
		}
		defer res.Body.Close()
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
	res, err := c.graph.RoundTrip(req)
	if err != nil {
		return errStorage
	}
	defer res.Body.Close()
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
	return c.put(ctx, path, r, info.Size, true)
}
func (c *cloudStore) PutBytesAtomic(ctx context.Context, path string, data []byte, sha string) error {
	if fmt.Sprintf("%x", sha1.Sum(data)) != sha {
		return errStorage
	}
	return c.put(ctx, path, bytes.NewReader(data), int64(len(data)), false)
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
