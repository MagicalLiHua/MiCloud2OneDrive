package httpapi

import (
	"context"
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/huali/m2od/internal/config"
	"github.com/huali/m2od/internal/netdial"
	"github.com/huali/m2od/internal/protocol/micloudsync/state"
	"github.com/huali/m2od/internal/provider"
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

type observedProvider struct {
	provider.StorageProvider
	hostname string
}

func (p observedProvider) LastDownloadHost() string { return p.hostname }

type fakeOptimizer struct {
	networkProber
	t *testing.T
}

const transferHost = "files.my.microsoftpersonalcontent.com"

func (o fakeOptimizer) OptimizeWithOptions(_ context.Context, hosts, _ []string, opt netdial.OptimizeOptions) []netdial.OptimizeResult {
	if opt.SampleURL != "" || !slices.Contains(hosts, transferHost) {
		o.t.Error("unexpected sample or missing observed host")
	}
	var results []netdial.OptimizeResult
	for _, h := range hosts {
		v := netdial.OptimizeResult{Host: h, BestMs: 900}
		switch h {
		case transferHost:
			v.BestMs, v.Improved, v.SelectedCount = 75, true, 1
			v.SelectedIPs = []string{"203.0.113.42"}
			v.WinningDoH = "https://dns.example/query?secret"
		case "my.microsoftpersonalcontent.com":
			v.BestMs = 400
		}
		results = append(results, v)
	}
	return results
}

func TestOptimizeObservedHostThroughAdminSnapshot(t *testing.T) {
	f := setup(t, false)
	r := f.api.rt
	f.api.mu.Lock()
	r.rawProvider = observedProvider{r.rawProvider, transferHost}
	r.dialer = fakeOptimizer{r.dialer, t}
	r.bindProbeHost()
	f.api.mu.Unlock()
	got := f.post("/local/admin/netprobe/optimize", state.M{
		"dohPreset": "system", "apply": true, "sampleUrl": "https://example.test/private?secret",
	}, 200)
	want := float64(netdial.RecommendedChunkBytes(75))
	if got["rankingMode"] != "latency" || got["recommendedChunkBytes"] != want || got["chunkBytes"] != want || got["applied"] != true {
		t.Fatalf("wrong transfer recommendation: %+v", got)
	}
	raw, _ := json.Marshal(got)
	if !strings.Contains(string(raw), transferHost) || strings.Contains(string(raw), "203.0.113.42") || strings.Contains(string(raw), "://") || strings.Contains(string(raw), "secret") {
		t.Fatal("expected only a host label, not an address or URL")
	}
	cfg, err := config.Load(filepath.Join(f.dir, "m2od-core.json"))
	if err != nil || !slices.Equal(cfg.NetDial.CandidateIPs[transferHost], []string{"203.0.113.42"}) {
		t.Fatal("observed host candidates were not persisted")
	}
	rows := state.Array(f.post("/local/admin/netprobe", state.M{}, 200)["results"])
	if len(rows) != 4 || state.Map(rows[3])["host"] != transferHost {
		t.Fatal("lost observed hostname after dialer swap")
	}
}

func TestProbeHostsRejectUnsafeOrDuplicateObservations(t *testing.T) {
	region, _ := config.RegionProfile("global")
	r := &runtimeState{region: region}
	for _, h := range []string{"", region.DownloadHost, "https://" + transferHost, transferHost + ":443", transferHost + "/private", transferHost + "?sig=x", " " + transferHost, "203.0.113.42", "example.test", "files.sharepoint.cn"} {
		r.rawProvider = observedProvider{hostname: h}
		if !slices.Equal(r.activeProbeHosts(), probeHosts(region)) {
			t.Errorf("accepted invalid or duplicate observation %q", h)
		}
	}
}
