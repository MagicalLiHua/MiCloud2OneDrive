package httpapi

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/huali/m2od/internal/auth"
	"github.com/huali/m2od/internal/config"
	"github.com/huali/m2od/internal/protocol/micloudsync/state"
)

func (r *runtimeState) startDeviceCode(ctx context.Context, p state.M) state.Response {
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
	if region.Name == "21vianet" && strings.EqualFold(tenant, "consumers") {
		tenant = "common"
	}
	now := time.Now()
	for key, s := range r.deviceSessions {
		if !now.Before(s.expires) {
			delete(r.deviceSessions, key)
		}
	}
	if len(r.deviceSessions) >= 16 {
		return state.Error(429, "TOO_MANY_SESSIONS")
	}
	dcClient := &http.Client{
		Transport: r.transport,
		Timeout:   20 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	dc, err := auth.StartDeviceCode(ctx, dcClient, region.AuthBase, tenant, id, auth.DefaultScope)
	if err != nil {
		return state.Error(502, "DEVICE_CODE_FAILED")
	}
	sessionID := rand.Text()
	r.deviceSessions[sessionID] = deviceSession{
		authBase:   region.AuthBase,
		tenant:     tenant,
		clientID:   id,
		deviceCode: dc.DeviceCode,
		region:     region,
		interval:   dc.Interval,
		expires:    now.Add(time.Duration(dc.ExpiresIn) * time.Second),
	}
	return state.OK(state.M{
		"sessionId":       sessionID,
		"userCode":        dc.UserCode,
		"verificationUri": dc.VerificationURI,
		"expiresIn":       dc.ExpiresIn,
		"interval":        dc.Interval,
	})
}

func (r *runtimeState) pollDeviceCode(ctx context.Context, p state.M) state.Response {
	sid, _ := p["sessionId"].(string)
	s, ok := r.deviceSessions[sid]
	if !ok || !time.Now().Before(s.expires) {
		delete(r.deviceSessions, sid)
		return state.Invalid()
	}
	_, pending, slowDown, err := r.auth.PollDeviceCode(ctx, s.authBase, s.tenant, s.clientID, s.deviceCode)
	if err != nil {
		delete(r.deviceSessions, sid)
		code := "DEVICE_AUTH_FAILED"
		msg := err.Error()
		switch {
		case strings.Contains(msg, "authorization_declined"):
			code = "AUTH_DECLINED"
		case strings.Contains(msg, "expired_token"):
			code = "AUTH_EXPIRED"
		}
		return state.Error(400, code)
	}
	if pending {
		status := "pending"
		if slowDown {
			status = "slow_down"
		}
		return state.OK(state.M{"status": status, "configured": false})
	}
	delete(r.deviceSessions, sid)
	next := r.cfg
	next.Provider = "onedrive"
	next.Region = s.region.Name
	raw, wrapped, perr := r.buildProviders(next, s.region)
	if perr != nil || r.persist(next) != nil {
		return state.Error(500, "CONFIG_WRITE_FAILED")
	}
	r.cfg, r.region, r.rawProvider, r.provider = next, s.region, raw, wrapped
	clear(r.sessions)
	clear(r.deviceSessions)
	if r.stateCache != nil {
		_ = r.stateCache.Clear()
	}
	return state.OK(state.M{"status": "authorized", "configured": true})
}

func (r *runtimeState) configureWebDAV(p state.M) state.Response {
	endpoint, ok := p["endpoint"].(string)
	if !ok || strings.TrimSpace(endpoint) == "" {
		return state.Invalid()
	}
	username, _ := p["username"].(string)
	password, _ := p["password"].(string)
	rootPath, _ := p["rootPath"].(string)
	if strings.TrimSpace(rootPath) == "" {
		rootPath = "MiCloud"
	}
	var quota int64
	if state.Has(p, "quotaBytes") {
		qn, qok := p["quotaBytes"].(json.Number)
		if !qok {
			return state.Invalid()
		}
		var qerr error
		quota, qerr = qn.Int64()
		if qerr != nil || quota < 0 {
			return state.Invalid()
		}
	}
	next := r.cfg
	next.Provider = "webdav"
	next.WebDAV = config.WebDAVConfig{
		Endpoint:   strings.TrimSpace(endpoint),
		Username:   strings.TrimSpace(username),
		Password:   password,
		RootPath:   strings.TrimSpace(rootPath),
		QuotaBytes: quota,
	}
	// Clear OneDrive-specific candidate IPs when switching hosts.
	next.NetDial.CandidateIPs = nil
	d, err := newDialer(next)
	if err != nil {
		return state.Invalid()
	}
	raw, wrapped, perr := r.buildProviders(next, r.region)
	if perr != nil {
		return state.Invalid()
	}
	if r.persist(next) != nil {
		return state.Error(500, "CONFIG_WRITE_FAILED")
	}
	r.cfg, r.dialer, r.rawProvider, r.provider = next, d, raw, wrapped
	r.transport.swap(d)
	clear(r.sessions)
	clear(r.deviceSessions)
	if r.stateCache != nil {
		_ = r.stateCache.Clear()
	}
	return state.OK(state.M{"provider": "webdav", "configured": true})
}

func (r *runtimeState) switchOneDrive() state.Response {
	next := r.cfg
	next.Provider = "onedrive"
	next.NetDial.CandidateIPs = nil
	d, err := newDialer(next)
	if err != nil {
		return state.Invalid()
	}
	raw, wrapped, perr := r.buildProviders(next, r.region)
	if perr != nil {
		return state.Error(500, "PROVIDER_INIT_FAILED")
	}
	if r.persist(next) != nil {
		return state.Error(500, "CONFIG_WRITE_FAILED")
	}
	r.cfg, r.dialer, r.rawProvider, r.provider = next, d, raw, wrapped
	r.transport.swap(d)
	if r.stateCache != nil {
		_ = r.stateCache.Clear()
	}
	return state.OK(state.M{"provider": "onedrive", "configured": r.providerConfigured()})
}

func (r *runtimeState) clearCaches() state.Response {
	if r.mediaLRU != nil {
		if err := r.mediaLRU.Clear(); err != nil {
			return state.Error(500, "CACHE_CLEAR_FAILED")
		}
	}
	if r.stateCache != nil {
		if err := r.stateCache.Clear(); err != nil {
			return state.Error(500, "CACHE_CLEAR_FAILED")
		}
	}
	stats := r.cacheStats()
	stats["cleared"] = true
	return state.OK(stats)
}
