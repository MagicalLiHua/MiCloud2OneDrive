package auth

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestStartDeviceCodeDefaultsAndRedaction(t *testing.T) {
	var gotPath, gotContentType, gotClientID, gotScope string
	srv := deviceServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotContentType = r.Header.Get("Content-Type")
		if err := r.ParseForm(); err != nil {
			t.Errorf("ParseForm: %v", err)
		}
		gotClientID = r.PostForm.Get("client_id")
		gotScope = r.PostForm.Get("scope")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"device_code":      "super-secret-device-code",
			"user_code":        "ABCD-EFGH",
			"verification_uri": "https://microsoft.com/devicelogin",
			"expires_in":       0,
			"interval":         0,
			"message":          "Enter ABCD-EFGH to sign in.",
		})
	}))
	defer srv.Close()

	resp, err := StartDeviceCode(context.Background(), srv.Client(), srv.URL+"/", "", " my-client-id ", "")
	if err != nil {
		t.Fatalf("StartDeviceCode: %v", err)
	}
	if gotPath != "/consumers/oauth2/v2.0/devicecode" {
		t.Fatalf("path = %q", gotPath)
	}
	if gotContentType != "application/x-www-form-urlencoded" {
		t.Fatalf("content-type = %q", gotContentType)
	}
	if gotClientID != "my-client-id" || gotScope != DefaultScope {
		t.Fatalf("form client_id=%q scope=%q", gotClientID, gotScope)
	}
	if resp.DeviceCode != "super-secret-device-code" || resp.UserCode != "ABCD-EFGH" {
		t.Fatalf("unexpected codes: %+v", resp.Redacted())
	}
	if resp.VerificationURI != "https://microsoft.com/devicelogin" {
		t.Fatalf("verificationUri = %q", resp.VerificationURI)
	}
	if resp.Interval != 5 || resp.ExpiresIn != 900 {
		t.Fatalf("defaults interval=%d expiresIn=%d, want 5/900", resp.Interval, resp.ExpiresIn)
	}
	if resp.Tenant != "consumers" || resp.ClientID != "my-client-id" || resp.AuthBase != srv.URL {
		t.Fatalf("metadata mismatch: %+v", resp.Redacted())
	}

	if strings.Contains(resp.String(), "super-secret-device-code") {
		t.Fatal("String() leaked DeviceCode")
	}
	redactedJSON, err := json.Marshal(resp.Redacted())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(redactedJSON), "super-secret-device-code") {
		t.Fatal("Redacted() leaked DeviceCode")
	}
	rawJSON, err := json.Marshal(resp)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(rawJSON), "super-secret-device-code") {
		t.Fatal("json.Marshal leaked DeviceCode")
	}
}

func TestStartDeviceCodeIntervalClampAndValidation(t *testing.T) {
	for _, tc := range []struct {
		name         string
		rawInterval  int
		wantInterval int
		verifyURI    string
		wantErr      bool
	}{
		{"negative defaults to 5", -3, 5, "https://login.example.com/device", false},
		{"min kept", 1, 1, "http://127.0.0.1:8080/device", false},
		{"mid kept", 15, 15, "http://localhost:8080/device", false},
		{"over 60 clamped", 120, 60, "http://[::1]:8080/device", false},
		{"non-https verify uri", 5, 0, "http://example.com/device", true},
		{"fragment verify uri", 5, 0, "https://example.com/device#frag", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := deviceServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"device_code":      "dc",
					"user_code":        "UC",
					"verification_uri": tc.verifyURI,
					"expires_in":       600,
					"interval":         tc.rawInterval,
				})
			}))
			defer srv.Close()

			resp, err := StartDeviceCode(context.Background(), srv.Client(), srv.URL, "common", "cid", "openid")
			if tc.wantErr {
				if err == nil {
					t.Fatal("expected error")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if resp.Interval != tc.wantInterval || resp.ExpiresIn != 600 {
				t.Fatalf("interval=%d expiresIn=%d, want %d/600", resp.Interval, resp.ExpiresIn, tc.wantInterval)
			}
		})
	}
}

