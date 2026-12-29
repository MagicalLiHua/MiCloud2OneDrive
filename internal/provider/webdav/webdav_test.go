package webdav

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/huali/m2od/internal/provider"
)

type davNode struct {
	isDir bool
	data  []byte
	etag  string
}

type fakeDAVServer struct {
	mu                sync.Mutex
	basePath          string
	requireAuth       bool
	user              string
	pass              string
	nodes             map[string]*davNode // keyed by cleaned path relative to basePath; "" is root
	quotaMode         string              // "both" | "avail" | "used" | "none" | "negative"
	quotaAvail        int64
	quotaUsed         int64
	disableMove       int // 0=enabled, 405 or 501
	putStatus         int // default 201
	omitETag          bool
	weakETag          bool
	flipETagOnStat    bool
	lastPutETag       string
	redirectTarget    string
	extraListHrefs    []string
	authHeaderSeen    bool
	lastMoveOverwrite string
	lastMoveIfMatch   string
	lastMoveDest      string
	lastPutIfNone     string
	lastPutCL         int64
	lastAcceptEnc     string
	methodsSeen       []string
	stat404InBody     bool
}

func newFakeDAVServer(basePath, user, pass string) *fakeDAVServer {
	s := &fakeDAVServer{
		basePath:    strings.Trim(basePath, "/"),
		requireAuth: user != "" || pass != "",
		user:        user,
		pass:        pass,
		nodes: map[string]*davNode{
			"": {isDir: true},
		},
		quotaMode: "none",
		putStatus: http.StatusCreated,
	}
	return s
}

func (s *fakeDAVServer) relFromURLPath(p string) (string, bool) {
	trimmed := strings.Trim(p, "/")
	if s.basePath == "" {
		return trimmed, true
	}
	if trimmed == s.basePath {
		return "", true
	}
	prefix := s.basePath + "/"
	if !strings.HasPrefix(trimmed, prefix) {
		return "", false
	}
	return strings.TrimPrefix(trimmed, prefix), true
}

func (s *fakeDAVServer) hrefFor(rel string, isDir bool) string {
	var segs []string
	if s.basePath != "" {
		for _, p := range strings.Split(s.basePath, "/") {
			segs = append(segs, url.PathEscape(p))
		}
	}
	if rel != "" {
		for _, p := range strings.Split(rel, "/") {
			segs = append(segs, url.PathEscape(p))
		}
	}
	out := "/" + strings.Join(segs, "/")
	if isDir && out != "/" {
		out += "/"
	}
	return out
}

