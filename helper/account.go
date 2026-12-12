package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	thottSiteURL = "https://thott.bot"
	thottMCPURL  = "https://mcp.thott.bot"
	thottScope   = "mcp"
)

func addonUserAgent() string {
	v := strings.TrimSpace(version)
	if v == "" {
		v = "dev"
	}
	return fmt.Sprintf("thott-bot-app/%s (%s/%s)", v, runtime.GOOS, runtime.GOARCH)
}

type accountToken struct {
	ClientID     string `json:"clientId"`
	AccessToken  string `json:"accessToken"`
	RefreshToken string `json:"refreshToken,omitempty"`
	ExpiresAt    int64  `json:"expiresAt"`
}

type pendingAuth struct {
	clientID    string
	redirectURI string
	verifier    string
	state       string
	expiresAt   time.Time
}

type accountStore struct {
	mu          sync.Mutex
	refreshMu   sync.Mutex
	path        string
	siteURL     string
	mcpURL      string
	client      *http.Client
	token       *accountToken
	pending     *pendingAuth
	regURI      string
	regClientID string
	authErr     string
	onChange    func()
	onSignOut   func()
}

func newAccountStore(onChange func()) *accountStore {
	s := &accountStore{
		path:     filepath.Join(configDir(), "account.json"),
		siteURL:  thottSiteURL,
		mcpURL:   thottMCPURL,
		client:   &http.Client{Timeout: 15 * time.Second},
		onChange: onChange,
	}
	s.load()
	return s
}

func (a *accountStore) load() {
	data, err := os.ReadFile(a.path)
	if errors.Is(err, fs.ErrNotExist) {
		return
	}
	var tok accountToken
	if err == nil && json.Unmarshal(data, &tok) == nil && tok.AccessToken != "" {
		a.mu.Lock()
		a.token = &tok
		a.mu.Unlock()
	}
}

func (a *accountStore) save(tok *accountToken) error {
	data, err := json.MarshalIndent(tok, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(a.path), 0o700); err != nil {
		return err
	}
	if err := writeFileAtomic(a.path, append(data, '\n')); err != nil {
		return err
	}
	_ = os.Chmod(a.path, 0o600)
	return nil
}

func (a *accountStore) signedIn() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.token != nil && a.token.AccessToken != ""
}

func (a *accountStore) authError() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.authErr
}

func (a *accountStore) signOut() {
	a.signOutWithReason("")
}

func (a *accountStore) signOutWithReason(reason string) {
	a.mu.Lock()
	a.token = nil
	a.pending = nil
	a.authErr = reason
	onSignOut := a.onSignOut
	onChange := a.onChange
	a.mu.Unlock()
	_ = os.Remove(a.path)
	if onSignOut != nil {
		onSignOut()
	}
	if onChange != nil {
		onChange()
	}
}

func (a *accountStore) signOutIfToken(failedToken, reason string) {
	a.mu.Lock()
	same := a.token != nil && a.token.AccessToken == failedToken
	a.mu.Unlock()
	if same {
		a.signOutWithReason(reason)
	}
}

func (a *accountStore) accessToken(ctx context.Context) (string, error) {
	return a.resolveToken(ctx, "")
}

// forceRefresh handles a 401 by refreshing once under refreshMu. If another goroutine
// already rotated past failedToken, it returns the newer access token without double-refreshing.
func (a *accountStore) forceRefresh(ctx context.Context, failedToken string) (string, error) {
	return a.resolveToken(ctx, failedToken)
}

func (a *accountStore) resolveToken(ctx context.Context, failedToken string) (string, error) {
	a.mu.Lock()
	tok := a.token
	a.mu.Unlock()
	if tok == nil || tok.AccessToken == "" {
		return "", errors.New("not signed in")
	}
	if failedToken == "" && (tok.ExpiresAt == 0 || time.Now().Unix() < tok.ExpiresAt-60) {
		return tok.AccessToken, nil
	}
	if failedToken != "" && tok.AccessToken != failedToken {
		return tok.AccessToken, nil
	}
	a.refreshMu.Lock()
	defer a.refreshMu.Unlock()
	a.mu.Lock()
	tok = a.token
	a.mu.Unlock()
	if tok == nil || tok.AccessToken == "" {
		return "", errors.New("not signed in")
	}
	if failedToken == "" && (tok.ExpiresAt == 0 || time.Now().Unix() < tok.ExpiresAt-60) {
		return tok.AccessToken, nil
	}
	if failedToken != "" && tok.AccessToken != failedToken {
		return tok.AccessToken, nil
	}
	if tok.RefreshToken == "" || tok.ClientID == "" {
		if failedToken != "" {
			a.signOutIfToken(failedToken, "Your session expired. Sign in again.")
		}
		return "", errors.New("sign-in expired")
	}
	// Detach from caller ctx so exiting WoW mid-upload doesn't lose a rotated refresh token.
	refreshCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	fresh, revoked, err := a.refresh(refreshCtx, *tok)
	if err != nil {
		if revoked {
			a.mu.Lock()
			stillSame := a.token != nil && a.token.RefreshToken == tok.RefreshToken
			a.mu.Unlock()
			if stillSame {
				a.signOutWithReason("Your session expired. Sign in again.")
			}
		}
		return "", err
	}
	a.mu.Lock()
	if a.token == nil || a.token.RefreshToken != tok.RefreshToken {
		a.mu.Unlock()
		return "", errors.New("not signed in")
	}
	a.token = &fresh
	a.mu.Unlock()
	if err := a.save(&fresh); err != nil {
		// Retry once so a transient disk blip never strands a rotated refresh token.
		if err2 := a.save(&fresh); err2 != nil {
			logf("Couldn't persist refreshed account token: %v", err2)
		}
	}
	return fresh.AccessToken, nil
}

