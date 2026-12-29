package httpapi

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/huali/m2od/internal/config"
	"github.com/huali/m2od/internal/netdial"
	"github.com/huali/m2od/internal/protocol/micloudsync/state"
)

func TestAdminNetDialPresetConcurrencyAndOptimizeValidation(t *testing.T) {
	f := setup(t, false)

	// Hot-reload DoH preset + downloadConcurrency + chunkBytes.
	data := f.post("/local/admin/netdial", state.M{
		"dohPreset":           "alidns",
		"dohUrl":              "",
		"proxyUrl":            "",
		"chunkBytes":          2560 << 10,
		"downloadConcurrency": 8,
	}, 200)
	if data["dohPreset"] != "alidns" || data["downloadConcurrency"] != float64(8) {
		t.Fatalf("unexpected netdial response: %+v", data)
	}

	// Reject out-of-range concurrency.
	f.post("/local/admin/netdial", state.M{
		"dohPreset":           "system",
		"chunkBytes":          2560 << 10,
		"downloadConcurrency": 16,
	}, 400)

	// GET /local/admin/status reflects preset + concurrency without leaking raw custom URLs.
	st := f.get("/local/admin/status")
	cfgMap := state.Map(state.Map(st["config"])["netDial"])
	if cfgMap["dohPreset"] != "alidns" || cfgMap["downloadConcurrency"] != float64(8) || cfgMap["candidateHostCount"] != float64(0) {
		t.Fatalf("unexpected admin status netDial: %+v", cfgMap)
	}

	// Reject insecure / invalid custom DoH on optimize.
	f.post("/local/admin/netprobe/optimize", state.M{"dohPreset": "custom", "dohUrl": "http://insecure.example/dns-query"}, 400)
	f.post("/local/admin/netprobe/optimize", state.M{"dohPreset": "custom", "dohUrl": "https://user:pass@dns.example/dns-query"}, 400)
	f.post("/local/admin/netprobe/optimize", state.M{"dohPreset": "bogus"}, 400)

	cfg, err := config.Load(filepath.Join(f.dir, "m2od-core.json"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.NetDial.DoHURL != netdial.DoHAliDNS || cfg.NetDial.DownloadConcurrency != 8 {
		raw, _ := json.Marshal(cfg.NetDial)
		t.Fatalf("unexpected persisted netDial: %s", raw)
	}
	raw, _ := json.Marshal(st)
	if strings.Contains(string(raw), "dns.alidns.com") {
		t.Fatalf("unexpected raw dohUrl in status: %s", raw)
	}
}