func (s *fakeDAVServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.methodsSeen = append(s.methodsSeen, r.Method)
	if r.Header.Get("Authorization") != "" {
		s.authHeaderSeen = true
	}
	if s.requireAuth {
		u, p, ok := r.BasicAuth()
		if !ok || u != s.user || p != s.pass {
			w.Header().Set("WWW-Authenticate", `Basic realm="dav"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
	}
	if s.redirectTarget != "" {
		http.Redirect(w, r, s.redirectTarget, http.StatusFound)
		return
	}

	rel, ok := s.relFromURLPath(r.URL.Path)
	if !ok {
		http.Error(w, "outside base", http.StatusNotFound)
		return
	}

	switch r.Method {
	case "PROPFIND":
		s.handlePropfind(w, r, rel)
	case "MKCOL":
		s.handleMkcol(w, rel)
	case http.MethodGet:
		s.handleGet(w, r, rel)
	case http.MethodPut:
		s.handlePut(w, r, rel)
	case "MOVE":
		s.handleMove(w, r, rel)
	case http.MethodDelete:
		if _, exists := s.nodes[rel]; !exists {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		delete(s.nodes, rel)
		w.WriteHeader(http.StatusNoContent)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (s *fakeDAVServer) handlePropfind(w http.ResponseWriter, r *http.Request, rel string) {
	node, exists := s.nodes[rel]
	if !exists {
		if s.stat404InBody {
			w.Header().Set("Content-Type", "application/xml; charset=utf-8")
			w.WriteHeader(http.StatusMultiStatus)
			_, _ = fmt.Fprintf(w, `<?xml version="1.0"?><D:multistatus xmlns:D="DAV:"><D:response><D:href>%s</D:href><D:status>HTTP/1.1 404 Not Found</D:status></D:response></D:multistatus>`,
				escapeXML(s.hrefFor(rel, false)))
			return
		}
		w.WriteHeader(http.StatusNotFound)
		return
	}
	depth := r.Header.Get("Depth")
	var buf bytes.Buffer
	buf.WriteString(`<?xml version="1.0" encoding="utf-8"?><D:multistatus xmlns:D="DAV:">`)
	s.writeResponse(&buf, rel, node, rel == "")
	if depth == "1" && node.isDir {
		prefix := ""
		if rel != "" {
			prefix = rel + "/"
		}
		for k, child := range s.nodes {
			if k == rel || !strings.HasPrefix(k, prefix) {
				continue
			}
			rem := strings.TrimPrefix(k, prefix)
			if strings.Contains(rem, "/") {
				continue
			}
			s.writeResponse(&buf, k, child, false)
		}
		for _, extra := range s.extraListHrefs {
			_, _ = fmt.Fprintf(&buf, `<D:response><D:href>%s</D:href><D:propstat><D:prop><D:displayname>evil</D:displayname><D:getcontentlength>10</D:getcontentlength></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response>`,
				escapeXML(extra))
		}
	}
	buf.WriteString(`</D:multistatus>`)
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.WriteHeader(http.StatusMultiStatus)
	_, _ = w.Write(buf.Bytes())
}

func (s *fakeDAVServer) writeResponse(buf *bytes.Buffer, rel string, node *davNode, includeQuota bool) {
	_, _ = fmt.Fprintf(buf, `<D:response><D:href>%s</D:href><D:propstat><D:prop>`, escapeXML(s.hrefFor(rel, node.isDir)))
	if node.isDir {
		buf.WriteString(`<D:resourcetype><D:collection/></D:resourcetype>`)
	} else {
		buf.WriteString(`<D:resourcetype/>`)
		_, _ = fmt.Fprintf(buf, `<D:getcontentlength>%d</D:getcontentlength>`, len(node.data))
	}
	if rel != "" {
		_, _ = fmt.Fprintf(buf, `<D:displayname>%s</D:displayname>`, escapeXML(path.Base(rel)))
	}
	etag := node.etag
	if s.flipETagOnStat && !node.isDir && etag == s.lastPutETag && etag != "" {
		etag = `"flipped-etag"`
	}
	if !s.omitETag && etag != "" {
		_, _ = fmt.Fprintf(buf, `<D:getetag>%s</D:getetag>`, escapeXML(etag))
	}
	var missing []string
	if includeQuota {
		switch s.quotaMode {
		case "both":
			_, _ = fmt.Fprintf(buf, `<D:quota-available-bytes>%d</D:quota-available-bytes>`, s.quotaAvail)
			_, _ = fmt.Fprintf(buf, `<D:quota-used-bytes>%d</D:quota-used-bytes>`, s.quotaUsed)
		case "avail":
			_, _ = fmt.Fprintf(buf, `<D:quota-available-bytes>%d</D:quota-available-bytes>`, s.quotaAvail)
			missing = append(missing, `<D:quota-used-bytes/>`)
		case "used":
			_, _ = fmt.Fprintf(buf, `<D:quota-used-bytes>%d</D:quota-used-bytes>`, s.quotaUsed)
			missing = append(missing, `<D:quota-available-bytes/>`)
		case "negative":
			buf.WriteString(`<D:quota-available-bytes>-3</D:quota-available-bytes>`)
			missing = append(missing, `<D:quota-used-bytes/>`)
		case "none":
			missing = append(missing, `<D:quota-available-bytes/>`, `<D:quota-used-bytes/>`)
		}
	}
	buf.WriteString(`</D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat>`)
	if len(missing) > 0 {
		buf.WriteString(`<D:propstat><D:prop>`)
		for _, m := range missing {
			buf.WriteString(m)
		}
		buf.WriteString(`</D:prop><D:status>HTTP/1.1 404 Not Found</D:status></D:propstat>`)
	}
	buf.WriteString(`</D:response>`)
}

func (s *fakeDAVServer) handleMkcol(w http.ResponseWriter, rel string) {
	if _, exists := s.nodes[rel]; exists {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	parent := path.Dir(rel)
	if parent == "." {
		parent = ""
	}
	pn, ok := s.nodes[parent]
	if !ok || !pn.isDir {
		w.WriteHeader(http.StatusConflict)
		return
	}
	s.nodes[rel] = &davNode{isDir: true, etag: fmt.Sprintf(`"dir-%s"`, sha1Hex([]byte(rel))[:8])}
	w.WriteHeader(http.StatusCreated)
}

func (s *fakeDAVServer) handleGet(w http.ResponseWriter, r *http.Request, rel string) {
	s.lastAcceptEnc = r.Header.Get("Accept-Encoding")
	node, exists := s.nodes[rel]
	if !exists || node.isDir {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	if node.etag != "" && !s.omitETag {
		w.Header().Set("ETag", node.etag)
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Encoding", "identity")
	data := node.data
	if rh := r.Header.Get("Range"); rh != "" {
		span, ok := strings.CutPrefix(rh, "bytes=")
		if !ok {
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		ls, rs, ok := strings.Cut(span, "-")
		if !ok {
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		start, err1 := strconv.Atoi(ls)
		end := len(data) - 1
		if rs != "" {
			var err2 error
			end, err2 = strconv.Atoi(rs)
			if err2 != nil {
				w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
				return
			}
		}
		if err1 != nil || start < 0 || start >= len(data) || end < start {
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		if end >= len(data) {
			end = len(data) - 1
		}
		slice := data[start : end+1]
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(data)))
		w.Header().Set("Content-Length", strconv.Itoa(len(slice)))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(slice)
		return
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func (s *fakeDAVServer) handlePut(w http.ResponseWriter, r *http.Request, rel string) {
	s.lastPutIfNone = r.Header.Get("If-None-Match")
	s.lastPutCL = r.ContentLength
	parent := path.Dir(rel)
	if parent == "." {
		parent = ""
	}
	pn, ok := s.nodes[parent]
	if !ok || !pn.isDir {
		w.WriteHeader(http.StatusConflict)
		return
	}
	existing, exists := s.nodes[rel]
	if exists && existing.isDir {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if r.Header.Get("If-None-Match") == "*" && exists {
		w.WriteHeader(http.StatusPreconditionFailed)
		return
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	etag := ""
	if !s.omitETag {
		etag = fmt.Sprintf(`"%s"`, sha1Hex(body)[:16])
		if s.weakETag {
			etag = "W/" + etag
		}
		s.lastPutETag = etag
		w.Header().Set("ETag", etag)
	}
	s.nodes[rel] = &davNode{isDir: false, data: body, etag: etag}
	w.WriteHeader(s.putStatus)
}

func (s *fakeDAVServer) handleMove(w http.ResponseWriter, r *http.Request, srcRel string) {
	if s.disableMove != 0 {
		w.WriteHeader(s.disableMove)
		return
	}
	s.lastMoveOverwrite = r.Header.Get("Overwrite")
	s.lastMoveIfMatch = r.Header.Get("If-Match")
	s.lastMoveDest = r.Header.Get("Destination")

	src, exists := s.nodes[srcRel]
	if !exists {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	if ifMatch := r.Header.Get("If-Match"); ifMatch != "" && src.etag != ifMatch {
		w.WriteHeader(http.StatusPreconditionFailed)
		return
	}
	destURL, err := url.Parse(r.Header.Get("Destination"))
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	dstRel, ok := s.relFromURLPath(destURL.Path)
	if !ok || dstRel == "" {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	parent := path.Dir(dstRel)
	if parent == "." {
		parent = ""
	}
	if pn, ok := s.nodes[parent]; !ok || !pn.isDir {
		w.WriteHeader(http.StatusConflict)
		return
	}
	_, dstExists := s.nodes[dstRel]
	if dstExists && strings.EqualFold(r.Header.Get("Overwrite"), "F") {
		w.WriteHeader(http.StatusPreconditionFailed)
		return
	}
	s.nodes[dstRel] = src
	delete(s.nodes, srcRel)
	if dstExists {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	w.WriteHeader(http.StatusCreated)
}

func escapeXML(s string) string {
	var buf bytes.Buffer
	_ = xml.EscapeText(&buf, []byte(s))
	return buf.String()
}

func sha1Hex(data []byte) string {
	sum := sha1.Sum(data)
	return hex.EncodeToString(sum[:])
}

func newTestClient(t *testing.T, srv *httptest.Server, optsMut func(*Options)) *Client {
	t.Helper()
	opts := Options{
		Endpoint: srv.URL, HTTPClient: srv.Client(),
		Username:      "alice",
		Password:      "s3cr3t-pass",
		QuotaBytes:    100 << 20,
		StateDir:      t.TempDir(),
		AppFolderRoot: "MiCloud",
	}
	if optsMut != nil {
		optsMut(&opts)
	}
	cl, err := New(opts)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return cl
}

func assertNoLeak(t *testing.T, err *provider.Error, endpoint, user, pass string) {
	t.Helper()
	if err == nil {
		return
	}
	msg := err.Error() + "|" + err.Stage + "|" + err.Code + "|" + err.RetryAfter
	for _, secret := range []string{endpoint, user, pass} {
		if secret != "" && strings.Contains(msg, secret) {
			t.Fatalf("provider.Error leaked %q in %q", secret, msg)
		}
	}
}

func TestNewValidation(t *testing.T) {
	cases := []Options{
		{},
		{Endpoint: "ftp://example.com"},
		{Endpoint: "https://user:pass@example.com"},
		{Endpoint: "https://example.com/dav?x=1"},
		{Endpoint: "https://example.com/dav#frag"},
		{Endpoint: "https://example.com/dav", QuotaBytes: -1},
		{Endpoint: "https://example.com/dav", RootPath: "../escape"},
		{Endpoint: "https://example.com/dav", AppFolderRoot: "/abs"},
		{Endpoint: "https://example.com/dav", AppFolderRoot: "a\\b"},
	}
	for i, tc := range cases {
		if _, err := New(tc); err == nil {
			t.Fatalf("case %d (%+v): expected error", i, tc)
		}
	}
}

func TestNameAndPathTraversalRejection(t *testing.T) {
	fs := newFakeDAVServer("", "alice", "s3cr3t-pass")
	srv := davServer(fs)
	defer srv.Close()
	cl := newTestClient(t, srv, nil)
	if cl.Name() != "webdav" {
		t.Fatalf("Name() = %q", cl.Name())
	}

	badPaths := []string{
		"",
		"/abs",
		"a\\b",
		"a#b",
		"a?b",
		"a\x00b",
		"a\nb",
		".",
		"..",
		"../etc/passwd",
		"a/../b",
		"a/./b",
		"a//b",
		"a/",
	}
	ctx := context.Background()
	for _, p := range badPaths {
		if _, err := cl.ResolveFolder(ctx, provider.FolderRequest{TargetPath: p}); err == nil || err.Status != 400 {
			t.Fatalf("ResolveFolder(%q): got %v", p, err)
		}
		if _, err := cl.ListPage(ctx, provider.ListOptions{FolderPath: p}); err == nil || err.Status != 400 {
			t.Fatalf("ListPage(%q): got %v", p, err)
		}
		if _, err := cl.GetJSON(ctx, p, &struct{}{}); err == nil || err.Status != 400 {
			t.Fatalf("GetJSON(%q): got %v", p, err)
		}
		if err := cl.PutJSONAtomic(ctx, p, map[string]int{"a": 1}); err == nil || err.Status != 400 {
			t.Fatalf("PutJSONAtomic(%q): got %v", p, err)
		}
		if err := cl.PutBytes(ctx, p, []byte("x"), ""); err == nil || err.Status != 400 {
			t.Fatalf("PutBytes(%q): got %v", p, err)
		}
		if p != "" {
			enc := "wd_" + base64.RawURLEncoding.EncodeToString([]byte(p))
			if _, err := cl.StatByID(ctx, enc); err == nil || err.Status != 400 {
				t.Fatalf("StatByID(%q -> %q): got %v", p, enc, err)
			}
			if _, _, _, err := cl.OpenContent(ctx, enc, ""); err == nil || err.Status != 400 {
				t.Fatalf("OpenContent(%q): got %v", p, err)
			}
		}
	}

	for _, badID := range []string{"", "notwd", "wd_!!!", "wd_abc="} {
		if _, err := cl.StatByID(ctx, badID); err == nil || err.Status != 400 {
			t.Fatalf("StatByID(%q): got %v", badID, err)
		}
	}
	// Root ID is rejected for file-content and move/rename source operations.
	if _, _, _, err := cl.OpenContent(ctx, "wd_", ""); err == nil || err.Status != 400 {
		t.Fatalf("OpenContent(root): got %v", err)
	}
	if _, err := cl.MoveSafe(ctx, provider.MoveRequest{ItemID: "wd_", TargetPath: "dest"}); err == nil || err.Status != 400 {
		t.Fatalf("MoveSafe(root): got %v", err)
	}
	if _, err := cl.RenameSafe(ctx, provider.RenameRequest{ItemID: "wd_", NewName: "x"}); err == nil || err.Status != 400 {
		t.Fatalf("RenameSafe(root): got %v", err)
	}
}

func TestBasicAuthAndNoCrossOriginRedirectLeak(t *testing.T) {
	var evilHit bool
	var evilAuth string
	evil := davServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		evilHit = true
		evilAuth = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusOK)
	}))
	defer evil.Close()

	fs := newFakeDAVServer("/dav", "alice", "s3cr3t-pass")
	fs.redirectTarget = evil.URL + "/steal"
	srv := davServer(fs)
	defer srv.Close()

	cl := newTestClient(t, srv, func(o *Options) { o.Endpoint = srv.URL + "/dav" })
	ctx := context.Background()

	if _, err := cl.Quota(ctx); err == nil {
		t.Fatal("expected redirect error from Quota")
	} else {
		assertNoLeak(t, err, srv.URL, "alice", "s3cr3t-pass")
	}
	if _, _, _, err := cl.OpenContent(ctx, encodeItemID("secret.jpg"), ""); err == nil {
		t.Fatal("expected redirect error from OpenContent")
	} else {
		assertNoLeak(t, err, srv.URL, "alice", "s3cr3t-pass")
	}
	if evilHit || evilAuth != "" {
		t.Fatalf("redirect target was contacted! hit=%v auth=%q", evilHit, evilAuth)
	}

	// Verify no Authorization header is sent when username and password are empty.
	openFS := newFakeDAVServer("", "", "")
	openSrv := davServer(openFS)
	defer openSrv.Close()
	openCl := newTestClient(t, openSrv, func(o *Options) { o.Username = ""; o.Password = "" })
	if _, err := openCl.Quota(ctx); err != nil {
		t.Fatalf("open Quota: %v", err)
	}
	if openFS.authHeaderSeen {
		t.Fatal("unexpected Authorization header sent when credentials empty")
	}
}

func TestQuotaModes(t *testing.T) {
	fs := newFakeDAVServer("/dav", "alice", "s3cr3t-pass")
	srv := davServer(fs)
	defer srv.Close()
	cl := newTestClient(t, srv, func(o *Options) {
		o.Endpoint = srv.URL + "/dav"
		o.QuotaBytes = 5000
	})
	ctx := context.Background()

	fs.quotaMode = "both"
	fs.quotaUsed = 1200
	fs.quotaAvail = 3800
	q, err := cl.Quota(ctx)
	if err != nil || q.Backend != "webdav" || q.Used != 1200 || q.Remaining != 3800 || q.Total != 5000 {
		t.Fatalf("both: q=%+v err=%v", q, err)
	}

	fs.quotaMode = "avail"
	fs.quotaAvail = 2048
	q, err = cl.Quota(ctx)
	if err != nil || q.Used != 0 || q.Remaining != 2048 || q.Total != 2048 {
		t.Fatalf("avail: q=%+v err=%v", q, err)
	}

	fs.quotaMode = "used"
	fs.quotaUsed = 1500
	q, err = cl.Quota(ctx)
	if err != nil || q.Used != 1500 || q.Remaining != 3500 || q.Total != 5000 {
		t.Fatalf("used: q=%+v err=%v", q, err)
	}

	fs.quotaMode = "none"
	q, err = cl.Quota(ctx)
	if err != nil || q.Used != 0 || q.Remaining != 5000 || q.Total != 5000 {
		t.Fatalf("none fallback: q=%+v err=%v", q, err)
	}

	fs.quotaMode = "negative"
	q, err = cl.Quota(ctx)
	if err != nil || q.Used != 0 || q.Remaining != 5000 || q.Total != 5000 {
		t.Fatalf("negative fallback: q=%+v err=%v", q, err)
	}
}

func TestResolveFolderStatAndListPage(t *testing.T) {
	fs := newFakeDAVServer("/dav", "alice", "s3cr3t-pass")
	srv := davServer(fs)
	defer srv.Close()
	cl := newTestClient(t, srv, func(o *Options) {
		o.Endpoint = srv.URL + "/dav"
		o.RootPath = "user1/photos"
	})
	// Create base jail directory in fake server.
	fs.basePath = "dav/user1/photos"
	ctx := context.Background()

	if _, err := cl.ResolveFolder(ctx, provider.FolderRequest{TargetPath: "MiCloud/albums/trip"}); err == nil || err.Status != 404 {
		t.Fatalf("expected 404 when Create=false, got %v", err)
	}
	dir, err := cl.ResolveFolder(ctx, provider.FolderRequest{TargetPath: "MiCloud/albums/trip", Create: true})
	if err != nil {
		t.Fatalf("ResolveFolder create: %v", err)
	}
	if !dir.IsFolder || dir.DriveID != "webdav" || dir.Path != "MiCloud/albums/trip" || dir.Name != "trip" || dir.ItemID != encodeItemID("MiCloud/albums/trip") || dir.ParentID != encodeItemID("MiCloud/albums") {
		t.Fatalf("unexpected folder item: %+v", dir)
	}
	// Resolve with matching TargetParentID succeeds, mismatched fails.
	if _, err := cl.ResolveFolder(ctx, provider.FolderRequest{TargetPath: "MiCloud/albums/trip", TargetParentID: dir.ItemID}); err != nil {
		t.Fatalf("binding match failed: %v", err)
	}
	if _, err := cl.ResolveFolder(ctx, provider.FolderRequest{TargetPath: "MiCloud/albums/other", TargetParentID: dir.ItemID}); err == nil || err.Status != 412 {
		t.Fatalf("expected 412 on binding mismatch, got %v", err)
	}

	// Simulate concurrent MKCOL returning 405 on existing collection.
	fs.nodes["MiCloud/albums/race"] = &davNode{isDir: true, etag: `"race"`}
	if raceDir, err := cl.ResolveFolder(ctx, provider.FolderRequest{TargetPath: "MiCloud/albums/race", Create: true}); err != nil || !raceDir.IsFolder {
		t.Fatalf("concurrent MKCOL 405 failed: item=%+v err=%v", raceDir, err)
	}

	// Populate files with special characters (spaces, Unicode, plus).
	names := []string{"z.jpg", "photo 1.jpg", "a+b.jpg", "照片.jpg", "m.jpg"}
	for _, name := range names {
		data := []byte("content-" + name)
		if _, err := cl.PutSafe(ctx, provider.PutSafeRequest{
			DriveID:        "webdav",
			TargetParentID: dir.ItemID,
			TargetPath:     dir.Path,
			Name:           name,
			Size:           int64(len(data)),
			SHA1:           sha1Hex(data),
			Data:           data,
		}); err != nil {
			t.Fatalf("PutSafe(%q): %v", name, err)
		}
	}
	// Add a file at the existing path and verify ResolveFolder returns 409.
	if _, err := cl.ResolveFolder(ctx, provider.FolderRequest{TargetPath: "MiCloud/albums/trip/z.jpg", Create: true}); err == nil || err.Status != 409 {
		t.Fatalf("expected 409 on file collision, got %v", err)
	}

	// Inject out-of-jail and traversal hrefs to verify ListPage ignores them.
	fs.extraListHrefs = []string{
		"/dav/user2/secret.jpg",
		"/dav/user1/photos2/secret.jpg",
		"/dav/user1/photos/MiCloud/albums/trip/..%2Fescape.jpg",
		"https://evil.example.com/dav/user1/photos/MiCloud/albums/trip/x.jpg",
	}

	var got []string
	cursor := ""
	for {
		page, err := cl.ListPage(ctx, provider.ListOptions{
			FolderPath: "MiCloud/albums/trip",
			Cursor:     cursor,
			Limit:      2,
		})
		if err != nil {
			t.Fatalf("ListPage(cursor=%q): %v", cursor, err)
		}
		for _, it := range page.Items {
			got = append(got, it.Name)
			if it.ParentID != dir.ItemID {
				t.Fatalf("child parentID mismatch: %+v", it)
			}
		}
		if !page.HasMore {
			if page.Cursor != "" {
				t.Fatalf("expected empty cursor when HasMore=false, got %q", page.Cursor)
			}
			break
		}
		cursor = page.Cursor
	}
	want := []string{"a+b.jpg", "m.jpg", "photo 1.jpg", "z.jpg", "照片.jpg"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("ListPage order = %v, want %v", got, want)
	}
	if _, err := cl.ListPage(ctx, provider.ListOptions{FolderPath: "MiCloud/albums/trip", Cursor: "abc"}); err == nil || err.Status != 400 {
		t.Fatalf("expected 400 on bad cursor, got %v", err)
	}
	// Past-end cursor returns empty page.
	emptyPage, err := cl.ListPage(ctx, provider.ListOptions{FolderPath: "MiCloud/albums/trip", Cursor: "99", Limit: 2})
	if err != nil || len(emptyPage.Items) != 0 || emptyPage.HasMore {
		t.Fatalf("past-end cursor: page=%+v err=%v", emptyPage, err)
	}

	// Verify StatByID handles 404 inside multistatus body.
	fs.stat404InBody = true
	if _, err := cl.StatByID(ctx, encodeItemID("missing.jpg")); err == nil || err.Status != 404 {
		t.Fatalf("expected 404 for multistatus 404, got %v", err)
	}
	// Verify StatByID on root works.
	rootItem, err := cl.StatByID(ctx, "wd_")
	if err != nil || !rootItem.IsFolder || rootItem.ItemID != "wd_" {
		t.Fatalf("StatByID root: item=%+v err=%v", rootItem, err)
	}
}

func TestOpenContentAndRange(t *testing.T) {
	fs := newFakeDAVServer("", "alice", "s3cr3t-pass")
	srv := davServer(fs)
	defer srv.Close()
	cl := newTestClient(t, srv, nil)
	ctx := context.Background()

	payload := []byte("0123456789abcdef")
	fs.nodes["clip.bin"] = &davNode{data: payload, etag: `"etag-1"`}
	id := encodeItemID("clip.bin")

	rc, status, hdrs, err := cl.OpenContent(ctx, id, "")
	if err != nil || status != http.StatusOK {
		t.Fatalf("OpenContent full: status=%d err=%v", status, err)
	}
	got, _ := io.ReadAll(rc)
	_ = rc.Close()
	if !bytes.Equal(got, payload) || fs.lastAcceptEnc != "identity" || hdrs["ETag"] != `"etag-1"` || hdrs["Content-Length"] != "16" {
		t.Fatalf("unexpected full response: got=%q hdrs=%v acceptEnc=%q", got, hdrs, fs.lastAcceptEnc)
	}

	rc2, status2, hdrs2, err2 := cl.OpenContent(ctx, id, "bytes=4-9")
	if err2 != nil || status2 != http.StatusPartialContent {
		t.Fatalf("OpenContent range: status=%d err=%v", status2, err2)
	}
	got2, _ := io.ReadAll(rc2)
	_ = rc2.Close()
	if string(got2) != "456789" || hdrs2["Content-Range"] != "bytes 4-9/16" || hdrs2["Content-Length"] != "6" {
		t.Fatalf("unexpected range response: got=%q hdrs=%v", got2, hdrs2)
	}
}

func TestPutSafeEdgeCases(t *testing.T) {
	fs := newFakeDAVServer("", "alice", "s3cr3t-pass")
	srv := davServer(fs)
	defer srv.Close()
	cl := newTestClient(t, srv, nil)
	ctx := context.Background()

	dir, err := cl.ResolveFolder(ctx, provider.FolderRequest{TargetPath: "album", Create: true})
	if err != nil {
		t.Fatalf("ResolveFolder: %v", err)
	}
	data := []byte("hello webdav")
	sum := sha1Hex(data)

	// Size mismatch -> 400
	if _, err := cl.PutSafe(ctx, provider.PutSafeRequest{TargetParentID: dir.ItemID, Name: "a.jpg", Size: 1, SHA1: sum, Data: data}); err == nil || err.Status != 400 {
		t.Fatalf("expected 400 on size mismatch, got %v", err)
	}
	// SHA-1 mismatch -> 412
	if _, err := cl.PutSafe(ctx, provider.PutSafeRequest{TargetParentID: dir.ItemID, Name: "a.jpg", Size: int64(len(data)), SHA1: strings.Repeat("0", 40), Data: data}); err == nil || err.Status != 412 {
		t.Fatalf("expected 412 on sha1 mismatch, got %v", err)
	}
	// Success
	it, err := cl.PutSafe(ctx, provider.PutSafeRequest{TargetParentID: dir.ItemID, TargetPath: "album", Name: "a.jpg", Size: int64(len(data)), SHA1: sum, Data: data})
	if err != nil {
		t.Fatalf("PutSafe: %v", err)
	}
	if fs.lastPutIfNone != "*" || it.SHA1 != sum || it.SHA1Source != "input" || it.Size != int64(len(data)) || it.ETag == "" || it.CTag != it.ETag {
		t.Fatalf("unexpected PutSafe item: %+v ifNone=%q", it, fs.lastPutIfNone)
	}
	// Second PutSafe on same name -> 412 (If-None-Match: *)
	if _, err := cl.PutSafe(ctx, provider.PutSafeRequest{TargetParentID: dir.ItemID, Name: "a.jpg", Size: int64(len(data)), SHA1: sum, Data: data}); err == nil || err.Status != 412 {
		t.Fatalf("expected 412 on duplicate PutSafe, got %v", err)
	}
	// Weak ETag rejected on readback
	fs.weakETag = true
	if _, err := cl.PutSafe(ctx, provider.PutSafeRequest{TargetParentID: dir.ItemID, Name: "weak.jpg", Size: int64(len(data)), SHA1: sum, Data: data}); err == nil || err.Status != 412 {
		t.Fatalf("expected 412 on weak ETag, got %v", err)
	}
	fs.weakETag = false
	// Flipped ETag on readback rejected
	fs.flipETagOnStat = true
	if _, err := cl.PutSafe(ctx, provider.PutSafeRequest{TargetParentID: dir.ItemID, Name: "flip.jpg", Size: int64(len(data)), SHA1: sum, Data: data}); err == nil || err.Status != 412 {
		t.Fatalf("expected 412 on flipped ETag, got %v", err)
	}
	fs.flipETagOnStat = false
	// 204 without ETag still succeeds
	fs.putStatus = http.StatusNoContent
	fs.omitETag = true
	if it2, err := cl.PutSafe(ctx, provider.PutSafeRequest{TargetParentID: dir.ItemID, Name: "noetag.jpg", Size: int64(len(data)), SHA1: sum, Data: data}); err != nil || it2.Size != int64(len(data)) {
		t.Fatalf("PutSafe 204/no-etag failed: item=%+v err=%v", it2, err)
	}
}

func TestChunkedUploadStreaming(t *testing.T) {
	fs := newFakeDAVServer("", "alice", "s3cr3t-pass")
	srv := davServer(fs)
	defer srv.Close()
	stateDir := t.TempDir()
	cl := newTestClient(t, srv, func(o *Options) { o.StateDir = stateDir })
	ctx := context.Background()

	dir, err := cl.ResolveFolder(ctx, provider.FolderRequest{TargetPath: "videos", Create: true})
	if err != nil {
		t.Fatalf("ResolveFolder: %v", err)
	}

	// Build a 2.5 MiB deterministic payload.
	payload := bytes.Repeat([]byte("0123456789abcdef"), (2560*1024)/16)
	total := int64(len(payload))
	sum := sha1Hex(payload)
	opID := strings.Repeat("a1", 32) // 64 lowercase hex chars

	// Invalid opID rejected.
	if _, err := cl.UploadBegin(ctx, "SHORT", provider.UploadPin{}); err == nil || err.Status != 400 {
		t.Fatalf("expected 400 on bad opID, got %v", err)
	}
	if _, err := cl.UploadBegin(ctx, strings.Repeat("A", 64), provider.UploadPin{}); err == nil || err.Status != 400 {
		t.Fatalf("expected 400 on uppercase opID, got %v", err)
	}
	if _, err := cl.UploadStatus(ctx, opID); err == nil || err.Status != 410 {
		t.Fatalf("expected 410 on unknown opID, got %v", err)
	}

	pin := provider.UploadPin{
		DriveID:        "webdav",
		TargetParentID: dir.ItemID,
		TargetPath:     dir.Path,
		Name:           "movie.mp4",
		Size:           total,
		SHA1:           sum,
	}
	begin, err := cl.UploadBegin(ctx, opID, pin)
	if err != nil || begin.State != "active" || len(begin.NextExpectedRanges) != 1 || begin.NextExpectedRanges[0] != "0-" {
		t.Fatalf("UploadBegin: reply=%+v err=%v", begin, err)
	}
	if _, err := cl.UploadBegin(ctx, opID, pin); err == nil || err.Status != 409 {
		t.Fatalf("expected 409 on duplicate opID, got %v", err)
	}

	// Verify staging permissions: 0700 dirs, 0600 files.
	opDir := filepath.Join(stateDir, "webdav-staging", opID)
	if st, err := os.Stat(opDir); err != nil || st.Mode().Perm() != 0o700 {
		t.Fatalf("opDir mode: err=%v mode=%o", err, st.Mode().Perm())
	}
	if st, err := os.Stat(filepath.Join(opDir, "meta.json")); err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("meta.json mode: err=%v mode=%o", err, st.Mode().Perm())
	}
	if st, err := os.Stat(filepath.Join(opDir, "data.part")); err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("data.part mode: err=%v mode=%o", err, st.Mode().Perm())
	}

	// Send first two chunks.
	const chunkSize = 1 << 20
	r1, err := cl.UploadChunk(ctx, opID, 0, total, payload[:chunkSize])
	if err != nil || r1.State != "active" || r1.NextExpectedRanges[0] != strconv.Itoa(chunkSize)+"-" {
		t.Fatalf("chunk1: reply=%+v err=%v", r1, err)
	}
	// Wrong offset rejected.
	if _, err := cl.UploadChunk(ctx, opID, 0, total, payload[:chunkSize]); err == nil || err.Status != 409 {
		t.Fatalf("expected 409 on wrong offset, got %v", err)
	}
	stReply, err := cl.UploadStatus(ctx, opID)
	if err != nil || stReply.State != "active" || stReply.NextExpectedRanges[0] != strconv.Itoa(chunkSize)+"-" {
		t.Fatalf("UploadStatus mid: reply=%+v err=%v", stReply, err)
	}
	r2, err := cl.UploadChunk(ctx, opID, chunkSize, total, payload[chunkSize:2*chunkSize])
	if err != nil || r2.State != "active" || r2.NextExpectedRanges[0] != strconv.Itoa(2*chunkSize)+"-" {
		t.Fatalf("chunk2: reply=%+v err=%v", r2, err)
	}

	// Corrupt final chunk -> 412 digest mismatch.
	badLast := bytes.Clone(payload[2*chunkSize:])
	badLast[0] ^= 0xff
	if _, err := cl.UploadChunk(ctx, opID, 2*chunkSize, total, badLast); err == nil || err.Status != 412 {
		t.Fatalf("expected 412 on bad final chunk SHA-1, got %v", err)
	}

	// Correct final chunk commits via streaming PUT with Content-Length & If-None-Match: *.
	final, err := cl.UploadChunk(ctx, opID, 2*chunkSize, total, payload[2*chunkSize:])
	if err != nil || final.State != "committed" || final.Receipt == nil {
		t.Fatalf("final chunk: reply=%+v err=%v", final, err)
	}
	if fs.lastPutIfNone != "*" || fs.lastPutCL != total || final.Receipt.Size != total || final.Receipt.SHA1 != sum {
		t.Fatalf("unexpected commit state: receipt=%+v ifNone=%q cl=%d", final.Receipt, fs.lastPutIfNone, fs.lastPutCL)
	}
	// Staging data.part must be cleaned up.
	if _, err := os.Stat(filepath.Join(opDir, "data.part")); !os.IsNotExist(err) {
		t.Fatalf("expected data.part removed, stat err=%v", err)
	}
	// UploadStatus after commit still reports committed + receipt.
	done, err := cl.UploadStatus(ctx, opID)
	if err != nil || done.State != "committed" || done.Receipt == nil || done.Receipt.ItemID != final.Receipt.ItemID {
		t.Fatalf("UploadStatus committed: reply=%+v err=%v", done, err)
	}
	// Verify downloaded content matches original payload.
	rc, status, _, err := cl.OpenContent(ctx, final.Receipt.ItemID, "")
	if err != nil || status != http.StatusOK {
		t.Fatalf("OpenContent uploaded: status=%d err=%v", status, err)
	}
	got, _ := io.ReadAll(rc)
	_ = rc.Close()
	if !bytes.Equal(got, payload) {
		t.Fatal("uploaded bytes mismatch")
	}
}

func TestMoveSafeAndRenameSafe(t *testing.T) {
	fs := newFakeDAVServer("", "alice", "s3cr3t-pass")
	srv := davServer(fs)
	defer srv.Close()
	cl := newTestClient(t, srv, nil)
	ctx := context.Background()

	srcDir, _ := cl.ResolveFolder(ctx, provider.FolderRequest{TargetPath: "src", Create: true})
	dstDir, _ := cl.ResolveFolder(ctx, provider.FolderRequest{TargetPath: "dst", Create: true})

	data := []byte("movable")
	item, err := cl.PutSafe(ctx, provider.PutSafeRequest{
		TargetParentID: srcDir.ItemID,
		TargetPath:     "src",
		Name:           "pic.jpg",
		Size:           int64(len(data)),
		SHA1:           sha1Hex(data),
		Data:           data,
	})
	if err != nil {
		t.Fatalf("PutSafe: %v", err)
	}

	// Precondition mismatch fails with 412.
	if _, err := cl.MoveSafe(ctx, provider.MoveRequest{
		ItemID:         item.ItemID,
		ExpectedETag:   `"wrong"`,
		TargetParentID: dstDir.ItemID,
	}); err == nil || err.Status != 412 {
		t.Fatalf("expected 412 on ETag mismatch, got %v", err)
	}
	if _, err := cl.MoveSafe(ctx, provider.MoveRequest{
		ItemID:         item.ItemID,
		ExpectedSize:   999,
		TargetParentID: dstDir.ItemID,
	}); err == nil || err.Status != 412 {
		t.Fatalf("expected 412 on Size mismatch, got %v", err)
	}

	// Conflict when target exists.
	fs.nodes["dst/pic.jpg"] = &davNode{data: []byte("other"), etag: `"other"`}
	if _, err := cl.MoveSafe(ctx, provider.MoveRequest{
		ItemID:           item.ItemID,
		ExpectedParentID: srcDir.ItemID,
		ExpectedName:     "pic.jpg",
		ExpectedSize:     int64(len(data)),
		ExpectedETag:     item.ETag,
		TargetParentID:   dstDir.ItemID,
	}); err == nil || err.Status != 412 {
		t.Fatalf("expected 412 on existing target, got %v", err)
	}
	delete(fs.nodes, "dst/pic.jpg")

	moved, err := cl.MoveSafe(ctx, provider.MoveRequest{
		ItemID:           item.ItemID,
		DriveID:          "webdav",
		ExpectedParentID: srcDir.ItemID,
		ExpectedName:     "pic.jpg",
		ExpectedSize:     int64(len(data)),
		ExpectedETag:     item.ETag,
		TargetParentID:   dstDir.ItemID,
		TargetPath:       "dst",
	})
	if err != nil {
		t.Fatalf("MoveSafe: %v", err)
	}
	if moved.ParentID != dstDir.ItemID || moved.Path != "dst/pic.jpg" || fs.lastMoveOverwrite != "F" || fs.lastMoveIfMatch != item.ETag {
		t.Fatalf("unexpected MoveSafe result: moved=%+v overwrite=%q ifMatch=%q", moved, fs.lastMoveOverwrite, fs.lastMoveIfMatch)
	}

	// Rename precondition failure & success.
	if _, err := cl.RenameSafe(ctx, provider.RenameRequest{
		ItemID:       moved.ItemID,
		ExpectedName: "wrong.jpg",
		NewName:      "renamed.jpg",
	}); err == nil || err.Status != 412 {
		t.Fatalf("expected 412 on RenameSafe name mismatch, got %v", err)
	}
	renamed, err := cl.RenameSafe(ctx, provider.RenameRequest{
		ItemID:       moved.ItemID,
		DriveID:      "webdav",
		ParentID:     dstDir.ItemID,
		ExpectedName: "pic.jpg",
		ExpectedETag: moved.ETag,
		NewName:      "renamed.jpg",
	})
	if err != nil {
		t.Fatalf("RenameSafe: %v", err)
	}
	if renamed.Name != "renamed.jpg" || renamed.Path != "dst/renamed.jpg" || renamed.ParentID != dstDir.ItemID || fs.lastMoveOverwrite != "F" {
		t.Fatalf("unexpected RenameSafe result: %+v", renamed)
	}
}

func TestJSONAtomicAndPutBytesIdempotence(t *testing.T) {
	fs := newFakeDAVServer("", "alice", "s3cr3t-pass")
	srv := davServer(fs)
	defer srv.Close()
	cl := newTestClient(t, srv, nil)
	ctx := context.Background()

	type doc struct {
		Version int    `json:"version"`
		Name    string `json:"name"`
	}
	var out doc
	found, err := cl.GetJSON(ctx, "state/index.json", &out)
	if err != nil || found {
		t.Fatalf("expected (false, nil) on missing JSON, got (%v, %v)", found, err)
	}

	if err := cl.PutJSONAtomic(ctx, "state/index.json", doc{Version: 1, Name: "first"}); err != nil {
		t.Fatalf("PutJSONAtomic: %v", err)
	}
	if fs.lastMoveOverwrite != "T" {
		t.Fatalf("expected Overwrite: T for atomic JSON move, got %q", fs.lastMoveOverwrite)
	}
	found, err = cl.GetJSON(ctx, "state/index.json", &out)
	if err != nil || !found || out.Version != 1 || out.Name != "first" {
		t.Fatalf("GetJSON: found=%v out=%+v err=%v", found, out, err)
	}

	// Unsupported MOVE must not degrade to a non-atomic overwrite.
	for _, code := range []int{405, 501} {
		fs.disableMove = code
		if e := cl.PutJSONAtomic(ctx, "state/index.json", doc{Version: code}); e == nil || e.Code != "atomic_move_unsupported" {
			t.Fatal("unsupported MOVE did not fail closed")
		}
		for name := range fs.nodes {
			if strings.HasSuffix(name, ".tmp") {
				t.Fatal("temporary file left behind")
			}
		}
		if ok, e := cl.GetJSON(ctx, "state/index.json", &out); e != nil || !ok || out.Version != 1 {
			t.Fatal("previous version overwritten")
		}
	}
	fs.disableMove = 0

	// 16 MiB cap enforced on PutJSONAtomic and GetJSON.
	tooBig := strings.Repeat("a", maxJSONBytes+1)
	if err := cl.PutJSONAtomic(ctx, "state/big.json", tooBig); err == nil || err.Status != 413 {
		t.Fatalf("expected 413 on oversized PutJSONAtomic, got %v", err)
	}
	fs.nodes["MiCloud/state/big.json"] = &davNode{data: make([]byte, maxJSONBytes+1), etag: `"big"`}
	if _, err := cl.GetJSON(ctx, "state/big.json", &out); err == nil || err.Status != 413 {
		t.Fatalf("expected 413 on oversized GetJSON, got %v", err)
	}

	// PutBytes SHA-1 validation and 412 idempotence.
	blob := []byte("immutable-blob")
	blobSHA := sha1Hex(blob)
	if err := cl.PutBytes(ctx, "blobs/b1", blob, strings.Repeat("f", 40)); err == nil || err.Status != 412 {
		t.Fatalf("expected 412 on bad expectedSHA1, got %v", err)
	}
	if err := cl.PutBytes(ctx, "blobs/b1", blob, blobSHA); err != nil {
		t.Fatalf("PutBytes first: %v", err)
	}
	if fs.lastPutIfNone != "*" {
		t.Fatalf("expected If-None-Match: *, got %q", fs.lastPutIfNone)
	}
	// Identical 412 with SHA-1 -> nil
	if err := cl.PutBytes(ctx, "blobs/b1", blob, blobSHA); err != nil {
		t.Fatalf("PutBytes idempotent with sha1: %v", err)
	}
	// Identical 412 without SHA-1 -> nil
	if err := cl.PutBytes(ctx, "blobs/b1", blob, ""); err != nil {
		t.Fatalf("PutBytes idempotent without sha1: %v", err)
	}
	// Different bytes 412 -> 412 error
	diff := []byte("different-blob")
	if err := cl.PutBytes(ctx, "blobs/b1", diff, sha1Hex(diff)); err == nil || err.Status != 412 {
		t.Fatalf("expected 412 on conflicting bytes, got %v", err)
	}
}

// Preserve net/http framing and streaming in sandboxes that deny TCP bind.
var fixturePort atomic.Int32

type davListener struct {
	connections chan net.Conn
	done        chan struct{}
	addr        net.TCPAddr
	once        sync.Once
}

func (l *davListener) Addr() net.Addr { return &l.addr }
func (l *davListener) Close() error   { l.once.Do(func() { close(l.done) }); return nil }
func (l *davListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.connections:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}
func (l *davListener) dial(ctx context.Context, _, addr string) (net.Conn, error) {
	if addr != l.addr.String() {
		return nil, net.ErrClosed
	}
	a, b := net.Pipe()
	select {
	case l.connections <- b:
		return a, nil
	case <-ctx.Done():
	case <-l.done:
	}
	a.Close()
	b.Close()
	return nil, net.ErrClosed
}
func davServer(h http.Handler) *httptest.Server {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil && !errors.Is(err, os.ErrPermission) {
		panic(err)
	}
	if err != nil {
		ln = &davListener{connections: make(chan net.Conn), done: make(chan struct{}), addr: net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 10000 + int(fixturePort.Add(1))}}
	}
	srv := &httptest.Server{Listener: ln, Config: &http.Server{Handler: h}}
	srv.Start()
	if l, ok := ln.(*davListener); ok {
		srv.Client().Transport.(*http.Transport).DialContext = l.dial
	}
	return srv
}

func TestRootLayoutDiscovery(t *testing.T) {
	for _, tc := range []struct{ name, parent, marker string }{
		{"empty", "", ""},
		{"fresh", "", "gallery/state.json"},
		{"legacy", "MiCloud", "gallery/state.json"},
		{"legacyBlobLedger", "MiCloud", "blobs/index.json"},
		{"contactsOnly", "MiCloud", "sync/contacts.json"},
		{"smsOnly", "MiCloud", "sync/sms-v2.json"},
		{"notesMediaOnly", "MiCloud", "notes/media.json"},
		{"schedulerOnly", "MiCloud", "appbackup/scheduler.json"},
		{"cleanupOnly", "MiCloud", "appbackup/cleanup.json"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fs := newFakeDAVServer("dav", "alice", "s3cr3t-pass")
			if tc.marker != "" {
				fs.nodes[joinRel(tc.parent, "MiCloud/"+tc.marker)] = &davNode{data: []byte(`{"owner":"selected"}`)}
			}
			srv := davServer(fs)
			defer srv.Close()
			c := newTestClient(t, srv, func(o *Options) {
				o.Endpoint += "/dav"
				o.RootPath = "/MiCloud/"
			})
			if len(fs.methodsSeen) != 0 {
				t.Fatal("network discovery during construction")
			}
			if e := c.EnsureRootResolved(t.Context()); e != nil {
				t.Fatal(e)
			}
			if c.ResolvedRootPath() != tc.parent {
				t.Fatal("wrong parent", c.ResolvedRootPath())
			}
			for _, method := range fs.methodsSeen {
				if method != methodPropfind {
					t.Fatal("unexpected discovery request", method)
				}
			}
			if tc.marker == "" {
				if len(fs.nodes) != 1 || c.itemURL("MiCloud/gallery/state.json", false) != srv.URL+"/dav/MiCloud/gallery/state.json" {
					t.Fatal("empty account modified or incorrectly normalized")
				}
				return
			}
			var doc map[string]string
			if ok, e := c.GetJSON(t.Context(), tc.marker, &doc); e != nil || !ok || doc["owner"] != "selected" {
				t.Fatalf("selected wrong ledger: %v %v", doc, e)
			}
		})
	}
	for _, ns := range []string{"gallery", "notes", "sync", "appbackup", "blobs", "sfs", "pdc"} {
		t.Run("collection/"+ns, func(t *testing.T) {
			fs := newFakeDAVServer("", "", "")
			fs.nodes["user/MiCloud/MiCloud/"+ns] = &davNode{isDir: true}
			srv := davServer(fs)
			defer srv.Close()
			c := newTestClient(t, srv, func(o *Options) { o.RootPath = "user/MiCloud" })
			if e := c.EnsureRootResolved(t.Context()); e != nil || c.ResolvedRootPath() != "user/MiCloud" {
				t.Fatal("missed legacy collection", e)
			}
		})
	}
}

func TestRootDiscoveryRetriesAndPinsLayout(t *testing.T) {
	var probes atomic.Int32
	fs := newFakeDAVServer("", "", "")
	fs.nodes["MiCloud/MiCloud/gallery"] = &davNode{isDir: true}
	fs.nodes["MiCloud/MiCloud/gallery/state.json"] = &davNode{data: []byte("true")}
	srv := davServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == methodPropfind && probes.Add(1) == 1 {
			w.WriteHeader(503)
			return
		}
		if r.Method != methodPropfind && r.Method != http.MethodGet {
			t.Error("unexpected mutation", r.Method)
		}
		fs.ServeHTTP(w, r)
	}))
	defer srv.Close()
	c := newTestClient(t, srv, func(o *Options) { o.RootPath = "MiCloud" })
	if e := c.PutBytes(t.Context(), "gallery/file", nil, ""); e == nil || e.Status != 503 {
		t.Fatal("did not fail closed", e)
	}
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			var value bool
			if ok, e := c.GetJSON(t.Context(), "gallery/state.json", &value); e != nil || !ok || !value {
				t.Error("retry missed legacy document", e)
			}
		})
	}
	wg.Wait()
	if probes.Load() != 2 || c.ResolvedRootPath() != "MiCloud" {
		t.Fatal("layout not pinned", probes.Load(), c.ResolvedRootPath())
	}
}

func TestFinalPutRecovery(t *testing.T) {
	for _, mode := range []string{"lostResponse", "beforeCreate", "sameSizeReplacement", "existing"} {
		t.Run(mode, func(t *testing.T) {
			fs := newFakeDAVServer("", "alice", "s3cr3t-pass")
			fs.nodes["videos"] = &davNode{isDir: true}
			fs.omitETag = mode == "sameSizeReplacement"
			data := []byte("original")
			if mode == "existing" {
				fs.nodes["videos/clip"] = &davNode{data: data}
			}
			pin := provider.UploadPin{TargetPath: "videos", Name: "clip", Size: int64(len(data)), SHA1: sha1Hex(data)}
			op := strings.Repeat("a", 64)
			var c *Client
			var puts atomic.Int32
			srv := davServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPut {
					m, e := c.loadUploadMeta(op)
					if e != nil || m == nil || m.Phase != "put_pending" || m.Offset != pin.Size || r.Header.Get("If-None-Match") != "*" {
						t.Error("PUT before durable intent or without create-only guard")
					}
					if puts.Add(1) == 1 && mode == "beforeCreate" {
						w.WriteHeader(503)
						return
					}
					if mode == "lostResponse" {
						fs.putStatus = 503 // stored bytes but no success response
					}
				}
				if mode == "sameSizeReplacement" && r.Method == methodPropfind && r.URL.Path == "/videos/clip" {
					fs.mu.Lock()
					fs.nodes["videos/clip"].data = []byte("replaced")
					fs.mu.Unlock()
				}
				fs.ServeHTTP(w, r)
			}))
			defer srv.Close()
			dir := t.TempDir()
			opts := func(o *Options) { o.StateDir = dir }
			c = newTestClient(t, srv, opts)
			if _, e := c.UploadBegin(t.Context(), op, pin); e != nil {
				t.Fatal(e)
			}
			if _, e := c.UploadChunk(t.Context(), op, 0, pin.Size, data[:3]); e != nil {
				t.Fatal(e)
			}
			if _, e := c.UploadChunk(t.Context(), op, 3, pin.Size, data[3:]); e == nil {
				t.Fatal("unverified commit")
			}
			if staged, err := os.ReadFile(c.opDataPath(op)); err != nil || !bytes.Equal(staged, data) {
				t.Fatal("lost staging", err)
			}
			restarted := newTestClient(t, srv, opts)
			var result provider.UploadSessionReply
			var e *provider.Error
			if mode == "beforeCreate" {
				for range 2 {
					status, err := restarted.UploadStatus(t.Context(), op)
					if err != nil || !status.Settled || status.State != "active" || status.Receipt != nil ||
						len(status.NextExpectedRanges) != 1 || status.NextExpectedRanges[0] != "3-" || puts.Load() != 1 {
						t.Fatal("status published or lost final range", status, err, puts.Load())
					}
				}
				result, e = restarted.UploadChunk(t.Context(), op, 3, pin.Size, data[3:])
			} else {
				result, e = restarted.UploadStatus(t.Context(), op)
			}
			if mode == "existing" {
				if e != nil || result.State != "active" || result.Receipt != nil || puts.Load() != 1 {
					t.Fatal("adopted conflicting file", result, e)
				}
				return
			}
			if mode == "sameSizeReplacement" {
				if e == nil || e.Code != "digest_mismatch" || result.Receipt != nil || puts.Load() != 1 {
					t.Fatal("accepted replacement", result, e)
				}
				if _, err := os.Stat(c.opDataPath(op)); err != nil {
					t.Fatal(err)
				}
				return
			}
			wantPuts := int32(1)
			if mode == "beforeCreate" {
				wantPuts++
			}
			if e != nil || result.State != "committed" || result.Receipt == nil || result.Receipt.SHA1 != pin.SHA1 || puts.Load() != wantPuts {
				t.Fatal("recovery failed", result, e, puts.Load())
			}
			if mode == "lostResponse" && result.Receipt.SHA1Source != "content_readback" {
				t.Fatal("missing remote proof")
			}
			if _, err := os.Stat(c.opDataPath(op)); !os.IsNotExist(err) {
				t.Fatal("retained verified stage", err)
			}
		})
	}
}
