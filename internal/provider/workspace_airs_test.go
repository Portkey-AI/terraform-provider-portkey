package provider

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
	"github.com/portkey-ai/terraform-provider-portkey/internal/client"
)

// workspaceRaw builds a workspace object with every attribute null except the
// ones given.
func workspaceRaw(t *testing.T, s resource.SchemaResponse, attrs map[string]tftypes.Value) tftypes.Value {
	t.Helper()
	objType := s.Schema.Type().TerraformType(context.Background()).(tftypes.Object)
	vals := map[string]tftypes.Value{}
	for name, typ := range objType.AttributeTypes {
		if v, ok := attrs[name]; ok {
			vals[name] = v
		} else {
			vals[name] = tftypes.NewValue(typ, nil)
		}
	}
	return tftypes.NewValue(objType, vals)
}

// airsClientFailingOnRequests returns an AIRS client whose API server fails the
// test if it is ever called.
func airsClientFailingOnRequests(t *testing.T) *client.Client {
	t.Helper()
	token := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"access_token":"t","expires_in":900}`))
	}))
	api := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected API request: %s %s", r.Method, r.URL)
	}))
	t.Cleanup(token.Close)
	t.Cleanup(api.Close)
	c, err := client.NewClientWithConfig(client.ClientConfig{BaseURL: api.URL, ClientID: "a", ClientSecret: "b", TSGID: "1", AuthURL: token.URL})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func newWorkspaceResource(c *client.Client) (*workspaceResource, resource.SchemaResponse) {
	r := &workspaceResource{client: c}
	var sresp resource.SchemaResponse
	r.Schema(context.Background(), resource.SchemaRequest{}, &sresp)
	return r, sresp
}

func TestWorkspaceResource_AIRS_CreateExplainsImportWorkflow(t *testing.T) {
	r, sresp := newWorkspaceResource(airsClientFailingOnRequests(t))
	plan := tfsdk.Plan{Schema: sresp.Schema, Raw: workspaceRaw(t, sresp, map[string]tftypes.Value{
		"name": tftypes.NewValue(tftypes.String, "tf-test"),
	})}
	resp := &resource.CreateResponse{State: tfsdk.State{Schema: sresp.Schema}}
	r.Create(context.Background(), resource.CreateRequest{Plan: plan}, resp)

	if !resp.Diagnostics.HasError() {
		t.Fatal("expected create to fail on AIRS")
	}
	d := resp.Diagnostics[0]
	if !strings.Contains(d.Summary(), "Strata Cloud Manager") || !strings.Contains(d.Detail(), "terraform import portkey_workspace") || !strings.Contains(d.Detail(), "tf-test") {
		t.Errorf("unhelpful diagnostic: %s / %s", d.Summary(), d.Detail())
	}
}

func TestWorkspaceResource_AIRS_DestroyOnlyForgetsTheWorkspace(t *testing.T) {
	r, sresp := newWorkspaceResource(airsClientFailingOnRequests(t))
	state := tfsdk.State{Schema: sresp.Schema, Raw: workspaceRaw(t, sresp, map[string]tftypes.Value{
		"id":           tftypes.NewValue(tftypes.String, "w-1"),
		"name":         tftypes.NewValue(tftypes.String, "tf-test"),
		"force_delete": tftypes.NewValue(tftypes.Bool, true), // must not cascade-delete dependents
	})}
	resp := &resource.DeleteResponse{State: state}
	r.Delete(context.Background(), resource.DeleteRequest{State: state}, resp)

	if resp.Diagnostics.HasError() {
		t.Fatalf("destroy must succeed: %v", resp.Diagnostics)
	}
	if len(resp.Diagnostics) != 1 || !strings.Contains(resp.Diagnostics[0].Summary(), "state only") {
		t.Errorf("expected a single 'state only' warning, got %v", resp.Diagnostics)
	}
}
