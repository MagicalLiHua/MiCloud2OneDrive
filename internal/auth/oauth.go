package auth

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/huali/m2od/internal/config"
)

const (
	SourceAzurePKCE    = "azure_pkce"
	SourceAzureDevice  = "azure_device"
	SourceRcloneImport = "rclone_import"

	DefaultScope = "Files.ReadWrite.All offline_access"
)

// Credential stores user-owned OAuth state. Never contains a hardcoded ClientID.
type Credential struct {
	// An opaque local account binding, preserved across token rotations. Not
	// derived from a token: delegated /me accounts may share tenant and client.
	CacheID       string    `json:"cacheId,omitempty"`
	Source        string    `json:"source"`
	ClientID      string    `json:"clientId"`
	Tenant        string    `json:"tenant"`
	TokenEndpoint string    `json:"tokenEndpoint"`
	AccessToken   string    `json:"accessToken"`
	RefreshToken  string    `json:"refreshToken,omitempty"`
	TokenType     string    `json:"tokenType"`
	Scope         string    `json:"scope,omitempty"`
	DriveID       string    `json:"driveId,omitempty"`
	DriveType     string    `json:"driveType,omitempty"`
	Expiry        time.Time `json:"expiry"`
}

// Redacted returns a safe, secret-free summary suitable for dashboards and logs.
func (c Credential) Redacted() map[string]any {
	var exp any
	var ttl any
	if !c.Expiry.IsZero() {
		exp = c.Expiry.Unix()
		ttl = max(0, time.Until(c.Expiry).Milliseconds())
	}
	return map[string]any{
		"source":        c.Source,
		"configured":    c.AccessToken != "" || c.RefreshToken != "",
		"hasRefresh":    c.RefreshToken != "",
		"hasClientId":   c.ClientID != "",
		"tenant":        c.Tenant,
		"driveType":     c.DriveType,
		"expiresAtUnix": exp,
		"ttlMs":         ttl,
	}
}

func (c Credential) String() string { return "Credential(redacted)" }

type rcloneToken struct {
	AccessToken  string    `json:"access_token"`
	TokenType    string    `json:"token_type"`
	RefreshToken string    `json:"refresh_token"`
	Expiry       time.Time `json:"expiry"`
}

// ParseRcloneTokenJSON parses the JSON emitted by `rclone authorize "onedrive"`.
// Callers must supply their own clientID and tokenEndpoint (zero hardcoded IDs).
func ParseRcloneTokenJSON(raw []byte, clientID, tenant, tokenEndpoint string) (Credential, error) {
	if strings.TrimSpace(clientID) == "" {
		return Credential{}, errors.New("client_id is required (no hardcoded third-party ID)")
	}
	if _, err := url.ParseRequestURI(tokenEndpoint); err != nil {
		return Credential{}, errors.New("invalid token endpoint")
	}
	var tok rcloneToken
	if err := json.Unmarshal(bytes.TrimSpace(raw), &tok); err != nil {
		return Credential{}, errors.New("invalid rclone token json")
	}
	if tok.AccessToken == "" && tok.RefreshToken == "" {
		return Credential{}, errors.New("rclone token missing access_token and refresh_token")
	}
	if tok.RefreshToken == "" && (tok.Expiry.IsZero() || !tok.Expiry.After(time.Now())) {
		return Credential{}, errors.New("access-only rclone token requires a future expiry")
	}
	if tok.TokenType == "" {
		tok.TokenType = "Bearer"
	}
	if tenant == "" {
		tenant = "consumers"
	}
	return Credential{
		Source:        SourceRcloneImport,
		ClientID:      strings.TrimSpace(clientID),
		Tenant:        tenant,
		TokenEndpoint: tokenEndpoint,
		AccessToken:   tok.AccessToken,
		RefreshToken:  tok.RefreshToken,
		TokenType:     tok.TokenType,
		Scope:         DefaultScope,
		Expiry:        tok.Expiry,
	}, nil
}

