package httpapi

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/huali/m2od/internal/auth"
	"github.com/huali/m2od/internal/cache"
	"github.com/huali/m2od/internal/config"
	"github.com/huali/m2od/internal/netdial"
	"github.com/huali/m2od/internal/protocol/gallery"
	"github.com/huali/m2od/internal/protocol/micloudsync/state"
	"github.com/huali/m2od/internal/provider"
	"github.com/huali/m2od/internal/provider/onedrive"
	"github.com/huali/m2od/internal/provider/webdav"
)

// Graph, unsigned content and OAuth clients all retain this transport. A
// settings change retires idle connections without interrupting live streams.
type liveTransport struct {
	active   atomic.Pointer[http.Transport]
	activeH1 atomic.Pointer[http.Transport]
	override http.RoundTripper
}

func (t *liveTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if t.override != nil {
		return t.override.RoundTrip(req)
	}
	return t.active.Load().RoundTrip(req)
}

func (t *liveTransport) h1RoundTripper() http.RoundTripper {
	return roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if t.override != nil {
			return t.override.RoundTrip(req)
		}
		return t.activeH1.Load().RoundTrip(req)
	})
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func (t *liveTransport) swap(d *netdial.Dialer) {
	old := t.active.Swap(d.Transport())
	oldH1 := t.activeH1.Swap(d.TransportH1())
	if old != nil {
		old.CloseIdleConnections()
	}
	if oldH1 != nil {
		oldH1.CloseIdleConnections()
	}
}

type pkceSession struct {
	clientID, tenant, redirect string
	pair                       auth.PKCEPair
	region                     config.RegionConfig
	expires                    time.Time
}

type deviceSession struct {
	authBase, tenant, clientID string
	deviceCode                 string
	region                     config.RegionConfig
	interval                   int
	expires                    time.Time
}

type networkProber interface {
	Probe(context.Context, []string) []netdial.ProbeResult
	OptimizeWithOptions(context.Context, []string, []string, netdial.OptimizeOptions) []netdial.OptimizeResult
}

type downloadHostSource interface{ LastDownloadHost() string }

// The unlocked admin probe snapshot carries the dialer but not rawProvider.
// Bind the current account's hostname reader when installing each dialer.
type providerProber struct {
	networkProber
	downloadHostSource
}

func (r *runtimeState) bindProbeHost() {
	if source, ok := r.rawProvider.(downloadHostSource); ok {
		r.dialer = providerProber{r.dialer, source}
	}
}

// The server serializes admin mutations against protocol requests so an
// account switch cannot mix old state with a new user's access token.
type runtimeState struct {
	accountGen     uint64
	netGen         uint64
	workers        *refreshGroup
	namespace      string
	cfg            config.Config
	configPath     string
	region         config.RegionConfig
	rawProvider    provider.StorageProvider
	provider       provider.StorageProvider
	mediaLRU       *cache.LRU
	stateCache     *cache.StateCache
	ctx            context.Context
	cancel         context.CancelFunc
	auth           *auth.Store
	dialer         networkProber
	chunkBytes     atomic.Int64
	transport      *liveTransport
	sessions       map[string]pkceSession
	deviceSessions map[string]deviceSession
	finishing      map[string]bool // session IDs claimed until the issuer exchange and commit complete
	probe          func(context.Context, []string) []netdial.ProbeResult
}

func newDialer(cfg config.Config) (*netdial.Dialer, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	n := cfg.NetDial
	for _, endpoint := range []string{n.DoHURL, n.ProxyURL} {
		if endpoint == "" {
			continue
		}
		u, err := url.Parse(endpoint)
		if err != nil || u.Hostname() == "" || strings.Contains(endpoint, "#") || strings.HasSuffix(u.Host, ":") {
			return nil, errors.New("invalid network endpoint")
		}
		if u.Port() != "" {
			if port, err := strconv.ParseUint(u.Port(), 10, 16); err != nil || port == 0 {
				return nil, errors.New("invalid network port")
			}
		}
	}
	return netdial.New(netdial.Options{
		DoHURL: n.DoHURL, CandidateIPs: n.CandidateIPs, ProxyURL: n.ProxyURL,
		ChunkBytes: n.ChunkBytes, ProbeTimeout: time.Duration(n.ProbeTimeoutMs) * time.Millisecond,
	})
}

