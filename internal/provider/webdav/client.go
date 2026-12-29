package webdav

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/huali/m2od/internal/provider"
)

const (
	driveID          = "webdav"
	itemIDPrefix     = "wd_"
	maxJSONBytes     = 16 << 20
	maxXMLBytes      = 32 << 20
	defaultListLimit = 199
	maxListLimit     = 1000
	methodPropfind   = "PROPFIND"
	methodMkcol      = "MKCOL"
	methodMove       = "MOVE"
)

var (
	hex40Re = regexp.MustCompile(`^[0-9a-f]{40}$`)
	hex64Re = regexp.MustCompile(`^[0-9a-f]{64}$`)

	_ provider.StorageProvider = (*Client)(nil)
)

// Options configures a pure-Go stdlib WebDAV StorageProvider.
type Options struct {
	Endpoint      string
	Username      string
	Password      string
	RootPath      string
	QuotaBytes    int64
	StateDir      string
	AppFolderRoot string
	HTTPClient    *http.Client
}

// Client implements provider.StorageProvider over HTTP/WebDAV (RFC 4918).
type Client struct {
	// After successful discovery baseSegs and rootPath are immutable.
	rootMu     sync.Mutex
	legacyRoot string // nonempty only while the layout is undecided
	probe      *rootProbe

	endpoint   *url.URL
	origin     string
	baseSegs   []string
	rootPath   string
	username   string
	password   string
	quotaBytes int64
	stateDir   string
	appRoot    string
	httpClient *http.Client
	uploadHTTP *http.Client
	streamHTTP *http.Client
	uploadMu   sync.Mutex // protects only the lock registry
	operations map[string]*operationLock
}

// ParentRoot removes an already specified application suffix exactly once.
// This is the fresh layout; raw adapters should use Client.ResolvedRootPath
// so they also follow a detected legacy layout.
func ParentRoot(root, app string) string {
	root = strings.Trim(root, "/")
	if app == "" {
		app = "MiCloud"
	}
	if root == app {
		return ""
	}
	return strings.TrimSuffix(root, "/"+app)
}

// New validates opts and builds a WebDAV Client that disables cross-origin redirects
// so HTTP Basic credentials cannot leak to redirect targets.
func New(opts Options) (*Client, error) {
	if opts.Endpoint == "" {
		return nil, errors.New("endpoint required")
	}
	u, err := url.Parse(opts.Endpoint)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, errors.New("invalid webdav endpoint")
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Opaque != "" {
		return nil, errors.New("webdav endpoint must not contain credentials, query, or fragment")
	}
	if opts.QuotaBytes < 0 {
		return nil, errors.New("quotaBytes must be non-negative")
	}
	var baseSegs []string
	if epPath := strings.Trim(u.EscapedPath(), "/"); epPath != "" {
		segs, ok := decodeEscapedSegments("/" + epPath)
		if !ok {
			return nil, errors.New("invalid webdav endpoint path")
		}
		baseSegs = append(baseSegs, segs...)
	}
	root := strings.Trim(opts.RootPath, "/")
	parent := ParentRoot(root, opts.AppFolderRoot)
	if root != "" {
		if _, err := cleanRelPath(root); err != nil {
			return nil, errors.New("invalid rootPath")
		}
		if parent != "" {
			baseSegs = append(baseSegs, strings.Split(parent, "/")...)
		}
	}
	appRoot := opts.AppFolderRoot
	if appRoot == "" {
		appRoot = "MiCloud"
	}
	cleanAppRoot, err := cleanRelPath(appRoot)
	if err != nil {
		return nil, errors.New("invalid appFolderRoot")
	}

	baseClient := opts.HTTPClient
	if baseClient == nil {
		baseClient = &http.Client{Timeout: 60 * time.Second}
	}
	safeHTTP := *baseClient
	safeHTTP.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	safeUpload := *baseClient
	safeUpload.Timeout = 0
	safeUpload.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

	// No wall-clock limit on a progressing stream. liveTransport supplies
	// bounded dial, TLS and header deadlines; the watchdog also covers custom transports.
	stream := safeHTTP
	stream.Timeout = 0
	epCopy := *u
	epCopy.Path = ""
	epCopy.RawPath = ""

	c := &Client{
		rootPath:   parent,
		endpoint:   &epCopy,
		origin:     u.Scheme + "://" + u.Host,
		baseSegs:   baseSegs,
		username:   opts.Username,
		password:   opts.Password,
		quotaBytes: opts.QuotaBytes,
		stateDir:   opts.StateDir,
		appRoot:    cleanAppRoot,
		httpClient: &safeHTTP,
		uploadHTTP: &safeUpload, streamHTTP: &stream, operations: make(map[string]*operationLock),
	}
	if root != parent {
		// Old clients appended the app folder even when RootPath ended in it.
		// Do not contact the endpoint while constructing the local server.
		c.legacyRoot = root
	}
	if opts.StateDir != "" {
		if err := os.MkdirAll(opts.StateDir, 0o700); err != nil {
			return nil, err
		}
	}
	return c, nil
}

