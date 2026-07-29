package oidc

import (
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
	"strings"
	"sync"
	"time"
)

// Config is installation-level trust configuration. It is supplied through the
// environment rather than the API: it decides who may authenticate at all, so
// it does not belong to tenant data a compromised administrator could edit.
type Config struct {
	Issuer         string
	ClientID       string
	ClientSecret   string
	RedirectURL    string
	Scopes         []string
	AllowedDomains []string
	// Label names the button in the console.
	Label string
	// AllowInsecureIssuer permits a plaintext issuer outside loopback. It exists
	// for the end-to-end suite's in-network mock provider and must never be set
	// in a deployment: without TLS the ID token and client secret are exposed.
	AllowInsecureIssuer bool
}

func (c Config) Enabled() bool {
	return c.Issuer != "" && c.ClientID != "" && c.RedirectURL != ""
}

// Validate reports configuration that is present but unusable, so a broken
// deployment fails at startup rather than at a user's first login.
func (c Config) Validate() error {
	if !c.Enabled() {
		return nil
	}
	issuer, err := url.Parse(c.Issuer)
	if err != nil || issuer.Scheme != "https" && issuer.Scheme != "http" || issuer.Host == "" {
		return errors.New("OIDC_ISSUER must be an absolute http(s) URL")
	}
	if issuer.Scheme != "https" && !isLoopback(issuer.Hostname()) && !c.AllowInsecureIssuer {
		return errors.New("OIDC_ISSUER must use https; set OIDC_ALLOW_INSECURE_ISSUER only for local testing")
	}
	if c.ClientSecret == "" {
		return errors.New("OIDC_CLIENT_SECRET is required")
	}
	if _, err := url.Parse(c.RedirectURL); err != nil {
		return errors.New("the OIDC redirect URL is not a valid URL")
	}
	return nil
}

func isLoopback(host string) bool {
	return host == "localhost" || host == "127.0.0.1" || host == "::1" ||
		strings.HasSuffix(host, ".localhost")
}

// AllowsEmail applies the optional domain allowlist. An empty list allows every
// account the provider authenticates.
func (c Config) AllowsEmail(email string) bool {
	if len(c.AllowedDomains) == 0 {
		return true
	}
	at := strings.LastIndex(email, "@")
	if at < 0 {
		return false
	}
	domain := strings.ToLower(email[at+1:])
	for _, allowed := range c.AllowedDomains {
		if strings.EqualFold(strings.TrimPrefix(allowed, "@"), domain) {
			return true
		}
	}
	return false
}

type discovery struct {
	Issuer                string   `json:"issuer"`
	AuthorizationEndpoint string   `json:"authorization_endpoint"`
	TokenEndpoint         string   `json:"token_endpoint"`
	JWKSURI               string   `json:"jwks_uri"`
	ChallengeMethods      []string `json:"code_challenge_methods_supported"`
}

// Provider is a discovered OIDC provider with a cached key set.
type Provider struct {
	config    Config
	client    *http.Client
	keys      *RemoteKeySet
	mu        sync.Mutex
	metadata  discovery
	fetchedAt time.Time
}

func NewProvider(config Config, client *http.Client) *Provider {
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	return &Provider{config: config, client: client}
}

func (p *Provider) Config() Config { return p.config }