func newRuntime(cfg config.Config, configPath string, transport http.RoundTripper) (*runtimeState, error) {
	return newRuntimeWithContext(context.Background(), cfg, configPath, transport)
}
func newRuntimeWithContext(parent context.Context, cfg config.Config, configPath string, transport http.RoundTripper) (*runtimeState, error) {
	cfg.ApplyDefaults()
	d, err := newDialer(cfg)
	if err != nil {
		return nil, err
	}
	if configPath == "" {
		configPath = filepath.Join(cfg.DataDir, "m2od-core.json")
	}
	region, _ := config.RegionProfile(cfg.Region) // validated above
	ctx, cancel := context.WithCancel(parent)
	r := &runtimeState{
		cfg: cfg, configPath: configPath, region: region, dialer: d,
		ctx: ctx, cancel: cancel,
		transport:      &liveTransport{override: transport},
		sessions:       make(map[string]pkceSession),
		deviceSessions: make(map[string]deviceSession),
		finishing:      make(map[string]bool),
	}
	if !cfg.NetDial.DisableStateCache {
		if sc, serr := cache.NewStateCache(cfg.DataDir); serr == nil {
			r.stateCache = sc
		}
	}
	r.transport.active.Store(d.Transport())
	r.transport.activeH1.Store(d.TransportH1())
	r.chunkBytes.Store(cfg.NetDial.ChunkBytes)
	r.auth = auth.NewStore(filepath.Join(cfg.DataDir, "oauth.json"), &http.Client{
		Transport: r.transport, Timeout: 30 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	})
	if err = r.auth.Load(); err != nil && !os.IsNotExist(err) {
		cancel()
		return nil, errors.New("cannot load OAuth store")
	}
	if r.rawProvider, err = r.buildProvider(cfg, region); err != nil {
		cancel()
		return nil, err
	}
	r.attachCaches()
	return r, nil
}

// Only the digest is used as a cache key. A durable local account ID is
// independent of access-token refresh and changes on reauthorization.
func storageIdentity(cfg config.Config, account string) string {
	parts := []string{cfg.Provider, cfg.Region, cfg.Gallery.AppFolderRoot}
	if cfg.Provider == "webdav" {
		parts = append(parts, cfg.WebDAV.Endpoint, cfg.WebDAV.Username, cfg.WebDAV.RootPath)
	} else {
		parts = append(parts, account, cfg.Gallery.DriveID, cfg.Gallery.StorageNamespace)
	}
	raw, _ := json.Marshal(parts)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}
func (r *runtimeState) attachCaches() {
	r.bindProbeHost()
	r.namespace = storageIdentity(r.cfg, r.auth.CacheIdentity())
	r.workers = newRefreshGroup(r.ctx)
	r.provider = cachedStorage(r.rawProvider, r.stateCache, r.namespace, r.workers)
	r.mediaLRU = nil
	if n := r.cfg.NetDial; !n.DisableMediaCache && n.CacheMaxBytes > 0 {
		r.mediaLRU, _ = cache.NewScopedLRU(r.cfg.DataDir, n.CacheMaxBytes, r.namespace+":")
	}
}