type rootProbe struct {
	done chan struct{}
	err  *provider.Error
}

// EnsureRootResolved shares an in-flight probe, but caches only a conclusive
// layout. A caller waiting behind another request can still cancel independently.
func (c *Client) EnsureRootResolved(ctx context.Context) *provider.Error {
	c.rootMu.Lock()
	if c.legacyRoot == "" {
		c.rootMu.Unlock()
		return nil
	}
	if p := c.probe; p != nil {
		c.rootMu.Unlock()
		select {
		case <-p.done:
			return p.err
		case <-ctx.Done():
			return fail(502, "layout", "canceled")
		}
	}
	p := &rootProbe{done: make(chan struct{})}
	c.probe = p
	c.rootMu.Unlock()

	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	legacy, err := c.hasLegacyState(ctx)

	c.rootMu.Lock()
	defer c.rootMu.Unlock()
	if err == nil {
		if legacy {
			c.baseSegs = append(c.baseSegs, strings.Split(c.appRoot, "/")...)
			c.rootPath = c.legacyRoot
		}
		c.legacyRoot = ""
	}
	p.err = err
	c.probe = nil
	close(p.done)
	return err
}

// ResolvedRootPath returns the endpoint-relative parent for raw ledger writes.
// Call EnsureRootResolved successfully first; an empty parent can be valid.
func (c *Client) ResolvedRootPath() string {
	c.rootMu.Lock()
	defer c.rootMu.Unlock()
	return c.rootPath
}

func (c *Client) hasLegacyState(ctx context.Context) (bool, *provider.Error) {
	// Probe both standalone documents and collections: manifests, deltas,
	// media, hash buckets, SFS namespaces and PDC spaces have dynamic names.
	for _, marker := range []string{
		"gallery", "blobs", "notes", "sync", "appbackup", "sfs", "pdc",
		"gallery/state.json", "gallery/state.json.gz", "gallery/state.1.json.gz", "gallery/albums",
		"blobs/index.json", "notes/state.json", "notes/todo-state.json", "notes/media.json",
		"sync/contacts.json", "sync/calllog.json", "sync/sms.json",
		"sync/calllog-v2.json", "sync/sms-v2.json", "sync/mms-parts",
		"appbackup/state.json", "appbackup/scheduler.json", "appbackup/cleanup.json",
		"appbackup/snapshots", "sfs/recorder/state.json",
	} {
		_, e := c.statAtRoot(ctx, "layout", c.appRoot+"/"+c.appRoot+"/"+marker, false)
		if e == nil {
			return true, nil
		}
		if e.Status != http.StatusNotFound {
			return false, e
		}
	}
	return false, nil
}

func (c *Client) Name() string { return driveID }