// ParseRcloneConfSection extracts a single [remoteName] OneDrive section from a
// user-provided rclone.conf without storing the full file or other remotes.
// Fails closed if neither the section nor fallbackClientID supplies a client_id.
func ParseRcloneConfSection(raw []byte, remoteName, fallbackClientID, authBase string) (Credential, error) {
	if strings.TrimSpace(remoteName) == "" {
		return Credential{}, errors.New("remote name required")
	}
	sc := bufio.NewScanner(bytes.NewReader(raw))
	sc.Buffer(make([]byte, 0, 64<<10), 256<<10)
	target := "[" + remoteName + "]"
	inSection := false
	found := false
	vals := map[string]string{}
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			if inSection {
				break
			}
			if line == target {
				inSection = true
				found = true
			}
			continue
		}
		if !inSection {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		vals[strings.ToLower(strings.TrimSpace(k))] = strings.TrimSpace(v)
	}
	if err := sc.Err(); err != nil {
		return Credential{}, errors.New("failed reading rclone config")
	}
	if !found {
		return Credential{}, fmt.Errorf("remote section %q not found", remoteName)
	}
	if t := strings.ToLower(vals["type"]); t != "" && t != "onedrive" {
		return Credential{}, fmt.Errorf("remote type %q is not onedrive", t)
	}
	clientID := vals["client_id"]
	if clientID == "" {
		clientID = strings.TrimSpace(fallbackClientID)
	}
	global, _ := config.RegionProfile("global")
	authBase = strings.TrimRight(orDefault(authBase, global.AuthBase), "/")
	if strings.EqualFold(vals["region"], "cn") && strings.EqualFold(authBase, global.AuthBase) {
		china, _ := config.RegionProfile("21vianet")
		authBase = china.AuthBase
	}
	base, err := url.Parse(authBase)
	if err != nil || base.Hostname() == "" {
		return Credential{}, errors.New("invalid auth base")
	}
	host := strings.TrimSuffix(strings.ToLower(base.Hostname()), ".")
	tenant := vals["tenant"]
	if host == "chinacloudapi.cn" || strings.HasSuffix(host, ".chinacloudapi.cn") {
		if strings.EqualFold(tenant, "consumers") {
			return Credential{}, errors.New("21Vianet does not support the consumers tenant")
		}
		tenant = orDefault(tenant, "common")
	} else {
		tenant = orDefault(tenant, "consumers")
	}
	endpoint := authBase + "/" + url.PathEscape(tenant) + "/oauth2/v2.0/token"
	cred, err := ParseRcloneTokenJSON([]byte(vals["token"]), clientID, tenant, endpoint)
	if err != nil {
		return Credential{}, err
	}
	cred.DriveID = vals["drive_id"]
	cred.DriveType = vals["drive_type"]
	return cred, nil
}

// PKCEPair holds an S256 verifier/challenge pair and CSRF state.
type PKCEPair struct {
	Verifier  string
	Challenge string
	State     string
}

func NewPKCEPair() (PKCEPair, error) {
	var vBuf [32]byte
	var sBuf [16]byte
	if _, err := rand.Read(vBuf[:]); err != nil {
		return PKCEPair{}, err
	}
	if _, err := rand.Read(sBuf[:]); err != nil {
		return PKCEPair{}, err
	}
	verifier := base64.RawURLEncoding.EncodeToString(vBuf[:])
	sum := sha256.Sum256([]byte(verifier))
	return PKCEPair{
		Verifier:  verifier,
		Challenge: base64.RawURLEncoding.EncodeToString(sum[:]),
		State:     base64.RawURLEncoding.EncodeToString(sBuf[:]),
	}, nil
}

func BuildAuthorizeURL(authBase, tenant, clientID, redirectURI, scope string, pair PKCEPair) (string, error) {
	if clientID == "" || redirectURI == "" {
		return "", errors.New("clientID and redirectURI required")
	}
	if tenant == "" {
		tenant = "consumers"
	}
	if scope == "" {
		scope = DefaultScope
	}
	q := url.Values{
		"client_id":             {clientID},
		"response_type":         {"code"},
		"redirect_uri":          {redirectURI},
		"response_mode":         {"query"},
		"scope":                 {scope},
		"code_challenge":        {pair.Challenge},
		"code_challenge_method": {"S256"},
		"state":                 {pair.State},
	}
	return strings.TrimRight(authBase, "/") + "/" + url.PathEscape(tenant) + "/oauth2/v2.0/authorize?" + q.Encode(), nil
}

