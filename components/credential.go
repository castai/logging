package components

import (
	"context"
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

// Credential provides the credential attached to every log-ingest request.
//
// Implementations must be safe for concurrent use: the batch client flushes
// from a single goroutine, but the APIClient is exported and may be used
// concurrently by callers.
type Credential interface {
	// Apply attaches the credential to the request headers.
	Apply(ctx context.Context, header http.Header) error
	// Invalidate discards any cached credential state, so the next Apply
	// re-authenticates.
	//
	// It reports whether a *different* credential will be obtained. A static
	// credential returns false: re-authenticating would yield the same
	// rejected key, so retrying the request would be pointless. An OAuth
	// credential returns true whenever it can re-mint a token, including
	// when it had no token cached — the rejected token may have come from a
	// token the server no longer accepts.
	Invalidate() bool
	// Mode names the credential mode, for logging and diagnostics.
	Mode() string
}

// StaticCredential sends a long-lived API key in the X-API-Key header.
//
// This is the historical mode and remains the default for callers that only
// configure an API key.
type StaticCredential struct {
	// APIKey is the opaque API key.
	APIKey string
	// HeaderName is the header the key is sent in. Empty means X-API-Key.
	HeaderName string
}

// Apply implements Credential.
func (c StaticCredential) Apply(_ context.Context, header http.Header) error {
	if c.APIKey == "" {
		return errors.New("static credential has an empty API key")
	}
	headerName := c.HeaderName
	if headerName == "" {
		headerName = headerAPIKey
	}
	header.Set(headerName, c.APIKey)
	return nil
}

// Mode implements Credential.
func (c StaticCredential) Mode() string { return "static" }

// Invalidate implements Credential. The static credential holds no cache, and
// re-authenticating would yield the same key, so it reports false.
func (c StaticCredential) Invalidate() bool { return false }

// OAuthCredential sends a short-lived bearer token obtained through the
// OAuth 2.0 client-credentials grant.
//
// The token is fetched on first use, cached until shortly before it expires,
// and refreshed automatically. A 401 from the server invalidates the cached
// token so the next attempt authenticates again — that covers a credential
// that was rotated while the cached token was still inside its lifetime.
type OAuthCredential struct {
	// TokenURL is the authorization server's token endpoint.
	TokenURL string
	// ClientID is the OAuth client id.
	ClientID string
	// ClientSecret is the OAuth client secret.
	ClientSecret string
	// Audience is the audience the token is minted for. Optional.
	Audience string
	// Scopes are the requested scopes. Optional.
	Scopes []string

	mu     sync.Mutex
	cached *oauthToken
	// now is overridable in tests.
	now func() time.Time
}

// oauthToken is the subset of an OAuth access token this client needs.
type oauthToken struct {
	accessToken string
	// expiresAt is when the token stops being usable.
	expiresAt time.Time
}

// Mode implements Credential.
func (c *OAuthCredential) Mode() string { return "oauth" }

// Apply implements Credential. It resolves the current access token,
// fetching or refreshing it as needed, and sets the Authorization header.
func (c *OAuthCredential) Apply(ctx context.Context, header http.Header) error {
	token, err := c.token(ctx)
	if err != nil {
		return err
	}
	header.Set("Authorization", "Bearer "+token.accessToken)
	return nil
}

// Invalidate drops the cached token so the next Apply fetches a fresh one.
//
// It reports whether a new token will be obtained. The OAuth credential can
// always re-mint, so it returns true: the rejected token may have been
// revoked server-side while still inside its lifetime.
func (c *OAuthCredential) Invalidate() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.cached = nil
	return true
}

// token returns a valid access token, fetching one if the cache is empty or
// the cached token is close to expiry.
func (c *OAuthCredential) token(ctx context.Context) (*oauthToken, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	now := c.currentTime()
	if c.cached != nil && now.Add(tokenExpiryMargin).Before(c.cached.expiresAt) {
		return c.cached, nil
	}

	token, err := c.fetchToken(ctx)
	if err != nil {
		return nil, err
	}
	c.cached = token
	return token, nil
}

// currentTime returns the current time, honouring the test override.
func (c *OAuthCredential) currentTime() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

// tokenExpiryMargin is how long before expiry a cached token is considered
// stale. It matches x/oauth2's own margin, so the token is always refreshed
// before it can expire mid-request.
const tokenExpiryMargin = 10 * time.Second

// fetchToken performs the client-credentials token request.
func (c *OAuthCredential) fetchToken(ctx context.Context) (*oauthToken, error) {
	form := url.Values{}
	form.Set("grant_type", "client_credentials")
	if c.Audience != "" {
		form.Set("audience", c.Audience)
	}
	if len(c.Scopes) > 0 {
		form.Set("scope", strings.Join(c.Scopes, " "))
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.TokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, fmt.Errorf("building token request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	// Client authentication via HTTP Basic, matching the CAST AI
	// authorization server's AuthenticateClient implementation.
	req.SetBasicAuth(c.ClientID, c.ClientSecret)

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("requesting access token: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if err != nil {
		return nil, fmt.Errorf("reading token response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("token request failed with status %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var parsed struct {
		AccessToken string `json:"access_token"`
		TokenType   string `json:"token_type"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("parsing token response: %w", err)
	}
	if parsed.AccessToken == "" {
		return nil, errors.New("token endpoint returned an empty access token")
	}

	expiresIn := parsed.ExpiresIn
	if expiresIn <= 0 {
		// Without an expiry hint, treat the token as short-lived rather than
		// caching it indefinitely.
		expiresIn = 60
	}

	return &oauthToken{
		accessToken: parsed.AccessToken,
		expiresAt:   c.currentTime().Add(time.Duration(expiresIn) * time.Second),
	}, nil
}
