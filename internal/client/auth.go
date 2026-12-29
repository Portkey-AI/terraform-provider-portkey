package client

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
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

// Default API endpoints.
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
	// tokenFailureMemory is how long, after a token request has failed for good,
	// that other callers are failed immediately instead of each running their
	// own full retry budget (see serviceAccountAuth.failErr).
	tokenFailureMemory = 10 * time.Second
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
	retryMax                                int
	retryWait                               time.Duration // first backoff; doubles per attempt, capped at defaultRetryWaitMax
	failureMemory                           time.Duration
	sleep                                   func(ctx context.Context, d time.Duration) error // replaced in tests

	// sem has capacity one and is held while the token is read or replaced. A
	// channel rather than a mutex so a caller that is cancelled while queued
	// behind a slow exchange can leave instead of waiting it out.
	sem       chan struct{}
	token     string
	refreshAt time.Time // when to fetch a replacement: shortly before the token expires

	// failErr is the error of the last token request that failed after using
	// its whole retry budget, until failUntil. Callers queued behind the lock
	// would otherwise each start their own budget one after another: with a
	// hanging endpoint that is minutes per caller, and hours across a large
	// apply.
	failErr   error
	failUntil time.Time
}

func newServiceAccountAuth(clientID, clientSecret, tsgID, tokenURL string, retryMax int) *serviceAccountAuth {
	if retryMax < 0 {
		// A negative budget would skip the attempt loop altogether and hand back
		// an empty token with no error.
		retryMax = 0
	}
	return &serviceAccountAuth{
		clientID:     clientID,
		clientSecret: clientSecret,
		tsgID:        tsgID,
		tokenURL:     tokenURL,
		httpClient: &http.Client{
			Timeout: tokenRequestTimeout,
			// The request carries the client secret in a Basic header, which Go
			// would resend on a same-host redirect, including from https to http.
			// A token endpoint has no reason to redirect, so a redirect is an error.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		now:           time.Now,
		retryMax:      retryMax,
		retryWait:     defaultRetryWaitMin,
		failureMemory: tokenFailureMemory,
		sleep:         sleepContext,
		sem:           make(chan struct{}, 1),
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
	// Wait our turn, but give up if our own context ends first. A free slot is
	// taken without looking at the context: select chooses at random when both
	// are ready, which would make a cancelled caller sometimes leave and
	// sometimes proceed.
	select {
	case a.sem <- struct{}{}:
	default:
		select {
		case a.sem <- struct{}{}:
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	defer func() { <-a.sem }()

	if a.token != "" && a.now().Before(a.refreshAt) {
		return a.token, nil
	}
	if a.failErr != nil && a.now().Before(a.failUntil) {
		return "", fmt.Errorf("%w (the token request failed moments ago; not retrying yet)", a.failErr)
	}

	// Transient failures are retried like any other API call, since every
	// operation depends on this one request. Rejected credentials (4xx) are not.
	var lastErr error
	wait := a.retryWait
	for attempt := 0; attempt <= a.retryMax; attempt++ {
		if attempt > 0 {
			if err := a.sleep(ctx, wait); err != nil {
				return "", fmt.Errorf("%w (last token error: %v)", err, lastErr)
			}
			if wait *= 2; wait > defaultRetryWaitMax {
				wait = defaultRetryWaitMax
			}
		}
		token, refreshAt, retryable, err := a.requestToken(ctx)
		if err == nil {
			a.token = token
			a.refreshAt = refreshAt
			a.failErr = nil
			return a.token, nil
		}
		lastErr = err
		if !retryable {
			break
		}
	}
	// A caller's own cancellation says nothing about the endpoint, so it is not
	// remembered; anything else is.
	if ctx.Err() == nil && a.failureMemory > 0 {
		a.failErr = lastErr
		a.failUntil = a.now().Add(a.failureMemory)
	}
	return "", lastErr
}

// requestToken makes one token request. retryable reports whether a failure
// is worth repeating.
func (a *serviceAccountAuth) requestToken(ctx context.Context) (token string, refreshAt time.Time, retryable bool, err error) {
	form := url.Values{}
	form.Set("grant_type", "client_credentials")
	form.Set("scope", "tsg_id:"+a.tsgID)

	// expires_in runs from when the server issued the token, which is no later
	// than the response arriving. Counting from before the request is sent keeps
	// a slow response from making an expired token look fresh.
	sentAt := a.now()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", time.Time{}, false, fmt.Errorf("error creating token request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	// RFC 6749 section 2.3.1: each credential is form-encoded before it is placed
	// in the Basic header, so a secret containing "+", "%" or ":" survives the
	// server's decoding. The token endpoint decodes them (checked against a live
	// one), and a plain UUID-style secret is unchanged by it.
	req.SetBasicAuth(url.QueryEscape(a.clientID), url.QueryEscape(a.clientSecret))

	resp, err := a.httpClient.Do(req)
	if err != nil {
		return "", time.Time{}, ctx.Err() == nil, fmt.Errorf("error requesting access token: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		// The status line already arrived, and it decides whether repeating can
		// help: a body cut short on a 401 is still a rejected credential, and a
		// 501 is still unsupported. Only a 200 whose body broke off (or a status
		// that is itself transient) is worth another attempt.
		if resp.StatusCode != http.StatusOK {
			return "", time.Time{}, tokenStatusIsTransient(resp.StatusCode), &AuthError{
				StatusCode: resp.StatusCode,
				Body:       "(the response body could not be read: " + err.Error() + ")",
			}
		}
		return "", time.Time{}, true, fmt.Errorf("error reading token response: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		return "", time.Time{}, tokenStatusIsTransient(resp.StatusCode), &AuthError{StatusCode: resp.StatusCode, Body: describeTokenError(body)}
	}

	var tr struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int64  `json:"expires_in"`
	}
	if err := json.Unmarshal(body, &tr); err != nil {
		// A 200 that isn't JSON usually means auth_url points at something
		// other than the token endpoint (a login page, a proxy).
		return "", time.Time{}, false, fmt.Errorf("token response from %s was not valid JSON (is auth_url the token endpoint?): %w", a.tokenURL, err)
	}
	if tr.AccessToken == "" {
		return "", time.Time{}, false, fmt.Errorf("token response did not contain an access_token")
	}
	if tr.ExpiresIn <= 0 {
		tr.ExpiresIn = 900 // documented lifetime is 15 minutes
	}

	lifetime := time.Duration(tr.ExpiresIn) * time.Second
	// Refresh shortly before expiry, but never so early that a short-lived
	// token would be refetched on every request. The clock starts when the
	// request was sent, not when the response arrived.
	margin := tokenRefreshMargin
	if margin > lifetime/2 {
		margin = lifetime / 2
	}
	return tr.AccessToken, sentAt.Add(lifetime - margin), false, nil
}

// maxTokenErrorBytes bounds how much of an unexpected token response is shown.
const maxTokenErrorBytes = 300

// describeTokenError summarises a failed token response. The token endpoint
// answers with {"error","error_description"}; anything else (an HTML page from
// a proxy or WAF, say) is truncated so it can't flood diagnostics or CI logs.
func describeTokenError(body []byte) string {
	var e struct {
		Error       string `json:"error"`
		Description string `json:"error_description"`
	}
	if json.Unmarshal(body, &e) == nil && e.Error != "" {
		if e.Description != "" {
			return e.Error + ": " + e.Description
		}
		return e.Error
	}
	s := strings.TrimSpace(string(body))
	if len(s) > maxTokenErrorBytes {
		s = s[:maxTokenErrorBytes] + "… (truncated)"
	}
	return s
}

// AuthError is returned when the token endpoint answers with anything other
// than a token. It is distinct from APIError so callers never mistake a
// credentials problem for a missing resource. Use RejectedCredentials to tell a
// credentials problem from an endpoint problem.
type AuthError struct {
	StatusCode int
	Body       string
}

// RejectedCredentials reports whether the token endpoint refused the
// credentials themselves (as opposed to being unavailable or misrouted).
func (e *AuthError) RejectedCredentials() bool {
	return e.StatusCode == http.StatusBadRequest ||
		e.StatusCode == http.StatusUnauthorized ||
		e.StatusCode == http.StatusForbidden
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

// sleepContext waits for d, or returns the context's error if it ends first.
func sleepContext(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}

// tokenStatusIsTransient reports whether a failed token request is worth
// repeating: throttling and server-side failures are. 501 and 505 say the
// request itself is unsupported, which repeating will not change, and every
// other 4xx is a decision about the credentials.
func tokenStatusIsTransient(status int) bool {
	return status == http.StatusTooManyRequests ||
		(status >= 500 && status != http.StatusNotImplemented && status != http.StatusHTTPVersionNotSupported)
}
