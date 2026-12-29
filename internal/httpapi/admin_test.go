package httpapi

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/huali/m2od/internal/config"
	"github.com/huali/m2od/internal/protocol/micloudsync/state"
)

type tokenExchange func(*http.Request) (*http.Response, error)

func (f tokenExchange) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestPKCEExpiryAndRegionSwitch(t *testing.T) {
	cfg := config.Default(t.TempDir())
	path := filepath.Join(cfg.DataDir, "m2od-core.json")
	failed := true
	calls := 0
	exchange := tokenExchange(func(req *http.Request) (*http.Response, error) {
		calls++
		defer req.Body.Close()
		if req.URL.String() != "https://login.chinacloudapi.cn/tenant/oauth2/v2.0/token" {
			t.Fatal("wrong regional token endpoint")
		}
		status, body := 200, `{"access_token":"new-account","expires_in":3600}`
		if failed {
			status, body = 400, `{"error":"sensitive-upstream-error"}`
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	r, err := newRuntime(cfg, path, exchange)
	if err != nil {
		t.Fatal(err)
	}
	defer r.close()
	if err := r.persist(cfg); err != nil {
		t.Fatal(err)
	}
	if r.importRclone(state.M{"clientId": "old-client", "tokenJson": `{"access_token":"old-account","expiry":"2099-01-01T00:00:00Z"}`}).StatusCode != 200 {
		t.Fatal("initial account")
	}
	original := r.provider
	server := &Server{rt: r, ctx: r.ctx}
	finish := func(p state.M) state.Response { return server.finishOAuth(t.Context(), p, false) }
	start := func() state.M {
		t.Helper()
		begin := r.startPKCE(state.M{"region": "21vianet", "tenant": "tenant", "clientId": "other-client"})
		data := state.Map(begin.Body["data"])
		u, err := url.Parse(state.Text(data["authorizeUrl"]))
		if err != nil || u.Host != "login.chinacloudapi.cn" || u.Query().Get("state") != data["state"] {
			t.Fatal("wrong regional authorization URL")
		}
		return state.M{"state": data["state"], "sessionId": data["sessionId"], "code": "auth-code"}
	}
	expired := start()
	id := state.Text(expired["sessionId"])
	session := r.sessions[id]
	session.expires = time.Now().Add(-time.Second)
	r.sessions[id] = session
	if finish(expired).StatusCode != 400 || len(r.sessions) != 0 || calls != 0 {
		t.Fatal("expired session must be removed without contacting the token endpoint")
	}

	reply := finish(start())
	raw, _ := json.Marshal(reply.Body)
	if reply.StatusCode != 502 || bytes.Contains(raw, []byte("sensitive-upstream-error")) || calls != 1 {
		t.Fatal("expected sanitized failure")
	}
	checkAccount := func(region, account string, sameProvider bool) {
		t.Helper()
		saved, err := config.Load(path)
		if err != nil || saved.Region != region || r.region.Name != region || (original == r.provider) != sameProvider {
			t.Fatal("provider and persistent profile differ")
		}
		if err := r.auth.Load(); err != nil {
			t.Fatal("unreadable OAuth store")
		}
		if token, err := r.auth.AccessToken(t.Context()); err != nil || token != account {
			t.Fatal("wrong account")
		}
	}
	checkAccount("global", "old-account", true)
	failed = false
	if finish(start()).StatusCode != 200 || calls != 2 || len(r.sessions) != 0 {
		t.Fatal("region change")
	}
	checkAccount("21vianet", "new-account", false)
}

func TestAdminRejectsAmbiguousTokenAndFailedNetworkSave(t *testing.T) {
	cfg := config.Default(t.TempDir())
	cfg.NetDial.ProxyURL = "https://user:proxy-secret@proxy.invalid:443"
	cfg.NetDial.DoHURL = "https://dns.invalid/query?key=dns-secret"
	// A directory at the destination forces the final atomic rename to fail.
	path := filepath.Join(cfg.DataDir, "m2od-core.json")
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	r, err := newRuntime(cfg, path, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer r.close()

	const token = `{"access_token":"private","access_\u0074oken":"ambiguous"}`
	for _, p := range []state.M{
		{"clientId": "client", "tokenJson": token},
		{"clientId": "client", "remoteName": "od", "rcloneConf": "[od]\ntype = onedrive\ntoken = " + token},
	} {
		if r.importRclone(p).StatusCode != 400 || r.auth.Summary()["configured"] != false {
			t.Fatal("ambiguous import accepted")
		}
	}

	before := r.transport.active.Load()
	reply := r.updateNetwork(state.M{"chunkBytes": json.Number("2621440"), "proxyUrl": "", "dohUrl": ""})
	if reply.StatusCode != 500 || r.transport.active.Load() != before || r.cfg.NetDial.ProxyURL != cfg.NetDial.ProxyURL || r.chunkBytes.Load() != cfg.NetDial.ChunkBytes {
		t.Fatal("network change took effect despite failed persistence")
	}
	status := r.admin(t.Context(), "GET", "/local/admin/status", nil)
	raw, err := json.Marshal(status.Body)
	if err != nil || status.StatusCode != 200 || bytes.Contains(raw, []byte("secret")) || bytes.Contains(raw, []byte(".invalid")) {
		t.Fatal("admin status exposed network settings")
	}
}
