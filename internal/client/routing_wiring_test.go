package client

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

// recorder is an API server that records "METHOD path?query" for each request.
type recorder struct {
	*httptest.Server
	mu       sync.Mutex
	requests []string
	respond  func(w http.ResponseWriter, r *http.Request)
}

func newRecorder(t *testing.T, respond func(w http.ResponseWriter, r *http.Request)) *recorder {
	t.Helper()
	rec := &recorder{respond: respond}
	rec.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec.mu.Lock()
		rec.requests = append(rec.requests, r.Method+" "+r.URL.RequestURI())
		rec.mu.Unlock()
		if rec.respond != nil {
			rec.respond(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"id":"x","slug":"x","data":[]}`))
	}))
	t.Cleanup(rec.Close)
	return rec
}

func (r *recorder) got() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.requests...)
}

func airsClientFor(t *testing.T, apiURL string) *Client {
	t.Helper()
	tok := newTokenServer(t, 900, http.StatusOK)
	c, err := NewClientWithConfig(ClientConfig{BaseURL: apiURL, ClientID: "a", ClientSecret: "b", TSGID: "1", AuthURL: tok.URL, MaxRetries: new(int)})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// doRequest must actually use the resolved URL. Reverting it to BaseURL+path
// would leave resolveURL correct but unused.
func TestDoRequest_UsesResolvedURLForEachMode(t *testing.T) {
	rec := newRecorder(t, nil)

	if _, err := airsClientFor(t, rec.URL).doRequest(context.Background(), http.MethodGet, "/secret-references", nil); err != nil {
		t.Fatal(err)
	}
	pk, _ := NewClientWithConfig(ClientConfig{BaseURL: rec.URL + "/v1", APIKey: "k"})
	if _, err := pk.doRequest(context.Background(), http.MethodGet, "/secret-references", nil); err != nil {
		t.Fatal(err)
	}

	want := []string{"GET /ai_gw/admin/v2/secret-references", "GET /v1/secret-references"}
	if got := rec.got(); strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("requests = %v, want %v", got, want)
	}
}

func TestDoRequest_UnsupportedRouteMakesNoNetworkCalls(t *testing.T) {
	var apiCalls, tokenCalls atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { apiCalls.Add(1) }))
	defer api.Close()
	tok := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		tokenCalls.Add(1)
		_, _ = w.Write([]byte(`{"access_token":"t","expires_in":900}`))
	}))
	defer tok.Close()

	c, _ := NewClientWithConfig(ClientConfig{BaseURL: api.URL, ClientID: "a", ClientSecret: "b", TSGID: "1", AuthURL: tok.URL})
	_, err := c.doRequest(context.Background(), http.MethodGet, "/prompts", nil)

	var ue *UnsupportedError
	if !errors.As(err, &ue) {
		t.Fatalf("want *UnsupportedError, got %v", err)
	}
	if apiCalls.Load() != 0 || tokenCalls.Load() != 0 {
		t.Errorf("an unsupported route must not touch the network: api=%d token=%d", apiCalls.Load(), tokenCalls.Load())
	}
}

func TestListAPIKeys_AIRSQueriesAndMergesBothKeyTypes(t *testing.T) {
	rec := newRecorder(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/service") {
			_, _ = w.Write([]byte(`{"data":[{"id":"svc-1"}]}`))
		} else {
			_, _ = w.Write([]byte(`{"data":[{"id":"usr-1"},{"id":"usr-2"}]}`))
		}
	})
	c := airsClientFor(t, rec.URL)

	keys, err := c.ListAPIKeys(context.Background(), "w1")
	if err != nil {
		t.Fatal(err)
	}
	if len(keys) != 3 || keys[0].ID != "svc-1" || keys[2].ID != "usr-2" {
		t.Errorf("merged keys = %+v", keys)
	}
	want := "GET /ai_gw/v2/api-keys/service?workspace_id=w1|GET /ai_gw/v2/api-keys/user?workspace_id=w1"
	if got := strings.Join(rec.got(), "|"); got != want {
		t.Errorf("requests = %s\nwant       %s", got, want)
	}
}

func TestListAPIKeys_AIRSFailsIfEitherKeyTypeFails(t *testing.T) {
	for _, failing := range []string{"service", "user"} {
		rec := newRecorder(t, func(w http.ResponseWriter, r *http.Request) {
			if strings.Contains(r.URL.Path, "/"+failing) {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			_, _ = w.Write([]byte(`{"data":[{"id":"k"}]}`))
		})
		keys, err := airsClientFor(t, rec.URL).ListAPIKeys(context.Background(), "w1")
		if err == nil || keys != nil {
			t.Errorf("%s failing: want an error and no partial result, got keys=%v err=%v", failing, keys, err)
		} else if !strings.Contains(err.Error(), "listing "+failing+" API keys") {
			t.Errorf("%s failing: error should name the key type, got %v", failing, err)
		}
	}
}

func TestListAPIKeys_AIRSNeedsAWorkspace(t *testing.T) {
	rec := newRecorder(t, nil)
	if _, err := airsClientFor(t, rec.URL).ListAPIKeys(context.Background(), ""); err == nil {
		t.Error("expected an error without a workspace")
	}
	if len(rec.got()) != 0 {
		t.Errorf("no request should be made: %v", rec.got())
	}
}

// For resources that carry workspace_id in the body, the client itself must
// put it on the scope: without it the create goes to the organisation API,
// which rejects the request.
func TestCreates_RouteByTheirOwnWorkspace(t *testing.T) {
	const w = "11111111-1111-4111-8111-111111111111"
	creates := map[string]func(c *Client, workspace string) error{
		"guardrails": func(c *Client, ws string) error {
			_, err := c.CreateGuardrail(context.Background(), CreateGuardrailRequest{Name: "g", WorkspaceID: ws})
			return err
		},
		"integrations": func(c *Client, ws string) error {
			_, err := c.CreateIntegration(context.Background(), CreateIntegrationRequest{Name: "i", AIProviderID: "openai", WorkspaceID: ws})
			return err
		},
		"mcp-integrations": func(c *Client, ws string) error {
			_, err := c.CreateMcpIntegration(context.Background(), CreateMcpIntegrationRequest{Name: "m", WorkspaceID: ws})
			return err
		},
	}
	for name, create := range creates {
		for _, tc := range []struct{ ws, prefix string }{{w, "/ai_gw/v2"}, {"", "/ai_gw/admin/v2"}} {
			rec := newRecorder(t, nil)
			_ = create(airsClientFor(t, rec.URL), tc.ws)
			want := "POST " + tc.prefix + "/" + name
			if got := rec.got(); len(got) == 0 || got[0] != want {
				t.Errorf("%s with workspace %q: requested %v, want %s", name, tc.ws, got, want)
			}
		}
	}
}