func (c *Client) Quota(ctx context.Context) (provider.QuotaInfo, *provider.Error) {
	if e := c.EnsureRootResolved(ctx); e != nil {
		return provider.QuotaInfo{}, e
	}
	req, err := c.newRequest(ctx, methodPropfind, c.itemURL("", true), strings.NewReader(propfindQuotaBody))
	if err != nil {
		return provider.QuotaInfo{}, fail(400, "quota", "bad_request")
	}
	req.Header.Set("Depth", "0")
	req.Header.Set("Content-Type", "application/xml; charset=utf-8")
	resp, e := c.do(c.httpClient, "quota", req)
	if e != nil {
		return provider.QuotaInfo{}, e
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusMultiStatus && resp.StatusCode != http.StatusOK {
		return provider.QuotaInfo{}, mapStatusError("quota", resp)
	}
	raw, err := readBounded(resp.Body, maxXMLBytes)
	if err != nil {
		return provider.QuotaInfo{}, fail(502, "quota", "xml_read")
	}
	ms, err := parseMultistatus(raw)
	if err != nil {
		return provider.QuotaInfo{}, fail(502, "quota", "xml_decode")
	}
	var entry *parsedEntry
	for _, r := range ms.Responses {
		_, isRoot, ok := c.hrefToRelPath(r.Href)
		if !ok || !isRoot {
			continue
		}
		pe := parseEntry(r, "")
		if pe.found200 {
			entry = &pe
			break
		}
	}
	if entry == nil || (!entry.hasAvail && !entry.hasUsed) {
		return provider.QuotaInfo{
			Total:     c.quotaBytes,
			Used:      0,
			Remaining: c.quotaBytes,
			Backend:   driveID,
		}, nil
	}
	used := entry.quotaUsed
	rem := entry.quotaAvail
	total := used + rem
	if entry.hasUsed && !entry.hasAvail {
		if c.quotaBytes > 0 {
			total = c.quotaBytes
			if c.quotaBytes > used {
				rem = c.quotaBytes - used
			} else {
				rem = 0
			}
		} else {
			total = 0 // capacity unknown; used is not a limit
			rem = 0
		}
	}
	return provider.QuotaInfo{
		Total:     total,
		Used:      used,
		Remaining: rem,
		Backend:   driveID,
	}, nil
}

func (c *Client) StatByID(ctx context.Context, itemID string) (provider.Item, *provider.Error) {
	rel, isRoot, err := decodeFolderOrRootID(itemID)
	if err != nil {
		return provider.Item{}, fail(400, "input", "invalid_item_id")
	}
	return c.statRel(ctx, "stat", rel, isRoot)
}

func (c *Client) ResolveFolder(ctx context.Context, req provider.FolderRequest) (provider.Item, *provider.Error) {
	if req.DriveID != "" && req.DriveID != driveID {
		return provider.Item{}, fail(412, "album", "binding_mismatch")
	}
	clean, err := cleanRelPath(req.TargetPath)
	if err != nil {
		return provider.Item{}, fail(400, "input", "invalid_path")
	}
	if req.TargetParentID != "" {
		it, e := c.StatByID(ctx, req.TargetParentID)
		if e != nil {
			return provider.Item{}, e
		}
		if !it.IsFolder || it.Path != clean {
			return provider.Item{}, fail(412, "album", "binding_mismatch")
		}
		return it, nil
	}
	it, e := c.statRel(ctx, "album", clean, false)
	if e == nil {
		if !it.IsFolder {
			return provider.Item{}, fail(409, "album", "target_not_folder")
		}
		return it, nil
	}
	if e.Status != 404 {
		return provider.Item{}, e
	}
	if !req.Create {
		return provider.Item{}, fail(404, "album", "album_absent")
	}
	if parentRel := parentRelPath(clean); parentRel != "" {
		if _, pe := c.ResolveFolder(ctx, provider.FolderRequest{DriveID: req.DriveID, TargetPath: parentRel, Create: true}); pe != nil {
			return provider.Item{}, pe
		}
	}
	mreq, merr := c.newRequest(ctx, methodMkcol, c.itemURL(clean, true), nil)
	if merr != nil {
		return provider.Item{}, fail(400, "album_create", "bad_request")
	}
	mresp, me := c.do(c.httpClient, "album_create", mreq)
	if me != nil {
		return provider.Item{}, me
	}
	_ = mresp.Body.Close()
	if mresp.StatusCode != http.StatusCreated && mresp.StatusCode != http.StatusMethodNotAllowed {
		return provider.Item{}, mapStatusError("album_create", mresp)
	}
	verified, ve := c.statRel(ctx, "album_create", clean, false)
	if ve != nil {
		return provider.Item{}, ve
	}
	if !verified.IsFolder {
		return provider.Item{}, fail(409, "album_create", "target_not_folder")
	}
	return verified, nil
}

func (c *Client) ListPage(ctx context.Context, opts provider.ListOptions) (provider.ListResult, *provider.Error) {
	clean, err := cleanRelPath(opts.FolderPath)
	if err != nil {
		return provider.ListResult{}, fail(400, "input", "invalid_path")
	}
	offset := 0
	if opts.Cursor != "" {
		n, perr := strconv.Atoi(opts.Cursor)
		if perr != nil || n < 0 {
			return provider.ListResult{}, fail(400, "input", "invalid_cursor")
		}
		offset = n
	}
	limit := opts.Limit
	if limit <= 0 {
		limit = defaultListLimit
	} else if limit > maxListLimit {
		limit = maxListLimit
	}

	if e := c.EnsureRootResolved(ctx); e != nil {
		return provider.ListResult{}, e
	}
	req, err := c.newRequest(ctx, methodPropfind, c.itemURL(clean, true), strings.NewReader(propfindStatBody))
	if err != nil {
		return provider.ListResult{}, fail(400, "list", "bad_request")
	}
	req.Header.Set("Depth", "1")
	req.Header.Set("Content-Type", "application/xml; charset=utf-8")
	resp, e := c.do(c.httpClient, "list", req)
	if e != nil {
		return provider.ListResult{}, e
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusMultiStatus && resp.StatusCode != http.StatusOK {
		return provider.ListResult{}, mapStatusError("list", resp)
	}
	raw, err := readBounded(resp.Body, maxXMLBytes)
	if err != nil {
		return provider.ListResult{}, fail(502, "list", "xml_read")
	}
	ms, err := parseMultistatus(raw)
	if err != nil {
		return provider.ListResult{}, fail(502, "list", "xml_decode")
	}

	folderID := encodeItemID(clean)
	sawSelf := false
	items := make([]provider.Item, 0, len(ms.Responses))
	for _, r := range ms.Responses {
		rel, isRoot, ok := c.hrefToRelPath(r.Href)
		if !ok || isRoot {
			continue
		}
		pe := parseEntry(r, rel)
		if rel == clean {
			if pe.responseCode == 404 {
				return provider.ListResult{}, fail(404, "list", "not_found")
			}
			if pe.found200 && !pe.isFolder {
				return provider.ListResult{}, fail(409, "list", "target_not_folder")
			}
			sawSelf = pe.found200
			continue
		}
		if !pe.found200 || parentRelPath(rel) != clean {
			continue
		}
		items = append(items, entryToItem(pe))
	}
	if !sawSelf && len(items) == 0 {
		// Verify folder exists rather than returning an empty success for an unexpected body.
		it, se := c.statRel(ctx, "list", clean, false)
		if se != nil {
			return provider.ListResult{}, se
		}
		if !it.IsFolder {
			return provider.ListResult{}, fail(409, "list", "target_not_folder")
		}
	}

	slices.SortFunc(items, func(a, b provider.Item) int {
		if cmp := strings.Compare(a.Name, b.Name); cmp != 0 {
			return cmp
		}
		return strings.Compare(a.ItemID, b.ItemID)
	})

	if offset > len(items) {
		offset = len(items)
	}
	end := min(offset+limit, len(items))
	hasMore := end < len(items)
	nextCursor := ""
	if hasMore {
		nextCursor = strconv.Itoa(end)
	}
	return provider.ListResult{
		OK:            true,
		Complete:      true,
		Folder:        clean,
		DriveID:       driveID,
		FolderID:      folderID,
		ParentID:      folderID,
		RequestCursor: opts.Cursor,
		Limit:         limit,
		Cursor:        nextCursor,
		HasMore:       hasMore,
		UpdatedAt:     time.Now().UnixMilli(),
		Items:         items[offset:end],
	}, nil
}

const streamIdleTimeout = 90 * time.Second

type progressBody struct {
	io.ReadCloser
	timer  *time.Timer
	cancel context.CancelFunc
}

func (b *progressBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err != nil {
		b.timer.Stop()
	} else if n > 0 {
		b.timer.Reset(streamIdleTimeout)
	}
	return n, err
}
func (b *progressBody) Close() error { b.timer.Stop(); b.cancel(); return b.ReadCloser.Close() }

func (c *Client) OpenContent(ctx context.Context, itemID string, rangeHeader string) (io.ReadCloser, int, map[string]string, *provider.Error) {
	rel, err := decodeItemID(itemID)
	if err != nil {
		return nil, 0, nil, fail(400, "input", "invalid_item_id")
	}
	return c.openRelContent(ctx, rel, rangeHeader)
}

func (c *Client) openRelContent(ctx context.Context, rel, rangeHeader string) (io.ReadCloser, int, map[string]string, *provider.Error) {
	if e := c.EnsureRootResolved(ctx); e != nil {
		return nil, 0, nil, e
	}
	req, err := c.newRequest(ctx, http.MethodGet, c.itemURL(rel, false), nil)
	if err != nil {
		return nil, 0, nil, fail(400, "content", "bad_request")
	}
	req.Header.Set("Cache-Control", "no-store")
	req.Header.Set("Accept-Encoding", "identity")
	if rangeHeader != "" {
		req.Header.Set("Range", rangeHeader)
	}
	streamCtx, cancel := context.WithCancel(ctx)
	timer := time.AfterFunc(30*time.Second, cancel)
	resp, e := c.do(c.streamHTTP, "content", req.WithContext(streamCtx))
	if e != nil {
		timer.Stop()
		cancel()
		return nil, 0, nil, e
	}
	timer.Reset(streamIdleTimeout)
	resp.Body = &progressBody{ReadCloser: resp.Body, timer: timer, cancel: cancel}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		_ = resp.Body.Close()
		return nil, 0, nil, mapStatusError("content", resp)
	}
	return resp.Body, resp.StatusCode, copyContentHeaders(resp.Header), nil
}

func (c *Client) PutSafe(ctx context.Context, req provider.PutSafeRequest) (provider.Item, *provider.Error) {
	if req.DriveID != "" && req.DriveID != driveID {
		return provider.Item{}, fail(400, "input", "invalid_put")
	}
	wantSHA1 := strings.ToLower(req.SHA1)
	if !validSegment(req.Name) || req.Size < 0 || int64(len(req.Data)) != req.Size || !hex40Re.MatchString(wantSHA1) {
		return provider.Item{}, fail(400, "input", "invalid_put")
	}
	parentRel, e := c.resolveTargetDir(req.TargetParentID, req.TargetPath)
	if e != nil {
		return provider.Item{}, e
	}
	sum := sha1.Sum(req.Data)
	if hex.EncodeToString(sum[:]) != wantSHA1 {
		return provider.Item{}, fail(412, "input", "digest_mismatch")
	}
	destRel := joinRel(parentRel, req.Name)
	if e := c.EnsureRootResolved(ctx); e != nil {
		return provider.Item{}, e
	}
	hreq, err := c.newRequest(ctx, http.MethodPut, c.itemURL(destRel, false), bytes.NewReader(req.Data))
	if err != nil {
		return provider.Item{}, fail(400, "put", "bad_request")
	}
	hreq.ContentLength = req.Size
	hreq.Header.Set("Content-Type", "application/octet-stream")
	hreq.Header.Set("If-None-Match", "*")
	resp, de := c.do(c.httpClient, "put", hreq)
	if de != nil {
		return provider.Item{}, de
	}
	putETag := strings.TrimSpace(resp.Header.Get("ETag"))
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusNoContent {
		return provider.Item{}, mapStatusError("put", resp)
	}
	verified, ve := c.StatByID(ctx, encodeItemID(destRel))
	if ve != nil {
		return provider.Item{}, ve
	}
	if verified.IsFolder || verified.Size != req.Size {
		return provider.Item{}, fail(412, "put", "creation_unverified")
	}
	if verified.ETag != "" && !strongTag(verified.ETag) {
		return provider.Item{}, fail(412, "put", "weak_etag")
	}
	if putETag != "" && strongTag(putETag) && verified.ETag != "" && verified.ETag != putETag {
		return provider.Item{}, fail(412, "put", "version_changed")
	}
	if verified.SHA1 == "" {
		verified.SHA1 = wantSHA1
		verified.SHA1Source = "input"
	}
	return verified, nil
}

func (c *Client) MoveSafe(ctx context.Context, req provider.MoveRequest) (provider.Item, *provider.Error) {
	if req.DriveID != "" && req.DriveID != driveID {
		return provider.Item{}, fail(400, "input", "invalid_move")
	}
	srcRel, err := decodeItemID(req.ItemID)
	if err != nil {
		return provider.Item{}, fail(400, "input", "invalid_item_id")
	}
	if req.TargetParentID == "" && req.TargetPath == "" {
		return provider.Item{}, fail(400, "input", "invalid_move")
	}
	targetParentRel, te := c.resolveTargetDir(req.TargetParentID, req.TargetPath)
	if te != nil {
		return provider.Item{}, te
	}
	before, se := c.StatByID(ctx, req.ItemID)
	if se != nil {
		return provider.Item{}, se
	}
	if (req.ExpectedParentID != "" && before.ParentID != req.ExpectedParentID) ||
		(req.ExpectedName != "" && before.Name != req.ExpectedName) ||
		(req.ExpectedSize > 0 && before.Size != req.ExpectedSize) ||
		(req.ExpectedETag != "" && before.ETag != req.ExpectedETag) ||
		(req.ExpectedCTag != "" && before.CTag != req.ExpectedCTag) {
		return provider.Item{}, fail(412, "move", "source_changed")
	}
	if req.ExpectedSHA1 != "" && before.SHA1 != "" && !strings.EqualFold(before.SHA1, req.ExpectedSHA1) {
		return provider.Item{}, fail(412, "move", "sha1_mismatch")
	}
	dstRel := joinRel(targetParentRel, before.Name)
	hdrs := map[string]string{
		"Destination": c.itemURL(dstRel, before.IsFolder),
		"Overwrite":   "F",
	}
	if req.ExpectedETag != "" && strongTag(req.ExpectedETag) {
		hdrs["If-Match"] = req.ExpectedETag
	}
	if me := c.move(ctx, "move", srcRel, before.IsFolder, hdrs); me != nil {
		return provider.Item{}, me
	}
	after, ae := c.StatByID(ctx, encodeItemID(dstRel))
	if ae != nil {
		return provider.Item{}, ae
	}
	if after.Name != before.Name || after.Size != before.Size || after.IsFolder != before.IsFolder || after.ParentID != encodeItemID(targetParentRel) {
		return provider.Item{}, fail(412, "move", "move_unverified")
	}
	return after, nil
}

func (c *Client) RenameSafe(ctx context.Context, req provider.RenameRequest) (provider.Item, *provider.Error) {
	if req.DriveID != "" && req.DriveID != driveID {
		return provider.Item{}, fail(400, "input", "invalid_rename")
	}
	srcRel, err := decodeItemID(req.ItemID)
	if err != nil {
		return provider.Item{}, fail(400, "input", "invalid_item_id")
	}
	if !validSegment(req.NewName) {
		return provider.Item{}, fail(400, "input", "invalid_rename")
	}
	before, se := c.StatByID(ctx, req.ItemID)
	if se != nil {
		return provider.Item{}, se
	}
	if (req.ParentID != "" && before.ParentID != req.ParentID) ||
		(req.ExpectedName != "" && before.Name != req.ExpectedName) ||
		(req.ExpectedPath != "" && before.Path != req.ExpectedPath) ||
		(req.ExpectedETag != "" && before.ETag != req.ExpectedETag) ||
		(req.ExpectedCTag != "" && before.CTag != req.ExpectedCTag) {
		return provider.Item{}, fail(412, "rename", "source_changed")
	}
	dstRel := joinRel(parentRelPath(srcRel), req.NewName)
	hdrs := map[string]string{
		"Destination": c.itemURL(dstRel, before.IsFolder),
		"Overwrite":   "F",
	}
	if req.ExpectedETag != "" && strongTag(req.ExpectedETag) {
		hdrs["If-Match"] = req.ExpectedETag
	}
	if me := c.move(ctx, "rename", srcRel, before.IsFolder, hdrs); me != nil {
		return provider.Item{}, me
	}
	after, ae := c.StatByID(ctx, encodeItemID(dstRel))
	if ae != nil {
		return provider.Item{}, ae
	}
	if after.Name != req.NewName || after.ParentID != before.ParentID || after.Size != before.Size || after.IsFolder != before.IsFolder {
		return provider.Item{}, fail(412, "rename", "rename_unverified")
	}
	return after, nil
}

func (c *Client) GetJSON(ctx context.Context, relPath string, out any) (bool, *provider.Error) {
	fullRel, err := c.appRel(relPath)
	if err != nil {
		return false, fail(400, "store", "invalid_path")
	}
	body, status, _, e := c.openRelContent(ctx, fullRel, "")
	if e != nil {
		if e.Status == 404 {
			return false, nil
		}
		return false, e
	}
	defer body.Close()
	if status != http.StatusOK {
		return false, fail(502, "store_read", "partial_content")
	}
	raw, err := readBounded(body, maxJSONBytes)
	if err != nil {
		if errors.Is(err, errTooLarge) {
			return false, fail(413, "store", "json_too_large")
		}
		return false, fail(502, "store_read", "webdav_read")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if !json.Valid(raw) || dec.Decode(out) != nil {
		return false, fail(502, "store", "invalid_json")
	}
	return true, nil
}

func (c *Client) PutJSONAtomic(ctx context.Context, relPath string, value any) *provider.Error {
	fullRel, err := c.appRel(relPath)
	if err != nil {
		return fail(400, "store", "invalid_path")
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return fail(400, "store", "encode_failed")
	}
	if len(raw) > maxJSONBytes {
		return fail(413, "store", "json_too_large")
	}
	if _, pe := c.ResolveFolder(ctx, provider.FolderRequest{TargetPath: parentRelPath(fullRel), Create: true}); pe != nil {
		return pe
	}
	tmpRel := fullRel + "." + rand.Text() + ".tmp"
	cleanup := func() {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		c.deleteBestEffort(cleanupCtx, tmpRel)
	}
	if pe := c.putRaw(ctx, "store_write", tmpRel, "application/json", raw, map[string]string{"If-None-Match": "*"}); pe != nil {
		if pe.Status != http.StatusPreconditionFailed {
			cleanup()
		}
		return pe
	}
	me := c.move(ctx, "store_write", tmpRel, false, map[string]string{"Destination": c.itemURL(fullRel, false), "Overwrite": "T"})
	if me != nil {
		cleanup()
		if me.Status == http.StatusMethodNotAllowed || me.Status == http.StatusNotImplemented {
			return fail(me.Status, "store_write", "atomic_move_unsupported")
		}
	}
	return me
}

func (c *Client) PutBytes(ctx context.Context, relPath string, data []byte, expectedSHA1 string) *provider.Error {
	fullRel, err := c.appRel(relPath)
	if err != nil {
		return fail(400, "store", "invalid_path")
	}
	wantSHA1 := strings.ToLower(expectedSHA1)
	if wantSHA1 != "" {
		sum := sha1.Sum(data)
		if !hex40Re.MatchString(wantSHA1) || hex.EncodeToString(sum[:]) != wantSHA1 {
			return fail(412, "store", "digest_mismatch")
		}
	}
	if _, pe := c.ResolveFolder(ctx, provider.FolderRequest{TargetPath: parentRelPath(fullRel), Create: true}); pe != nil {
		return pe
	}
	e := c.putRaw(ctx, "store_put", fullRel, "application/octet-stream", data, map[string]string{"If-None-Match": "*"})
	if e != nil && e.Status == http.StatusPreconditionFailed {
		// 412 is idempotent only when the existing remote object is byte-identical.
		body, status, headers, readErr := c.openRelContent(ctx, fullRel, "")
		if readErr != nil {
			return e
		}
		defer body.Close()
		size := int64(len(data))
		if status != http.StatusOK || !matchesContentHeaders(headers, size) {
			return e
		}
		limited := io.LimitReader(body, size+1)
		if wantSHA1 != "" {
			h := sha1.New()
			n, err := io.Copy(h, limited)
			if err != nil || n != size || hex.EncodeToString(h.Sum(nil)) != wantSHA1 {
				return e
			}
		} else if existing, err := io.ReadAll(limited); err != nil || !bytes.Equal(existing, data) {
			return e
		}
		return nil
	}
	return e
}

func (c *Client) statRel(ctx context.Context, stage, rel string, isRoot bool) (provider.Item, *provider.Error) {
	if e := c.EnsureRootResolved(ctx); e != nil {
		return provider.Item{}, e
	}
	return c.statAtRoot(ctx, stage, rel, isRoot)
}

// Discovery itself must stat markers relative to the original parent.
func (c *Client) statAtRoot(ctx context.Context, stage, rel string, isRoot bool) (provider.Item, *provider.Error) {
	req, err := c.newRequest(ctx, methodPropfind, c.itemURL(rel, isRoot), strings.NewReader(propfindStatBody))
	if err != nil {
		return provider.Item{}, fail(400, stage, "bad_request")
	}
	req.Header.Set("Depth", "0")
	req.Header.Set("Content-Type", "application/xml; charset=utf-8")
	resp, e := c.do(c.httpClient, stage, req)
	if e != nil {
		return provider.Item{}, e
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusMultiStatus && resp.StatusCode != http.StatusOK {
		return provider.Item{}, mapStatusError(stage, resp)
	}
	raw, err := readBounded(resp.Body, maxXMLBytes)
	if err != nil {
		return provider.Item{}, fail(502, stage, "xml_read")
	}
	ms, err := parseMultistatus(raw)
	if err != nil {
		return provider.Item{}, fail(502, stage, "xml_decode")
	}
	for _, r := range ms.Responses {
		gotRel, gotRoot, ok := c.hrefToRelPath(r.Href)
		if !ok {
			continue
		}
		if (isRoot && !gotRoot) || (!isRoot && (gotRoot || gotRel != rel)) {
			continue
		}
		pe := parseEntry(r, rel)
		if pe.responseCode == 404 {
			return provider.Item{}, fail(404, stage, "not_found")
		}
		if !pe.found200 {
			continue
		}
		if isRoot {
			pe.isFolder = true
		}
		return entryToItem(pe), nil
	}
	// A malformed or unrelated multistatus is not evidence of absence.
	return provider.Item{}, fail(502, stage, "stat_unverified")
}

func (c *Client) move(ctx context.Context, stage, srcRel string, isFolder bool, headers map[string]string) *provider.Error {
	req, err := c.newRequest(ctx, methodMove, c.itemURL(srcRel, isFolder), nil)
	if err != nil {
		return fail(400, stage, "bad_request")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, e := c.do(c.httpClient, stage, req)
	if e != nil {
		return e
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusNoContent && resp.StatusCode != http.StatusOK {
		return mapStatusError(stage, resp)
	}
	return nil
}

func (c *Client) putRaw(ctx context.Context, stage, rel, contentType string, data []byte, headers map[string]string) *provider.Error {
	req, err := c.newRequest(ctx, http.MethodPut, c.itemURL(rel, false), bytes.NewReader(data))
	if err != nil {
		return fail(400, stage, "bad_request")
	}
	req.ContentLength = int64(len(data))
	req.Header.Set("Content-Type", contentType)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, e := c.do(c.httpClient, stage, req)
	if e != nil {
		return e
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusNoContent {
		return mapStatusError(stage, resp)
	}
	return nil
}

func (c *Client) deleteBestEffort(ctx context.Context, rel string) {
	req, err := c.newRequest(ctx, http.MethodDelete, c.itemURL(rel, false), nil)
	if err != nil {
		return
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return
	}
	_ = resp.Body.Close()
}

func (c *Client) newRequest(ctx context.Context, method, fullURL string, body io.Reader) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, fullURL, body)
	if err != nil {
		return nil, err
	}
	if c.username != "" || c.password != "" {
		req.SetBasicAuth(c.username, c.password)
	}
	return req, nil
}

func (c *Client) do(hc *http.Client, stage string, req *http.Request) (*http.Response, *provider.Error) {
	resp, err := hc.Do(req)
	if err != nil {
		return nil, fail(502, stage, "webdav_transport")
	}
	return resp, nil
}

func (c *Client) itemURL(rel string, trailingSlash bool) string {
	var b strings.Builder
	b.WriteString(c.origin)
	if len(c.baseSegs) == 0 && rel == "" {
		b.WriteByte('/')
		return b.String()
	}
	for _, seg := range c.baseSegs {
		b.WriteByte('/')
		b.WriteString(url.PathEscape(seg))
	}
	if rel != "" {
		for _, seg := range strings.Split(rel, "/") {
			b.WriteByte('/')
			b.WriteString(url.PathEscape(seg))
		}
	}
	if trailingSlash {
		b.WriteByte('/')
	}
	return b.String()
}

func (c *Client) appRel(relPath string) (string, error) {
	clean, err := cleanRelPath(relPath)
	if err != nil {
		return "", err
	}
	return c.appRoot + "/" + clean, nil
}

func (c *Client) resolveTargetDir(targetParentID, targetPath string) (string, *provider.Error) {
	var parentRel string
	if targetParentID != "" {
		decoded, _, err := decodeFolderOrRootID(targetParentID)
		if err != nil {
			return "", fail(400, "input", "invalid_parent_id")
		}
		parentRel = decoded
		if targetPath != "" {
			clean, cerr := cleanRelPath(targetPath)
			if cerr != nil {
				return "", fail(400, "input", "invalid_path")
			}
			if clean != parentRel {
				return "", fail(412, "input", "binding_mismatch")
			}
		}
		return parentRel, nil
	}
	clean, err := cleanRelPath(targetPath)
	if err != nil {
		return "", fail(400, "input", "invalid_path")
	}
	return clean, nil
}

func entryToItem(e parsedEntry) provider.Item {
	id := encodeItemID(e.rel)
	name := ""
	parentID := encodeItemID("")
	if e.rel != "" {
		name = path.Base(e.rel)
		parentID = encodeItemID(parentRelPath(e.rel))
	}
	it := provider.Item{
		OK:       true,
		ItemID:   id,
		DriveID:  driveID,
		ParentID: parentID,
		Name:     name,
		Path:     e.rel,
		Size:     e.size,
		ETag:     e.etag,
		CTag:     e.etag,
		IsFolder: e.isFolder,
	}
	if e.isFolder {
		it.FolderID = id
		it.Size = 0
	}
	return it
}

func encodeItemID(rel string) string {
	return itemIDPrefix + base64.RawURLEncoding.EncodeToString([]byte(rel))
}

func decodeItemID(id string) (string, error) {
	rel, isRoot, err := decodeFolderOrRootID(id)
	if err != nil {
		return "", err
	}
	if isRoot {
		return "", errors.New("root item id not allowed")
	}
	return rel, nil
}

func decodeFolderOrRootID(id string) (rel string, isRoot bool, err error) {
	if !strings.HasPrefix(id, itemIDPrefix) || len(id) > 4096 {
		return "", false, errors.New("invalid item id prefix")
	}
	enc := strings.TrimPrefix(id, itemIDPrefix)
	if enc == "" {
		return "", true, nil
	}
	raw, err := base64.RawURLEncoding.Strict().DecodeString(enc)
	if err != nil {
		return "", false, errors.New("invalid item id encoding")
	}
	clean, err := cleanRelPath(string(raw))
	if err != nil {
		return "", false, err
	}
	return clean, false, nil
}

func cleanRelPath(rel string) (string, error) {
	if rel == "" || strings.HasPrefix(rel, "/") || strings.ContainsAny(rel, "\\#?") || hasControlChar(rel) {
		return "", errors.New("invalid path")
	}
	parts := strings.Split(rel, "/")
	for _, p := range parts {
		if p == "" || p == "." || p == ".." {
			return "", errors.New("path traversal rejected")
		}
	}
	return strings.Join(parts, "/"), nil
}

func hasControlChar(s string) bool {
	for i := range len(s) {
		if s[i] < 0x20 || s[i] == 0x7f {
			return true
		}
	}
	return false
}

func validSegment(s string) bool {
	if s == "" || len(s) > 255 || strings.TrimSpace(s) != s || strings.ContainsRune(s, '\ufffd') || strings.Contains(s, "/") {
		return false
	}
	_, err := cleanRelPath(s)
	return err == nil
}

func parentRelPath(rel string) string {
	dir := path.Dir(rel)
	if dir == "." || dir == "/" {
		return ""
	}
	return dir
}

func joinRel(dir, name string) string {
	if dir == "" {
		return name
	}
	return dir + "/" + name
}

func strongTag(t string) bool {
	return t != "" && len(t) <= 1024 && strings.TrimSpace(t) == t && !strings.HasPrefix(t, "W/") && !strings.ContainsAny(t, "*\r\n\x00")
}

func copyContentHeaders(h http.Header) map[string]string {
	out := map[string]string{}
	for _, k := range []string{"Content-Type", "Content-Length", "Content-Encoding", "Content-Range", "ETag"} {
		if v := strings.Join(h.Values(k), ","); v != "" {
			out[k] = v
		}
	}
	return out
}

func matchesContentHeaders(headers map[string]string, size int64) bool {
	if enc := headers["Content-Encoding"]; enc != "" && !strings.EqualFold(enc, "identity") {
		return false
	}
	if length := headers["Content-Length"]; length != "" {
		n, err := strconv.ParseInt(length, 10, 64)
		return err == nil && n == size
	}
	return true
}

var errTooLarge = errors.New("body too large")

func readBounded(r io.Reader, max int64) ([]byte, error) {
	raw, err := io.ReadAll(io.LimitReader(r, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > max {
		return nil, errTooLarge
	}
	return raw, nil
}

func fail(status int, stage, code string) *provider.Error {
	return &provider.Error{Status: status, Stage: stage, Code: code}
}

func mapStatusError(stage string, resp *http.Response) *provider.Error {
	status := resp.StatusCode
	switch status {
	case http.StatusUnauthorized:
		return fail(401, stage, "unauthorized")
	case http.StatusForbidden:
		return fail(403, stage, "forbidden")
	case http.StatusNotFound:
		return fail(404, stage, "not_found")
	case http.StatusMethodNotAllowed:
		return fail(405, stage, "method_not_allowed")
	case http.StatusConflict:
		return fail(409, stage, "conflict")
	case http.StatusPreconditionFailed:
		return fail(412, stage, "precondition_failed")
	case http.StatusLocked:
		return fail(423, stage, "locked")
	case http.StatusTooManyRequests, http.StatusServiceUnavailable:
		return &provider.Error{
			Status:     status,
			Stage:      stage,
			Code:       "busy",
			RetryAfter: sanitizeRetryAfter(resp.Header.Get("Retry-After")),
		}
	case http.StatusNotImplemented:
		return fail(501, stage, "not_implemented")
	default:
		if status >= 400 && status < 500 {
			return fail(status, stage, "rejected")
		}
		return fail(502, stage, "webdav_error")
	}
}

func sanitizeRetryAfter(v string) string {
	v = strings.TrimSpace(v)
	if _, err := strconv.ParseUint(v, 10, 32); err == nil {
		return v
	}
	if t, err := http.ParseTime(v); err == nil {
		return t.UTC().Format(http.TimeFormat)
	}
	return ""
}
