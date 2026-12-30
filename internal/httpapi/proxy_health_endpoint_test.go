package httpapi

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/huali/m2od/internal/protocol/micloudsync/state"
)

func TestProxyHealthAdminEndpoint(t *testing.T) {
	f := setup(t, false)
	f.post("/local/admin/proxy/health", state.M{"url": "https://evil.example"}, 400)
	res := f.post("/local/admin/proxy/health", state.M{}, 200)
	raw, err := json.Marshal(res)
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	if !strings.Contains(text, `"status":"unconfigured"`) || !strings.Contains(text, `"errorCode":"missing_proxy"`) {
		t.Fatalf("unexpected proxy health response: %s", text)
	}
	if strings.Contains(text, "127.0.0.1") || strings.Contains(text, "://") {
		t.Fatalf("proxy health leaked endpoint text: %s", text)
	}
}
