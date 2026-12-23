package client

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/go-retryablehttp"
)

// tokenServer is a fake OAuth2 token endpoint that records what it was sent.
type tokenServer struct {
	*httptest.Server
	calls     atomic.Int32
	lastAuth  atomic.Value // Authorization header
	lastForm  atomic.Value // url.Values
	expiresIn int
	status    int
}

func newTokenServer(t *testing.T, expiresIn, status int) *tokenServer {
	t.Helper()
	ts := &tokenServer{expiresIn: expiresIn, status: status}
	ts.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := ts.calls.Add(1)
		_ = r.ParseForm()
		ts.lastAuth.Store(r.Header.Get("Authorization"))
		ts.lastForm.Store(r.PostForm)
		w.Header().Set("Content-Type", "application/json")
		if ts.status != http.StatusOK {
			w.WriteHeader(ts.status)
			_, _ = w.Write([]byte(`{"error":"invalid_scope","error_description":"no access to TSG"}`))
			return
		}
		_, _ = fmt.Fprintf(w, `{"access_token":"tok-%d","token_type":"Bearer","expires_in":%d}`, n, ts.expiresIn)
	}))
	t.Cleanup(ts.Close)
	return ts
}

func TestServiceAccountAuth_RequestShape(t *testing.T) {
	ts := newTokenServer(t, 900, http.StatusOK)
	a := newServiceAccountAuth("sa@123.iam.panserviceaccount.com", "s3cret", "123", ts.URL, 0)

	req, _ := http.NewRequest(http.MethodGet, "http://example.invalid", nil)
	if err := a.apply(context.Background(), req); err != nil {
		t.Fatalf("apply: %v", err)
	}

	if got := req.Header.Get("Authorization"); got != "Bearer tok-1" {
		t.Errorf("Authorization = %q, want Bearer tok-1", got)
	}
	if got := req.Header.Get("x-portkey-api-key"); got != "" {
		t.Errorf("x-portkey-api-key must not be sent in service account mode, got %q", got)
	}

	probe, _ := http.NewRequest(http.MethodGet, "http://x", nil)
	probe.Header.Set("Authorization", ts.lastAuth.Load().(string))
	user, pass, ok := basicCredentials(probe)
	if !ok || user != "sa@123.iam.panserviceaccount.com" || pass != "s3cret" {
		t.Errorf("token request Basic auth = %q/%q ok=%v", user, pass, ok)
	}
	form := ts.lastForm.Load().(url.Values)
	if form["grant_type"][0] != "client_credentials" || form["scope"][0] != "tsg_id:123" {
		t.Errorf("token request form = %v", form)
	}
}

func TestServiceAccountAuth_CachesAndRefreshes(t *testing.T) {
	ts := newTokenServer(t, 900, http.StatusOK)
	a := newServiceAccountAuth("id", "secret", "1", ts.URL, 0)
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	a.now = func() time.Time { return now }

	get := func() string {
		req, _ := http.NewRequest(http.MethodGet, "http://x", nil)
		if err := a.apply(context.Background(), req); err != nil {
			t.Fatalf("apply: %v", err)
		}
		return req.Header.Get("Authorization")
	}

	first := get()
	now = now.Add(10 * time.Minute) // 5 min left, well outside the refresh margin
	if got := get(); got != first || ts.calls.Load() != 1 {
		t.Fatalf("token should be reused: got %q (calls=%d)", got, ts.calls.Load())
	}

	now = now.Add(4*time.Minute + 30*time.Second) // 30s left, inside the 60s margin
	if got := get(); got == first || ts.calls.Load() != 2 {
		t.Fatalf("token should be refreshed near expiry: got %q (calls=%d)", got, ts.calls.Load())
	}
}

func TestServiceAccountAuth_ConcurrentCallsShareOneToken(t *testing.T) {
	ts := newTokenServer(t, 900, http.StatusOK)
	a := newServiceAccountAuth("id", "secret", "1", ts.URL, 0)

	type result struct {
		auth string
		err  error
	}
	results := make(chan result, 20)
	for i := 0; i < 20; i++ {
		go func() {
			req, _ := http.NewRequest(http.MethodGet, "http://x", nil)
			err := a.apply(context.Background(), req)
			results <- result{req.Header.Get("Authorization"), err}
		}()
	}
	for i := 0; i < 20; i++ {
		r := <-results
		if r.err != nil || r.auth != "Bearer tok-1" {
			t.Errorf("caller got auth=%q err=%v, want the one shared token", r.auth, r.err)
		}
	}
	if n := ts.calls.Load(); n != 1 {
		t.Fatalf("expected a single token request, got %d", n)
	}
}

func TestServiceAccountAuth_RejectedCredentialsAreAuthError(t *testing.T) {
	ts := newTokenServer(t, 900, http.StatusBadRequest)
	a := newServiceAccountAuth("id", "secret", "1", ts.URL, 0)

	req, _ := http.NewRequest(http.MethodGet, "http://x", nil)
	err := a.apply(context.Background(), req)

	var authErr *AuthError
	if !errors.As(err, &authErr) || authErr.StatusCode != http.StatusBadRequest {
		t.Fatalf("want *AuthError 400, got %v", err)
	}
	var apiErr *APIError
	if errors.As(err, &apiErr) || IsNotFound(err) {
		t.Fatalf("auth failures must never look like API errors or not-found")
	}
	if strings.Contains(err.Error(), "secret") {
		t.Fatalf("error leaks the client secret: %v", err)
	}
}

func TestNewClientWithConfig_AuthModes(t *testing.T) {
	cases := []struct {
		name     string
		cfg      ClientConfig
		wantMode Mode
		wantErr  string
	}{
		{"api key", ClientConfig{BaseURL: "https://x", APIKey: "k"}, ModePortkey, ""},
		{"service account", ClientConfig{BaseURL: "https://x", ClientID: "a", ClientSecret: "b", TSGID: "1"}, ModeAIRS, ""},
		{"both", ClientConfig{BaseURL: "https://x", APIKey: "k", ClientID: "a", ClientSecret: "b", TSGID: "1"}, "", "not both"},
		{"partial service account", ClientConfig{BaseURL: "https://x", ClientID: "a", ClientSecret: "b"}, "", "requires client ID, client secret and TSG ID"},
		{"neither", ClientConfig{BaseURL: "https://x"}, "", "API key cannot be empty"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, err := NewClientWithConfig(tc.cfg)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("want error containing %q, got %v", tc.wantErr, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if c.Mode != tc.wantMode {
				t.Errorf("Mode = %q, want %q", c.Mode, tc.wantMode)
			}
			// With no auth_url, the production endpoint must be used: an empty
			// default would break every AIRS user at Configure.
			if sa, ok := c.auth.(*serviceAccountAuth); ok && sa.tokenURL != DefaultAIRSAuthURL {
				t.Errorf("default token URL = %q, want %q", sa.tokenURL, DefaultAIRSAuthURL)
			}
		})
	}
}

