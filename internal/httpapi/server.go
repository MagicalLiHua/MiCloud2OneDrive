// Package httpapi serves the authenticated, loopback-only Android bridge.
package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/huali/m2od/internal/auth"
	"github.com/huali/m2od/internal/config"
	"github.com/huali/m2od/internal/ledger"
	"github.com/huali/m2od/internal/protocol/gallery"
	"github.com/huali/m2od/internal/protocol/micloudsync/state"
)

const Version = "0.9.0-alpha"
const keyHeader = "X-MiCloud-Local-Key"

type Options struct {
	Config     config.Config
	ConfigPath string
	Logger     *log.Logger
	// Optional host-provided native inventory. Absent means no steady writes.
	AlbumReader gallery.AlbumReader
	Transport   http.RoundTripper
}

type Server struct {
	http                 *http.Server
	log                  *log.Logger
	key, origin, backend string
	reader               gallery.AlbumReader
	ctx                  context.Context
	cancel               context.CancelFunc

	// A protocol operation must see one account from admission through commit.
	mu        sync.RWMutex
	adminMu   sync.Mutex
	rt        *runtimeState
	protocols *protocols
	blobs     *blobAdapter
}

func New(opts Options) (*Server, error) {
	rt, err := newRuntime(opts.Config, opts.ConfigPath, opts.Transport)
	if err != nil {
		return nil, err
	}
	cfg := rt.config()
	key, err := auth.LoadOrCreateLocalKey(filepath.Join(cfg.DataDir, "local.key"))
	if err != nil {
		rt.close()
		return nil, err
	}
	s := &Server{rt: rt, key: key, backend: cfg.Provider, origin: "http://" + cfg.ListenAddr, reader: opts.AlbumReader, log: opts.Logger}
	if s.log == nil {
		s.log = log.Default()
	}
	s.ctx, s.cancel = context.WithCancel(context.Background())
	s.http = &http.Server{Addr: cfg.ListenAddr, Handler: s, ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout: 60 * time.Second, MaxHeaderBytes: 64 << 10,
		// net/http diagnostics may contain untrusted request text.
		ErrorLog: log.New(io.Discard, "", 0)}
	if err = s.bindAccount(); err != nil {
		s.cancel()
		rt.close()
		return nil, err
	}
	return s, nil
}

// Replacing credentials invalidates every outstanding upload ticket, cursor
// and in-memory snapshot. Never reuse them against a different drive.
func (s *Server) bindAccount() error {
	if s.protocols != nil {
		_ = s.protocols.gallery.Shutdown()
	}
	cfg := s.rt.config()
	store := newCloudStore(s.rt)
	b := &blobAdapter{engine: ledger.NewBlobEngine(store, cfg.DataDir)}
	g, err := newGallery(cfg, store, store, b.engine, s.reader)
	if err != nil {
		return err
	}
	s.blobs = b
	s.protocols = newProtocols(store, b.engine, b, store, g, s.rt.auth.Summary, s.rt.cacheStats, cfg.DataDir)
	s.protocols.reader = s.reader
	s.protocols.chunkBytes = &s.rt.chunkBytes
	if s.rt.providerConfigured() {
		// Do not make a dashboard request refresh credentials or block startup.
		go func(p *protocols) {
			s.mu.RLock()
			defer s.mu.RUnlock()
			if s.protocols != p || s.ctx.Err() != nil {
				return
			}
			ctx, cancel := context.WithTimeout(s.ctx, 30*time.Second)
			defer cancel()
			p.prime(ctx)
		}(s.protocols)
	}
	return nil
}

