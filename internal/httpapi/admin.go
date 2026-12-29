package httpapi

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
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
	"github.com/huali/m2od/internal/config"
	"github.com/huali/m2od/internal/netdial"
	"github.com/huali/m2od/internal/protocol/gallery"
	"github.com/huali/m2od/internal/protocol/micloudsync/state"
	"github.com/huali/m2od/internal/provider"
	"github.com/huali/m2od/internal/provider/onedrive"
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

// The server serializes admin mutations against protocol requests so an
// account switch cannot mix old state with a new user's access token.
type runtimeState struct {
	cfg        config.Config
	configPath string
	region     config.RegionConfig
	provider   provider.StorageProvider
	auth       *auth.Store
	dialer     *netdial.Dialer
	chunkBytes atomic.Int64
	transport  *liveTransport
	sessions   map[string]pkceSession
	probe      func(context.Context, []string) []netdial.ProbeResult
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
	cfg.ApplyDefaults()
	d, err := newDialer(cfg)
	if err != nil {
		return nil, err
	}
	if configPath == "" {
		configPath = filepath.Join(cfg.DataDir, "m2od-core.json")
	}
	region, _ := config.RegionProfile(cfg.Region) // validated above
	r := &runtimeState{cfg: cfg, configPath: configPath, region: region, dialer: d,
		transport: &liveTransport{override: transport}, sessions: make(map[string]pkceSession)}
	r.transport.active.Store(d.Transport())
	r.transport.activeH1.Store(d.TransportH1())
	r.chunkBytes.Store(cfg.NetDial.ChunkBytes)
	r.auth = auth.NewStore(filepath.Join(cfg.DataDir, "oauth.json"), &http.Client{
		Transport: r.transport, Timeout: 30 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	})
	if err = r.auth.Load(); err != nil && !os.IsNotExist(err) {
		return nil, errors.New("cannot load OAuth store")
	}
	if r.provider, err = r.newProvider(region); err != nil {
		return nil, err
	}
	return r, nil
}

func (r *runtimeState) newProvider(region config.RegionConfig) (provider.StorageProvider, error) {
	return onedrive.New(onedrive.Options{
		Region: region, Tokens: r.auth, StateDir: r.cfg.DataDir, AppFolderRoot: r.cfg.Gallery.AppFolderRoot,
		DriveID: r.cfg.Gallery.DriveID, StorageNamespace: r.cfg.Gallery.StorageNamespace,
		ChunkBytes: r.cfg.NetDial.ChunkBytes, DownloadConcurrency: r.cfg.NetDial.DownloadConcurrency,
		HTTPClient: &http.Client{Transport: r.graph(region), Timeout: time.Minute},
		Unsigned:   &http.Client{Transport: r.transport.h1RoundTripper()},
	})
}

