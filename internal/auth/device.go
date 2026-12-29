package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	deviceCodeGrantType   = "urn:ietf:params:oauth:grant-type:device_code"
	deviceResponseLimit   = 64 << 10
	defaultDeviceInterval = 5
	minDeviceInterval     = 1
	maxDeviceInterval     = 60
	defaultDeviceExpires  = 900
)

// DeviceCodeResponse holds the user-facing verification prompt and polling
// metadata returned by the OAuth 2.0 device authorization endpoint.
// DeviceCode is intentionally omitted from JSON serialization, String, and Redacted.
type DeviceCodeResponse struct {
	UserCode        string `json:"userCode"`
	DeviceCode      string `json:"-"`
	VerificationURI string `json:"verificationUri"`
	ExpiresIn       int    `json:"expiresIn"`
	Interval        int    `json:"interval"`
	Message         string `json:"message,omitempty"`
	AuthBase        string `json:"authBase"`
	Tenant          string `json:"tenant"`
	ClientID        string `json:"clientId"`
}

func (r DeviceCodeResponse) String() string { return "DeviceCodeResponse(redacted)" }

// Redacted returns a secret-free summary safe for logs and UI status payloads.
func (r DeviceCodeResponse) Redacted() map[string]any {
	return map[string]any{
		"userCode":        r.UserCode,
		"verificationUri": r.VerificationURI,
		"expiresIn":       r.ExpiresIn,
		"interval":        r.Interval,
		"message":         r.Message,
		"authBase":        r.AuthBase,
		"tenant":          r.Tenant,
		"hasDeviceCode":   r.DeviceCode != "",
		"hasClientId":     r.ClientID != "",
	}
}

type deviceCodeWire struct {
	DeviceCode      string `json:"device_code"`
	UserCode        string `json:"user_code"`
	VerificationURI string `json:"verification_uri"`
	ExpiresIn       int    `json:"expires_in"`
	Interval        int    `json:"interval"`
	Message         string `json:"message"`
	Error           string `json:"error"`
}

// StartDeviceCode initiates an OAuth 2.0 device authorization flow.
func StartDeviceCode(ctx context.Context, client *http.Client, authBase, tenant, clientID, scope string) (DeviceCodeResponse, error) {
	clientID = strings.TrimSpace(clientID)
	if clientID == "" {
		return DeviceCodeResponse{}, errors.New("client_id is required")
	}
	base, err := validateDeviceAuthBase(authBase)
	if err != nil {
		return DeviceCodeResponse{}, err
	}
	tenant = orDefault(strings.TrimSpace(tenant), "consumers")
	scope = orDefault(strings.TrimSpace(scope), DefaultScope)
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}

	endpoint := base + "/" + url.PathEscape(tenant) + "/oauth2/v2.0/devicecode"
	form := url.Values{
		"client_id": {clientID},
		"scope":     {scope},
	}
	status, body, err := postDeviceForm(ctx, client, endpoint, form, "oauth device code")
	if err != nil {
		return DeviceCodeResponse{}, err
	}

	var wire deviceCodeWire
	if err := json.Unmarshal(body, &wire); err != nil {
		return DeviceCodeResponse{}, fmt.Errorf("oauth device code invalid response (http %d)", status)
	}
	if status != http.StatusOK {
		return DeviceCodeResponse{}, fmt.Errorf("oauth device code error (http %d, code=%s)", status, sanitizeOAuthErrorCode(wire.Error))
	}
	if wire.Error != "" {
		return DeviceCodeResponse{}, fmt.Errorf("oauth device code error (http %d, code=%s)", status, sanitizeOAuthErrorCode(wire.Error))
	}
	if strings.TrimSpace(wire.DeviceCode) == "" {
		return DeviceCodeResponse{}, errors.New("oauth device code response missing device_code")
	}
	userCode := strings.TrimSpace(wire.UserCode)
	if userCode == "" {
		return DeviceCodeResponse{}, errors.New("oauth device code response missing user_code")
	}
	verificationURI := strings.TrimSpace(wire.VerificationURI)
	if verificationURI == "" {
		return DeviceCodeResponse{}, errors.New("oauth device code response missing verification_uri")
	}
	if err := validateVerificationURI(verificationURI); err != nil {
		return DeviceCodeResponse{}, err
	}

	interval := wire.Interval
	if interval <= 0 {
		interval = defaultDeviceInterval
	} else if interval > maxDeviceInterval {
		interval = maxDeviceInterval
	}
	if interval < minDeviceInterval {
		interval = minDeviceInterval
	}
	expiresIn := wire.ExpiresIn
	if expiresIn <= 0 {
		expiresIn = defaultDeviceExpires
	}

	return DeviceCodeResponse{
		UserCode:        userCode,
		DeviceCode:      wire.DeviceCode,
		VerificationURI: verificationURI,
		ExpiresIn:       expiresIn,
		Interval:        interval,
		Message:         wire.Message,
		AuthBase:        base,
		Tenant:          tenant,
		ClientID:        clientID,
	}, nil
}

// PollDeviceCode performs a single OAuth 2.0 device token polling request and
// persists the resulting credential atomically via s.Save on authorization success.
func (s *Store) PollDeviceCode(ctx context.Context, authBase, tenant, clientID, deviceCode string) (cred Credential, pending bool, slowDown bool, err error) {
	cred, pending, slowDown, err = s.PollDeviceCodeResult(ctx, authBase, tenant, clientID, deviceCode)
	if err == nil && !pending {
		if err = s.Save(cred); err != nil {
			cred = Credential{}
		}
	}
	return
}