func (s *Server) ListenAndServe() error {
	addr := s.http.Addr
	if host, port, err := net.SplitHostPort(addr); err == nil && host == "localhost" {
		addr = net.JoinHostPort("127.0.0.1", port)
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	if !loopback(ln.Addr().String()) {
		ln.Close()
		return errors.New("loopback listener required")
	}
	return s.http.Serve(ln)
}

func (s *Server) Shutdown(ctx context.Context) error {
	s.cancel()
	err := s.http.Shutdown(ctx)
	if err != nil {
		_ = s.http.Close()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rt.close()
	return errors.Join(err, s.protocols.gallery.Shutdown())
}

func loopback(addr string) bool {
	peer, err := netip.ParseAddrPort(addr)
	return err == nil && peer.Addr().Unmap().IsLoopback()
}

// Return only constants. Even an unknown path or HTTP verb may be a secret.
func routeLabel(path string) string {
	switch path {
	case "/health":
		return "/health"
	case "/status/dashboard":
		return "/status/dashboard"
	case "/local/native/status":
		return "/local/native/status"
	case "/local/gallery/rollout":
		return "/local/gallery/rollout"
	case "/local/admin/status":
		return "/local/admin/status"
	case "/local/admin/netprobe":
		return "/local/admin/netprobe"
	case "/local/admin/netprobe/optimize":
		return "/local/admin/netprobe/optimize"
	case "/local/admin/netdial":
		return "/local/admin/netdial"
	case "/local/admin/oauth/import-rclone":
		return "/local/admin/oauth/import-rclone"
	case "/local/admin/oauth/pkce/start":
		return "/local/admin/oauth/pkce/start"
	case "/local/admin/oauth/pkce/finish":
		return "/local/admin/oauth/pkce/finish"
	case "/local/admin/oauth/device/start":
		return "/local/admin/oauth/device/start"
	case "/local/admin/oauth/device/poll":
		return "/local/admin/oauth/device/poll"
	case "/local/admin/provider/webdav":
		return "/local/admin/provider/webdav"
	case "/local/admin/provider/onedrive":
		return "/local/admin/provider/onedrive"
	case "/local/admin/cache/clear":
		return "/local/admin/cache/clear"
	}
	for _, prefix := range []string{"/kss/upload/", "/kss/download/", "/cloudpier-content/", "/cloudpier-thumb/"} {
		if strings.HasPrefix(path, prefix) {
			return prefix + ":id"
		}
	}
	for _, prefix := range []string{"/mic/status/", "/mic/appbackup/", "/mic/pdc/", "/mic/open/pdc/", "/mic/gallery/", "/mic/sfs/", "/mic/file/", "/mic/note/", "/mic/todo/", "/mic/contact/", "/mic/phonecall/", "/mic/sms/", "/local/note-media/"} {
		if strings.HasPrefix(path, prefix) {
			return prefix + "*"
		}
	}
	return "unknown"
}

func respond(w http.ResponseWriter, r state.Response) {
	body, err := json.Marshal(r.Body)
	if err != nil {
		r = state.Error(500, "ENCODING_FAILED")
		body, _ = json.Marshal(r.Body)
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(r.StatusCode)
	_, _ = w.Write(body)
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	s.log.Printf("request %s", routeLabel(path))
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if !loopback(r.RemoteAddr) {
		respond(w, state.Error(403, "LOOPBACK_REQUIRED"))
		return
	}
	if r.Method == "GET" && path == "/health" {
		respond(w, state.Response{StatusCode: 200, Body: state.M{"ok": true, "version": Version, "backend": s.rt.cfg.Provider, "onedriveConfigured": s.rt.providerConfigured()}})
		return
	}
	keys := r.Header.Values(keyHeader)
	if len(keys) != 1 || !auth.MatchLocalKey(keys[0], s.key) {
		respond(w, state.Error(401, "UNAUTHORIZED"))
		return
	}
	switch r.Method {
	case "GET", "POST", "PUT", "HEAD", "DELETE", "PATCH":
	default:
		respond(w, state.Error(405, "METHOD_NOT_ALLOWED"))
		return
	}
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		respond(w, state.Invalid())
		return
	}
	params, err := gallery.UniqueParams(q)
	if err != nil {
		respond(w, state.Invalid())
		return
	}
	if strings.HasPrefix(path, "/kss/") || strings.HasPrefix(path, "/cloudpier-content/") || strings.HasPrefix(path, "/cloudpier-thumb/") {
		s.mu.RLock()
		defer s.mu.RUnlock()
		s.stream(w, r)
		return
	}
	admin := strings.HasPrefix(path, "/local/admin/")
	if admin && len(q) != 0 {
		respond(w, state.Invalid())
		return
	}
	if r.Method != "GET" && r.Method != "HEAD" {
		if err := readParams(w, r, params, admin); err != nil {
			var tooBig *http.MaxBytesError
			if errors.As(err, &tooBig) {
				respond(w, state.Error(413, "BODY_TOO_LARGE"))
			} else {
				respond(w, state.Invalid())
			}
			return
		}
	}
	switchesAccount := admin && r.Method == "POST" && (path == "/local/admin/oauth/import-rclone" || path == "/local/admin/oauth/pkce/finish" || path == "/local/admin/oauth/device/poll" || path == "/local/admin/provider/webdav" || path == "/local/admin/provider/onedrive")
	if switchesAccount {
		s.mu.Lock()
		defer s.mu.Unlock()
	} else {
		s.mu.RLock()
		defer s.mu.RUnlock()
	}
	if s.ctx.Err() != nil || r.Context().Err() != nil {
		respond(w, state.Error(503, "STOPPING"))
		return
	}
	if admin {
		// Transport rotation need not wait for a video to finish uploading.
		s.adminMu.Lock()
		defer s.adminMu.Unlock()
		result := s.rt.admin(r.Context(), r.Method, path, params)
		shouldRebind := switchesAccount && result.StatusCode == 200
		if shouldRebind && path == "/local/admin/oauth/device/poll" {
			data := state.Map(result.Body["data"])
			shouldRebind = data["configured"] == true
		}
		if shouldRebind {
			if s.bindAccount() != nil {
				result = state.Error(500, "ACCOUNT_INIT_FAILED")
			}
		}
		respond(w, result)
		return
	}
	if path == "/local/native/status" {
		if r.Method != "GET" {
			respond(w, state.Error(405, "METHOD_NOT_ALLOWED"))
			return
		}
		respond(w, state.Response{StatusCode: 200, Body: s.protocols.nativeStatus(r.Context(), s.blobs.engine.SessionCount())})
		return
	}
	if r.Method == "GET" && path == "/local/gallery/rollout" {
		respond(w, state.Response{StatusCode: 200, Body: s.protocols.rollout()})
		return
	}
	result, ok := s.protocols.handle(r.Context(), r.Method, path, q, params, s.origin)
	if !ok {
		result = state.Error(404, "NOT_FOUND")
	}
	respond(w, result)
}

// Only control requests reach this parser. Preserve json.Number so IDs and
// counters need not pass through float64 before the protocol validates them.
func readParams(w http.ResponseWriter, r *http.Request, out state.M, admin bool) error {
	const limit = 8 << 20
	if r.ContentLength > limit {
		return &http.MaxBytesError{Limit: limit}
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	if err != nil || len(raw) == 0 {
		return err
	}
	kind, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil && r.Header.Get("Content-Type") != "" {
		return err
	}
	var fields state.M
	switch {
	case kind == "application/json" || kind == "":
		v, e := gallery.ParseUniqueJSON(raw)
		if e != nil {
			return e
		}
		fields = state.Map(v)
	case kind == "application/x-www-form-urlencoded" && !admin:
		form, e := url.ParseQuery(string(raw))
		if e != nil {
			return e
		}
		fields, err = gallery.UniqueParams(form)
		if err != nil {
			return err
		}
	}
	if fields == nil {
		return errors.New("expected an object")
	}
	for k, v := range fields {
		if k == "" || state.Has(out, k) {
			return errors.New("ambiguous parameter")
		}
		// Android often form-encodes JSON envelopes. Check these selectors
		// before state.Object/Batch can collapse duplicate keys.
		switch k {
		case "params", "entry", "entity", "record", "batchContent", "data", "kss", "commitMeta":
			if text, ok := v.(string); ok {
				text = strings.TrimSpace(text)
				if strings.HasPrefix(text, "{") || strings.HasPrefix(text, "[") {
					if _, err := gallery.ParseUniqueJSON([]byte(text)); err != nil {
						return err
					}
				}
			}
		}
		out[k] = v
	}
	return nil
}