// On non-account changes retain the wrapper referenced by live protocol handlers.
func (r *runtimeState) renewWorkers() {
	r.workers = newRefreshGroup(r.ctx)
	if c, ok := r.provider.(*cachedProvider); ok {
		c.mu.Lock()
		c.workers = r.workers
		c.mu.Unlock()
	}
}
func (r *runtimeState) buildProvider(cfg config.Config, region config.RegionConfig) (provider.StorageProvider, error) {
	var raw provider.StorageProvider
	var err error
	if cfg.Provider == "webdav" {
		raw, err = webdav.New(webdav.Options{
			Endpoint:      cfg.WebDAV.Endpoint,
			Username:      cfg.WebDAV.Username,
			Password:      cfg.WebDAV.Password,
			RootPath:      cfg.WebDAV.RootPath,
			QuotaBytes:    cfg.WebDAV.QuotaBytes,
			StateDir:      filepath.Join(cfg.DataDir, "webdav-accounts", storageIdentity(cfg, "")),
			AppFolderRoot: cfg.Gallery.AppFolderRoot,
			HTTPClient:    &http.Client{Transport: r.transport, Timeout: time.Minute},
		})
	} else {
		raw, err = onedrive.New(onedrive.Options{
			Region: region, Tokens: r.auth, StateDir: cfg.DataDir, AppFolderRoot: cfg.Gallery.AppFolderRoot,
			DriveID: cfg.Gallery.DriveID, StorageNamespace: cfg.Gallery.StorageNamespace,
			ChunkBytes: cfg.NetDial.ChunkBytes, DownloadConcurrency: cfg.NetDial.DownloadConcurrency,
			// This total timeout bounds control calls. OneDrive reuses the same
			// Graph transport with an idle watchdog for streaming content.
			HTTPClient: &http.Client{Transport: r.graph(region), Timeout: time.Minute},
			Unsigned:   &http.Client{Transport: r.transport.h1RoundTripper()},
		})
	}
	return raw, err
}
func (r *runtimeState) authSummary() map[string]any {
	if r.cfg.Provider == "webdav" {
		return state.M{"configured": r.cfg.WebDAV.Endpoint != ""}
	}
	return r.auth.Summary()
}

func (r *runtimeState) providerConfigured() bool {
	if r.cfg.Provider == "webdav" {
		return r.cfg.WebDAV.Endpoint != ""
	}
	return r.auth.Summary()["configured"] == true
}

func (r *runtimeState) cacheStats() state.M {
	var failures uint64
	if r.stateCache != nil {
		failures = r.stateCache.Failures()
	}
	if r.mediaLRU == nil {
		return state.M{
			"bytes": int64(0), "maxBytes": int64(0), "items": 0,
			"hits": int64(0), "misses": int64(0), "hitRatio": nil,
			"mediaEnabled": false, "stateEnabled": r.stateCache != nil, "stateSaveFailures": failures,
		}
	}
	st := r.mediaLRU.Stats()
	var ratio any
	if st.Hits+st.Misses > 0 {
		ratio = st.HitRatio
	}
	return state.M{
		"bytes": st.Bytes, "diskBytes": st.DiskBytes, "unlinkFailures": st.UnlinkFailures, "maxBytes": st.MaxBytes, "items": st.Items,
		"hits": st.Hits, "misses": st.Misses, "hitRatio": ratio,
		"mediaEnabled": true, "stateEnabled": r.stateCache != nil, "stateSaveFailures": failures,
	}
}

func (r *runtimeState) config() config.Config { return r.cfg }
func (r *runtimeState) close() {
	if r.cancel != nil {
		r.cancel()
	}
	r.workers.stop()
	clear(r.sessions)
	clear(r.deviceSessions)
	r.transport.active.Load().CloseIdleConnections()
	r.transport.activeH1.Load().CloseIdleConnections()
}

func (r *runtimeState) activeProbeHosts() []string {
	hosts, _ := r.probeTargets()
	return hosts
}

