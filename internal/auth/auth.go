// Package auth obtains and caches Azure B2C tokens (client_credentials).
package auth

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// TokenSkew refreshes the token when less than this remains.
const TokenSkew = 60 * time.Second

// Config is the subset of config.json needed to authenticate.
type Config struct {
	AuthURL      string
	Policy       string
	SaaSTenantID string
	APIKey       string
	ClientID     string
	ClientSecret string
	Scope        string
}

// Token is the B2C response contract.
type Token struct {
	AccessToken string `json:"access_token"`
	TokenType   string `json:"token_type"`
	NotBefore   int64  `json:"not_before"`
	ExpiresIn   int64  `json:"expires_in"`
	ExpiresOn   int64  `json:"expires_on"`
	Resource    string `json:"resource"`
}

// Error marks a non-recoverable authentication failure (exit code 3).
type Error struct {
	Detail string
	Status int
}

func (e *Error) Error() string { return "autenticación: " + e.Detail }

// Provider caches one token in memory for the lifetime of the process.
type Provider struct {
	cfg Config
	hc  *http.Client
	now func() time.Time

	mu     sync.Mutex
	token  string
	expiry time.Time
}

// New builds a Provider. now may be nil (time.Now).
func New(cfg Config, hc *http.Client, now func() time.Time) *Provider {
	if now == nil {
		now = time.Now
	}
	if hc == nil {
		hc = &http.Client{Timeout: 30 * time.Second}
	}
	return &Provider{cfg: cfg, hc: hc, now: now}
}

// Token returns a valid access token, refreshing it when needed.
func (p *Provider) Token(ctx context.Context) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.token != "" && p.now().Add(TokenSkew).Before(p.expiry) {
		return p.token, nil
	}
	return p.refresh(ctx)
}

// Invalidate drops the cached token (used after a 401).
func (p *Provider) Invalidate() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.token = ""
	p.expiry = time.Time{}
}

func (p *Provider) refresh(ctx context.Context) (string, error) {
	endpoint, err := p.endpoint()
	if err != nil {
		return "", err
	}
	form := url.Values{
		"grant_type":    {"client_credentials"},
		"client_id":     {p.cfg.ClientID},
		"client_secret": {p.cfg.ClientSecret},
		"scope":         {p.cfg.Scope},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return "", &Error{Detail: err.Error()}
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")

	res, err := p.hc.Do(req)
	if err != nil {
		return "", &Error{Detail: err.Error()}
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return "", &Error{Detail: err.Error()}
	}
	if res.StatusCode != http.StatusOK {
		return "", &Error{Status: res.StatusCode, Detail: describeFailure(res.StatusCode, raw)}
	}
	var tok Token
	if err := json.Unmarshal(raw, &tok); err != nil {
		return "", &Error{Status: res.StatusCode, Detail: "respuesta ilegible: " + err.Error()}
	}
	if tok.AccessToken == "" {
		return "", &Error{Status: res.StatusCode, Detail: "respuesta sin access_token"}
	}
	expiry := p.now().Add(time.Duration(tok.ExpiresIn) * time.Second)
	if tok.ExpiresOn > 0 {
		expiry = time.Unix(tok.ExpiresOn, 0)
	}
	if tok.ExpiresIn <= 0 && tok.ExpiresOn <= 0 {
		return "", &Error{Status: res.StatusCode, Detail: "respuesta sin expires_in ni expires_on"}
	}
	p.token = tok.AccessToken
	p.expiry = expiry
	return tok.AccessToken, nil
}

func (p *Provider) endpoint() (string, error) {
	u, err := url.Parse(p.cfg.AuthURL)
	if err != nil {
		return "", &Error{Detail: "auth_url inválida: " + err.Error()}
	}
	q := u.Query()
	q.Set("p", p.cfg.Policy)
	q.Set("saasTenantId", p.cfg.SaaSTenantID)
	q.Set("apiKey", p.cfg.APIKey)
	u.RawQuery = q.Encode()
	return u.String(), nil
}

// describeFailure surfaces the B2C error shape
// {"error":"invalid_client","error_description":"AADB2C90018: ..."}.
func describeFailure(status int, raw []byte) string {
	var payload struct {
		Error       string `json:"error"`
		Description string `json:"error_description"`
	}
	var parts []string
	if err := json.Unmarshal(raw, &payload); err == nil {
		if payload.Error != "" {
			parts = append(parts, payload.Error)
		}
		if payload.Description != "" {
			parts = append(parts, firstLine(payload.Description))
		}
	}
	detail := strings.Join(parts, ": ")
	if detail == "" {
		detail = snippet(raw)
	}
	return fmt.Sprintf("HTTP %d: %s", status, detail)
}

func firstLine(s string) string {
	if i := strings.IndexAny(s, "\r\n"); i >= 0 {
		s = s[:i]
	}
	return strings.TrimSpace(s)
}

func snippet(b []byte) string {
	s := strings.TrimSpace(string(b))
	if len(s) > 400 {
		s = s[:400] + "…"
	}
	if s == "" {
		return "(cuerpo vacío)"
	}
	return s
}
