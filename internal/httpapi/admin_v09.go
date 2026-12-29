package httpapi

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/huali/m2od/internal/auth"
	"github.com/huali/m2od/internal/config"
	"github.com/huali/m2od/internal/protocol/micloudsync/state"
)

func (s *Server) startDeviceCode(ctx context.Context, p state.M) state.Response {
	s.mu.RLock()
	r := s.rt
	gen, defaultRegion := r.accountGen, r.cfg.Region
	s.mu.RUnlock()
	id, tenant, ok := oauthApplication(p)
	name, valid := p["region"].(string)
	if !ok || (!valid && state.Has(p, "region")) {
		return state.Invalid()
	}
	if name == "" {
		name = defaultRegion
	}
	region, err := config.RegionProfile(name)
	if err != nil {
		return state.Invalid()
	}
	if region.Name == "21vianet" && strings.EqualFold(tenant, "consumers") {
		tenant = "common"
	}
	now := time.Now()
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
	s.mu.Lock()
	defer s.mu.Unlock()
	if gen != r.accountGen || ctx.Err() != nil || s.ctx.Err() != nil {
		return state.Error(409, "STALE_SESSION")
	}
	for key, s := range r.deviceSessions {
		if !now.Before(s.expires) {
			delete(r.deviceSessions, key)
		}
	}
	if len(r.deviceSessions) >= 16 {
		return state.Error(429, "TOO_MANY_SESSIONS")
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

func deviceFailure(code string) state.Response {
	label := "DEVICE_AUTH_FAILED"
	switch code {
	case "expired_token":
		label = "AUTH_EXPIRED"
	case "access_denied", "authorization_declined":
		label = "AUTH_DECLINED"
	}
	res := state.Error(400, label)
	res.Body["data"] = state.M{"status": code, "code": code, "retryable": false, "configured": false}
	return res
}

// Claim the session and release both locks before contacting the issuer.
// No token is written until the exclusive account commit rechecks the snapshot.
func (s *Server) finishOAuth(ctx context.Context, p state.M, device bool) state.Response {
	id, _ := p["sessionId"].(string)
	code, _ := p["code"].(string)
	actual, _ := p["state"].(string)
	s.mu.RLock()
	s.sessionMu.Lock()
	r := s.rt
	gen := r.accountGen
	dc, dcOK := r.deviceSessions[id]
	pk, pkOK := r.sessions[id]
	now := time.Now()
	if dcOK && !now.Before(dc.expires) {
		delete(r.deviceSessions, id)
		dcOK = false
	}
	if pkOK && !now.Before(pk.expires) {
		delete(r.sessions, id)
		pkOK = false
	}
	valid := (device && dcOK) || (!device && pkOK)
	busy := valid && r.finishing[id]
	if valid && !busy {
		r.finishing[id] = true
	}
	s.sessionMu.Unlock()
	s.mu.RUnlock()
	if busy {
		return state.OK(state.M{"status": "pending", "code": "busy", "retryable": true, "configured": false})
	}
	if valid {
		defer func() {
			s.sessionMu.Lock()
			delete(r.finishing, id)
			s.sessionMu.Unlock()
		}()
	}
	var cred auth.Credential
	var err error
	region := pk.region
	if device {
		if !dcOK {
			return deviceFailure("expired_token")
		}
		region = dc.region
		var pending, slow bool
		cred, pending, slow, err = r.auth.PollDeviceCodeResult(ctx, dc.authBase, dc.tenant, dc.clientID, dc.deviceCode)
		if pending {
			status, reason := "pending", "authorization_pending"
			if slow {
				status, reason = "slow_down", "slow_down"
			}
			return state.OK(state.M{"status": status, "code": reason, "retryable": true, "configured": false})
		}
	} else {
		if !pkOK || actual != pk.pair.State || code == "" || strings.ContainsAny(code, " \t\n\r?#&") {
			return state.Invalid()
		}
		cred, err = r.auth.ExchangeAuthCodeResult(ctx, pk.region.AuthBase, pk.tenant, pk.clientID, pk.redirect, code, pk.pair.State, actual, pk.pair.Verifier)
	}
	if err != nil {
		reason := "unexpected_response"
		var pe *auth.DevicePollError
		if errors.As(err, &pe) {
			reason = pe.Code
		}
		if reason == "transient_error" {
			return state.OK(state.M{"status": reason, "code": reason, "retryable": true, "configured": false})
		}
		s.mu.RLock()
		s.sessionMu.Lock()
		if device && r.deviceSessions[id] == dc {
			delete(r.deviceSessions, id)
		}
		if !device && r.sessions[id] == pk {
			delete(r.sessions, id)
		}
		s.sessionMu.Unlock()
		s.mu.RUnlock()
		if device {
			return deviceFailure(reason)
		}
		return state.Error(502, "OAUTH_EXCHANGE_FAILED")
	}
	return s.commitAccount(ctx, func() state.Response {
		if gen != r.accountGen || (device && r.deviceSessions[id] != dc) || (!device && r.sessions[id] != pk) {
			return state.Error(409, "STALE_SESSION")
		}
		if device && !time.Now().Before(dc.expires) {
			delete(r.deviceSessions, id)
			return deviceFailure("expired_token")
		}
		if !device && !time.Now().Before(pk.expires) {
			delete(r.sessions, id)
			return state.Invalid()
		}
		return r.authorize(region, cred)
	})
}

func (r *runtimeState) authorize(region config.RegionConfig, cred auth.Credential) state.Response {
	next := r.cfg
	if next.Provider != "onedrive" || next.Region != region.Name {
		next.NetDial.CandidateIPs = nil
	}
	next.Provider, next.Region = "onedrive", region.Name
	return r.switchAccount(next, region, &cred)
}

func (r *runtimeState) configureWebDAV(p state.M) state.Response {
	next := r.cfg
	next.Provider = "webdav"
	w := &next.WebDAV
	for key, dst := range map[string]*string{"endpoint": &w.Endpoint, "username": &w.Username, "rootPath": &w.RootPath} {
		if v, ok := p[key]; ok {
			str, valid := v.(string)
			if !valid {
				return state.Invalid()
			}
			*dst = strings.TrimSpace(str)
		}
	}
	if w.Endpoint == "" {
		return state.Invalid()
	}
	if w.RootPath == "" {
		w.RootPath = "MiCloud"
	}
	// A blank password means unchanged, but never forward a saved secret
	// to a new endpoint or username. Whitespace is significant.
	if w.Endpoint != r.cfg.WebDAV.Endpoint || w.Username != r.cfg.WebDAV.Username {
		w.Password = ""
	}
	if v, ok := p["password"]; ok {
		password, valid := v.(string)
		if !valid {
			return state.Invalid()
		}
		if password != "" {
			w.Password = password
		}
	}
	if v, ok := p["quotaBytes"]; ok {
		n, valid := v.(json.Number)
		if !valid {
			return state.Invalid()
		}
		q, err := n.Int64()
		if err != nil || q < 0 {
			return state.Invalid()
		}
		w.QuotaBytes = q
	}
	next.NetDial.CandidateIPs = nil
	return r.switchAccount(next, r.region, nil)
}
func (r *runtimeState) switchOneDrive() state.Response {
	next := r.cfg
	next.Provider = "onedrive"
	next.NetDial.CandidateIPs = nil
	return r.switchAccount(next, r.region, nil)
}

func (r *runtimeState) switchAccount(next config.Config, region config.RegionConfig, cred *auth.Credential) state.Response {
	d, err := newDialer(next)
	if err != nil {
		return state.Invalid()
	}
	raw, err := r.buildProvider(next, region)
	if err != nil {
		return state.Invalid()
	}
	r.workers.stop()
	if r.invalidateCaches() != nil {
		r.renewWorkers()
		return state.Error(500, "CACHE_CLEAR_FAILED")
	}
	configErr := errors.New("configuration write failed")
	save := func() error {
		if r.persist(next) != nil {
			return configErr
		}
		return nil
	}
	if cred != nil {
		err = r.auth.SaveWithCommit(*cred, save)
	} else {
		err = save()
	}
	if err != nil {
		r.renewWorkers()
		switch err {
		case configErr:
			return state.Error(500, "CONFIG_WRITE_FAILED")
		case auth.ErrRollback:
			return state.Error(500, "OAUTH_ROLLBACK_FAILED")
		}
		return state.Error(500, "OAUTH_WRITE_FAILED")
	}
	r.cfg, r.region, r.rawProvider, r.dialer = next, region, raw, d
	r.accountGen++
	r.transport.swap(d)
	r.attachCaches()
	clear(r.sessions)
	clear(r.deviceSessions)
	data := state.M{"provider": next.Provider, "configured": r.providerConfigured()}
	if cred != nil {
		data["status"] = "authorized"
		data["retryable"] = false
	}
	return state.OK(data)
}
func (r *runtimeState) invalidateCaches() error {
	var err error
	if r.mediaLRU != nil {
		err = r.mediaLRU.Clear()
	}
	if r.stateCache != nil {
		err = errors.Join(err, r.stateCache.Clear())
	}
	return err
}
func (r *runtimeState) clearCaches() state.Response {
	r.workers.stop()
	defer r.renewWorkers()
	if r.invalidateCaches() != nil {
		return state.Error(500, "CACHE_CLEAR_FAILED")
	}
	stats := r.cacheStats()
	stats["cleared"] = true
	return state.OK(stats)
}
