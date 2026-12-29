package auth

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestParseRcloneConfRequiresClientID(t *testing.T) {
	conf := []byte(`
[od]
type = onedrive
token = {"access_token":"a1","refresh_token":"r1","token_type":"Bearer","expiry":"2099-01-01T00:00:00Z"}
drive_id = drv1
drive_type = personal
`)
	if _, err := ParseRcloneConfSection(conf, "od", "", "https://login.microsoftonline.com"); err == nil {
		t.Fatal("expected error when no client_id provided")
	}
	cred, err := ParseRcloneConfSection(conf, "od", "user-client-id", "https://login.microsoftonline.com")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cred.ClientID != "user-client-id" || cred.DriveID != "drv1" || cred.Source != SourceRcloneImport {
		t.Fatalf("unexpected cred: %+v", cred.Redacted())
	}
	if strings.Contains(cred.String(), "a1") || strings.Contains(cred.String(), "r1") {
		t.Fatal("String() leaked secret token")
	}
}

type tokenTransport func(*http.Request) (*http.Response, error)

func (f tokenTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestStoreSingleFlightRefreshAndPersistence(t *testing.T) {
	var hits atomic.Int32
	client := &http.Client{Transport: tokenTransport(func(r *http.Request) (*http.Response, error) {
		defer r.Body.Close()
		w := httptest.NewRecorder()
		hits.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "fresh-tok",
			"refresh_token": "fresh-ref",
			"token_type":    "Bearer",
			"expires_in":    3600,
		})
		return w.Result(), nil
	})}

	dir := t.TempDir()
	path := filepath.Join(dir, "oauth.json")
	st := NewStore(path, client)
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	st.SetClock(func() time.Time { return now })

	if err := st.Save(Credential{
		Source:        SourceAzurePKCE,
		ClientID:      "cid",
		Tenant:        "consumers",
		TokenEndpoint: "https://issuer.test/token",
		AccessToken:   "expiring",
		RefreshToken:  "old-ref",
		Expiry:        now.Add(2 * time.Minute),
	}); err != nil {
		t.Fatal(err)
	}
	tok, err := st.AccessToken(context.Background())
	if err != nil || tok != "fresh-tok" {
		t.Fatalf("got tok=%q err=%v", tok, err)
	}
	tok2, err := st.AccessToken(context.Background())
	if err != nil || tok2 != "fresh-tok" || hits.Load() != 1 {
		t.Fatalf("expected cached token (hits=1), got hits=%d err=%v", hits.Load(), err)
	}
	reloaded := NewStore(path, client)
	reloaded.SetClock(func() time.Time { return now })
	if err := reloaded.Load(); err != nil {
		t.Fatal(err)
	}
	if tok3, err := reloaded.AccessToken(context.Background()); err != nil || tok3 != "fresh-tok" || hits.Load() != 1 {
		t.Fatalf("reloaded store did not persist refreshed token: tok=%q hits=%d err=%v", tok3, hits.Load(), err)
	}
}

func TestLocalKeyCreateAndConstantTimeMatch(t *testing.T) {
	p := filepath.Join(t.TempDir(), "local.key")
	k1, err := LoadOrCreateLocalKey(p)
	if err != nil || len(k1) != 64 {
		t.Fatalf("unexpected key: len=%d err=%v", len(k1), err)
	}
	k2, err := LoadOrCreateLocalKey(p)
	if err != nil || k1 != k2 {
		t.Fatalf("key rotated unexpectedly")
	}
	if !MatchLocalKey(k1, k2) || MatchLocalKey(k1, k1+"x") || MatchLocalKey("", k1) {
		t.Fatal("MatchLocalKey mismatch")
	}
}
