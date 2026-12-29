package httpapi

import (
	"bytes"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/huali/m2od/internal/auth"
	"github.com/huali/m2od/internal/config"
	"github.com/huali/m2od/internal/netdial"
	"github.com/huali/m2od/internal/protocol/micloudsync/state"
)

// A loopback-equivalent listener for sandboxes which forbid TCP bind.
// Both paths exercise net/http's parser, body framing, and streaming.
type pipeListener struct {
	incoming chan net.Conn
	closed   chan struct{}
}
type pipeConn struct{ net.Conn }

func (pipeConn) RemoteAddr() net.Addr  { return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 12345} }
func (l *pipeListener) Addr() net.Addr { return pipeConn{}.RemoteAddr() }
func (l *pipeListener) Close() error   { close(l.closed); return nil }
func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case conn := <-l.incoming:
		return pipeConn{conn}, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}
func (l *pipeListener) dial(ctx context.Context, _, _ string) (net.Conn, error) {
	c, s := net.Pipe()
	select {
	case l.incoming <- s:
		return c, nil
	case <-ctx.Done():
		c.Close()
		s.Close()
		return nil, ctx.Err()
	}
}
func testHTTP(t *testing.T, h http.Handler) (string, *http.Client) {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err == nil {
		ln.Close()
		srv := httptest.NewServer(h)
		t.Cleanup(srv.Close)
		return srv.URL, srv.Client()
	}
	if !errors.Is(err, os.ErrPermission) {
		t.Fatal(err)
	}
	l := &pipeListener{incoming: make(chan net.Conn), closed: make(chan struct{})}
	srv := &http.Server{Handler: h}
	tr := &http.Transport{DialContext: l.dial}
	go srv.Serve(l)
	t.Cleanup(func() { tr.CloseIdleConnections(); srv.Close() })
	return "http://127.0.0.1:12345", &http.Client{Transport: tr, Timeout: 20 * time.Second}
}

type fixture struct {
	t              *testing.T
	api            *Server
	client         *http.Client
	base, dir, key string
	logs           bytes.Buffer
	challenge      chan string
}