// DevicePollError contains only a fixed, public OAuth classification.
type DevicePollError struct{ Code string }

func (e *DevicePollError) Error() string { return "oauth device token error: " + e.Code }

// PollDeviceCodeResult does not publish credentials. The caller can validate
// its session and commit config and credentials together after the request.
func (s *Store) PollDeviceCodeResult(ctx context.Context, authBase, tenant, clientID, deviceCode string) (cred Credential, pending bool, slowDown bool, err error) {
	clientID = strings.TrimSpace(clientID)
	if clientID == "" {
		return Credential{}, false, false, errors.New("client_id is required")
	}
	if strings.TrimSpace(deviceCode) == "" {
		return Credential{}, false, false, errors.New("device_code is required")
	}
	base, err := validateDeviceAuthBase(authBase)
	if err != nil {
		return Credential{}, false, false, err
	}
	tenant = orDefault(strings.TrimSpace(tenant), "consumers")

	endpoint := base + "/" + url.PathEscape(tenant) + "/oauth2/v2.0/token"
	form := url.Values{
		"grant_type":  {deviceCodeGrantType},
		"client_id":   {clientID},
		"device_code": {deviceCode},
	}
	status, body, err := postDeviceForm(ctx, s.client, endpoint, form, "oauth device token")
	if err != nil || status >= 500 || status == 408 || status == 429 {
		return Credential{}, false, false, &DevicePollError{"transient_error"}
	}
	var tok TokenResponse
	if err := json.Unmarshal(body, &tok); err != nil {
		return Credential{}, false, false, fmt.Errorf("oauth device token invalid response (http %d)", status)
	}
	if status != http.StatusOK || tok.AccessToken == "" || tok.Error != "" {
		switch strings.TrimSpace(tok.Error) {
		case "authorization_pending":
			return Credential{}, true, false, nil
		case "slow_down":
			return Credential{}, true, true, nil
		case "temporarily_unavailable", "server_error":
			return Credential{}, false, false, &DevicePollError{"transient_error"}
		case "authorization_declined", "expired_token", "bad_verification_code", "access_denied", "invalid_grant", "invalid_client":
			return Credential{}, false, false, &DevicePollError{strings.TrimSpace(tok.Error)}
		default:
			return Credential{}, false, false, &DevicePollError{"unexpected_response"}
		}
	}

	expiresIn := tok.ExpiresIn
	if expiresIn <= 0 {
		expiresIn = 3600
	}
	s.mu.Lock()
	now := s.now()
	s.mu.Unlock()
	cred = Credential{
		Source:        SourceAzureDevice,
		ClientID:      clientID,
		Tenant:        tenant,
		TokenEndpoint: endpoint,
		AccessToken:   tok.AccessToken,
		RefreshToken:  tok.RefreshToken,
		TokenType:     orDefault(tok.TokenType, "Bearer"),
		Scope:         orDefault(tok.Scope, DefaultScope),
		Expiry:        now.Add(time.Duration(expiresIn) * time.Second),
	}
	return cred, false, false, nil
}

func postDeviceForm(ctx context.Context, client *http.Client, endpoint string, form url.Values, label string) (int, []byte, error) {
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return 0, nil, errors.New(label + " request build failed")
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Cache-Control", "no-store")
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, errors.New(label + " request failed")
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, deviceResponseLimit+1))
	if err != nil {
		return 0, nil, errors.New(label + " read failed")
	}
	if len(body) > deviceResponseLimit {
		return 0, nil, errors.New(label + " response exceeded size limit")
	}
	return resp.StatusCode, body, nil
}

func validateDeviceAuthBase(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.Contains(trimmed, "#") {
		return "", errors.New("authBase must use https or loopback http")
	}
	trimmed = strings.TrimRight(trimmed, "/")
	u, err := url.Parse(trimmed)
	if err != nil || u.Host == "" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", errors.New("authBase must use https or loopback http")
	}
	if u.Scheme != "https" && !isLoopbackHTTP(u) {
		return "", errors.New("authBase must use https or loopback http")
	}
	return trimmed, nil
}

func validateVerificationURI(raw string) error {
	if strings.Contains(raw, "#") {
		return errors.New("oauth device code verification_uri must use https or loopback http")
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.Hostname() == "" || u.User != nil || u.Fragment != "" {
		return errors.New("oauth device code verification_uri must use https or loopback http")
	}
	if u.Scheme != "https" && !isLoopbackHTTP(u) {
		return errors.New("oauth device code verification_uri must use https or loopback http")
	}
	return nil
}

func sanitizeOAuthErrorCode(code string) string {
	code = strings.TrimSpace(code)
	if code == "" || len(code) > 64 {
		return "unexpected_response"
	}
	for i := 0; i < len(code); i++ {
		c := code[i]
		isValid := (c >= 'a' && c <= 'z') ||
			(c >= 'A' && c <= 'Z') ||
			(c >= '0' && c <= '9') ||
			c == '_' || c == '-' || c == '.'
		if !isValid {
			return "unexpected_response"
		}
	}
	return code
}
