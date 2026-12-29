package onedrive

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/huali/m2od/internal/auth"
	"github.com/huali/m2od/internal/config"
	"github.com/huali/m2od/internal/provider"
)

const (
	graphSelect       = "id,name,size,eTag,cTag,file,folder,parentReference,deleted,remoteItem"
	conflictBehavior  = "@microsoft.graph.conflictBehavior"
	maxPutBytes       = 8 << 20
	maxJSONBytes      = 16 << 20
	maxGraphBodyBytes = 4 << 20
	chunkAlignment    = int64(320 << 10)
	maxChunkSize      = int64(10 << 20)
)

var (
	hex40Re       = regexp.MustCompile(`^[0-9a-f]{40}$`)
	hex64Re       = regexp.MustCompile(`^[0-9a-f]{64}$`)
	reservedNames = regexp.MustCompile(`(?i)^(con|prn|aux|nul|com[0-9]|lpt[0-9])(\.|$)|^desktop\.ini$|^~\$|_vti_|^\.lock$|[\x00-\x1f\x7f]`)
)

// Options configures the pure-Go OneDrive provider.
type Options struct {
	Region              config.RegionConfig
	Tokens              auth.TokenSource
	StateDir            string
	DriveID             string // Empty selects the signed-in user's drive.
	StorageNamespace    string // "" or "root" for CloudPier; "approot" for app storage.
	AppFolderRoot       string
	HTTPClient          *http.Client // authenticated Graph requests (no redirect on signed endpoints)
	Unsigned            *http.Client // pre-signed upload/download URLs (NEVER sends Bearer token)
	ChunkBytes          int64
	DownloadConcurrency int
}

type Client struct {
	region              config.RegionConfig
	tokens              auth.TokenSource
	stateDir            string
	driveID             string
	storageRoot         string
	appRoot             string
	authHTTP            *http.Client
	rawHTTP             *http.Client
	chunk               int64
	downloadConcurrency atomic.Int64
}

func New(opts Options) (*Client, error) {
	if opts.Tokens == nil {
		return nil, errors.New("tokens source required")
	}
	if opts.Region.GraphBase == "" {
		r, err := config.RegionProfile("global")
		if err != nil {
			return nil, err
		}
		opts.Region = r
	}
	storageRoot := "root"
	switch opts.StorageNamespace {
	case "", "root":
	case "approot":
		storageRoot = "special/approot"
	default:
		return nil, errors.New("invalid storage namespace")
	}
	if opts.DriveID == "." || opts.DriveID == ".." {
		return nil, errors.New("invalid drive ID")
	}
	if opts.StateDir == "" {
		return nil, errors.New("stateDir required")
	}
	if err := os.MkdirAll(opts.StateDir, 0o700); err != nil {
		return nil, err
	}
	if opts.AppFolderRoot == "" {
		opts.AppFolderRoot = "MiCloud"
	}
	cleanRoot, err := cleanRelPath(opts.AppFolderRoot)
	if err != nil {
		return nil, err
	}
	chunk := opts.ChunkBytes
	if chunk == 0 {
		chunk = config.DefaultChunkBytes
	}
	if chunk <= 0 || chunk > maxChunkSize || chunk%chunkAlignment != 0 {
		return nil, errors.New("invalid chunk size")
	}
	authClient := opts.HTTPClient
	if authClient == nil {
		authClient = &http.Client{Timeout: 60 * time.Second}
	}
	rawClient := opts.Unsigned
	if rawClient == nil {
		rawClient = &http.Client{
			Timeout:       120 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}
	}
	// Ensure authHTTP never blindly follows redirects that could leak Authorization headers.
	safeAuth := *authClient
	safeAuth.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	safeRaw := *rawClient
	safeRaw.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

	cl := &Client{
		region:      opts.Region,
		tokens:      opts.Tokens,
		stateDir:    opts.StateDir,
		driveID:     opts.DriveID,
		storageRoot: storageRoot,
		appRoot:     cleanRoot,
		authHTTP:    &safeAuth,
		rawHTTP:     &safeRaw,
		chunk:       chunk,
	}
	cl.SetDownloadConcurrency(opts.DownloadConcurrency)
	return cl, nil
}