// The fake stores uploaded bytes on disk. No test backend retains a video
// in memory or bypasses OneDrive's HTTP client and credential source.
func fakeCloud(t *testing.T, challenge chan string) http.RoundTripper {
	dir := t.TempDir()
	var files sync.Map
	files.Store("gallery/state.json", `{"tagCounter":2,"idCounter":12,"albums":{},"thumbnails":{},"items":{"11":{"id":"11","tag":1,"status":"custom","size":10,"type":"video","mimeType":"video/mp4","fileName":"private.mov","_cloudpierItemId":"cloud-private-11"},"12":{"id":"12","tag":2,"status":"custom","type":"image","size":20}}}`)
	files.Store("sfs/recorder/state.json", `{"tagCounter":1,"idCounter":200001,"files":{"1":{"id":"1","tag":1,"size":15,"fileName":"voice-secret.m4a","modify_time":"1700000000000"}}}`)
	base, client := testHTTP(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(keyHeader) != "" {
			t.Error("local key forwarded")
		}
		switch r.Host {
		case "login.microsoftonline.com":
			if r.Method != "POST" || r.URL.Path != "/consumers/oauth2/v2.0/token" || r.PostFormValue("code") != "one-time-code" || r.PostFormValue("grant_type") != "authorization_code" || r.PostFormValue("client_id") != "demo-client" {
				t.Error("invalid OAuth exchange")
			}
			digest := sha256.Sum256([]byte(r.PostFormValue("code_verifier")))
			challenge <- base64.RawURLEncoding.EncodeToString(digest[:])
			io.WriteString(w, `{"access_token":"new-secret","refresh_token":"refresh-secret","expires_in":7200}`)
			return
		case "graph.microsoft.com":
			if a := r.Header.Get("Authorization"); a != "Bearer access-secret" && a != "Bearer new-secret" {
				t.Error("unexpected Graph credentials")
				w.WriteHeader(401)
				return
			}
		case "files.my.microsoftpersonalcontent.com":
			if r.Header.Get("Authorization") != "" {
				t.Error("token sent to signed download")
			}
		default:
			t.Error("unexpected outbound host")
			w.WriteHeader(403)
			return
		}
		const drive = "/v1.0/me/drive"
		switch r.URL.Path {
		case drive + "/root/children", drive + "/root:/MiCloud:/children":
			var folder state.M
			if r.Method != "POST" || json.NewDecoder(r.Body).Decode(&folder) != nil || folder["@microsoft.graph.conflictBehavior"] != "fail" {
				t.Error("unexpected folder write")
			}
			if folder["name"] == "MiCloud" {
				w.WriteHeader(409)
				return
			}
			if folder["name"] != "notes" {
				t.Error("unexpected folder")
			}
			files.Store("notes/", true)
			w.WriteHeader(201)
			return
		case drive:
			io.WriteString(w, `{"quota":{"total":1000,"used":100,"remaining":900}}`)
			return
		case drive + "/items/cloud-private-11/content":
			http.ServeContent(w, r, "video.mp4", time.Time{}, strings.NewReader("0123456789"))
			return
		case drive + "/items/cloud-private-11/thumbnails/0/medium/content":
			http.ServeContent(w, r, "preview.jpg", time.Time{}, strings.NewReader("preview"))
			return
		case drive + "/items/cloud-private-11/thumbnails/0/small/content",
			drive + "/items/cloud-private-11/thumbnails/0/large/content":
			http.ServeContent(w, r, "preview.jpg", time.Time{}, strings.NewReader(filepath.Base(filepath.Dir(r.URL.Path))))
			return
		}
		path := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, drive+"/root:/MiCloud/"), ":/content")
		if path == r.URL.Path {
			w.WriteHeader(404)
			return
		}
		binary := strings.HasPrefix(path, "blobs/") && path != "blobs/index.json"
		switch r.Method {
		case "PUT":
			if _, ok := files.Load("notes/"); !ok && strings.HasPrefix(path, "notes/") {
				w.WriteHeader(404)
				return
			}
			if binary {
				if r.Header.Get("If-None-Match") != "*" || r.URL.Query().Get("@microsoft.graph.conflictBehavior") != "fail" {
					t.Error("expected create-only write")
				}
				f, e := os.CreateTemp(dir, "blob")
				if e != nil {
					t.Error(e)
					w.WriteHeader(500)
					return
				}
				n, e := io.Copy(f, r.Body)
				f.Close()
				if e != nil || n != r.ContentLength {
					t.Error("incomplete cloud upload")
				}
				if _, loaded := files.LoadOrStore(path, f.Name()); loaded {
					w.WriteHeader(412)
					return
				}
			} else {
				data, e := io.ReadAll(r.Body)
				if e != nil || !json.Valid(data) {
					t.Error("invalid JSON document")
				}
				files.Store(path, string(data))
			}
			w.WriteHeader(201)
		case "GET":
			v, ok := files.Load(path)
			if !ok {
				w.WriteHeader(404)
				return
			}
			if !binary {
				io.WriteString(w, v.(string))
				return
			}
			if r.Host == "graph.microsoft.com" {
				w.Header().Set("Location", "https://files.my.microsoftpersonalcontent.com"+r.URL.Path+"?sig=private-signature")
				w.WriteHeader(302)
				return
			}
			f, e := os.Open(v.(string))
			if e != nil {
				t.Error(e)
				w.WriteHeader(500)
				return
			}
			defer f.Close()
			http.ServeContent(w, r, "blob", time.Time{}, f)
		default:
			t.Error("unexpected Graph method")
			w.WriteHeader(405)
		}
	}))
	dest, _ := url.Parse(base)
	return tokenExchange(func(req *http.Request) (*http.Response, error) {
		r := req.Clone(req.Context())
		r.Host = req.URL.Host
		r.URL.Scheme, r.URL.Host = dest.Scheme, dest.Host
		return client.Transport.RoundTrip(r)
	})
}