func (r *runtimeState) probeTargets() ([]string, string) {
	if r.cfg.Provider == "webdav" && r.cfg.WebDAV.Endpoint != "" {
		if u, err := url.Parse(r.cfg.WebDAV.Endpoint); err == nil && u.Hostname() != "" {
			return []string{u.Hostname()}, u.Hostname()
		}
	}
	hosts := probeHosts(r.region)
	source, ok := r.rawProvider.(downloadHostSource)
	if !ok {
		source, ok = r.dialer.(downloadHostSource)
	}
	if !ok || r.cfg.Provider == "webdav" {
		return hosts, ""
	}
	host := strings.ToLower(source.LastDownloadHost())
	// Only a bare hostname from the region's signed-download allowlist.
	if host == "" || strings.ContainsAny(host, ":/?#@") || net.ParseIP(host) != nil ||
		onedrive.ValidateDownloadURL("https://"+host+"/", r.region.Name, r.region.DownloadHost) != nil {
		return hosts, ""
	}
	for _, existing := range hosts {
		if strings.EqualFold(existing, host) {
			return hosts, host
		}
	}
	return append(hosts, host), host
}

func probeHosts(region config.RegionConfig) []string {
	issuer, _ := url.Parse(region.AuthBase)
	graph, _ := url.Parse(region.GraphBase)
	hosts := []string{issuer.Hostname(), graph.Hostname(), region.UploadHost}
	if region.DownloadHost != region.UploadHost {
		hosts = append(hosts, region.DownloadHost)
	}
	return hosts
}

// Probe needs no local key, OAuth credentials, provider state or write access.
func Probe(ctx context.Context, cfg config.Config) ([]netdial.ProbeResult, error) {
	cfg.ApplyDefaults()
	d, err := newDialer(cfg)
	if err != nil {
		return nil, err
	}
	region, _ := config.RegionProfile(cfg.Region)
	return d.Probe(ctx, probeHosts(region)), nil
}

func (r *runtimeState) admin(ctx context.Context, method, path string, p state.M) state.Response {
	switch method + " " + path {
	case "GET /local/admin/status":
		n, g := r.cfg.NetDial, r.cfg.Gallery
		summary := r.authSummary()
		// Even these non-secret labels may contain arbitrary imported text.
		delete(summary, "tenant")
		delete(summary, "driveType")
		switch summary["source"] {
		case auth.SourceRcloneImport, auth.SourceAzurePKCE, auth.SourceAzureDevice:
		default:
			delete(summary, "source")
		}
		return state.OK(state.M{
			"version":  Version,
			"provider": r.cfg.Provider,
			"auth":     summary,
			"webdav": state.M{
				"configured":  r.cfg.WebDAV.Endpoint != "",
				"hasPassword": r.cfg.WebDAV.Password != "",
			},
			"cache": r.cacheStats(),
			"config": state.M{
				"provider": r.cfg.Provider, "region": r.region.Name,
				"netDial": state.M{"chunkBytes": n.ChunkBytes, "hasProxy": n.ProxyURL != "", "hasDoH": n.DoHURL != "",
					"dohPreset":           netdial.PresetName(n.DoHURL),
					"candidateHostCount":  len(n.CandidateIPs),
					"downloadConcurrency": n.DownloadConcurrency, "probeTimeoutMs": n.ProbeTimeoutMs,
					"cacheMaxBytes": n.CacheMaxBytes},
				// Track A/B: add configuredMode, effectiveMode and reason from Gallery rollout once available.
				"gallery": state.M{"mode": g.Mode, "allowChanges": g.AllowChanges, "ownerEdits": g.OwnerEdits, "maxFileBytes": g.MaxFileBytes},
			}})
	case "POST /local/admin/proxy/health":
		if len(p) != 0 {
			return state.Invalid()
		}
		res := netdial.ProbeProxyHealth(ctx, netdial.ProxyHealthOptions{
			ProxyURL: r.cfg.NetDial.ProxyURL,
			Timeout:  8 * time.Second,
		})
		return state.OK(state.M{
			"status":       res.Status,
			"reachable":    res.Reachable,
			"rttMs":        res.RTTMs,
			"ttfbMs":       res.TTFBMs,
			"downloadKBps": res.DownloadKBps,
			"sampledBytes": res.SampledBytes,
			"httpStatus":   res.HTTPStatus,
			"errorCode":    res.ErrorCode,
		})
	case "POST /local/admin/netprobe":
		run := r.probe
		if run == nil {
			run = r.dialer.Probe
		}
		rows := []state.M{}
		for _, v := range run(ctx, r.activeProbeHosts()) {
			rows = append(rows, state.M{"host": r.probeLabel(v.Host), "mode": v.Mode, "ok": v.OK, "connectMs": v.ConnectMs,
				"recommendedChunkBytes": v.RecommendedChunkBytes, "errorCode": v.ErrorCode})
		}
		return state.OK(state.M{"results": rows})
	case "POST /local/admin/netdial":
		return r.updateNetwork(p)
	case "POST /local/admin/oauth/import-rclone":
		return r.importRclone(p)
	case "POST /local/admin/oauth/pkce/start":
		return r.startPKCE(p)
	case "POST /local/admin/provider/webdav":
		return r.configureWebDAV(p)
	case "POST /local/admin/provider/onedrive":
		return r.switchOneDrive()
	case "POST /local/admin/cache/clear":
		return r.clearCaches()
	case "POST /local/admin/gallery/options":
		return r.updateGalleryOptions(p)
	default:
		return state.Error(404, "NOT_FOUND")
	}
}