func (r *runtimeState) config() config.Config { return r.cfg }
func (r *runtimeState) close() {
	clear(r.sessions)
	r.transport.active.Load().CloseIdleConnections()
	r.transport.activeH1.Load().CloseIdleConnections()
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
		summary := r.auth.Summary()
		// Even these non-secret labels may contain arbitrary imported text.
		delete(summary, "tenant")
		delete(summary, "driveType")
		switch summary["source"] {
		case auth.SourceRcloneImport, auth.SourceAzurePKCE, auth.SourceAzureDevice:
		default:
			delete(summary, "source")
		}
		return state.OK(state.M{"version": Version, "auth": summary, "config": state.M{
			"provider": r.cfg.Provider, "region": r.region.Name,
			"netDial": state.M{"chunkBytes": n.ChunkBytes, "hasProxy": n.ProxyURL != "", "hasDoH": n.DoHURL != "",
				"dohPreset":           netdial.PresetName(n.DoHURL),
				"candidateHostCount":  len(n.CandidateIPs),
				"downloadConcurrency": n.DownloadConcurrency, "probeTimeoutMs": n.ProbeTimeoutMs},
			"gallery": state.M{"mode": g.Mode, "allowChanges": g.AllowChanges, "maxFileBytes": g.MaxFileBytes},
		}})
	case "POST /local/admin/netprobe":
		run := r.probe
		if run == nil {
			run = r.dialer.Probe
		}
		rows := []state.M{}
		for _, v := range run(ctx, probeHosts(r.region)) {
			rows = append(rows, state.M{"host": v.Host, "mode": v.Mode, "ok": v.OK, "connectMs": v.ConnectMs,
				"recommendedChunkBytes": v.RecommendedChunkBytes, "errorCode": v.ErrorCode})
		}
		return state.OK(state.M{"results": rows})
	case "POST /local/admin/netprobe/optimize":
		return r.optimizeNetwork(ctx, p)
	case "POST /local/admin/netdial":
		return r.updateNetwork(p)
	case "POST /local/admin/oauth/import-rclone":
		return r.importRclone(p)
	case "POST /local/admin/oauth/pkce/start":
		return r.startPKCE(p)
	case "POST /local/admin/oauth/pkce/finish":
		return r.finishPKCE(ctx, p)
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

func (r *runtimeState) optimizeNetwork(ctx context.Context, p state.M) state.Response {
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

	hosts := probeHosts(r.region)
	results := r.dialer.Optimize(ctx, hosts, dohURLs)

	rows := make([]state.M, 0, len(results))
	newCandidates := map[string][]string{}
	dohWins := map[string]int{}
	var worstLatency int64
	anyImproved := false
	for _, v := range results {
		rows = append(rows, state.M{
			"host":                  v.Host,
			"directMs":              v.DirectMs,
			"bestMs":                v.BestMs,
			"candidateCount":        v.CandidateCount,
			"selectedCount":         v.SelectedCount,
			"improved":              v.Improved,
			"recommendedChunkBytes": v.RecommendedChunkBytes,
			"errorCode":             v.ErrorCode,
		})
		if v.BestMs > worstLatency {
			worstLatency = v.BestMs
		}
		if v.Improved && len(v.SelectedIPs) > 0 {
			newCandidates[v.Host] = v.SelectedIPs
			anyImproved = true
			if v.WinningDoH != "" {
				dohWins[v.WinningDoH]++
			}
		}
	}

	recommendedChunk := r.cfg.NetDial.ChunkBytes
	if worstLatency > 0 {
		recommendedChunk = netdial.RecommendedChunkBytes(worstLatency)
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
		if worstLatency > 0 {
			next.NetDial.ChunkBytes = recommendedChunk
		}
		d, err := newDialer(next)
		if err != nil {
			return state.Invalid()
		}
		if r.persist(next) != nil {
			return state.Error(500, "CONFIG_WRITE_FAILED")
		}
		r.cfg, r.dialer = next, d
		r.chunkBytes.Store(next.NetDial.ChunkBytes)
		r.transport.swap(d)
		applied = true
	}

	return state.OK(state.M{
		"results":               rows,
		"applied":               applied,
		"anyImproved":           anyImproved,
		"dohPreset":             netdial.PresetName(r.cfg.NetDial.DoHURL),
		"candidateHostCount":    len(r.cfg.NetDial.CandidateIPs),
		"chunkBytes":            r.cfg.NetDial.ChunkBytes,
		"downloadConcurrency":   r.cfg.NetDial.DownloadConcurrency,
		"recommendedChunkBytes": recommendedChunk,
	})
}

func (r *runtimeState) updateNetwork(p state.M) state.Response {
	next := r.cfg
	doh, dohOK := p["dohUrl"].(string)
	proxy, proxyOK := p["proxyUrl"].(string)
	preset, presetOK := p["dohPreset"].(string)
	chunk, ok := p["chunkBytes"].(json.Number)
	if !ok || (!dohOK && state.Has(p, "dohUrl")) || (!proxyOK && state.Has(p, "proxyUrl")) || (!presetOK && state.Has(p, "dohPreset")) {
		return state.Invalid()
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
	if r.persist(next) != nil {
		return state.Error(500, "CONFIG_WRITE_FAILED")
	}
	r.cfg, r.dialer = next, d
	r.chunkBytes.Store(size)
	if od, isOD := r.provider.(*onedrive.Client); isOD {
		od.SetDownloadConcurrency(next.NetDial.DownloadConcurrency)
	}
	r.transport.swap(d)
	return state.OK(state.M{"chunkBytes": size, "downloadConcurrency": next.NetDial.DownloadConcurrency, "dohPreset": netdial.PresetName(doh)})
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
	next, drive := r.cfg, r.provider
	change := region.Name != r.region.Name
	if change {
		next.Region = region.Name
		drive, err = r.newProvider(region)
		if err != nil || r.persist(next) != nil {
			return state.Error(500, "CONFIG_WRITE_FAILED")
		}
	}
	if r.auth.Save(cred) != nil {
		if change && r.persist(r.cfg) != nil {
			return state.Error(500, "CONFIG_WRITE_FAILED")
		}
		return state.Error(500, "OAUTH_WRITE_FAILED")
	}
	r.cfg, r.region, r.provider = next, region, drive
	clear(r.sessions)
	return state.OK(state.M{"configured": true})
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

func (r *runtimeState) finishPKCE(ctx context.Context, p state.M) state.Response {
	id, _ := p["sessionId"].(string)
	code, _ := p["code"].(string)
	actual, _ := p["state"].(string)
	s, ok := r.sessions[id]
	if !ok || !time.Now().Before(s.expires) {
		delete(r.sessions, id)
		return state.Invalid()
	}
	if actual != s.pair.State || code == "" || strings.ContainsAny(code, " \t\n\r?#&") {
		return state.Invalid()
	}
	delete(r.sessions, id)
	next, drive := r.cfg, r.provider
	change := s.region.Name != r.region.Name
	if change {
		var err error
		next.Region = s.region.Name
		drive, err = r.newProvider(s.region)
		if err != nil || r.persist(next) != nil {
			return state.Error(500, "CONFIG_WRITE_FAILED")
		}
	}
	if _, err := r.auth.ExchangeAuthCode(ctx, s.region.AuthBase, s.tenant, s.clientID, s.redirect, code, s.pair.State, actual, s.pair.Verifier); err != nil {
		if change && r.persist(r.cfg) != nil {
			return state.Error(500, "CONFIG_WRITE_FAILED")
		}
		return state.Error(502, "OAUTH_EXCHANGE_FAILED")
	}
	r.cfg, r.region, r.provider = next, s.region, drive
	clear(r.sessions)
	return state.OK(state.M{"configured": true})
}