func setup(t *testing.T, configured bool) *fixture {
	t.Helper()
	f := &fixture{t: t, dir: t.TempDir(), challenge: make(chan string, 1)}
	cfg := config.Default(f.dir)
	var err error
	f.api, err = New(Options{Config: cfg, Logger: log.New(&f.logs, "", 0), Transport: fakeCloud(t, f.challenge)})
	if err != nil {
		t.Fatal(err)
	}
	f.api.rt.probe = func(ctx context.Context, hosts []string) []netdial.ProbeResult {
		var rows []netdial.ProbeResult
		for _, host := range hosts {
			rows = append(rows, netdial.ProbeResult{Host: host, OK: true, Mode: "direct", ConnectMs: 20, RecommendedChunkBytes: config.DefaultChunkBytes})
		}
		return rows
	}
	key, err := config.ReadPrivateFile(filepath.Join(f.dir, "local.key"), 256)
	if err != nil {
		t.Fatal(err)
	}
	f.key = strings.TrimSpace(string(key))
	t.Cleanup(func() {
		if err := f.api.Shutdown(context.Background()); err != nil {
			t.Error(err)
		}
		assertClean(t, f.logs.String(), f.key, "one-time-code", "demo-client", "private.mov", "voice-secret.m4a", "upload@example.org", "query-value", "upl_", "fid_")
	})
	f.base, f.client = testHTTP(t, f.api)
	if configured {
		f.importToken()
	}
	return f
}

func assertClean(t *testing.T, raw string, extra ...string) {
	t.Helper()
	for _, secret := range append(extra, "access-secret", "new-secret", "refresh-secret", "proxy-password", "private-signature", "cloud-private-11") {
		if strings.Contains(raw, secret) {
			t.Fatal("unexpected private value in response/log")
		}
	}
}

const imported = `{"access_token":"access-secret","refresh_token":"refresh-secret","expiry":"2099-01-01T00:00:00Z"}`

func (f *fixture) importToken() {
	f.t.Helper()
	f.post("/local/admin/oauth/import-rclone", state.M{"clientId": "demo-client", "tenant": "consumers", "tokenJson": imported}, 200)
}