func (r *runtimeState) persist(cfg config.Config) error {
	raw, err := json.Marshal(cfg)
	if err != nil || len(raw) > 64<<10 {
		return errors.New("invalid config")
	}
	return config.WritePrivateFile(r.configPath, raw)
}

func (r *runtimeState) probeLabel(host string) string {
	if r.cfg.Provider == "webdav" {
		return "webdav"
	}
	return host
}
func (r *runtimeState) optimizeNetwork(ctx context.Context, p state.M, commit func(config.Config, *netdial.Dialer) state.Response) state.Response {
	preset, _ := p["dohPreset"].(string)
	customDoH, _ := p["dohUrl"].(string)
	apply, _ := p["apply"].(bool)
	if !state.Has(p, "apply") {
		apply = true
	}
	var dohURLs []string
	var configuredDoH string
	switch strings.ToLower(strings.TrimSpace(preset)) {
	case "", "auto":
		dohURLs = []string{netdial.DoHAliDNS, netdial.DoHDNSPod}
	case "system":
		dohURLs = nil
		configuredDoH = ""
	case "alidns", "dnspod":
		u, _ := netdial.PresetDoHURL(preset)
		dohURLs = []string{u}
		configuredDoH = u
	case "custom":
		if customDoH == "" {
			return state.Invalid()
		}
		u, err := url.Parse(customDoH)
		if err != nil || u.Scheme != "https" || u.User != nil || u.Hostname() == "" || strings.Contains(customDoH, "#") {
			return state.Invalid()
		}
		dohURLs = []string{customDoH}
		configuredDoH = customDoH
	default:
		return state.Invalid()
	}

	hosts, observed := r.probeTargets()
	// No authorized sample is available. Never fetch a caller-supplied URL.
	results := r.dialer.OptimizeWithOptions(ctx, hosts, dohURLs, netdial.OptimizeOptions{})

	rows := make([]state.M, 0, len(results))
	newCandidates := map[string][]string{}
	dohWins := map[string]int{}
	var observedMs, transferMs, worstLatency int64
	anyImproved := false
	for _, v := range results {
		rows = append(rows, state.M{
			"host":                  r.probeLabel(v.Host),
			"directMs":              v.DirectMs,
			"bestMs":                v.BestMs,
			"candidateCount":        v.CandidateCount,
			"selectedCount":         v.SelectedCount,
			"improved":              v.Improved,
			"recommendedChunkBytes": v.RecommendedChunkBytes,
			"errorCode":             v.ErrorCode,
		})
		if v.ErrorCode == "" {
			worstLatency = max(worstLatency, v.BestMs)
			if v.Host == observed {
				observedMs = v.BestMs
			}
			if v.Host == r.region.DownloadHost || v.Host == r.region.UploadHost {
				transferMs = max(transferMs, v.BestMs)
			}
		}
		if v.Improved && len(v.SelectedIPs) > 0 {
			newCandidates[v.Host] = v.SelectedIPs
			anyImproved = true
			if v.WinningDoH != "" {
				dohWins[v.WinningDoH]++
			}
		}
	}

	latency := observedMs
	if latency <= 0 {
		latency = transferMs
	}
	if latency <= 0 {
		latency = worstLatency
	}
	recommendedChunk := r.cfg.NetDial.ChunkBytes
	if latency > 0 {
		recommendedChunk = netdial.RecommendedChunkBytes(latency)
	}
	applied := false
	if apply && r.cfg.NetDial.ProxyURL == "" {
		next := r.cfg
		if strings.ToLower(strings.TrimSpace(preset)) == "" || strings.ToLower(strings.TrimSpace(preset)) == "auto" {
			bestDoH := netdial.DoHAliDNS
			bestCount := -1
			for u, cnt := range dohWins {
				if cnt > bestCount {
					bestDoH, bestCount = u, cnt
				}
			}
			if anyImproved {
				next.NetDial.DoHURL = bestDoH
			}
		} else {
			next.NetDial.DoHURL = configuredDoH
		}
		if len(newCandidates) > 0 {
			next.NetDial.CandidateIPs = newCandidates
		} else if strings.ToLower(strings.TrimSpace(preset)) == "system" {
			next.NetDial.CandidateIPs = nil
		}
		if latency > 0 {
			next.NetDial.ChunkBytes = recommendedChunk
		}
		d, err := newDialer(next)
		if err != nil {
			return state.Invalid()
		}
		if res := commit(next, d); res.StatusCode != 200 {
			return res
		}
		r.cfg = next // Private probe snapshot, not the live runtime.
		applied = true
	}

	return state.OK(state.M{
		"results":               rows,
		"rankingMode":           "latency",
		"applied":               applied,
		"anyImproved":           anyImproved,
		"dohPreset":             netdial.PresetName(r.cfg.NetDial.DoHURL),
		"candidateHostCount":    len(r.cfg.NetDial.CandidateIPs),
		"chunkBytes":            r.cfg.NetDial.ChunkBytes,
		"downloadConcurrency":   r.cfg.NetDial.DownloadConcurrency,
		"recommendedChunkBytes": recommendedChunk,
	})
}