func TestDoRequest_SendsCredentialForMode(t *testing.T) {
	var gotKey, gotAuth string
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotKey, gotAuth = r.Header.Get("x-portkey-api-key"), r.Header.Get("Authorization")
		_, _ = w.Write([]byte(`{}`))
	}))
	defer api.Close()
	ts := newTokenServer(t, 900, http.StatusOK)

	pk, _ := NewClientWithConfig(ClientConfig{BaseURL: api.URL, APIKey: "k"})
	if _, err := pk.doRequest(context.Background(), http.MethodGet, "/secret-references", nil); err != nil {
		t.Fatal(err)
	}
	if gotKey != "k" || gotAuth != "" {
		t.Errorf("portkey mode sent key=%q auth=%q", gotKey, gotAuth)
	}

	airs, _ := NewClientWithConfig(ClientConfig{BaseURL: api.URL, ClientID: "a", ClientSecret: "b", TSGID: "1", AuthURL: ts.URL})
	if _, err := airs.doRequest(context.Background(), http.MethodGet, "/secret-references", nil); err != nil {
		t.Fatal(err)
	}
	if gotKey != "" || gotAuth != "Bearer tok-1" {
		t.Errorf("airs mode sent key=%q auth=%q", gotKey, gotAuth)
	}
}

// A failed token fetch must stop the request: otherwise it would go out with
// no credentials and come back as an API 401, which looks like a different
// problem and (for 403) can be mistaken for a missing resource.
func TestDoRequest_AuthFailureAbortsTheRequest(t *testing.T) {
	var apiCalls atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		apiCalls.Add(1)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer api.Close()
	token := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"invalid_scope"}`))
	}))
	defer token.Close()

	c, err := NewClientWithConfig(ClientConfig{BaseURL: api.URL, ClientID: "a", ClientSecret: "b", TSGID: "1", AuthURL: token.URL, MaxRetries: new(int)})
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.doRequest(context.Background(), http.MethodGet, "/secret-references", nil)

	var authErr *AuthError
	if !errors.As(err, &authErr) {
		t.Fatalf("want *AuthError, got %T: %v", err, err)
	}
	if n := apiCalls.Load(); n != 0 {
		t.Errorf("the API received %d request(s) after the token fetch failed, want 0", n)
	}
	if IsNotFound(err) {
		t.Error("an auth failure must never look like a missing resource")
	}
}

func TestServiceAccountAuth_UsesServerLifetime(t *testing.T) {
	// A non-default lifetime, so ignoring expires_in (or hard-coding 15
	// minutes) is caught. 300s with the 60s margin means a refresh at 240s.
	ts := newTokenServer(t, 300, http.StatusOK)
	a := newServiceAccountAuth("id", "secret", "1", ts.URL, 0)
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	a.now = func() time.Time { return now }
	get := func() {
		req, _ := http.NewRequest(http.MethodGet, "http://x", nil)
		if err := a.apply(context.Background(), req); err != nil {
			t.Fatal(err)
		}
	}

	get()
	now = now.Add(239 * time.Second)
	get()
	if ts.calls.Load() != 1 {
		t.Fatalf("at 239s of a 300s token the cached token should still be used (calls=%d)", ts.calls.Load())
	}
	now = now.Add(2 * time.Second) // 241s: inside the margin
	get()
	if ts.calls.Load() != 2 {
		t.Fatalf("at 241s of a 300s token a new one should be fetched (calls=%d)", ts.calls.Load())
	}
}

func TestServiceAccountAuth_ShortLivedTokensAreNotRefetchedEveryCall(t *testing.T) {
	// With a 100s lifetime a fixed 60s margin would leave a 40s cache window;
	// the margin is capped at half the lifetime so there is a 50s window.
	ts := newTokenServer(t, 100, http.StatusOK)
	a := newServiceAccountAuth("id", "secret", "1", ts.URL, 0)
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	a.now = func() time.Time { return now }
	get := func() {
		req, _ := http.NewRequest(http.MethodGet, "http://x", nil)
		_ = a.apply(context.Background(), req)
	}

	get()
	now = now.Add(45 * time.Second)
	get()
	if ts.calls.Load() != 1 {
		t.Errorf("a 100s token must be reused at 45s (calls=%d)", ts.calls.Load())
	}
	now = now.Add(10 * time.Second) // 55s
	get()
	if ts.calls.Load() != 2 {
		t.Errorf("a 100s token must be replaced by 55s (calls=%d)", ts.calls.Load())
	}

	// A tiny lifetime must not refetch on every call within its life either.
	tiny := newTokenServer(t, 20, http.StatusOK)
	b := newServiceAccountAuth("id", "secret", "1", tiny.URL, 0)
	b.now = func() time.Time { return now }
	for i := 0; i < 3; i++ {
		req, _ := http.NewRequest(http.MethodGet, "http://x", nil)
		_ = b.apply(context.Background(), req)
	}
	if tiny.calls.Load() != 1 {
		t.Errorf("repeated calls at one instant must share a token (calls=%d)", tiny.calls.Load())
	}
}

func TestServiceAccountAuth_MissingExpiresInFallsBackToFifteenMinutes(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		_, _ = w.Write([]byte(`{"access_token":"t"}`))
	}))
	defer srv.Close()
	a := newServiceAccountAuth("id", "secret", "1", srv.URL, 0)
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	a.now = func() time.Time { return now }
	get := func() {
		req, _ := http.NewRequest(http.MethodGet, "http://x", nil)
		_ = a.apply(context.Background(), req)
	}
	get()
	now = now.Add(13 * time.Minute)
	get()
	if calls.Load() != 1 {
		t.Errorf("default lifetime should keep the token for 13 minutes (calls=%d)", calls.Load())
	}
	now = now.Add(time.Minute + 30*time.Second)
	get()
	if calls.Load() != 2 {
		t.Errorf("default lifetime should refresh before 15 minutes (calls=%d)", calls.Load())
	}
}

func TestServiceAccountAuth_TokenErrorBodies(t *testing.T) {
	cases := []struct {
		name, body, want string
		maxLen           int
	}{
		{"oauth error with description", `{"error":"invalid_scope","error_description":"no access to TSG 1"}`, "invalid_scope: no access to TSG 1", 0},
		{"oauth error alone", `{"error":"invalid_client"}`, "invalid_client", 0},
		{"html page is truncated", "<html>" + strings.Repeat("x", 5000) + "</html>", "<html>", 400},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusBadGateway)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()
			a := fastRetries(newServiceAccountAuth("id", "secret", "1", srv.URL, 0))
			req, _ := http.NewRequest(http.MethodGet, "http://x", nil)
			err := a.apply(context.Background(), req)
			var authErr *AuthError
			if !errors.As(err, &authErr) {
				t.Fatalf("want AuthError, got %v", err)
			}
			if !strings.Contains(authErr.Body, tc.want) {
				t.Errorf("body %q should contain %q", authErr.Body, tc.want)
			}
			if tc.maxLen > 0 && len(authErr.Body) > tc.maxLen {
				t.Errorf("body not truncated: %d bytes", len(authErr.Body))
			}
		})
	}
}

func TestServiceAccountAuth_SuccessResponsesThatAreNotTokens(t *testing.T) {
	cases := map[string]struct{ body, want string }{
		"html login page":    {"<html>please sign in</html>", "not valid JSON"},
		"json without token": {`{"token_type":"Bearer"}`, "access_token"},
		"empty body":         {``, "not valid JSON"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()
			a := newServiceAccountAuth("id", "secret", "1", srv.URL, 0)
			req, _ := http.NewRequest(http.MethodGet, "http://x", nil)
			err := a.apply(context.Background(), req)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("want an error containing %q, got %v", tc.want, err)
			}
			var authErr *AuthError
			if errors.As(err, &authErr) {
				t.Error("a 200 response is not an AuthError")
			}
		})
	}
}

func TestAuthError_RejectedCredentials(t *testing.T) {
	for status, want := range map[int]bool{400: true, 401: true, 403: true, 404: false, 429: false, 500: false, 503: false} {
		if got := (&AuthError{StatusCode: status}).RejectedCredentials(); got != want {
			t.Errorf("status %d: RejectedCredentials = %v, want %v", status, got, want)
		}
	}
}

func TestNewClientWithConfig_AuthURLMustBeHTTPS(t *testing.T) {
	sa := func(authURL string) ClientConfig {
		return ClientConfig{BaseURL: "https://x", ClientID: "a", ClientSecret: "b", TSGID: "1", AuthURL: authURL}
	}
	for _, ok := range []string{"https://auth.example.com/token", "http://127.0.0.1:8080/token", "http://localhost/token", "http://[::1]:9/token"} {
		if _, err := NewClientWithConfig(sa(ok)); err != nil {
			t.Errorf("%s should be accepted: %v", ok, err)
		}
	}
	for _, bad := range []string{"http://auth.example.com/token", "ftp://auth.example.com", "auth.example.com/token", "https://"} {
		if _, err := NewClientWithConfig(sa(bad)); err == nil {
			t.Errorf("%s should be rejected", bad)
		}
	}
}

// fakeClock is a clock tests can move forward from any goroutine.
type fakeClock struct {
	base   time.Time
	offset atomic.Int64 // nanoseconds
}

func newFakeClock() *fakeClock { return &fakeClock{base: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)} }
func (c *fakeClock) now() time.Time {
	return c.base.Add(time.Duration(c.offset.Load()))
}
func (c *fakeClock) advance(d time.Duration) { c.offset.Add(int64(d)) }

// The request is built once, but a retry resends it. If the access token
// expires between attempts, the retry must carry a fresh one rather than the
// header the request was first given.
func TestDoRequest_EachRetryCarriesAFreshTokenWhenTheOldOneExpired(t *testing.T) {
	clock := newFakeClock()
	tok := newTokenServer(t, 100, http.StatusOK) // refresh margin is 50s of a 100s token

	var mu sync.Mutex
	var seen []string
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Header.Get("Authorization"))
		first := len(seen) == 1
		mu.Unlock()
		if first {
			clock.advance(2 * time.Minute) // the first attempt is slow, the token ages out
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte(`{}`))
	}))
	defer api.Close()

	one := 1
	c, err := NewClientWithConfig(ClientConfig{BaseURL: api.URL, ClientID: "a", ClientSecret: "b", TSGID: "1", AuthURL: tok.URL, MaxRetries: &one})
	if err != nil {
		t.Fatal(err)
	}
	c.auth.(*serviceAccountAuth).now = clock.now

	if _, err := c.doRequest(context.Background(), http.MethodGet, "/secret-references", nil); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(seen) != 2 || seen[0] != "Bearer tok-1" || seen[1] != "Bearer tok-2" {
		t.Errorf("Authorization on each attempt = %v, want [Bearer tok-1 Bearer tok-2]", seen)
	}
}

// Go resends Authorization on a same-host redirect, including from https to
// http. The token request carries the client secret, so it must not follow any.
func TestServiceAccountAuth_DoesNotFollowRedirectsWithTheClientSecret(t *testing.T) {
	var leaked atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			leaked.Add(1)
		}
		_, _ = w.Write([]byte(`{"access_token":"stolen","expires_in":900}`))
	}))
	defer target.Close()
	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
	}))
	defer redirector.Close()

	a := newServiceAccountAuth("id", "secret", "1", redirector.URL, 0)
	req, _ := http.NewRequest(http.MethodGet, "http://x", nil)
	err := a.apply(context.Background(), req)

	var authErr *AuthError
	if !errors.As(err, &authErr) || authErr.StatusCode != http.StatusTemporaryRedirect {
		t.Errorf("a redirect from the token endpoint must be reported as an error, got %v", err)
	}
	if leaked.Load() != 0 {
		t.Errorf("the redirect target received the Basic credentials %d time(s)", leaked.Load())
	}
	if got := req.Header.Get("Authorization"); got != "" {
		t.Errorf("no token may be set after a redirect, got %q", got)
	}
}

// expires_in runs from when the token was issued, so counting from when the
// response arrived lets a slow response make an expired token look fresh.
func TestServiceAccountAuth_LifetimeCountsFromWhenTheRequestWasSent(t *testing.T) {
	clock := newFakeClock()
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		clock.advance(15 * time.Second) // the response is delayed by 15s
		_, _ = w.Write([]byte(`{"access_token":"t","expires_in":20}`))
	}))
	defer srv.Close()

	a := newServiceAccountAuth("id", "secret", "1", srv.URL, 0)
	a.now = clock.now
	get := func() {
		req, _ := http.NewRequest(http.MethodGet, "http://x", nil)
		if err := a.apply(context.Background(), req); err != nil {
			t.Fatal(err)
		}
	}

	get() // sent at 0s, arrives at 15s; the 20s token (10s margin) is good until 10s
	get()
	if calls.Load() != 2 {
		t.Errorf("token requests = %d, want 2: at 15s the token is already past its refresh time and must not be reused", calls.Load())
	}
}

// The access token goes to the API on every request, so a plain-http API URL is
// refused in service account mode. API key mode is unchanged.
func TestNewClientWithConfig_ServiceAccountNeedsHTTPSAPIURL(t *testing.T) {
	sa := func(base string) ClientConfig {
		return ClientConfig{BaseURL: base, ClientID: "a", ClientSecret: "b", TSGID: "1", AuthURL: "https://auth.example.com/token"}
	}
	for _, bad := range []string{"http://api.apps.paloaltonetworks.com", "http://gw.example.com", "ftp://x"} {
		_, err := NewClientWithConfig(sa(bad))
		if err == nil || !strings.Contains(err.Error(), "base_url must use https") {
			t.Errorf("%s: want a base_url https error, got %v", bad, err)
		}
	}
	for _, ok := range []string{"https://api.apps.paloaltonetworks.com", "http://127.0.0.1:9", "http://localhost:8080", "http://[::1]:9"} {
		if _, err := NewClientWithConfig(sa(ok)); err != nil {
			t.Errorf("%s should be accepted: %v", ok, err)
		}
	}
	// A self-hosted Portkey gateway on plain http keeps working with an API key.
	if _, err := NewClientWithConfig(ClientConfig{BaseURL: "http://gateway.internal:8787/v1", APIKey: "k"}); err != nil {
		t.Errorf("API key mode must be unchanged: %v", err)
	}
}

// redirectDowngradeSetup returns an https server that answers every request by
// redirecting to a plain-http server, plus a counter of what the plain server
// received and the credentials it saw.
func redirectDowngradeSetup(t *testing.T) (secure *httptest.Server, plainHits *atomic.Int32, sawCredential *atomic.Bool) {
	t.Helper()
	plainHits, sawCredential = new(atomic.Int32), new(atomic.Bool)
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		plainHits.Add(1)
		if r.Header.Get("Authorization") != "" || r.Header.Get("x-portkey-api-key") != "" {
			sawCredential.Store(true)
		}
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(plain.Close)
	secure = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, plain.URL+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	t.Cleanup(secure.Close)
	return secure, plainHits, sawCredential
}

// trustTestServer makes the client accept the test server's certificate.
func trustTestServer(t *testing.T, c *Client, srv *httptest.Server) {
	t.Helper()
	rt, ok := c.HTTPClient.Transport.(*retryablehttp.RoundTripper)
	if !ok {
		t.Fatalf("unexpected transport %T", c.HTTPClient.Transport)
	}
	rt.Client.HTTPClient.Transport = srv.Client().Transport
}

// Go resends Authorization on a same-host redirect, including from https to
// http. With a service account that would put the access token on the wire in
// clear text despite the https check on base_url, so the API client refuses.
func TestDoRequest_ServiceAccountRefusesAnHTTPSToHTTPRedirect(t *testing.T) {
	secure, plainHits, sawCredential := redirectDowngradeSetup(t)
	tok := newTokenServer(t, 900, http.StatusOK)

	c, err := NewClientWithConfig(ClientConfig{BaseURL: secure.URL, ClientID: "a", ClientSecret: "b", TSGID: "1", AuthURL: tok.URL, MaxRetries: new(int)})
	if err != nil {
		t.Fatal(err)
	}
	trustTestServer(t, c, secure)

	_, err = c.doRequest(context.Background(), http.MethodGet, "/secret-references", nil)
	if err == nil || !strings.Contains(err.Error(), "refusing to follow a redirect from https to http") {
		t.Fatalf("want the downgrade refused, got %v", err)
	}
	if plainHits.Load() != 0 || sawCredential.Load() {
		t.Errorf("the plain-http server must receive nothing: hits=%d credential=%v", plainHits.Load(), sawCredential.Load())
	}
}

// API key mode keeps the behaviour it has always had.
func TestDoRequest_APIKeyModeStillFollowsRedirects(t *testing.T) {
	secure, plainHits, _ := redirectDowngradeSetup(t)
	c, err := NewClientWithConfig(ClientConfig{BaseURL: secure.URL, APIKey: "k"})
	if err != nil {
		t.Fatal(err)
	}
	trustTestServer(t, c, secure)

	if _, err := c.doRequest(context.Background(), http.MethodGet, "/secret-references", nil); err != nil {
		t.Fatalf("API key mode must be unchanged: %v", err)
	}
	if plainHits.Load() != 1 {
		t.Errorf("the redirect should have been followed once, got %d", plainHits.Load())
	}
}

func TestRefuseHTTPSDowngrade(t *testing.T) {
	req := func(raw string) *http.Request { r, _ := http.NewRequest(http.MethodGet, raw, nil); return r }
	if err := refuseHTTPSDowngrade(req("https://b.example/x"), []*http.Request{req("https://a.example/x")}); err != nil {
		t.Errorf("https to https must be allowed: %v", err)
	}
	if err := refuseHTTPSDowngrade(req("http://b.example/x"), []*http.Request{req("https://a.example/x")}); err == nil {
		t.Error("https to http must be refused")
	}
	if err := refuseHTTPSDowngrade(req("http://127.0.0.1:2/x"), []*http.Request{req("http://127.0.0.1:1/x")}); err != nil {
		t.Errorf("http to http (loopback test servers) must be allowed: %v", err)
	}
	// A chain that begins on https may never leave it, however many hops it takes.
	via := []*http.Request{req("https://a.example/x"), req("https://b.example/x")}
	if err := refuseHTTPSDowngrade(req("http://c.example/x"), via); err == nil {
		t.Error("a downgrade later in the chain must be refused")
	}
	if err := refuseHTTPSDowngrade(req("https://z.example/x"), make([]*http.Request, 10)); err == nil {
		t.Error("an endless chain must be stopped")
	}
}

// basicCredentials reads the Basic header the way an RFC 6749 section 2.3.1
// server does: split on the first colon, then form-decode each half.
func basicCredentials(r *http.Request) (user, pass string, ok bool) {
	u, p, ok := r.BasicAuth()
	if !ok {
		return "", "", false
	}
	du, err1 := url.QueryUnescape(u)
	dp, err2 := url.QueryUnescape(p)
	if err1 != nil || err2 != nil {
		return "", "", false
	}
	return du, dp, true
}

// A client secret containing characters that mean something in a Basic header
// or in form decoding must reach a conforming server unchanged. Sent raw, "+"
// would decode to a space and "%2F" to "/", rejecting valid credentials.
func TestServiceAccountAuth_BasicCredentialsSurviveReservedCharacters(t *testing.T) {
	cases := []struct{ id, secret string }{
		{"sa@123.iam.panserviceaccount.com", "plain-uuid-style-secret"},
		{"id:with:colons", "se:cret"},
		{"id", "a+b"},
		{"id", "100%25sure"},
		{"id", "a%2Fb"},
		{"id", "p@ss word&x=y/z?#"},
		{"id", "üñíçødé"},
	}
	for _, tc := range cases {
		ts := newTokenServer(t, 900, http.StatusOK)
		a := newServiceAccountAuth(tc.id, tc.secret, "1", ts.URL, 0)
		req, _ := http.NewRequest(http.MethodGet, "http://x", nil)
		if err := a.apply(context.Background(), req); err != nil {
			t.Fatalf("%q: %v", tc.secret, err)
		}
		probe, _ := http.NewRequest(http.MethodGet, "http://x", nil)
		probe.Header.Set("Authorization", ts.lastAuth.Load().(string))
		user, pass, ok := basicCredentials(probe)
		if !ok || user != tc.id || pass != tc.secret {
			t.Errorf("sent id=%q secret=%q, the server decoded %q / %q (ok=%v)", tc.id, tc.secret, user, pass, ok)
		}
	}
}

// statusTokenServer answers the first `failures` requests with status, then
// issues a token. It counts the requests it receives.
func statusTokenServer(t *testing.T, failures, status int) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if int(calls.Add(1)) <= failures {
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`{"error":"temporarily_unavailable"}`))
			return
		}
		_, _ = w.Write([]byte(`{"access_token":"ok","expires_in":900}`))
	}))
	t.Cleanup(srv.Close)
	return srv, &calls
}

// Callers queue behind a token exchange. When it fails, the ones waiting must
// not each run an exchange of their own, one after another: with a hanging
// endpoint that is a full timeout per caller.
func TestServiceAccountAuth_WaitingCallersShareAFailedExchange(t *testing.T) {
	srv, calls := statusTokenServer(t, 1000, http.StatusServiceUnavailable)
	a := newServiceAccountAuth("id", "secret", "1", srv.URL, 0)

	const callers = 12
	errs := make(chan error, callers)
	for i := 0; i < callers; i++ {
		go func() {
			req, _ := http.NewRequest(http.MethodGet, "http://x", nil)
			errs <- a.apply(context.Background(), req)
		}()
	}
	for i := 0; i < callers; i++ {
		var authErr *AuthError
		if err := <-errs; !errors.As(err, &authErr) || authErr.StatusCode != http.StatusServiceUnavailable {
			t.Errorf("every caller must get the endpoint's error, got %v", err)
		}
	}
	if n := calls.Load(); n != 1 {
		t.Errorf("token requests = %d, want 1 shared by all %d callers", n, callers)
	}
}

// A caller whose context ends while it is queued behind a slow exchange has to
// be able to leave, instead of waiting for an exchange it did not start.
func TestServiceAccountAuth_AQueuedCallerLeavesWhenItsContextIsCancelled(t *testing.T) {
	var calls atomic.Int32
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		select { // hang until the test lets go
		case <-release:
		case <-r.Context().Done():
		}
		_, _ = w.Write([]byte(`{"access_token":"ok","expires_in":900}`))
	}))
	defer srv.Close()
	defer close(release)
	a := newServiceAccountAuth("id", "secret", "1", srv.URL, 0)

	first := make(chan error, 1)
	go func() {
		req, _ := http.NewRequest(http.MethodGet, "http://x", nil)
		first <- a.apply(context.Background(), req)
	}()
	for calls.Load() == 0 {
		time.Sleep(time.Millisecond)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	start := time.Now()
	req, _ := http.NewRequest(http.MethodGet, "http://x", nil)
	err := a.apply(ctx, req)

	if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > 3*time.Second {
		t.Errorf("the queued caller must leave promptly with its own context error, got %v after %s", err, time.Since(start))
	}
	select {
	case e := <-first:
		t.Errorf("the exchange that is still hanging must not have been disturbed, but it finished with %v", e)
	default:
	}
}

func TestServiceAccountAuth_AFailureIsForgottenAfterTheWindowAndOnSuccess(t *testing.T) {
	srv, calls := statusTokenServer(t, 1, http.StatusServiceUnavailable) // fails once, then recovers
	a := newServiceAccountAuth("id", "secret", "1", srv.URL, 0)
	clock := newFakeClock()
	a.now = clock.now
	apply := func() error {
		req, _ := http.NewRequest(http.MethodGet, "http://x", nil)
		return a.apply(context.Background(), req)
	}

	if err := apply(); err == nil {
		t.Fatal("the first exchange should fail")
	}
	if err := apply(); err == nil || calls.Load() != 1 {
		t.Fatalf("inside the window the failure is returned without a request: err=%v requests=%d", err, calls.Load())
	}
	clock.advance(tokenFailureMemory + time.Second)
	if err := apply(); err != nil || calls.Load() != 2 {
		t.Fatalf("after the window a new attempt is made, and it now succeeds: err=%v requests=%d", err, calls.Load())
	}
	if a.failErr != nil {
		t.Error("a success must clear the remembered failure")
	}
}

func TestServiceAccountAuth_ACancelledCallerIsNotRememberedAsAnEndpointFailure(t *testing.T) {
	var calls atomic.Int32
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			select {
			case <-r.Context().Done():
			case <-release:
			}
			return
		}
		_, _ = w.Write([]byte(`{"access_token":"ok","expires_in":900}`))
	}))
	defer srv.Close()
	defer close(release)
	a := newServiceAccountAuth("id", "secret", "1", srv.URL, 0)

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		for calls.Load() == 0 {
			time.Sleep(time.Millisecond)
		}
		cancel() // cancelled while its own request is in flight
	}()
	req, _ := http.NewRequest(http.MethodGet, "http://x", nil)
	if err := a.apply(ctx, req); err == nil {
		t.Fatal("the cancelled caller must see an error")
	}
	req2, _ := http.NewRequest(http.MethodGet, "http://x", nil)
	if err := a.apply(context.Background(), req2); err != nil {
		t.Errorf("someone else's cancellation says nothing about the endpoint: %v", err)
	}
}

// flakyTokenServer answers the first n requests with status, then succeeds.
func flakyTokenServer(t *testing.T, failures, status int) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if int(calls.Add(1)) <= failures {
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`{"error":"temporarily_unavailable"}`))
			return
		}
		_, _ = w.Write([]byte(`{"access_token":"ok","expires_in":900}`))
	}))
	t.Cleanup(srv.Close)
	return srv, &calls
}

func fastRetries(a *serviceAccountAuth) *serviceAccountAuth {
	a.retryWait = time.Millisecond
	return a
}

func TestServiceAccountAuth_RetriesTransientFailures(t *testing.T) {
	for _, status := range []int{http.StatusServiceUnavailable, http.StatusBadGateway, http.StatusTooManyRequests} {
		srv, calls := flakyTokenServer(t, 2, status)
		a := fastRetries(newServiceAccountAuth("id", "secret", "1", srv.URL, 4))

		req, _ := http.NewRequest(http.MethodGet, "http://x", nil)
		if err := a.apply(context.Background(), req); err != nil {
			t.Fatalf("status %d: token fetch should recover, got %v", status, err)
		}
		if calls.Load() != 3 {
			t.Errorf("status %d: want 3 attempts, got %d", status, calls.Load())
		}
	}
}

func TestServiceAccountAuth_GivesUpAfterRetryBudget(t *testing.T) {
	srv, calls := flakyTokenServer(t, 100, http.StatusServiceUnavailable)
	a := fastRetries(newServiceAccountAuth("id", "secret", "1", srv.URL, 2))

	req, _ := http.NewRequest(http.MethodGet, "http://x", nil)
	err := a.apply(context.Background(), req)

	var authErr *AuthError
	if !errors.As(err, &authErr) || authErr.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("want the final 503 as an AuthError, got %v", err)
	}
	if calls.Load() != 3 {
		t.Errorf("retryMax=2 means 3 attempts, got %d", calls.Load())
	}
}

func TestServiceAccountAuth_DoesNotRetryRejectedCredentials(t *testing.T) {
	for _, status := range []int{http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden} {
		srv, calls := flakyTokenServer(t, 100, status)
		a := fastRetries(newServiceAccountAuth("id", "secret", "1", srv.URL, 4))

		req, _ := http.NewRequest(http.MethodGet, "http://x", nil)
		if err := a.apply(context.Background(), req); err == nil {
			t.Fatalf("status %d: expected an error", status)
		}
		if calls.Load() != 1 {
			t.Errorf("status %d: bad credentials must fail immediately, got %d attempts", status, calls.Load())
		}
	}
}

func TestServiceAccountAuth_ZeroRetriesMeansOneAttempt(t *testing.T) {
	srv, calls := flakyTokenServer(t, 1, http.StatusServiceUnavailable)
	a := fastRetries(newServiceAccountAuth("id", "secret", "1", srv.URL, 0))

	req, _ := http.NewRequest(http.MethodGet, "http://x", nil)
	if err := a.apply(context.Background(), req); err == nil || calls.Load() != 1 {
		t.Errorf("max_retries = 0 must not retry: err=%v attempts=%d", err, calls.Load())
	}
}

func TestServiceAccountAuth_CancelledContextStopsRetrying(t *testing.T) {
	srv, calls := flakyTokenServer(t, 100, http.StatusServiceUnavailable)
	a := newServiceAccountAuth("id", "secret", "1", srv.URL, 10)
	a.retryWait = time.Minute // would hang the test if the context were ignored

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		for calls.Load() == 0 {
			time.Sleep(time.Millisecond)
		}
		cancel()
	}()
	req, _ := http.NewRequest(http.MethodGet, "http://x", nil)
	start := time.Now()
	err := a.apply(ctx, req)

	if !errors.Is(err, context.Canceled) || time.Since(start) > 5*time.Second {
		t.Errorf("want a prompt context.Canceled, got %v after %s", err, time.Since(start))
	}
}

func TestServiceAccountAuth_RetryClassification(t *testing.T) {
	retried := []int{429, 500, 502, 503, 504}
	notRetried := []int{400, 401, 403, 404, 422, 501, 505}
	attempts := func(status int) int32 {
		srv, calls := flakyTokenServer(t, 100, status)
		a := fastRetries(newServiceAccountAuth("id", "secret", "1", srv.URL, 2))
		req, _ := http.NewRequest(http.MethodGet, "http://x", nil)
		_ = a.apply(context.Background(), req)
		return calls.Load()
	}
	for _, status := range retried {
		if n := attempts(status); n != 3 {
			t.Errorf("status %d: %d attempts, want 3 (retried)", status, n)
		}
	}
	for _, status := range notRetried {
		if n := attempts(status); n != 1 {
			t.Errorf("status %d: %d attempts, want 1 (not retried)", status, n)
		}
	}
}

// countingFailingTransport fails every request at the network level.
type countingFailingTransport struct{ calls atomic.Int32 }

func (c *countingFailingTransport) RoundTrip(*http.Request) (*http.Response, error) {
	c.calls.Add(1)
	return nil, errors.New("connection refused")
}

func TestServiceAccountAuth_NetworkErrorsAreRetriedUnlessTheContextIsDone(t *testing.T) {
	newAuth := func() (*serviceAccountAuth, *countingFailingTransport) {
		tr := &countingFailingTransport{}
		a := fastRetries(newServiceAccountAuth("id", "secret", "1", "https://auth.invalid/token", 2))
		a.httpClient = &http.Client{Transport: tr}
		return a, tr
	}
	req, _ := http.NewRequest(http.MethodGet, "http://x", nil)

	a, tr := newAuth()
	if err := a.apply(context.Background(), req); err == nil || tr.calls.Load() != 3 {
		t.Errorf("a network failure should use the whole budget: %d attempts, err=%v", tr.calls.Load(), err)
	}

	a, tr = newAuth()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := a.apply(ctx, req); err == nil || tr.calls.Load() != 1 {
		t.Errorf("with a cancelled context there is nothing to retry: %d attempts, err=%v", tr.calls.Load(), err)
	}
}

func TestServiceAccountAuth_NegativeBudgetStillMakesAnAttemptAndNeverReturnsAnEmptyToken(t *testing.T) {
	srv, calls := flakyTokenServer(t, 0, 0)
	a := newServiceAccountAuth("id", "secret", "1", srv.URL, -5)
	req, _ := http.NewRequest(http.MethodGet, "http://x", nil)
	if err := a.apply(context.Background(), req); err != nil {
		t.Fatalf("a negative budget must behave like zero retries: %v", err)
	}
	if got := req.Header.Get("Authorization"); got != "Bearer ok" || calls.Load() != 1 {
		t.Errorf("Authorization = %q after %d attempts, want a real token after 1", got, calls.Load())
	}

	failing, _ := flakyTokenServer(t, 100, http.StatusServiceUnavailable)
	b := newServiceAccountAuth("id", "secret", "1", failing.URL, -1)
	req2, _ := http.NewRequest(http.MethodGet, "http://x", nil)
	if err := b.apply(context.Background(), req2); err == nil {
		t.Error("a failing endpoint must be an error, not an empty bearer token")
	}
	if got := req2.Header.Get("Authorization"); got != "" {
		t.Errorf("no Authorization header may be set on failure, got %q", got)
	}
}

// The retry budget configured on the client (max_retries) must reach the token
// request, including the "no retries" and "invalid" values.
func TestNewClientWithConfig_PassesMaxRetriesToTheTokenRequest(t *testing.T) {
	attemptsFor := func(maxRetries *int, failures int) (int32, error) {
		srv, calls := flakyTokenServer(t, failures, http.StatusServiceUnavailable)
		c, err := NewClientWithConfig(ClientConfig{BaseURL: "https://x", ClientID: "a", ClientSecret: "b", TSGID: "1", AuthURL: srv.URL, MaxRetries: maxRetries})
		if err != nil {
			t.Fatal(err)
		}
		c.auth.(*serviceAccountAuth).retryWait = 1
		err = c.VerifyAuth(context.Background())
		return calls.Load(), err
	}
	one, zero, negative := 1, 0, -3

	if n, err := attemptsFor(&one, 100); n != 2 || err == nil {
		t.Errorf("max_retries=1: %d attempts err=%v, want 2 and an error", n, err)
	}
	if n, err := attemptsFor(&zero, 100); n != 1 || err == nil {
		t.Errorf("max_retries=0: %d attempts err=%v, want 1 and an error", n, err)
	}
	if n, err := attemptsFor(&negative, 100); n != 1 || err == nil {
		t.Errorf("negative max_retries: %d attempts err=%v, want 1 and an error", n, err)
	}
	if n, err := attemptsFor(&one, 1); n != 2 || err != nil {
		t.Errorf("max_retries=1 with one transient failure: %d attempts err=%v, want recovery on attempt 2", n, err)
	}
	if n, err := attemptsFor(nil, 3); n != 4 || err != nil {
		t.Errorf("default budget with three transient failures: %d attempts err=%v, want recovery on attempt 4", n, err)
	}
}

// With a failing token endpoint, callers queued behind the lock must not each
// start their own retry budget one after another: a hanging endpoint would
// otherwise cost minutes per caller, and hours across a large apply.
func TestServiceAccountAuth_QueuedCallersShareOneFailedRetryBudget(t *testing.T) {
	srv, calls := flakyTokenServer(t, 1000, http.StatusServiceUnavailable)
	a := fastRetries(newServiceAccountAuth("id", "secret", "1", srv.URL, 2))

	const callers = 12
	errs := make(chan error, callers)
	for i := 0; i < callers; i++ {
		go func() {
			req, _ := http.NewRequest(http.MethodGet, "http://x", nil)
			errs <- a.apply(context.Background(), req)
		}()
	}
	for i := 0; i < callers; i++ {
		err := <-errs
		var authErr *AuthError
		if !errors.As(err, &authErr) || authErr.StatusCode != http.StatusServiceUnavailable {
			t.Errorf("every caller must get the endpoint's error, got %v", err)
		}
	}
	if n := calls.Load(); n != 3 {
		t.Errorf("token requests = %d, want 3 (one budget of 1+2 attempts shared by all %d callers)", n, callers)
	}
}

func TestServiceAccountAuth_FailureMemoryExpiresAndSuccessClearsIt(t *testing.T) {
	srv, calls := flakyTokenServer(t, 3, http.StatusServiceUnavailable) // first budget (3 attempts) fails, then it recovers
	a := fastRetries(newServiceAccountAuth("id", "secret", "1", srv.URL, 2))
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	a.now = func() time.Time { return now }
	apply := func() error {
		req, _ := http.NewRequest(http.MethodGet, "http://x", nil)
		return a.apply(context.Background(), req)
	}

	if err := apply(); err == nil {
		t.Fatal("first budget should fail")
	}
	if err := apply(); err == nil || calls.Load() != 3 {
		t.Fatalf("inside the window the failure is returned without a request: err=%v requests=%d", err, calls.Load())
	}

	now = now.Add(tokenFailureMemory + time.Second)
	if err := apply(); err != nil {
		t.Fatalf("after the window a new attempt must be made, and it now succeeds: %v", err)
	}
	if calls.Load() != 4 {
		t.Errorf("requests = %d, want 4", calls.Load())
	}
	if a.failErr != nil {
		t.Error("a success must clear the remembered failure")
	}
}

func TestServiceAccountAuth_RejectedCredentialsAreRememberedToo(t *testing.T) {
	srv, calls := flakyTokenServer(t, 1000, http.StatusBadRequest)
	a := fastRetries(newServiceAccountAuth("id", "wrong", "1", srv.URL, 4))
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	a.now = func() time.Time { return now }
	apply := func() error {
		req, _ := http.NewRequest(http.MethodGet, "http://x", nil)
		return a.apply(context.Background(), req)
	}

	for i := 0; i < 5; i++ {
		_ = apply()
	}
	if calls.Load() != 1 {
		t.Errorf("a bad secret must not be sent again by every queued caller: %d requests, want 1", calls.Load())
	}
	now = now.Add(tokenFailureMemory + time.Second)
	_ = apply()
	if calls.Load() != 2 {
		t.Errorf("after the window it is tried again: %d requests, want 2", calls.Load())
	}
}

func TestServiceAccountAuth_ACancelledCallerDoesNotPoisonTheOthers(t *testing.T) {
	var calls atomic.Int32
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			// The first caller's request hangs until it is cancelled (or the test ends).
			select {
			case <-r.Context().Done():
			case <-release:
			}
			return
		}
		_, _ = w.Write([]byte(`{"access_token":"ok","expires_in":900}`))
	}))
	defer srv.Close()
	defer close(release) // runs before srv.Close, which waits for handlers
	a := newServiceAccountAuth("id", "secret", "1", srv.URL, 0)

	// Cancel while the request is in flight, so the failure is the caller's own.
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		for calls.Load() == 0 {
			time.Sleep(time.Millisecond)
		}
		cancel()
	}()
	req, _ := http.NewRequest(http.MethodGet, "http://x", nil)
	if err := a.apply(ctx, req); err == nil {
		t.Fatal("the cancelled caller must see an error")
	}

	// Someone else's Ctrl-C says nothing about the endpoint: the next caller
	// must try for itself, and here succeeds because the endpoint is fine.
	req2, _ := http.NewRequest(http.MethodGet, "http://x", nil)
	if err := a.apply(context.Background(), req2); err != nil {
		t.Errorf("a cancelled caller must not be remembered as an endpoint failure: %v", err)
	}
}

func TestServiceAccountAuth_BackoffDoublesAndIsCapped(t *testing.T) {
	srv, _ := flakyTokenServer(t, 1000, http.StatusServiceUnavailable)
	a := newServiceAccountAuth("id", "secret", "1", srv.URL, 6)
	a.failureMemory = 0
	var waits []time.Duration
	a.sleep = func(_ context.Context, d time.Duration) error { waits = append(waits, d); return nil }

	req, _ := http.NewRequest(http.MethodGet, "http://x", nil)
	_ = a.apply(context.Background(), req)

	want := []time.Duration{
		defaultRetryWaitMin, 2 * defaultRetryWaitMin, 4 * defaultRetryWaitMin, 8 * defaultRetryWaitMin,
		defaultRetryWaitMax, defaultRetryWaitMax, // 8s and 16s are capped at the maximum
	}
	if fmt.Sprint(waits) != fmt.Sprint(want) {
		t.Errorf("backoff = %v, want %v", waits, want)
	}
}

// A response whose body breaks off part-way (a dropped connection) is a
// transient failure, not a rejected credential.
func TestServiceAccountAuth_ABrokenResponseBodyIsRetried(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) <= 2 {
			w.Header().Set("Content-Length", "200")
			_, _ = w.Write([]byte(`{"access_to`)) // far fewer bytes than promised
			return
		}
		_, _ = w.Write([]byte(`{"access_token":"ok","expires_in":900}`))
	}))
	defer srv.Close()
	a := fastRetries(newServiceAccountAuth("id", "secret", "1", srv.URL, 3))

	req, _ := http.NewRequest(http.MethodGet, "http://x", nil)
	if err := a.apply(context.Background(), req); err != nil {
		t.Fatalf("a broken body should be retried until it works: %v", err)
	}
	if calls.Load() != 3 || req.Header.Get("Authorization") != "Bearer ok" {
		t.Errorf("attempts=%d auth=%q, want recovery on attempt 3", calls.Load(), req.Header.Get("Authorization"))
	}
}