func (f *fixture) do(req *http.Request, want int) (http.Header, []byte) {
	f.t.Helper()
	resp, err := f.client.Do(req)
	if err != nil {
		f.t.Fatal(err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		f.t.Fatal(err)
	}
	assertClean(f.t, string(data), f.key, "one-time-code")
	if resp.StatusCode != want {
		f.t.Fatalf("%s: status %d, want %d", routeLabel(req.URL.Path), resp.StatusCode, want)
	}
	return resp.Header, data
}
func (f *fixture) request(method, path string, body io.Reader) *http.Request {
	f.t.Helper()
	req, err := http.NewRequestWithContext(f.t.Context(), method, f.base+path, body)
	if err != nil {
		f.t.Fatal(err)
	}
	req.Header.Set(keyHeader, f.key)
	return req
}
func (f *fixture) json(req *http.Request, want int) state.M {
	f.t.Helper()
	h, data := f.do(req, want)
	if h.Get("Cache-Control") != "no-store" || h.Get("Content-Length") != fmt.Sprint(len(data)) {
		f.t.Fatal("missing no-store or fixed length")
	}
	var v state.M
	if json.Unmarshal(data, &v) != nil {
		f.t.Fatal("invalid JSON reply")
	}
	if want == 200 && req.URL.Path != "/health" && req.URL.Path != "/local/gallery/rollout" && req.URL.Path != "/local/native/status" && req.URL.Path != "/mic/gallery/v3/flush" {
		if v["result"] != "ok" || v["code"] != float64(0) || state.Map(v["data"]) == nil {
			f.t.Fatal("unexpected response envelope")
		}
		return state.Map(v["data"])
	}
	return v
}
func (f *fixture) get(path string) state.M {
	f.t.Helper()
	return f.json(f.request("GET", path, nil), 200)
}
func (f *fixture) post(path string, v state.M, want int) state.M {
	f.t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		f.t.Fatal(err)
	}
	req := f.request("POST", path, bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	return f.json(req, want)
}

func TestHTTPBoundary(t *testing.T) {
	f := setup(t, false)
	for _, path := range []string{"/health", "/status/dashboard", "/local/admin/status", "/kss/upload/secret", "/mic/note/v3/user/full", "/unknown"} {
		req := f.request("GET", path, nil)
		req.Header.Del(keyHeader)
		if path == "/health" {
			v := f.json(req, 200)
			if v["ok"] != true || v["version"] != Version || v["backend"] != "onedrive" || v["onedriveConfigured"] != false {
				t.Fatal("bad health projection")
			}
		} else {
			f.json(req, 401)
		}
	}
	for _, method := range []string{"HEAD", "POST"} {
		req := f.request(method, "/health", nil)
		req.Header.Del(keyHeader)
		f.do(req, 401)
	}
	req := f.request("GET", "/status/dashboard", nil)
	req.Header.Add(keyHeader, f.key)
	f.do(req, 401)
	req = httptest.NewRequest("GET", "/health", nil)
	req.RemoteAddr = "192.0.2.1:99"
	rec := httptest.NewRecorder()
	f.api.ServeHTTP(rec, req)
	if rec.Code != 403 {
		t.Fatal("non-loopback health accepted")
	}
	f.json(f.request("GET", "/bad/upload@example.org/private.mov?token=query-value", nil), 404)
	if f.get("/local/gallery/rollout")["mode"] != "off" {
		t.Fatal("unexpected rollout")
	}
}

func TestHTTPStatusAndRecords(t *testing.T) {
	f := setup(t, true)
	note := f.post("/mic/note/v3/user/note", state.M{"entry": state.M{"content": "first"}}, 200)
	id := state.Text(note["id"])
	if id == "" {
		t.Fatal("no note id")
	}
	f.post("/mic/note/v3/user/note/"+id, state.M{"entry": state.M{"content": "second", "tag": note["tag"]}}, 200)
	conflict := f.post("/mic/note/v3/user/full/"+id+"/delete", state.M{"tag": note["tag"]}, 409)
	if state.Map(conflict["data"])["conflict"] != true {
		t.Fatal("missing revision conflict")
	}
	const todo = "/mic/todo/v1/user/records"
	td := f.post(todo, state.M{"record": state.M{"type": "entity", "contentJson": state.M{"text": "one"}}}, 200)
	path := todo + "/" + state.Text(td["id"])
	f.post(path+"/update", state.M{"eTag": td["eTag"], "record": state.M{"label": "new"}}, 200)
	stale := f.post(path+"/delete", state.M{"eTag": td["eTag"]}, 409)
	if state.Map(stale["data"])["conflictType"] != "eTag" {
		t.Fatal("stale todo accepted")
	}
	files := state.Array(f.get("/mic/sfs/v2/user/ns/recorder/file")["files"])
	if len(files) != 1 || state.Map(files[0])["modify_time"] != float64(1700000000000) {
		t.Fatal("recorder timestamp is not numeric")
	}
	const status = "/mic/status/v2/user/"
	overview := f.get(status + "overview")
	parts := map[string]int64{}
	var total int64
	for _, it := range state.Array(overview["ItemInfoList"]) {
		row := state.Map(it)
		parts[state.Text(row["Name"])] = state.Int(row["Used"])
		total += state.Int(row["Used"])
	}
	if total != 100 || total != state.Int(overview["Used"]) || parts["GalleryImage"] != 30 || parts["Recorder"] != 15 {
		t.Fatal("bad usage breakdown", parts)
	}
	counts := state.Array(f.get(status + "records/detail")["countList"])
	if len(counts) != 3 || state.Map(counts[0])["mediaCount"] != "1" || state.Map(counts[0])["videoCount"] != "1" || state.Map(counts[1])["count"] != "1" || state.Map(counts[2])["count"] != "1" {
		t.Fatal("incorrect counts", counts)
	}
	counts = state.Array(f.get(status + "records/detail?types=" + url.QueryEscape(`["note"]`))["countList"])
	if len(counts) != 1 || state.Map(counts[0])["type"] != "note" {
		t.Fatal("type filter ignored")
	}
	d := f.get("/status/dashboard")
	if state.Int(state.Map(d["auth"])["ttlMs"]) <= 0 || state.Int(state.Map(d["quota"])["usedBytes"]) != 100 || state.Map(d["sync"])["mode"] != "off" || state.Int(state.Map(d["gallery"])["liveItems"]) != 2 || state.Map(state.Map(d["services"])["micloudd"])["version"] != Version {
		t.Fatal("incomplete dashboard")
	}
	raw, _ := json.Marshal(d)
	assertClean(t, string(raw), "private.mov", "voice-secret", "demo-client", f.dir, "consumers")
}

func TestHTTPAdmin(t *testing.T) {
	f := setup(t, false)
	f.importToken()
	check := func(source, access string) {
		t.Helper()
		data, err := config.ReadPrivateFile(filepath.Join(f.dir, "oauth.json"), 32<<10)
		var c auth.Credential
		if err != nil || json.Unmarshal(data, &c) != nil || c.Source != source || c.AccessToken != access || c.ClientID != "demo-client" {
			t.Fatal("bad private credentials")
		}
		if f.get("/health")["onedriveConfigured"] != true {
			t.Fatal("credentials not active")
		}
	}
	check(auth.SourceRcloneImport, "access-secret")
	f.post("/local/admin/oauth/import-rclone", state.M{"clientId": "demo-client", "tenant": "consumers", "remoteName": "cloud", "rcloneConf": "[cloud]\ntype = onedrive\ndrive_id = sensitive-id\ntoken = " + imported}, 200)
	check(auth.SourceRcloneImport, "access-secret")
	const pkce = "/local/admin/oauth/pkce/"
	start := f.post(pkce+"start", state.M{"clientId": "demo-client", "tenant": "consumers", "region": "global"}, 200)
	u, err := url.Parse(state.Text(start["authorizeUrl"]))
	if err != nil || u.Host != "login.microsoftonline.com" || u.Path != "/consumers/oauth2/v2.0/authorize" || u.Query().Get("code_challenge_method") != "S256" || u.Query().Get("state") != start["state"] || u.Query().Get("client_id") != "demo-client" || u.Query().Get("redirect_uri") == "" || state.Text(start["sessionId"]) == "" {
		t.Fatal("PKCE link")
	}
	end := state.M{"state": "wrong", "sessionId": start["sessionId"], "code": "one-time-code"}
	f.post(pkce+"finish", end, 400)
	end["state"] = start["state"]
	f.post(pkce+"finish", end, 200)
	if <-f.challenge != u.Query().Get("code_challenge") {
		t.Fatal("challenge mismatch")
	}
	check(auth.SourceAzurePKCE, "new-secret")
	f.post(pkce+"finish", end, 400)
	rows := state.Array(f.post("/local/admin/netprobe", state.M{}, 200)["results"])
	if len(rows) != 3 || state.Map(rows[0])["host"] != "login.microsoftonline.com" || state.Map(rows[1])["host"] != "graph.microsoft.com" || state.Map(rows[2])["host"] != "my.microsoftpersonalcontent.com" {
		t.Fatal("incorrect regional probes")
	}
	for _, v := range rows {
		for _, k := range []string{"host", "mode", "ok", "connectMs", "recommendedChunkBytes", "errorCode"} {
			if !state.Has(state.Map(v), k) {
				t.Fatal("probe missing", k)
			}
		}
	}
	before := f.api.rt.transport.active.Load()
	const dial = "/local/admin/netdial"
	for _, size := range []int{0, 123, 11 << 20, -1} {
		f.post(dial, state.M{"chunkBytes": size}, 400)
	}
	if before != f.api.rt.transport.active.Load() {
		t.Fatal("invalid settings applied")
	}
	const size = 2560 << 10
	f.post(dial, state.M{"chunkBytes": size, "dohUrl": "https://resolver.example/dns-query", "proxyUrl": "socks5://name:proxy-password@proxy.example:1080"}, 200)
	cfg, err := config.Load(filepath.Join(f.dir, "m2od-core.json"))
	if err != nil || cfg.NetDial.ChunkBytes != size || cfg.NetDial.ProxyURL == "" || before == f.api.rt.transport.active.Load() {
		t.Fatal("network update not live and persisted")
	}
	status := f.get("/local/admin/status")
	raw, _ := json.Marshal(status)
	assertClean(t, string(raw), "resolver.example", "proxy.example", "sensitive-id", "demo-client", f.dir)
	if status["version"] != Version || state.Map(status["auth"])["configured"] != true {
		t.Fatal("missing status")
	}
}

func TestHTTPRejectDuplicateParameters(t *testing.T) {
	f := setup(t, false)
	for _, tc := range []struct{ query, body, kind string }{
		{"", `{"entry":{"id":1,"\u0069d":2}}`, "application/json"},
		{"", `{"id":1,"id":2}`, "application/json"},
		{"?id=1&id=2", "{}", "application/json"},
		{"?id=1", `{"id":1}`, "application/json"},
		{"?id=1", "id=2", "application/x-www-form-urlencoded"},
		{"", "id=1&%69d=1", "application/x-www-form-urlencoded"},
		{"", "entry=" + url.QueryEscape(`{"id":1,"id":2}`), "application/x-www-form-urlencoded"},
	} {
		req := f.request("POST", "/mic/note/v3/user/note"+tc.query, strings.NewReader(tc.body))
		req.Header.Set("Content-Type", tc.kind)
		f.json(req, 400)
	}
}

func (f *fixture) checkSpan(path, span string, total int, expected string) {
	f.t.Helper()
	for _, method := range []string{"HEAD", "GET"} {
		req := f.request(method, path, nil)
		req.Header.Set("Range", "bytes="+span)
		h, data := f.do(req, 206)
		if h.Get("Content-Range") != fmt.Sprintf("bytes %s/%d", span, total) || h.Get("Content-Length") != fmt.Sprint(len(expected)) || method == "HEAD" && len(data) != 0 || method == "GET" && string(data) != expected {
			f.t.Fatal("invalid partial response", method, h)
		}
	}
}

func TestHTTPGalleryContent(t *testing.T) {
	f := setup(t, true)
	f.checkSpan("/cloudpier-content/11", "2-5", 10, "2345")
	f.checkSpan("/cloudpier-thumb/11", "1-3", 7, "rev")
	for size, want := range map[string]string{"small": "small", "medium": "preview", "large": "large", "../content": "preview"} {
		_, body := f.do(f.request("GET", "/cloudpier-thumb/11?size="+url.QueryEscape(size), nil), 200)
		if string(body) != want {
			t.Errorf("thumbnail %q = %q, want %q", size, body, want)
		}
	}
	f.json(f.request("GET", "/cloudpier-content/cloud-private-11", nil), 404)
}

type repeatingByte byte

func (c repeatingByte) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = byte(c)
	}
	return len(p), nil
}