type TokenResponse struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int64  `json:"expires_in"`
	Scope        string `json:"scope"`
	Error        string `json:"error"`
}

// TokenSource yields a valid Bearer access token.
type TokenSource interface {
	AccessToken(ctx context.Context) (string, error)
}

// Store is the single-process owner of OAuth token refresh and 0600 persistence.
type Store struct {
	path   string
	client *http.Client
	now    func() time.Time

	mu   sync.Mutex
	cred Credential
}

func NewStore(path string, client *http.Client) *Store {
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	return &Store{path: path, client: client, now: time.Now}
}

func (s *Store) SetClock(now func() time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if now != nil {
		s.now = now
	}
}

func (s *Store) Load() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	raw, err := config.ReadPrivateFile(s.path, 32<<10)
	if err != nil {
		return err
	}
	var c Credential
	if err := json.Unmarshal(raw, &c); err != nil {
		return errors.New("corrupt credential store")
	}
	if c.ClientID == "" || c.TokenEndpoint == "" || (c.AccessToken == "" && c.RefreshToken == "") {
		return errors.New("incomplete credential store")
	}
	if c.CacheID == "" {
		// Upgrade legacy profiles once so a restart uses the same namespace.
		c.CacheID = rand.Text()
		if err := s.writeLocked(c); err != nil {
			return err
		}
	}
	s.cred = c
	return nil
}

func (s *Store) CacheIdentity() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cred.CacheID + ":" + s.cred.DriveID
}

func (s *Store) writeLocked(c Credential) error {
	data, err := json.Marshal(c)
	if err != nil || len(data) > 32<<10 {
		return errors.New("invalid credential size")
	}
	return config.WritePrivateFile(s.path, data)
}

func (s *Store) Save(c Credential) error { return s.SaveWithCommit(c, nil) }

var ErrRollback = errors.New("credential rollback failed")

// SaveWithCommit serializes replacement against token refresh. The callback
// must not re-enter Store. A failed atomic config rename restores the exact
// previous file (or its absence); memory is published only on success.
func (s *Store) SaveWithCommit(c Credential, commit func() error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	var prev []byte
	var err error
	if commit != nil {
		prev, err = config.ReadPrivateFile(s.path, 32<<10)
		if err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	missing := os.IsNotExist(err)
	c.CacheID = rand.Text()
	if err := s.writeLocked(c); err != nil {
		return err
	}
	if commit != nil {
		if err := commit(); err != nil {
			var rollback error
			if missing {
				rollback = os.Remove(s.path)
			} else {
				rollback = config.WritePrivateFile(s.path, prev)
			}
			if rollback != nil {
				return ErrRollback
			}
			return err
		}
	}
	s.cred = c
	return nil
}

func (s *Store) Summary() map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cred.Redacted()
}

// AccessToken returns a cached token when >= 5 min remain, otherwise refreshes
// once under the store mutex and atomically persists the updated credential.
func (s *Store) AccessToken(ctx context.Context) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cred.AccessToken == "" && s.cred.RefreshToken == "" {
		return "", errors.New("oauth credential not configured")
	}
	if s.cred.AccessToken != "" && s.cred.Expiry.After(s.now().Add(5*time.Minute)) {
		return s.cred.AccessToken, nil
	}
	if s.cred.RefreshToken == "" {
		return "", errors.New("oauth token expired without refresh token")
	}
	form := url.Values{
		"client_id":     {s.cred.ClientID},
		"grant_type":    {"refresh_token"},
		"refresh_token": {s.cred.RefreshToken},
		"scope":         {orDefault(s.cred.Scope, DefaultScope)},
	}
	tok, err := postToken(ctx, s.client, s.cred.TokenEndpoint, form)
	if err != nil {
		return "", err
	}
	next := s.cred
	next.AccessToken = tok.AccessToken
	if tok.RefreshToken != "" {
		next.RefreshToken = tok.RefreshToken
	}
	if tok.TokenType != "" {
		next.TokenType = tok.TokenType
	}
	if tok.Scope != "" {
		next.Scope = tok.Scope
	}
	if tok.ExpiresIn <= 0 {
		tok.ExpiresIn = 3600
	}
	next.Expiry = s.now().Add(time.Duration(tok.ExpiresIn) * time.Second)
	if err := s.writeLocked(next); err != nil {
		return "", err
	}
	s.cred = next
	return s.cred.AccessToken, nil
}

