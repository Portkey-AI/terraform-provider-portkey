package client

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

// Mode selects which API flavour the client talks to.
type Mode string

const (
	// ModePortkey is the Portkey Admin API, authenticated with an admin API key.
	ModePortkey Mode = "portkey"
	// ModeAIRS is the Prisma AIRS AI Gateway Admin API, authenticated with a
	// Strata Cloud Manager service-account access token.
	ModeAIRS Mode = "airs"
)

// Defaults for Prisma AIRS (production).
const (
	DefaultPortkeyBaseURL = "https://api.portkey.ai/v1"
	DefaultAIRSBaseURL    = "https://api.apps.paloaltonetworks.com"
	DefaultAIRSAuthURL    = "https://auth.apps.paloaltonetworks.com/oauth2/access_token"
)

const (
	// tokenRefreshMargin refreshes the token this long before it expires, so a
	// request started just before expiry doesn't carry a dead token.
	tokenRefreshMargin  = 60 * time.Second
	tokenRequestTimeout = 30 * time.Second
)

// authenticator adds credentials to an outgoing request.
type authenticator interface {
	apply(ctx context.Context, req *http.Request) error
}

// apiKeyAuth sends the Portkey admin API key header.
type apiKeyAuth struct{ key string }

func (a apiKeyAuth) apply(_ context.Context, req *http.Request) error {
	req.Header.Set("x-portkey-api-key", a.key)
	return nil
}

// serviceAccountAuth exchanges service-account credentials for a short-lived
// bearer token (OAuth2 client_credentials) and caches it until shortly before
// it expires. Safe for concurrent use: Terraform runs resource operations in
// parallel.
type serviceAccountAuth struct {
	clientID, clientSecret, tsgID, tokenURL string
	httpClient                              *http.Client
	now                                     func() time.Time

	mu      sync.Mutex
	token   string
	expires time.Time
}

func newServiceAccountAuth(clientID, clientSecret, tsgID, tokenURL string) *serviceAccountAuth {
	return &serviceAccountAuth{
		clientID:     clientID,
		clientSecret: clientSecret,
		tsgID:        tsgID,
		tokenURL:     tokenURL,
		httpClient:   &http.Client{Timeout: tokenRequestTimeout},
		now:          time.Now,
	}
}

func (a *serviceAccountAuth) apply(ctx context.Context, req *http.Request) error {
	tok, err := a.accessToken(ctx)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	return nil
}

func (a *serviceAccountAuth) accessToken(ctx context.Context) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()

	if a.token != "" && a.now().Before(a.expires.Add(-tokenRefreshMargin)) {
		return a.token, nil
	}

	form := url.Values{}
	form.Set("grant_type", "client_credentials")
	form.Set("scope", "tsg_id:"+a.tsgID)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", fmt.Errorf("error creating token request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.SetBasicAuth(a.clientID, a.clientSecret)

	resp, err := a.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("error requesting access token: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", fmt.Errorf("error reading token response: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		// The token endpoint returns {"error","error_description"}; neither
		// contains the credentials, so the body is safe to surface.
		return "", &AuthError{StatusCode: resp.StatusCode, Body: string(body)}
	}

	var tr struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int64  `json:"expires_in"`
	}
	if err := json.Unmarshal(body, &tr); err != nil || tr.AccessToken == "" {
		return "", fmt.Errorf("token response did not contain an access_token")
	}
	if tr.ExpiresIn <= 0 {
		tr.ExpiresIn = 900 // documented lifetime is 15 minutes
	}

	a.token = tr.AccessToken
	a.expires = a.now().Add(time.Duration(tr.ExpiresIn) * time.Second)
	return a.token, nil
}

// AuthError is returned when the token endpoint rejects the service-account
// credentials. It is distinct from APIError so callers never mistake a
// credentials problem for a missing resource.
type AuthError struct {
	StatusCode int
	Body       string
}

func (e *AuthError) Error() string {
	return fmt.Sprintf("token request failed with status %d: %s", e.StatusCode, e.Body)
}

// VerifyAuth fetches an access token up front in service account mode so bad
// credentials fail at provider configuration rather than on the first
// resource. It is a no-op for API key auth, which has nothing to exchange.
func (c *Client) VerifyAuth(ctx context.Context) error {
	if sa, ok := c.auth.(*serviceAccountAuth); ok {
		_, err := sa.accessToken(ctx)
		return err
	}
	return nil
}