func TestHTTPStreamingKSS(t *testing.T) {
	f := setup(t, true)
	const size = (9 << 20) + 123
	const files = "/mic/sfs/v2/user/ns/recorder/file"
	digest := sha1.New()
	io.CopyN(digest, repeatingByte('x'), size)
	sha := fmt.Sprintf("%x", digest.Sum(nil))
	session := f.post(files, state.M{"fileName": "private.mov", "size": size, "sha1": sha}, 200)
	id := state.Text(session["uploadId"])
	if id == "" {
		t.Fatal("missing upload session")
	}
	input, output := io.Pipe()
	// Stop mid-body. A buffering router cannot create a disk stage until EOF.
	stage := make(chan bool, 1)
	go func() {
		defer output.Close()
		_, err := io.CopyN(output, repeatingByte('x'), 1<<20)
		staged := false
		for i := 0; err == nil && i < 100; i++ {
			matches, _ := filepath.Glob(filepath.Join(f.dir, "staging", ".upload-*"))
			if len(matches) == 1 {
				if st, e := os.Stat(matches[0]); e == nil && st.Size() > 0 {
					staged = true
					break
				}
			}
			time.Sleep(5 * time.Millisecond)
		}
		if staged {
			// Network changes must not wait on, or discard, an active upload.
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			req, _ := http.NewRequestWithContext(ctx, "POST", f.base+"/local/admin/netdial", strings.NewReader(`{"chunkBytes":2621440}`))
			req.Header.Set(keyHeader, f.key)
			req.Header.Set("Content-Type", "application/json")
			res, err := f.client.Do(req)
			if err != nil {
				t.Error(err)
			} else {
				res.Body.Close()
				if res.StatusCode != 200 {
					t.Error("netdial blocked during upload")
				}
			}
			cancel()
		}
		stage <- staged
		io.CopyN(output, repeatingByte('x'), size-(1<<20))
	}()
	req := f.request("PUT", "/kss/upload/"+id, input)
	req.ContentLength = size
	req.Header.Set("Content-Type", "application/octet-stream")
	receipt := f.json(req, 200)
	if !<-stage || receipt["sha1"] != sha || state.Int(receipt["size"]) != size {
		t.Fatal("body was not staged and verified")
	}
	if matches, _ := filepath.Glob(filepath.Join(f.dir, "staging", ".upload-*")); len(matches) != 0 {
		t.Fatal("leftover stage")
	}
	commit := f.post(files+"/storage", state.M{"uploadId": id, "kss": state.M{"file_meta": id, "commit_metas": []string{state.Text(receipt["commitMeta"])}}}, 200)
	if _, ok := state.Map(commit["content"])["modify_time"].(float64); !ok {
		t.Fatal("commit timestamp must be numeric")
	}
	path := "/kss/download/fid_" + sha[:24]
	f.checkSpan(path, "7-13", size, "xxxxxxx")
	req = f.request("GET", path, nil)
	req.Header.Set("Range", "bytes=99999999-")
	f.json(req, 416)
}