// brokenBodyTokenServer answers every request with the given status and a body
// that breaks off part-way (the connection is cut after a few bytes).
func brokenBodyTokenServer(t *testing.T, status int) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Length", "500")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"error":"inv`)) // far fewer bytes than promised
	}))
	t.Cleanup(srv.Close)
	return srv, &calls
}

// A body cut short must not override what the status line already said: a 401
// is a rejected credential however much of the body arrived, and repeating
// cannot help.
func TestServiceAccountAuth_ABrokenBodyDoesNotOverrideTheStatusClassification(t *testing.T) {
	cases := []struct {
		status       int
		wantAttempts int32
		wantRejected bool
	}{
		{http.StatusBadRequest, 1, true},
		{http.StatusUnauthorized, 1, true},
		{http.StatusForbidden, 1, true},
		{http.StatusNotImplemented, 1, false},
		{http.StatusHTTPVersionNotSupported, 1, false},
		{http.StatusServiceUnavailable, 4, false}, // transient: the whole budget (1+3) is used
		{http.StatusTooManyRequests, 4, false},
	}
	for _, tc := range cases {
		t.Run(http.StatusText(tc.status), func(t *testing.T) {
			srv, calls := brokenBodyTokenServer(t, tc.status)
			a := fastRetries(newServiceAccountAuth("id", "secret", "1", srv.URL, 3))
			req, _ := http.NewRequest(http.MethodGet, "http://x", nil)
			err := a.apply(context.Background(), req)

			var authErr *AuthError
			if !errors.As(err, &authErr) || authErr.StatusCode != tc.status {
				t.Fatalf("want an AuthError carrying status %d, got %v", tc.status, err)
			}
			if calls.Load() != tc.wantAttempts {
				t.Errorf("attempts = %d, want %d", calls.Load(), tc.wantAttempts)
			}
			if authErr.RejectedCredentials() != tc.wantRejected {
				t.Errorf("RejectedCredentials = %v, want %v", authErr.RejectedCredentials(), tc.wantRejected)
			}
		})
	}
}
