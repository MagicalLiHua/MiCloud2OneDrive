package httpapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/huali/m2od/internal/config"
	"github.com/huali/m2od/internal/protocol/micloudsync/state"
)

func TestAdminDeviceCodeWebDAVAndCache(t *testing.T) {
	var polls atomic.Int32
	oauthHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/consumers/oauth2/v2.0/devicecode":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"device_code":      "secret-device-code-value",
				"user_code":        "ABCD-EFGH",
				"verification_uri": "https://www.microsoft.com/link",
				"expires_in":       600,
				"interval":         5,
			})
		case "/consumers/oauth2/v2.0/token":
			n := polls.Add(1)
			if n == 1 {
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": "authorization_pending"})
				return
			}
			if n == 2 {
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": "slow_down"})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "dc-access-token",
				"refresh_token": "dc-refresh-token",
				"token_type":    "Bearer",
				"expires_in":    3600,
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	f := setup(t, false)
	f.api.rt.transport.override = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if strings.HasPrefix(req.URL.Path, "/consumers/oauth2/") {
			rec := httptest.NewRecorder()
			oauthHandler.ServeHTTP(rec, req)
			return rec.Result(), nil
		}
		return &http.Response{StatusCode: http.StatusNotFound, Header: make(http.Header), Body: http.NoBody}, nil
	})

	// 1. Device Code start & poll lifecycle (never leaks device_code).
	start := f.post("/local/admin/oauth/device/start", state.M{
		"clientId": "demo-client-id",
		"tenant":   "consumers",
		"region":   "global",
	}, 200)
	rawStart, _ := json.Marshal(start)
	if strings.Contains(string(rawStart), "secret-device-code-value") {
		t.Fatalf("leaked device_code in response: %s", rawStart)
	}
	if start["userCode"] != "ABCD-EFGH" || start["verificationUri"] != "https://www.microsoft.com/link" {
		t.Fatalf("unexpected start payload: %+v", start)
	}
	sid := start["sessionId"].(string)

	// Poll 1: pending
	p1 := f.post("/local/admin/oauth/device/poll", state.M{"sessionId": sid}, 200)
	if p1["status"] != "pending" || p1["configured"] != false {
		t.Fatalf("expected pending, got %+v", p1)
	}
	// Poll 2: slow_down
	p2 := f.post("/local/admin/oauth/device/poll", state.M{"sessionId": sid}, 200)
	if p2["status"] != "slow_down" || p2["configured"] != false {
		t.Fatalf("expected slow_down, got %+v", p2)
	}
	// Poll 3: authorized
	p3 := f.post("/local/admin/oauth/device/poll", state.M{"sessionId": sid}, 200)
	if p3["status"] != "authorized" || p3["configured"] != true {
		t.Fatalf("expected authorized, got %+v", p3)
	}

	// 2. Switch to WebDAV and confirm password never appears in status.
	f.post("/local/admin/provider/webdav", state.M{
		"endpoint":   "https://dav.example/remote.php/dav/files/user",
		"username":   "demo-user",
		"password":   "super-secret-dav-pass",
		"rootPath":   "MiCloud",
		"quotaBytes": 1000000,
	}, 200)
	st := f.get("/local/admin/status")
	rawSt, _ := json.Marshal(st)
	if strings.Contains(string(rawSt), "super-secret-dav-pass") || strings.Contains(string(rawSt), "dav.example") {
		t.Fatalf("leaked WebDAV secret/endpoint in status: %s", rawSt)
	}
	if st["provider"] != "webdav" || state.Map(st["webdav"])["configured"] != true || state.Map(st["webdav"])["hasPassword"] != true {
		t.Fatalf("unexpected webdav status: %+v", st)
	}

	// Switch back to OneDrive.
	back := f.post("/local/admin/provider/onedrive", state.M{}, 200)
	if back["provider"] != "onedrive" || back["configured"] != true {
		t.Fatalf("unexpected switch back response: %+v", back)
	}

	// 3. Cache clear & cacheMaxBytes hot-update.
	f.post("/local/admin/netdial", state.M{
		"chunkBytes":    2560 << 10,
		"cacheMaxBytes": 100 << 20,
	}, 200)
	cfg, err := config.Load(filepath.Join(f.dir, "m2od-core.json"))
	if err != nil || cfg.NetDial.CacheMaxBytes != 100<<20 {
		t.Fatalf("cacheMaxBytes not persisted: %+v err=%v", cfg.NetDial, err)
	}
	clr := f.post("/local/admin/cache/clear", state.M{}, 200)
	if clr["cleared"] != true || clr["bytes"] != float64(0) {
		t.Fatalf("unexpected cache clear response: %+v", clr)
	}
}

func TestOAuthCompletionDuringNetworkCommit(t *testing.T) {
	for _, flow := range []string{"pkce", "device"} {
		t.Run(flow, func(t *testing.T) {
			s := setup(t, false).api
			var exchanges atomic.Int32
			entered, release := make(chan struct{}), make(chan struct{})
			s.rt.transport.override = rtFunc(func(req *http.Request) (*http.Response, error) {
				switch {
				case strings.HasSuffix(req.URL.Path, "/devicecode"):
					return mockHTTPResp(200, nil, []byte(`{"device_code":"device","user_code":"ABCD-EFGH","verification_uri":"https://www.microsoft.com/link","expires_in":600,"interval":5}`)), nil
				case strings.HasSuffix(req.URL.Path, "/token"):
					if exchanges.Add(1) != 1 {
						return mockHTTPResp(400, nil, []byte(`{"error":"invalid_grant"}`)), nil
					}
					close(entered)
					select {
					case <-release:
					case <-req.Context().Done():
						return nil, req.Context().Err()
					}
					return mockHTTPResp(200, nil, []byte(`{"access_token":"test-access","expires_in":3600}`)), nil
				default:
					return mockHTTPResp(404, nil, nil), nil
				}
			})
			post := func(path string, p state.M) state.Response {
				return s.serveAdmin(t.Context(), "POST", "/local/admin/"+path, p)
			}
			begin := post("oauth/"+flow+"/start", state.M{"clientId": "test-client"})
			if begin.StatusCode != 200 {
				t.Fatal(begin)
			}
			data := state.Map(begin.Body["data"])
			path := "oauth/device/poll"
			params := state.M{"sessionId": data["sessionId"]}
			if flow == "pkce" {
				path = "oauth/pkce/finish"
				params["code"], params["state"] = "test-code", data["state"]
			}
			done := make(chan state.Response, 1)
			go func() { done <- post(path, params) }()
			select {
			case <-entered:
			case res := <-done:
				t.Fatalf("exchange did not start: %v", res)
			case <-time.After(3 * time.Second):
				t.Fatal("issuer not contacted")
			}
			duplicate := post(path, params)
			network := post("netdial", state.M{"chunkBytes": json.Number("2621440"), "cacheMaxBytes": json.Number("0")})
			close(release)
			result := <-done
			retry := state.Map(duplicate.Body["data"])
			if duplicate.StatusCode != 200 || retry["status"] != "pending" || retry["retryable"] != true || exchanges.Load() != 1 {
				t.Fatalf("duplicate: %v, exchanges=%d", duplicate, exchanges.Load())
			}
			if network.StatusCode != 200 || !s.rt.cfg.NetDial.DisableMediaCache {
				t.Fatalf("network commit lost: %v", network)
			}
			if result.StatusCode != 200 || state.Map(result.Body["data"])["status"] != "authorized" || !s.rt.providerConfigured() {
				t.Fatalf("one-time completion lost: %v", result)
			}
		})
	}
}