func TestHTTPNoteMedia(t *testing.T) {
	f := setup(t, false)
	const payload = "media"
	sha := fmt.Sprintf("%x", sha1.Sum([]byte(payload)))
	const media = "/local/note-media/"
	grant, err := json.Marshal(state.M{"expiresAt": time.Now().Add(time.Minute).UnixMilli(), "items": []state.M{{"type": "note_rec", "sha1": sha, "size": len(payload)}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := config.WritePrivateFile(filepath.Join(f.dir, "note-media-window.json"), grant); err != nil {
		t.Fatal(err)
	}
	f.importToken()
	form := func(path string, p url.Values) state.M {
		t.Helper()
		req := f.request("POST", media+path, strings.NewReader(p.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded; charset=UTF-8")
		return f.json(req, 200)
	}
	request := form("request", url.Values{"type": {"note_rec"}, "sha1": {sha}, "size": {"5"}})
	id := state.Text(request["uploadId"])
	upload := "/kss/upload/" + id
	status := f.get("/local/native/status")
	if status["audioActive"] != true || status["imageActive"] != false || status["sessions"] != float64(1) {
		t.Fatalf("native media grant and session: %v", status)
	}
	if request["uploadUrl"] != "http://"+config.DefaultListenAddr+upload {
		t.Fatal("unexpected upload origin")
	}
	f.json(f.request("PUT", upload, strings.NewReader("short!")), 409)
	receipt := f.json(f.request("POST", upload, strings.NewReader(payload)), 200)
	file := form("commit", url.Values{"type": {"note_rec"}, "uploadId": {id}, "commitMeta": {state.Text(receipt["commitMeta"])}})
	if file["fileId"] != "nm_r_"+sha {
		t.Fatal("unexpected attachment id")
	}
	storage := f.get(media + "storage?type=note_rec&fileId=nm_r_" + sha)
	path := "/kss/download/fid_" + sha[:24]
	if storage["downloadUrl"] != "http://"+config.DefaultListenAddr+path {
		t.Fatal("invalid download origin")
	}
	_, data := f.do(f.request("GET", path, nil), 200)
	if err := os.Remove(filepath.Join(f.dir, "note-media-window.json")); err != nil {
		t.Fatal(err)
	}
	status = f.get("/local/native/status")
	if status["audioActive"] != false || status["sessions"] != float64(0) {
		t.Fatalf("revoked grant or completed session still active: %v", status)
	}
	if string(data) != payload {
		t.Fatal("media changed")
	}
}