func (r *runtimeState) updateGalleryOptions(p state.M) state.Response {
	if len(p) != 1 || !state.Has(p, "ownerEdits") {
		return state.Invalid()
	}
	ownerEdits, ok := p["ownerEdits"].(bool)
	if !ok {
		return state.Invalid()
	}
	next := r.cfg
	next.Gallery.OwnerEdits = ownerEdits
	if err := next.Validate(); err != nil {
		return state.Invalid()
	}
	if err := r.persist(next); err != nil {
		return state.Error(500, "CONFIG_SAVE_FAILED")
	}
	r.cfg = next
	return state.OK(state.M{"ownerEdits": next.Gallery.OwnerEdits, "allowChanges": next.Gallery.AllowChanges})
}

func (r *runtimeState) updateNetwork(p state.M) state.Response {
	next := r.cfg
	doh, dohOK := p["dohUrl"].(string)
	hasProxy := state.Has(p, "proxyUrl")
	proxy, proxyOK := p["proxyUrl"].(string)
	clearProxy, clearOK := p["clearProxy"].(bool)
	preset, presetOK := p["dohPreset"].(string)
	chunk, ok := p["chunkBytes"].(json.Number)
	if !ok || (!dohOK && state.Has(p, "dohUrl")) || (!proxyOK && hasProxy) || (!clearOK && state.Has(p, "clearProxy")) || (!presetOK && state.Has(p, "dohPreset")) {
		return state.Invalid()
	}
	if clearProxy {
		if hasProxy && proxy != "" {
			return state.Invalid()
		}
		proxy = ""
	} else if !hasProxy {
		proxy = r.cfg.NetDial.ProxyURL
	}
	size, err := chunk.Int64()
	if err != nil {
		return state.Invalid()
	}
	if state.Has(p, "downloadConcurrency") {
		dcNum, dcOK := p["downloadConcurrency"].(json.Number)
		if !dcOK {
			return state.Invalid()
		}
		dc, dcErr := dcNum.Int64()
		if dcErr != nil || dc < 1 || dc > 8 {
			return state.Invalid()
		}
		next.NetDial.DownloadConcurrency = int(dc)
	}
	if state.Has(p, "cacheMaxBytes") {
		cmNum, cmOK := p["cacheMaxBytes"].(json.Number)
		if !cmOK {
			return state.Invalid()
		}
		cm, cmErr := cmNum.Int64()
		if cmErr != nil || cm < 0 || cm > config.MaxCacheBytes {
			return state.Invalid()
		}
		next.NetDial.CacheMaxBytes = cm
		next.NetDial.DisableMediaCache = cm == 0
	}
	if state.Has(p, "dohPreset") && preset != "custom" {
		resolved, valid := netdial.PresetDoHURL(preset)
		if !valid {
			return state.Invalid()
		}
		doh = resolved
	}
	if doh != r.cfg.NetDial.DoHURL || proxy != r.cfg.NetDial.ProxyURL {
		next.NetDial.CandidateIPs = nil
	}
	next.NetDial.DoHURL, next.NetDial.ProxyURL, next.NetDial.ChunkBytes = doh, proxy, size
	d, err := newDialer(next)
	if err != nil {
		return state.Invalid()
	}
	return r.commitNetwork(next, d)
}
func (r *runtimeState) commitNetwork(next config.Config, d *netdial.Dialer) state.Response {
	r.workers.stop()
	defer r.renewWorkers()
	media := r.mediaLRU
	if next.NetDial.DisableMediaCache || next.NetDial.CacheMaxBytes == 0 {
		if media != nil && media.Clear() != nil {
			return state.Error(500, "CACHE_CLEAR_FAILED")
		}
		media = nil
	} else if media == nil {
		var err error
		media, err = cache.NewScopedLRU(next.DataDir, next.NetDial.CacheMaxBytes, r.namespace+":")
		if err != nil {
			return state.Error(500, "CACHE_INIT_FAILED")
		}
	}
	if r.persist(next) != nil {
		return state.Error(500, "CONFIG_WRITE_FAILED")
	}
	r.cfg, r.dialer, r.mediaLRU = next, d, media
	r.bindProbeHost()
	if media != nil {
		media.SetMaxBytes(next.NetDial.CacheMaxBytes)
	}
	r.netGen++
	r.chunkBytes.Store(next.NetDial.ChunkBytes)
	if od, isOD := r.rawProvider.(*onedrive.Client); isOD {
		od.SetDownloadConcurrency(next.NetDial.DownloadConcurrency)
	}
	r.transport.swap(d)
	return state.OK(state.M{
		"chunkBytes":          next.NetDial.ChunkBytes,
		"downloadConcurrency": next.NetDial.DownloadConcurrency,
		"dohPreset":           netdial.PresetName(next.NetDial.DoHURL),
		"cacheMaxBytes":       next.NetDial.CacheMaxBytes,
		"hasProxy":            next.NetDial.ProxyURL != "",
	})
}