// doAuthed runs an authenticated HTTP request, retrying once with a forced token refresh on 401.
func (a *accountStore) doAuthed(ctx context.Context, client *http.Client, build func(token string) (*http.Request, error)) (*http.Response, error) {
	tok, err := a.accessToken(ctx)
	if err != nil {
		return nil, err
	}
	req, err := build(tok)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", addonUserAgent())
	resp, err := client.Do(req)
	if err != nil || resp.StatusCode != http.StatusUnauthorized {
		return resp, err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
	resp.Body.Close()

	fresh, err := a.forceRefresh(ctx, tok)
	if err != nil {
		return nil, err
	}
	req2, err := build(fresh)
	if err != nil {
		return nil, err
	}
	req2.Header.Set("User-Agent", addonUserAgent())
	resp2, err := client.Do(req2)
	if err != nil {
		return nil, err
	}
	if resp2.StatusCode == http.StatusUnauthorized {
		a.signOutIfToken(fresh, "Your session expired. Sign in again.")
	}
	return resp2, nil
}

func (a *accountStore) refresh(ctx context.Context, tok accountToken) (accountToken, bool, error) {
	form := url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {tok.RefreshToken},
		"client_id":     {tok.ClientID},
		"resource":      {a.mcpURL + "/mcp"},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.siteURL+"/token", strings.NewReader(form.Encode()))
	if err != nil {
		return accountToken{}, false, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("User-Agent", addonUserAgent())
	resp, err := a.client.Do(req)
	if err != nil {
		return accountToken{}, false, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode != http.StatusOK {
		bodyStr := string(body)
		revoked := resp.StatusCode == http.StatusUnauthorized ||
			(resp.StatusCode == http.StatusBadRequest && (strings.Contains(bodyStr, "invalid_grant") || strings.Contains(bodyStr, "invalid_client")))
		return accountToken{}, revoked, fmt.Errorf("token refresh failed (%d)", resp.StatusCode)
	}
	var out struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		ExpiresIn    int64  `json:"expires_in"`
	}
	if err := json.Unmarshal(body, &out); err != nil || out.AccessToken == "" {
		return accountToken{}, false, errors.New("invalid token response")
	}
	next := accountToken{
		ClientID:     tok.ClientID,
		AccessToken:  out.AccessToken,
		RefreshToken: firstOf(out.RefreshToken, tok.RefreshToken),
	}
	if out.ExpiresIn > 0 {
		next.ExpiresAt = time.Now().Unix() + out.ExpiresIn
	} else {
		next.ExpiresAt = time.Now().Unix() + 3600
	}
	return next, false, nil
}

// beginSignIn prepares an OAuth 2.1 + PKCE authorization URL targeting redirectURI
// so the user's browser completes sign-in linearly in one tab.
func (a *accountStore) beginSignIn(ctx context.Context, redirectURI string) (string, error) {
	a.mu.Lock()
	clientID := ""
	if a.regURI == redirectURI && a.regClientID != "" {
		clientID = a.regClientID
	}
	a.mu.Unlock()

	if clientID == "" {
		var err error
		clientID, err = a.registerClient(ctx, redirectURI)
		if err != nil {
			return "", err
		}
		a.mu.Lock()
		a.regURI = redirectURI
		a.regClientID = clientID
		a.mu.Unlock()
	}

	verifier := randomBase64URL(32)
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])
	state := randomBase64URL(16)

	a.mu.Lock()
	a.pending = &pendingAuth{
		clientID:    clientID,
		redirectURI: redirectURI,
		verifier:    verifier,
		state:       state,
		expiresAt:   time.Now().Add(10 * time.Minute),
	}
	a.mu.Unlock()

	params := url.Values{
		"response_type":         {"code"},
		"client_id":             {clientID},
		"redirect_uri":          {redirectURI},
		"scope":                 {thottScope},
		"state":                 {state},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
		"resource":              {a.mcpURL + "/mcp"},
	}
	return a.siteURL + "/authorize?" + params.Encode(), nil
}