func TestStartDeviceCodeRejectionsAndSanitization(t *testing.T) {
	if _, err := StartDeviceCode(context.Background(), nil, "https://login.microsoftonline.com", "consumers", "  ", ""); err == nil {
		t.Fatal("expected error for empty clientID")
	}
	for _, base := range []string{
		"",
		"http://login.microsoftonline.com",
		"http://192.168.1.10:8080",
		"ftp://login.microsoftonline.com",
		"https://user@login.microsoftonline.com",
		"https://login.microsoftonline.com?x=1",
		"https://login.microsoftonline.com#frag",
		"https://login.microsoftonline.com#",
	} {
		if _, err := StartDeviceCode(context.Background(), nil, base, "consumers", "cid", ""); err == nil {
			t.Errorf("expected non-HTTPS/invalid authBase rejection for %q", base)
		}
	}

	// Ensure server body/secrets are never echoed on errors or missing fields.
	t.Run("error body sanitized", func(t *testing.T) {
		srv := deviceServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"invalid client secret-leak","error_description":"raw-secret-desc"}`))
		}))
		defer srv.Close()

		_, err := StartDeviceCode(context.Background(), srv.Client(), srv.URL, "consumers", "cid", "")
		if err == nil {
			t.Fatal("expected error")
		}
		if strings.Contains(err.Error(), "secret-leak") || strings.Contains(err.Error(), "raw-secret-desc") {
			t.Fatalf("error leaked raw response body: %v", err)
		}
	})

	t.Run("oversized body rejected", func(t *testing.T) {
		srv := deviceServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"device_code":"dc","user_code":"uc","verification_uri":"https://a.test","message":"` + strings.Repeat("x", 65<<10) + `"}`))
		}))
		defer srv.Close()

		if _, err := StartDeviceCode(context.Background(), srv.Client(), srv.URL, "consumers", "cid", ""); err == nil {
			t.Fatal("expected oversized response rejection")
		}
	})

	t.Run("missing fields rejected", func(t *testing.T) {
		for _, payload := range []string{
			`{"user_code":"uc","verification_uri":"https://a.test"}`,
			`{"device_code":"dc","verification_uri":"https://a.test"}`,
			`{"device_code":"dc","user_code":"uc"}`,
			`not-json-secret`,
		} {
			srv := deviceServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(payload))
			}))
			_, err := StartDeviceCode(context.Background(), srv.Client(), srv.URL, "consumers", "cid", "")
			srv.Close()
			if err == nil {
				t.Errorf("expected error for payload %s", payload)
			}
			if strings.Contains(err.Error(), "not-json-secret") {
				t.Errorf("error leaked raw body: %v", err)
			}
		}
	})
}

