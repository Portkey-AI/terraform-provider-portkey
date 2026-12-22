package client

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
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
	a := newServiceAccountAuth("sa@123.iam.panserviceaccount.com", "s3cret", "123", ts.URL)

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
	user, pass, ok := probe.BasicAuth()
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
	a := newServiceAccountAuth("id", "secret", "1", ts.URL)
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
	a := newServiceAccountAuth("id", "secret", "1", ts.URL)

	done := make(chan struct{})
	for i := 0; i < 20; i++ {
		go func() {
			req, _ := http.NewRequest(http.MethodGet, "http://x", nil)
			_ = a.apply(context.Background(), req)
			done <- struct{}{}
		}()
	}
	for i := 0; i < 20; i++ {
		<-done
	}
	if n := ts.calls.Load(); n != 1 {
		t.Fatalf("expected a single token request, got %d", n)
	}
}

func TestServiceAccountAuth_RejectedCredentialsAreAuthError(t *testing.T) {
	ts := newTokenServer(t, 900, http.StatusBadRequest)
	a := newServiceAccountAuth("id", "secret", "1", ts.URL)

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
	if _, err := pk.doRequest(context.Background(), http.MethodGet, "/x", nil); err != nil {
		t.Fatal(err)
	}
	if gotKey != "k" || gotAuth != "" {
		t.Errorf("portkey mode sent key=%q auth=%q", gotKey, gotAuth)
	}

	airs, _ := NewClientWithConfig(ClientConfig{BaseURL: api.URL, ClientID: "a", ClientSecret: "b", TSGID: "1", AuthURL: ts.URL})
	if _, err := airs.doRequest(context.Background(), http.MethodGet, "/x", nil); err != nil {
		t.Fatal(err)
	}
	if gotKey != "" || gotAuth != "Bearer tok-1" {
		t.Errorf("airs mode sent key=%q auth=%q", gotKey, gotAuth)
	}
}