func (c *Client) Name() string { return "onedrive" }

func (c *Client) driveBase() string {
	base := strings.TrimRight(c.region.GraphBase, "/") + "/v1.0"
	if c.driveID != "" {
		return base + "/drives/" + url.PathEscape(c.driveID)
	}
	return base + "/me/drive"
}

func fail(status int, stage, code string) *provider.Error {
	return &provider.Error{Status: status, Stage: stage, Code: code}
}

func (c *Client) graphCall(ctx context.Context, stage, method, fullURL string, body any, headers map[string]string, want int, out any, alsoAccept ...int) *provider.Error {
	tok, err := c.tokens.AccessToken(ctx)
	if err != nil {
		return fail(401, stage, "token_unavailable")
	}
	var reader io.Reader
	if body != nil {
		switch b := body.(type) {
		case []byte:
			reader = bytes.NewReader(b)
		default:
			raw, err := json.Marshal(body)
			if err != nil {
				return fail(400, stage, "encode_failed")
			}
			reader = bytes.NewReader(raw)
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, fullURL, reader)
	if err != nil {
		return fail(400, stage, "bad_request")
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Cache-Control", "no-store")
	if body != nil && (headers == nil || headers["Content-Type"] == "") {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := c.authHTTP.Do(req)
	if err != nil {
		return fail(502, stage, "graph_transport")
	}
	defer resp.Body.Close()
	if resp.StatusCode != want && !slices.Contains(alsoAccept, resp.StatusCode) {
		return mapStatusError(stage, resp)
	}
	if out == nil {
		return nil
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxGraphBodyBytes+1))
	if err != nil || len(raw) > maxGraphBodyBytes {
		return fail(502, stage, "graph_read")
	}
	if rm, ok := out.(*json.RawMessage); ok {
		*rm = raw
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fail(502, stage, "graph_decode")
	}
	return nil
}

func mapStatusError(stage string, resp *http.Response) *provider.Error {
	status := resp.StatusCode
	switch status {
	case 404:
		return fail(404, stage, "not_found")
	case 409:
		return fail(409, stage, "graph_conflict")
	case 412:
		return fail(412, stage, "precondition_failed")
	case 429, 503:
		return &provider.Error{
			Status:     status,
			Stage:      stage,
			Code:       "graph_busy",
			RetryAfter: sanitizeRetryAfter(resp.Header.Get("Retry-After")),
		}
	default:
		if status >= 400 && status < 500 {
			return fail(status, stage, "graph_rejected")
		}
		return fail(502, stage, "graph_error")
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

type graphItem struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Size   int64  `json:"size"`
	ETag   string `json:"eTag"`
	CTag   string `json:"cTag"`
	Parent struct {
		ID      string `json:"id"`
		DriveID string `json:"driveId"`
		Path    string `json:"path"`
	} `json:"parentReference"`
	File *struct {
		Hashes struct {
			SHA1     string `json:"sha1Hash"`
			QuickXor string `json:"quickXorHash"`
		} `json:"hashes"`
	} `json:"file"`
	Folder *struct {
		ChildCount int `json:"childCount"`
	} `json:"folder"`
	Remote  *json.RawMessage `json:"remoteItem"`
	Deleted *json.RawMessage `json:"deleted"`
}

func (g graphItem) toItem(explicitPath string) (provider.Item, *provider.Error) {
	if g.Remote != nil || g.Deleted != nil || !validID(g.ID) || g.Name == "" {
		return provider.Item{}, fail(412, "response", "invalid_item")
	}
	rel := explicitPath
	if rel == "" && g.Parent.Path != "" {
		if idx := strings.Index(g.Parent.Path, "root:"); idx >= 0 {
			p := strings.TrimPrefix(g.Parent.Path[idx+5:], "/")
			if p == "" {
				rel = g.Name
			} else {
				parts := strings.Split(p, "/")
				for i, part := range parts {
					decoded, err := url.PathUnescape(part)
					if err != nil || decoded == "." || decoded == ".." || strings.ContainsAny(decoded, "/\\\x00") {
						return provider.Item{}, fail(412, "response", "invalid_parent_path")
					}
					parts[i] = decoded
				}
				rel = strings.Join(parts, "/") + "/" + g.Name
			}
		}
	}
	it := provider.Item{
		OK:       true,
		ItemID:   g.ID,
		DriveID:  g.Parent.DriveID,
		ParentID: g.Parent.ID,
		Name:     g.Name,
		Path:     rel,
		Size:     g.Size,
		ETag:     g.ETag,
		CTag:     g.CTag,
		IsFolder: g.Folder != nil,
	}
	if g.Folder != nil {
		it.FolderID = g.ID
		it.ChildCount = g.Folder.ChildCount
	}
	if g.File != nil {
		if g.File.Hashes.SHA1 != "" {
			it.SHA1 = strings.ToLower(g.File.Hashes.SHA1)
		}
		if g.File.Hashes.QuickXor != "" {
			if raw, err := base64.StdEncoding.DecodeString(g.File.Hashes.QuickXor); err == nil && len(raw) == 20 {
				it.QuickXor = hex.EncodeToString(raw)
			}
		}
	}
	return it, nil
}

func (c *Client) Quota(ctx context.Context) (provider.QuotaInfo, *provider.Error) {
	var body struct {
		Quota struct {
			Total     int64 `json:"total"`
			Used      int64 `json:"used"`
			Remaining int64 `json:"remaining"`
		} `json:"quota"`
	}
	u := c.driveBase() + "?$select=id,quota"
	if e := c.graphCall(ctx, "quota", http.MethodGet, u, nil, nil, http.StatusOK, &body); e != nil {
		return provider.QuotaInfo{}, e
	}
	rem := body.Quota.Remaining
	if rem <= 0 && body.Quota.Total > body.Quota.Used {
		rem = body.Quota.Total - body.Quota.Used
	}
	return provider.QuotaInfo{Total: body.Quota.Total, Used: body.Quota.Used, Remaining: rem, Backend: "onedrive"}, nil
}

func (c *Client) StatByID(ctx context.Context, itemID string) (provider.Item, *provider.Error) {
	if !validID(itemID) {
		return provider.Item{}, fail(400, "input", "invalid_item_id")
	}
	var g graphItem
	u := c.driveBase() + "/items/" + url.PathEscape(itemID) + "?$select=" + url.QueryEscape(graphSelect)
	if e := c.graphCall(ctx, "stat", http.MethodGet, u, nil, nil, http.StatusOK, &g); e != nil {
		return provider.Item{}, e
	}
	return g.toItem("")
}

func (c *Client) ResolveFolder(ctx context.Context, req provider.FolderRequest) (provider.Item, *provider.Error) {
	clean, err := cleanRelPath(req.TargetPath)
	if err != nil {
		return provider.Item{}, fail(400, "input", "invalid_path")
	}
	if req.TargetParentID != "" {
		it, e := c.StatByID(ctx, req.TargetParentID)
		if e != nil {
			return provider.Item{}, e
		}
		if !it.IsFolder || (req.DriveID != "" && it.DriveID != req.DriveID) || it.Path != clean {
			return provider.Item{}, fail(412, "album", "binding_mismatch")
		}
		return it, nil
	}
	u := c.driveBase() + "/root:/" + encodeGraphPath(clean) + "?$select=" + url.QueryEscape(graphSelect)
	var g graphItem
	e := c.graphCall(ctx, "album", http.MethodGet, u, nil, nil, http.StatusOK, &g)
	if e == nil {
		it, ierr := g.toItem(clean)
		if ierr != nil {
			return provider.Item{}, ierr
		}
		if !it.IsFolder || (req.DriveID != "" && it.DriveID != req.DriveID) {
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
	parentRel, leaf := path.Split(clean)
	parentRel = strings.TrimSuffix(parentRel, "/")
	if !validSegment(leaf) {
		return provider.Item{}, fail(400, "input", "invalid_name")
	}
	parent, pe := c.ResolveFolder(ctx, provider.FolderRequest{DriveID: req.DriveID, TargetPath: parentRel, Create: false})
	if pe != nil {
		return provider.Item{}, pe
	}
	payload := map[string]any{
		"name":           leaf,
		"folder":         map[string]any{},
		conflictBehavior: "fail",
	}
	cu := c.driveBase() + "/items/" + url.PathEscape(parent.ItemID) + "/children"
	var created graphItem
	if ce := c.graphCall(ctx, "album_create", http.MethodPost, cu, payload, nil, http.StatusCreated, &created); ce != nil {
		return provider.Item{}, ce
	}
	it, ierr := created.toItem(clean)
	if ierr != nil {
		return provider.Item{}, ierr
	}
	if !it.IsFolder || (req.DriveID != "" && it.DriveID != req.DriveID) || it.ParentID != parent.ItemID {
		return provider.Item{}, fail(412, "album_create", "creation_unverified")
	}
	return it, nil
}

func (c *Client) ListPage(ctx context.Context, opts provider.ListOptions) (provider.ListResult, *provider.Error) {
	clean, err := cleanRelPath(opts.FolderPath)
	if err != nil {
		return provider.ListResult{}, fail(400, "input", "invalid_path")
	}
	limit := opts.Limit
	if limit <= 0 || limit > 199 {
		limit = 199
	}
	dir, e := c.ResolveFolder(ctx, provider.FolderRequest{TargetPath: clean})
	if e != nil {
		return provider.ListResult{}, e
	}
	var targetURL string
	if opts.Cursor != "" {
		u, perr := url.Parse(opts.Cursor)
		if perr != nil || u.Scheme != "https" && !strings.HasPrefix(opts.Cursor, c.region.GraphBase) {
			return provider.ListResult{}, fail(400, "input", "invalid_cursor")
		}
		targetURL = opts.Cursor
	} else {
		q := url.Values{
			"$top":    {strconv.Itoa(limit)},
			"$select": {graphSelect},
		}
		targetURL = c.driveBase() + "/items/" + url.PathEscape(dir.ItemID) + "/children?" + q.Encode()
	}
	var page struct {
		Value    []graphItem `json:"value"`
		NextLink string      `json:"@odata.nextLink"`
	}
	if le := c.graphCall(ctx, "list", http.MethodGet, targetURL, nil, nil, http.StatusOK, &page); le != nil {
		return provider.ListResult{}, le
	}
	items := make([]provider.Item, 0, len(page.Value))
	for _, g := range page.Value {
		it, ierr := g.toItem(clean + "/" + g.Name)
		if ierr != nil {
			return provider.ListResult{}, ierr
		}
		items = append(items, it)
	}
	return provider.ListResult{
		OK:            true,
		Complete:      true,
		Folder:        clean,
		DriveID:       dir.DriveID,
		FolderID:      dir.ItemID,
		ParentID:      dir.ItemID,
		RequestCursor: opts.Cursor,
		Limit:         limit,
		Cursor:        page.NextLink,
		HasMore:       page.NextLink != "",
		UpdatedAt:     time.Now().UnixMilli(),
		Items:         items,
	}, nil
}

// OpenContent follows a single Graph 302 redirect only when the target host
// matches the configured regional downloadHost, using the unsigned client.
// When downloadConcurrency > 1 and the object is >= 4 MiB, it transparently
// prefetches remaining byte ranges concurrently with bounded memory.
func (c *Client) OpenContent(ctx context.Context, itemID string, rangeHeader string) (io.ReadCloser, int, map[string]string, *provider.Error) {
	if !validID(itemID) {
		return nil, 0, nil, fail(400, "input", "invalid_item_id")
	}
	if n := int(c.downloadConcurrency.Load()); n > 1 && !isSingleStream(ctx) {
		return c.openContentParallel(ctx, itemID, rangeHeader, n)
	}
	return c.openContentURL(ctx, c.contentURL(itemID), rangeHeader)
}

func (c *Client) openContentURL(ctx context.Context, u, rangeHeader string) (io.ReadCloser, int, map[string]string, *provider.Error) {
	tok, err := c.tokens.AccessToken(ctx)
	if err != nil {
		return nil, 0, nil, fail(401, "content", "token_unavailable")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, 0, nil, fail(400, "content", "bad_request")
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Cache-Control", "no-store")
	req.Header.Set("Accept-Encoding", "identity")
	if rangeHeader != "" {
		req.Header.Set("Range", rangeHeader)
	}
	resp, err := c.authHTTP.Do(req)
	if err != nil {
		return nil, 0, nil, fail(502, "content", "graph_transport")
	}
	if resp.StatusCode == http.StatusFound || resp.StatusCode == http.StatusTemporaryRedirect {
		loc := resp.Header.Get("Location")
		_ = resp.Body.Close()
		if !c.trustedURL(loc, c.region.DownloadHost) {
			return nil, 0, nil, fail(502, "content", "untrusted_redirect")
		}
		r2, err := http.NewRequestWithContext(ctx, http.MethodGet, loc, nil)
		if err != nil {
			return nil, 0, nil, fail(502, "content", "bad_redirect")
		}
		r2.Header.Set("Cache-Control", "no-store")
		r2.Header.Set("Accept-Encoding", "identity")
		if rangeHeader != "" {
			r2.Header.Set("Range", rangeHeader)
		}
		resp, err = c.rawHTTP.Do(r2)
		if err != nil {
			return nil, 0, nil, fail(502, "content", "download_transport")
		}
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		_ = resp.Body.Close()
		return nil, 0, nil, mapStatusError("content", resp)
	}
	hdrs := map[string]string{}
	for _, k := range []string{"Content-Type", "Content-Length", "Content-Encoding", "Content-Range", "ETag"} {
		if v := strings.Join(resp.Header.Values(k), ","); v != "" {
			hdrs[k] = v
		}
	}
	return resp.Body, resp.StatusCode, hdrs, nil
}

func (c *Client) PutSafe(ctx context.Context, req provider.PutSafeRequest) (provider.Item, *provider.Error) {
	if !validID(req.TargetParentID) || !validSegment(req.Name) || req.Size <= 0 || req.Size > maxPutBytes || int64(len(req.Data)) != req.Size || !hex40Re.MatchString(req.SHA1) {
		return provider.Item{}, fail(400, "input", "invalid_put")
	}
	sum := sha1.Sum(req.Data)
	if hex.EncodeToString(sum[:]) != req.SHA1 {
		return provider.Item{}, fail(412, "input", "digest_mismatch")
	}
	u := c.driveBase() + "/items/" + url.PathEscape(req.TargetParentID) + ":/" + url.PathEscape(req.Name) + ":/content?" + url.QueryEscape(conflictBehavior) + "=fail"
	var g graphItem
	hdrs := map[string]string{
		"Content-Type":  "application/octet-stream",
		"If-None-Match": "*",
	}
	if e := c.graphCall(ctx, "put", http.MethodPut, u, req.Data, hdrs, http.StatusCreated, &g); e != nil {
		return provider.Item{}, e
	}
	created, ie := g.toItem(req.TargetPath + "/" + req.Name)
	if ie != nil {
		return provider.Item{}, ie
	}
	if created.Size != req.Size || (created.SHA1 != "" && created.SHA1 != req.SHA1) || created.ParentID != req.TargetParentID || (req.DriveID != "" && created.DriveID != req.DriveID) || !strongTag(created.ETag) || !strongTag(created.CTag) {
		return provider.Item{}, fail(412, "put", "creation_unverified")
	}
	// Independent stat readback confirms stable content version and location.
	verified, ve := c.StatByID(ctx, created.ItemID)
	if ve != nil {
		return provider.Item{}, ve
	}
	if verified.CTag != created.CTag || verified.Size != req.Size || (verified.SHA1 != "" && verified.SHA1 != req.SHA1) {
		return provider.Item{}, fail(412, "put", "version_changed")
	}
	if verified.SHA1 == "" {
		verified.SHA1 = req.SHA1
		verified.SHA1Source = "input"
	}
	return verified, nil
}

func (c *Client) MoveSafe(ctx context.Context, req provider.MoveRequest) (provider.Item, *provider.Error) {
	if !validID(req.ItemID) || !validID(req.TargetParentID) || !strongTag(req.ExpectedETag) || !strongTag(req.ExpectedCTag) {
		return provider.Item{}, fail(400, "input", "invalid_move")
	}
	before, e := c.StatByID(ctx, req.ItemID)
	if e != nil {
		return provider.Item{}, e
	}
	if before.DriveID != req.DriveID || before.ParentID != req.ExpectedParentID || before.Name != req.ExpectedName || before.Size != req.ExpectedSize || before.ETag != req.ExpectedETag || before.CTag != req.ExpectedCTag {
		return provider.Item{}, fail(412, "move", "source_changed")
	}
	if req.ExpectedSHA1 != "" && before.SHA1 != req.ExpectedSHA1 {
		return provider.Item{}, fail(412, "move", "sha1_mismatch")
	}
	if req.ExpectedSHA1 == "" && req.ExpectedQuickXor != "" && before.QuickXor != req.ExpectedQuickXor {
		return provider.Item{}, fail(412, "move", "quickxor_mismatch")
	}
	payload := map[string]any{"parentReference": map[string]string{"id": req.TargetParentID}}
	u := c.driveBase() + "/items/" + url.PathEscape(req.ItemID)
	var g graphItem
	if me := c.graphCall(ctx, "move", http.MethodPatch, u, payload, map[string]string{"If-Match": req.ExpectedETag}, http.StatusOK, &g); me != nil {
		return provider.Item{}, me
	}
	after, ie := g.toItem(req.TargetPath + "/" + req.ExpectedName)
	if ie != nil {
		return provider.Item{}, ie
	}
	if after.ParentID != req.TargetParentID || after.CTag != req.ExpectedCTag || after.Size != req.ExpectedSize {
		return provider.Item{}, fail(412, "move", "move_unverified")
	}
	return after, nil
}

func (c *Client) RenameSafe(ctx context.Context, req provider.RenameRequest) (provider.Item, *provider.Error) {
	if !validID(req.ItemID) || !validSegment(req.NewName) || !strongTag(req.ExpectedETag) {
		return provider.Item{}, fail(400, "input", "invalid_rename")
	}
	before, e := c.StatByID(ctx, req.ItemID)
	if e != nil {
		return provider.Item{}, e
	}
	if before.DriveID != req.DriveID || before.ParentID != req.ParentID || before.Name != req.ExpectedName || before.ETag != req.ExpectedETag || (req.ExpectedCTag != "" && before.CTag != req.ExpectedCTag) {
		return provider.Item{}, fail(412, "rename", "source_changed")
	}
	payload := map[string]any{"name": req.NewName}
	u := c.driveBase() + "/items/" + url.PathEscape(req.ItemID)
	var g graphItem
	if re := c.graphCall(ctx, "rename", http.MethodPatch, u, payload, map[string]string{"If-Match": req.ExpectedETag}, http.StatusOK, &g); re != nil {
		return provider.Item{}, re
	}
	after, ie := g.toItem("")
	if ie != nil {
		return provider.Item{}, ie
	}
	if after.Name != req.NewName || after.ParentID != req.ParentID {
		return provider.Item{}, fail(412, "rename", "rename_unverified")
	}
	return after, nil
}

// GetJSON reads a JSON document jailed strictly under AppFolderRoot.
func (c *Client) GetJSON(ctx context.Context, relPath string, out any) (bool, *provider.Error) {
	u, err := c.storageURL(relPath)
	if err != nil {
		return false, fail(400, "store", "invalid_path")
	}
	body, status, _, e := c.openContentURL(ctx, u, "")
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
	raw, err := io.ReadAll(io.LimitReader(body, maxJSONBytes+1))
	if err != nil {
		return false, fail(502, "store_read", "graph_read")
	}
	if len(raw) > maxJSONBytes {
		return false, fail(413, "store", "json_too_large")
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return false, fail(502, "store", "invalid_json")
	}
	return true, nil
}

func (c *Client) PutJSONAtomic(ctx context.Context, relPath string, value any) *provider.Error {
	u, err := c.storageURL(relPath)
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
	return c.graphCall(ctx, "store_write", http.MethodPut, u, raw, map[string]string{"Content-Type": "application/json"}, http.StatusOK, nil, http.StatusCreated)
}

func (c *Client) PutBytes(ctx context.Context, relPath string, data []byte, expectedSHA1 string) *provider.Error {
	u, err := c.storageURL(relPath)
	if err != nil {
		return fail(400, "store", "invalid_path")
	}
	if expectedSHA1 != "" {
		sum := sha1.Sum(data)
		if !strings.EqualFold(hex.EncodeToString(sum[:]), expectedSHA1) {
			return fail(412, "store", "digest_mismatch")
		}
	}
	hdrs := map[string]string{"Content-Type": "application/octet-stream", "If-None-Match": "*"}
	e := c.graphCall(ctx, "store_put", http.MethodPut, u, data, hdrs, http.StatusCreated, nil)
	if e != nil && e.Status == 412 {
		// A conflict is idempotent only for the same object, even without a supplied digest.
		body, status, headers, readErr := c.openContentURL(ctx, u, "")
		if readErr != nil {
			return e
		}
		defer body.Close()
		size := int64(len(data))
		if status != http.StatusOK || !matchesContentHeaders(headers, size) {
			return e
		}
		limited := io.LimitReader(body, size+1)
		if expectedSHA1 != "" {
			h := sha1.New()
			n, err := io.Copy(h, limited)
			if err != nil || n != size || !strings.EqualFold(hex.EncodeToString(h.Sum(nil)), expectedSHA1) {
				return e
			}
		} else if existing, err := io.ReadAll(limited); err != nil || !bytes.Equal(existing, data) {
			return e
		}
		return nil
	}
	return e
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

func (c *Client) storageURL(rel string) (string, error) {
	clean, err := cleanRelPath(rel)
	if err != nil {
		return "", err
	}
	return c.driveBase() + "/" + c.storageRoot + ":/" + encodeGraphPath(c.appRoot+"/"+clean) + ":/content", nil
}

func (c *Client) trustedURL(raw, expectedHost string) bool {
	u, err := url.Parse(raw)
	if err != nil || len(raw) > 16384 || u.User != nil || u.Fragment != "" || u.Path == "" || u.Opaque != "" {
		return false
	}
	if u.Scheme == "https" && (u.Host == expectedHost || strings.HasSuffix(u.Host, "."+expectedHost)) {
		return true
	}
	// Allow loopback HTTP strictly when tests point GraphBase at an httptest server.
	g, gerr := url.Parse(c.region.GraphBase)
	if gerr == nil && g.Scheme == "http" && (g.Hostname() == "127.0.0.1" || g.Hostname() == "::1") && u.Scheme == "http" && u.Host == g.Host {
		return true
	}
	return false
}

func cleanRelPath(rel string) (string, error) {
	if rel == "" || strings.ContainsAny(rel, "\x00\\#?") || strings.HasPrefix(rel, "/") {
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

func encodeGraphPath(rel string) string {
	parts := strings.Split(rel, "/")
	for i, p := range parts {
		parts[i] = url.PathEscape(p)
	}
	return strings.Join(parts, "/")
}

func validID(id string) bool {
	return id != "" && len(id) <= 1024 && id != "." && !strings.Contains(id, "..") && !strings.ContainsAny(id, " \t\r\n/\\\x00")
}

func validSegment(s string) bool {
	return s != "" && len(s) <= 255 && strings.TrimSpace(s) == s &&
		!strings.ContainsAny(s, "\\/:*?\"<>|\ufffd") && !strings.Contains(s, "..") &&
		!strings.HasSuffix(s, ".") && !reservedNames.MatchString(s)
}

func strongTag(t string) bool {
	return t != "" && len(t) <= 1024 && strings.TrimSpace(t) == t && !strings.HasPrefix(t, "W/") && !strings.ContainsAny(t, "*\r\n\x00")
}

func fmtRange(start, end, total int64) string {
	return fmt.Sprintf("bytes %d-%d/%d", start, end, total)
}