var tenantName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.-]{0,252}$`)
var applicationID = regexp.MustCompile(`^[A-Za-z0-9._-]{1,256}$`)

func oauthApplication(p state.M) (id, tenant string, ok bool) {
	id, _ = p["clientId"].(string)
	tenant, ok = p["tenant"].(string)
	if !ok && state.Has(p, "tenant") {
		return "", "", false
	}
	if tenant == "" {
		tenant = "consumers"
	}
	return id, tenant, applicationID.MatchString(id) && tenantName.MatchString(tenant)
}

// A token inside a pasted config is itself JSON, invisible to the outer
// request parser. Check it before letting the Wave 1 parser decode the section.
func validSection(conf, name string) bool {
	found, token := false, false
	for line := range strings.Lines(conf) {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "[") {
			if found || line != "["+name+"]" {
				return false
			}
			found = true
		}
		key, value, ok := strings.Cut(line, "=")
		if found && ok && strings.EqualFold(strings.TrimSpace(key), "token") {
			if _, err := gallery.ParseUniqueJSON([]byte(value)); token || err != nil {
				return false
			}
			token = true
		}
	}
	return found && token
}

func (r *runtimeState) importRclone(p state.M) state.Response {
	id, tenant, ok := oauthApplication(p)
	regionName, regValid := p["region"].(string)
	if !ok || (!regValid && state.Has(p, "region")) || state.Has(p, "tokenJson") == state.Has(p, "rcloneConf") {
		return state.Invalid()
	}
	region := r.region
	if regionName != "" {
		var rerr error
		region, rerr = config.RegionProfile(regionName)
		if rerr != nil {
			return state.Invalid()
		}
	}
	endpoint := region.AuthBase + "/" + tenant + "/oauth2/v2.0/token"
	var cred auth.Credential
	var err error
	if state.Has(p, "tokenJson") {
		raw, _ := p["tokenJson"].(string)
		if obj, isObject := p["tokenJson"].(state.M); isObject {
			b, _ := json.Marshal(obj)
			raw = string(b)
		}
		if _, err := gallery.ParseUniqueJSON([]byte(raw)); err != nil {
			return state.Invalid()
		}
		cred, err = auth.ParseRcloneTokenJSON([]byte(raw), id, tenant, endpoint)
	} else {
		name, _ := p["remoteName"].(string)
		conf, _ := p["rcloneConf"].(string)
		if !validSection(conf, name) {
			return state.Invalid()
		}
		authBase := region.AuthBase
		if regionName == "" {
			authBase = r.region.AuthBase
		}
		cred, err = auth.ParseRcloneConfSection([]byte(conf), name, id, authBase)
		if state.Has(p, "tenant") {
			cred.Tenant, cred.TokenEndpoint = tenant, endpoint
		}
	}
	raw, marshalErr := json.Marshal(cred)
	if err != nil || marshalErr != nil || len(raw) > 32<<10 || !tenantName.MatchString(cred.Tenant) || !applicationID.MatchString(cred.ClientID) {
		return state.Invalid()
	}
	return r.authorize(region, cred)
}

func (r *runtimeState) startPKCE(p state.M) state.Response {
	id, tenant, ok := oauthApplication(p)
	name, valid := p["region"].(string)
	if !ok || (!valid && state.Has(p, "region")) {
		return state.Invalid()
	}
	if name == "" {
		name = r.cfg.Region
	}
	region, err := config.RegionProfile(name)
	if err != nil {
		return state.Invalid()
	}
	now := time.Now()
	for key, s := range r.sessions {
		if !now.Before(s.expires) {
			delete(r.sessions, key)
		}
	}
	if len(r.sessions) >= 16 {
		return state.Error(429, "TOO_MANY_SESSIONS")
	}
	pair, err := auth.NewPKCEPair()
	if err != nil {
		return state.Error(500, "PKCE_UNAVAILABLE")
	}
	redirect := region.AuthBase + "/common/oauth2/nativeclient"
	link, err := auth.BuildAuthorizeURL(region.AuthBase, tenant, id, redirect, auth.DefaultScope, pair)
	if err != nil {
		return state.Invalid()
	}
	sessionID := rand.Text()
	r.sessions[sessionID] = pkceSession{id, tenant, redirect, pair, region, now.Add(10 * time.Minute)}
	return state.OK(state.M{"authorizeUrl": link, "state": pair.State, "sessionId": sessionID})
}