// metadataFor fetches the discovery document once and reuses it.
func (p *Provider) metadataFor(ctx context.Context) (discovery, error) {
	p.mu.Lock()
	if p.metadata.Issuer != "" && time.Since(p.fetchedAt) < time.Hour {
		defer p.mu.Unlock()
		return p.metadata, nil
	}
	p.mu.Unlock()

	endpoint := strings.TrimRight(p.config.Issuer, "/") + "/.well-known/openid-configuration"
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return discovery{}, err
	}
	request.Header.Set("Accept", "application/json")
	response, err := p.client.Do(request)
	if err != nil {
		return discovery{}, errors.New("the identity provider is unreachable")
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return discovery{}, fmt.Errorf("the identity provider discovery document returned status %d", response.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if err != nil {
		return discovery{}, errors.New("the discovery document could not be read")
	}
	var document discovery
	if err := json.Unmarshal(body, &document); err != nil {
		return discovery{}, errors.New("the discovery document is not valid JSON")
	}
	// The issuer in the document must match what was configured, or a
	// misdirected discovery URL could silently swap providers.
	if strings.TrimRight(document.Issuer, "/") != strings.TrimRight(p.config.Issuer, "/") {
		return discovery{}, errors.New("the discovery document issuer does not match OIDC_ISSUER")
	}
	if document.AuthorizationEndpoint == "" || document.TokenEndpoint == "" || document.JWKSURI == "" {
		return discovery{}, errors.New("the discovery document is missing required endpoints")
	}

	p.mu.Lock()
	p.metadata, p.fetchedAt = document, time.Now()
	if p.keys == nil {
		p.keys = NewRemoteKeySet(document.JWKSURI, p.client)
	}
	p.mu.Unlock()
	return document, nil
}

// AuthCodeURL builds the redirect that starts a login.
func (p *Provider) AuthCodeURL(ctx context.Context, state, nonce, verifier string) (string, error) {
	document, err := p.metadataFor(ctx)
	if err != nil {
		return "", err
	}
	endpoint, err := url.Parse(document.AuthorizationEndpoint)
	if err != nil {
		return "", errors.New("the provider authorization endpoint is not a valid URL")
	}
	scopes := p.config.Scopes
	if len(scopes) == 0 {
		scopes = []string{"openid", "email", "profile"}
	}
	query := endpoint.Query()
	query.Set("response_type", "code")
	query.Set("client_id", p.config.ClientID)
	query.Set("redirect_uri", p.config.RedirectURL)
	query.Set("scope", strings.Join(scopes, " "))
	query.Set("state", state)
	query.Set("nonce", nonce)
	// PKCE protects the code even if the redirect leaks.
	query.Set("code_challenge", CodeChallenge(verifier))
	query.Set("code_challenge_method", "S256")
	endpoint.RawQuery = query.Encode()
	return endpoint.String(), nil
}

type tokenResponse struct {
	IDToken     string `json:"id_token"`
	AccessToken string `json:"access_token"`
	TokenType   string `json:"token_type"`
	Error       string `json:"error"`
	Description string `json:"error_description"`
}

// Exchange trades the authorization code for an ID token and verifies it.
func (p *Provider) Exchange(ctx context.Context, code, verifier, nonce string) (IDToken, error) {
	document, err := p.metadataFor(ctx)
	if err != nil {
		return IDToken{}, err
	}
	form := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"redirect_uri":  {p.config.RedirectURL},
		"code_verifier": {verifier},
		"client_id":     {p.config.ClientID},
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, document.TokenEndpoint,
		strings.NewReader(form.Encode()))
	if err != nil {
		return IDToken{}, err
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	request.Header.Set("Accept", "application/json")
	// Client secret travels in the Basic header rather than the body, which
	// keeps it out of provider access logs that record form parameters.
	request.SetBasicAuth(url.QueryEscape(p.config.ClientID), url.QueryEscape(p.config.ClientSecret))

	response, err := p.client.Do(request)
	if err != nil {
		return IDToken{}, errors.New("the identity provider token endpoint is unreachable")
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if err != nil {
		return IDToken{}, errors.New("the token response could not be read")
	}
	var tokens tokenResponse
	if err := json.Unmarshal(body, &tokens); err != nil {
		return IDToken{}, errors.New("the token response is not valid JSON")
	}
	if tokens.Error != "" {
		return IDToken{}, fmt.Errorf("the identity provider rejected the login: %s", tokens.Error)
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return IDToken{}, fmt.Errorf("the token endpoint returned status %d", response.StatusCode)
	}
	if tokens.IDToken == "" {
		return IDToken{}, errors.New("the identity provider returned no ID token")
	}

	p.mu.Lock()
	keys := p.keys
	p.mu.Unlock()
	if keys == nil {
		return IDToken{}, errors.New("the provider signing keys are unavailable")
	}
	return VerifyIDToken(tokens.IDToken, VerifyParams{
		Issuer:   p.config.Issuer,
		ClientID: p.config.ClientID,
		Nonce:    nonce,
		Keys:     keys,
		Now:      time.Now(),
	})
}

// RandomValue produces state, nonce, and PKCE verifiers.
func RandomValue() (string, error) {
	buffer := make([]byte, 32)
	if _, err := rand.Read(buffer); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buffer), nil
}

func CodeChallenge(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}