// ExchangeAuthCode finishes PKCE authorization and saves the resulting token.
func (s *Store) ExchangeAuthCode(ctx context.Context, authBase, tenant, clientID, redirectURI, code, expectedState, actualState, verifier string) (Credential, error) {
	cred, err := s.ExchangeAuthCodeResult(ctx, authBase, tenant, clientID, redirectURI, code, expectedState, actualState, verifier)
	if err != nil {
		return Credential{}, err
	}
	if err := s.Save(cred); err != nil {
		return Credential{}, err
	}
	return cred, nil
}

// ExchangeAuthCodeResult prepares a credential without publishing it.
func (s *Store) ExchangeAuthCodeResult(ctx context.Context, authBase, tenant, clientID, redirectURI, code, expectedState, actualState, verifier string) (Credential, error) {
	if expectedState == "" || actualState != expectedState {
		return Credential{}, errors.New("oauth state mismatch")
	}
	if tenant == "" {
		tenant = "consumers"
	}
	endpoint := strings.TrimRight(authBase, "/") + "/" + url.PathEscape(tenant) + "/oauth2/v2.0/token"
	form := url.Values{
		"client_id":     {clientID},
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"redirect_uri":  {redirectURI},
		"code_verifier": {verifier},
		"scope":         {DefaultScope},
	}
	tok, err := postToken(ctx, s.client, endpoint, form)
	if err != nil {
		return Credential{}, err
	}
	if tok.ExpiresIn <= 0 {
		tok.ExpiresIn = 3600
	}
	s.mu.Lock()
	now := s.now()
	s.mu.Unlock()
	cred := Credential{
		Source:        SourceAzurePKCE,
		ClientID:      clientID,
		Tenant:        tenant,
		TokenEndpoint: endpoint,
		AccessToken:   tok.AccessToken,
		RefreshToken:  tok.RefreshToken,
		TokenType:     orDefault(tok.TokenType, "Bearer"),
		Scope:         orDefault(tok.Scope, DefaultScope),
		Expiry:        now.Add(time.Duration(tok.ExpiresIn) * time.Second),
	}
	return cred, nil
}

func postToken(ctx context.Context, client *http.Client, endpoint string, form url.Values) (TokenResponse, error) {
	u, err := url.Parse(endpoint)
	if err != nil || (u.Scheme != "https" && !isLoopbackHTTP(u)) {
		return TokenResponse{}, errors.New("token endpoint must use https")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return TokenResponse{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Cache-Control", "no-store")
	resp, err := client.Do(req)
	if err != nil {
		return TokenResponse{}, errors.New("oauth token request failed")
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return TokenResponse{}, errors.New("oauth token read failed")
	}
	var tok TokenResponse
	if err := json.Unmarshal(body, &tok); err != nil {
		return TokenResponse{}, fmt.Errorf("oauth token invalid response (http %d)", resp.StatusCode)
	}
	if resp.StatusCode != http.StatusOK || tok.AccessToken == "" {
		code := tok.Error
		if code == "" {
			code = "unexpected_response"
		}
		return TokenResponse{}, fmt.Errorf("oauth token error (http %d, code=%s)", resp.StatusCode, code)
	}
	return tok, nil
}

func isLoopbackHTTP(u *url.URL) bool {
	if u.Scheme != "http" {
		return false
	}
	h := u.Hostname()
	return h == "127.0.0.1" || h == "::1" || h == "localhost"
}

func orDefault(v, d string) string {
	if v == "" {
		return d
	}
	return v
}
