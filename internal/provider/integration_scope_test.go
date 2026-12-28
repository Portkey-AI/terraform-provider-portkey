package provider

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/portkey-ai/terraform-provider-portkey/internal/client"
)

// airsServing returns an AIRS client whose API answers via route, and a func
// returning the "METHOD uri" of every request it received, in order.
func airsServing(t *testing.T, route func(r *http.Request) (int, string)) (*client.Client, func() []string) {
	t.Helper()
	token := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"access_token":"t","expires_in":900}`))
	}))
	var mu sync.Mutex
	var reqs []string
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		reqs = append(reqs, r.Method+" "+r.URL.RequestURI())
		mu.Unlock()
		status, body := route(r)
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(token.Close)
	t.Cleanup(api.Close)
	c, err := client.NewClientWithConfig(client.ClientConfig{BaseURL: api.URL, ClientID: "a", ClientSecret: "b", TSGID: "1", AuthURL: token.URL, MaxRetries: new(int)})
	if err != nil {
		t.Fatal(err)
	}
	return c, func() []string { mu.Lock(); defer mu.Unlock(); return append([]string(nil), reqs...) }
}

// A workspace-level integration also has model configuration, read from and
// written to /integrations/{slug}/models. Those calls carry the workspace like
// every other call the resource makes, so they go to the workspace API. (The
// organisation API also finds such an integration by slug when the service
// account has tenant-level access, but a service account limited to a workspace may
// need the workspace routes.)
func TestIntegrationResource_ReadScopesTheModelsCallToTheWorkspace(t *testing.T) {
	ws := testWorkspaceID
	c, requests := airsServing(t, func(r *http.Request) (int, string) {
		switch {
		case strings.Contains(r.URL.Path, "/models"):
			return 200, `{"models":[],"allow_all_models":true}`
		default:
			return 200, `{"id":"i1","slug":"int-x","name":"n","ai_provider_id":"p","workspace_id":"` + ws + `","type":"workspace"}`
		}
	})
	r := &integrationResource{client: c}
	var sresp resource.SchemaResponse
	r.Schema(context.Background(), resource.SchemaRequest{}, &sresp)
	state := tfsdk.State{Schema: sresp.Schema, Raw: rawFor(t, sresp, map[string]string{"id": "i1", "slug": "int-x", "name": "n", "workspace_id": ws})}
	resp := &resource.ReadResponse{State: state}
	r.Read(context.Background(), resource.ReadRequest{State: state}, resp)

	got := requests()
	want := []string{
		"GET /ai_gw/v2/integrations/int-x?workspace_id=" + ws,
		"GET /ai_gw/v2/integrations/int-x/models?workspace_id=" + ws,
	}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("requests = %v\nwant       %v (errors: %v)", got, want, resp.Diagnostics)
	}
}

// An organisation-level integration must keep using the organisation API.
func TestIntegrationResource_ReadKeepsOrganisationIntegrationsOnTheOrganisationAPI(t *testing.T) {
	c, requests := airsServing(t, func(r *http.Request) (int, string) {
		if strings.Contains(r.URL.Path, "/models") {
			return 200, `{"models":[],"allow_all_models":true}`
		}
		return 200, `{"id":"i1","slug":"int-x","name":"n","ai_provider_id":"p","type":"organisation"}`
	})
	r := &integrationResource{client: c}
	var sresp resource.SchemaResponse
	r.Schema(context.Background(), resource.SchemaRequest{}, &sresp)
	state := tfsdk.State{Schema: sresp.Schema, Raw: rawFor(t, sresp, map[string]string{"id": "i1", "slug": "int-x", "name": "n"})}
	r.Read(context.Background(), resource.ReadRequest{State: state}, &resource.ReadResponse{State: state})

	want := "GET /ai_gw/admin/v2/integrations/int-x/models"
	if got := requests(); len(got) < 2 || got[1] != want {
		t.Errorf("requests = %v, want the models call to be %s", got, want)
	}
}