// consumePendingState validates and clears a pending sign-in state for error callbacks
// so /oauth/callback only redirects with the local UI token when state matches an active flow.
func (a *accountStore) consumePendingState(state string) bool {
	if state == "" {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.pending == nil || a.pending.state != state || time.Now().After(a.pending.expiresAt) {
		return false
	}
	a.pending = nil
	return true
}

// finishSignIn validates the OAuth callback state, exchanges the code for tokens,
// persists them locally, and clears the pending flow.
func (a *accountStore) finishSignIn(ctx context.Context, state, code string) error {
	a.mu.Lock()
	p := a.pending
	if p == nil || p.state != state || time.Now().After(p.expiresAt) {
		a.mu.Unlock()
		return errors.New("invalid or expired sign-in state")
	}
	a.pending = nil
	a.mu.Unlock()

	tok, err := a.exchangeCode(ctx, p.clientID, p.redirectURI, p.verifier, code)
	if err != nil {
		return err
	}
	a.mu.Lock()
	a.token = &tok
	a.authErr = ""
	a.mu.Unlock()
	if err := a.save(&tok); err != nil {
		return err
	}
	logf("Signed in to thott.bot for character sync")
	if a.onChange != nil {
		a.onChange()
	}
	return nil
}

func (a *accountStore) registerClient(ctx context.Context, redirectURI string) (string, error) {
	payload, _ := json.Marshal(map[string]any{
		"client_name":                "thott.bot",
		"redirect_uris":              []string{redirectURI},
		"grant_types":                []string{"authorization_code", "refresh_token"},
		"response_types":             []string{"code"},
		"token_endpoint_auth_method": "none",
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.siteURL+"/register", bytes.NewReader(payload))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", addonUserAgent())
	resp, err := a.client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("client registration failed (%d)", resp.StatusCode)
	}
	var out struct {
		ClientID string `json:"client_id"`
	}
	if err := json.Unmarshal(body, &out); err != nil || out.ClientID == "" {
		return "", errors.New("missing client_id from registration")
	}
	return out.ClientID, nil
}

func (a *accountStore) exchangeCode(ctx context.Context, clientID, redirectURI, verifier, code string) (accountToken, error) {
	form := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"redirect_uri":  {redirectURI},
		"client_id":     {clientID},
		"code_verifier": {verifier},
		"resource":      {a.mcpURL + "/mcp"},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.siteURL+"/token", strings.NewReader(form.Encode()))
	if err != nil {
		return accountToken{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("User-Agent", addonUserAgent())
	resp, err := a.client.Do(req)
	if err != nil {
		return accountToken{}, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode != http.StatusOK {
		return accountToken{}, fmt.Errorf("token exchange failed (%d)", resp.StatusCode)
	}
	var out struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		ExpiresIn    int64  `json:"expires_in"`
	}
	if err := json.Unmarshal(body, &out); err != nil || out.AccessToken == "" {
		return accountToken{}, errors.New("invalid token exchange response")
	}
	tok := accountToken{
		ClientID:     clientID,
		AccessToken:  out.AccessToken,
		RefreshToken: out.RefreshToken,
	}
	if out.ExpiresIn > 0 {
		tok.ExpiresAt = time.Now().Unix() + out.ExpiresIn
	} else {
		tok.ExpiresAt = time.Now().Unix() + 3600
	}
	return tok, nil
}

func randomBase64URL(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

func cryptoRandFloat() float64 {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return float64(binary.LittleEndian.Uint64(b[:])>>11) / (1 << 53)
}

// fullJitterBackoff computes AWS-style Exponential Backoff with Full Jitter:
// random in [0, min(cap, base * 2^attempt)], respecting Retry-After when larger.
func fullJitterBackoff(attempt int, base, capDur, retryAfter time.Duration) time.Duration {
	if attempt < 0 {
		attempt = 0
	}
	ceil := base
	for i := 0; i < attempt && ceil < capDur; i++ {
		ceil *= 2
		if ceil > capDur {
			ceil = capDur
		}
	}
	// Keep a tiny 1s floor so immediate 0ms tight spins never happen.
	wait := time.Second + time.Duration(cryptoRandFloat()*float64(ceil))
	if wait > capDur {
		wait = capDur
	}
	if retryAfter > wait {
		if retryAfter > capDur {
			return capDur
		}
		return retryAfter
	}
	return wait
}

// jitteredInterval spreads periodic polling by +/- spread (e.g. 0.15 = +/-15%) to avoid thundering herds.
func jitteredInterval(d time.Duration, spread float64) time.Duration {
	factor := 1 + (cryptoRandFloat()*2-1)*spread
	return time.Duration(float64(d) * factor)
}

func parseRetryAfter(h string) time.Duration {
	h = strings.TrimSpace(h)
	if h == "" {
		return 0
	}
	if secs, err := strconv.Atoi(h); err == nil && secs > 0 {
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(h); err == nil {
		if d := time.Until(t); d > 0 {
			return d
		}
	}
	return 0
}