func TestPollDeviceCodeStatesAndPersistence(t *testing.T) {
	now := time.Date(2026, 12, 29, 14, 0, 0, 0, time.UTC)

	t.Run("pending", func(t *testing.T) {
		var gotGrant, gotClientID, gotDeviceCode, gotPath string
		srv := deviceServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotPath = r.URL.Path
			_ = r.ParseForm()
			gotGrant = r.PostForm.Get("grant_type")
			gotClientID = r.PostForm.Get("client_id")
			gotDeviceCode = r.PostForm.Get("device_code")
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": "authorization_pending"})
		}))
		defer srv.Close()

		st := NewStore(filepath.Join(t.TempDir(), "oauth.json"), srv.Client())
		cred, pending, slowDown, err := st.PollDeviceCode(context.Background(), srv.URL, "", "cid", "dev-1")
		if err != nil || !pending || slowDown || cred.AccessToken != "" {
			t.Fatalf("got cred=%+v pending=%v slowDown=%v err=%v", cred.Redacted(), pending, slowDown, err)
		}
		if gotPath != "/consumers/oauth2/v2.0/token" ||
			gotGrant != "urn:ietf:params:oauth:grant-type:device_code" ||
			gotClientID != "cid" || gotDeviceCode != "dev-1" {
			t.Fatalf("unexpected request: path=%q grant=%q cid=%q dc=%q", gotPath, gotGrant, gotClientID, gotDeviceCode)
		}
	})

	t.Run("slow_down", func(t *testing.T) {
		srv := deviceServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": "slow_down"})
		}))
		defer srv.Close()

		st := NewStore(filepath.Join(t.TempDir(), "oauth.json"), srv.Client())
		_, pending, slowDown, err := st.PollDeviceCode(context.Background(), srv.URL, "consumers", "cid", "dev-1")
		if err != nil || !pending || !slowDown {
			t.Fatalf("got pending=%v slowDown=%v err=%v, want true/true/nil", pending, slowDown, err)
		}
	})

	for _, code := range []string{"authorization_declined", "expired_token", "bad_verification_code"} {
		t.Run(code, func(t *testing.T) {
			srv := deviceServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"error":             code,
					"error_description": "secret-do-not-leak",
				})
			}))
			defer srv.Close()

			st := NewStore(filepath.Join(t.TempDir(), "oauth.json"), srv.Client())
			_, pending, slowDown, err := st.PollDeviceCode(context.Background(), srv.URL, "consumers", "cid", "dev-1")
			if pending || slowDown || err == nil {
				t.Fatalf("got pending=%v slowDown=%v err=%v", pending, slowDown, err)
			}
			if !strings.Contains(err.Error(), code) {
				t.Fatalf("error %q missing code %q", err.Error(), code)
			}
			if strings.Contains(err.Error(), "secret-do-not-leak") {
				t.Fatalf("error leaked description: %v", err)
			}
		})
	}

	t.Run("success persists 0600", func(t *testing.T) {
		srv := deviceServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "access-xyz",
				"refresh_token": "refresh-xyz",
				"token_type":    "Bearer",
				"expires_in":    1800,
				"scope":         DefaultScope,
			})
		}))
		defer srv.Close()

		path := filepath.Join(t.TempDir(), "oauth.json")
		st := NewStore(path, srv.Client())
		st.SetClock(func() time.Time { return now })

		cred, pending, slowDown, err := st.PollDeviceCode(context.Background(), srv.URL, "common", "cid", "dev-1")
		if err != nil || pending || slowDown {
			t.Fatalf("got pending=%v slowDown=%v err=%v", pending, slowDown, err)
		}
		if cred.Source != SourceAzureDevice || cred.AccessToken != "access-xyz" || cred.RefreshToken != "refresh-xyz" ||
			cred.ClientID != "cid" || cred.Tenant != "common" || cred.TokenEndpoint != srv.URL+"/common/oauth2/v2.0/token" ||
			!cred.Expiry.Equal(now.Add(1800*time.Second)) {
			t.Fatalf("unexpected credential: %+v", cred.Redacted())
		}

		info, err := os.Lstat(path)
		if err != nil {
			t.Fatal(err)
		}
		if !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
			t.Fatalf("expected regular 0600 file, got %v", info.Mode())
		}

		reloaded := NewStore(path, srv.Client())
		reloaded.SetClock(func() time.Time { return now })
		if err := reloaded.Load(); err != nil {
			t.Fatalf("Load: %v", err)
		}
		tok, err := reloaded.AccessToken(context.Background())
		if err != nil || tok != "access-xyz" {
			t.Fatalf("reloaded AccessToken = %q, %v", tok, err)
		}
		if got := reloaded.Summary()["source"]; got != SourceAzureDevice {
			t.Fatalf("reloaded source = %v, want %s", got, SourceAzureDevice)
		}
	})

	t.Run("non-https authBase rejected", func(t *testing.T) {
		st := NewStore(filepath.Join(t.TempDir(), "oauth.json"), nil)
		if _, _, _, err := st.PollDeviceCode(context.Background(), "http://login.microsoftonline.com", "consumers", "cid", "dev-1"); err == nil {
			t.Fatal("expected error for non-HTTPS authBase")
		}
		if _, _, _, err := st.PollDeviceCode(context.Background(), "https://login.microsoftonline.com", "consumers", "", "dev-1"); err == nil {
			t.Fatal("expected error for empty clientID")
		}
		if _, _, _, err := st.PollDeviceCode(context.Background(), "https://login.microsoftonline.com", "consumers", "cid", " "); err == nil {
			t.Fatal("expected error for empty deviceCode")
		}
	})

	t.Run("http 200 without access_token fails closed", func(t *testing.T) {
		srv := deviceServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = fmt.Fprint(w, `{"token_type":"Bearer"}`)
		}))
		defer srv.Close()

		st := NewStore(filepath.Join(t.TempDir(), "oauth.json"), srv.Client())
		if _, pending, slowDown, err := st.PollDeviceCode(context.Background(), srv.URL, "consumers", "cid", "dev-1"); err == nil || pending || slowDown {
			t.Fatalf("expected error, got pending=%v slowDown=%v err=%v", pending, slowDown, err)
		}
	})
}

// Device flow tests only need form parsing and HTTP responses. Keep the
// issuer in-process even on hosts that cannot bind loopback sockets.
type deviceIssuer struct {
	URL     string
	handler http.Handler
}

func deviceServer(h http.Handler) *deviceIssuer { return &deviceIssuer{"http://127.0.0.1:12345", h} }
func (s *deviceIssuer) Client() *http.Client {
	return &http.Client{Transport: tokenTransport(func(r *http.Request) (*http.Response, error) {
		defer r.Body.Close()
		w := httptest.NewRecorder()
		s.handler.ServeHTTP(w, r)
		return w.Result(), nil
	})}
}
func (*deviceIssuer) Close() {}
