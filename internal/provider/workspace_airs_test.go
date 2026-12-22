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

// A workspace guardrail carries workspace_id in the body, so the router can
// only tell it apart from an organisation guardrail through the scope. Without
// it the create went to the organisation API, which rejects workspace_id.
func TestGuardrailResource_AIRS_CreateRoutesByWorkspace(t *testing.T) {
	cases := []struct {
		name      string
		workspace tftypes.Value
		wantPath  string
	}{
		{"workspace guardrail", tftypes.NewValue(tftypes.String, "11111111-1111-4111-8111-111111111111"), "/ai_gw/v2/guardrails"},
		{"organisation guardrail", tftypes.NewValue(tftypes.String, nil), "/ai_gw/admin/v2/guardrails"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var gotPath string
			token := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(`{"access_token":"t","expires_in":900}`))
			}))
			defer token.Close()
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotPath = r.URL.Path
				w.WriteHeader(http.StatusInternalServerError) // end the flow after the first request
			}))
			defer api.Close()
			c, _ := client.NewClientWithConfig(client.ClientConfig{BaseURL: api.URL, ClientID: "a", ClientSecret: "b", TSGID: "1", AuthURL: token.URL, MaxRetries: new(int)})

			r := &guardrailResource{client: c}
			var sresp resource.SchemaResponse
			r.Schema(context.Background(), resource.SchemaRequest{}, &sresp)
			plan := tfsdk.Plan{Schema: sresp.Schema, Raw: workspaceRaw(t, sresp, map[string]tftypes.Value{
				"name":         tftypes.NewValue(tftypes.String, "g"),
				"workspace_id": tc.workspace,
				"checks":       tftypes.NewValue(tftypes.String, `[{"id":"default.wordCount"}]`),
				"actions":      tftypes.NewValue(tftypes.String, `{"onFail":"log"}`),
			})}
			r.Create(context.Background(), resource.CreateRequest{Plan: plan}, &resource.CreateResponse{State: tfsdk.State{Schema: sresp.Schema}})

			if gotPath != tc.wantPath {
				t.Errorf("create went to %q, want %q", gotPath, tc.wantPath)
			}
		})
	}
}

func TestWorkspaceResource_AIRS_RejectsNameAndDescriptionChanges(t *testing.T) {
	str := func(v string) tftypes.Value { return tftypes.NewValue(tftypes.String, v) }
	r, sresp := newWorkspaceResource(airsClientFailingOnRequests(t))
	state := tfsdk.State{Schema: sresp.Schema, Raw: workspaceRaw(t, sresp, map[string]tftypes.Value{
		"id": str("w"), "name": str("tf-test"), "description": str("Terraform Tests"),
	})}

	plan := func(name, desc string) tfsdk.Plan {
		return tfsdk.Plan{Schema: sresp.Schema, Raw: workspaceRaw(t, sresp, map[string]tftypes.Value{
			"id": str("w"), "name": str(name), "description": str(desc),
		})}
	}
	run := func(p tfsdk.Plan) *resource.ModifyPlanResponse {
		resp := &resource.ModifyPlanResponse{Plan: p}
		r.ModifyPlan(context.Background(), resource.ModifyPlanRequest{State: state, Plan: p}, resp)
		return resp
	}

	if resp := run(plan("tf-test", "Terraform Tests")); resp.Diagnostics.HasError() {
		t.Errorf("an unchanged workspace must plan cleanly: %v", resp.Diagnostics)
	}
	if resp := run(plan("tf-test", "changed")); !resp.Diagnostics.HasError() ||
		!strings.Contains(resp.Diagnostics[0].Summary(), "description is managed in Strata Cloud Manager") {
		t.Errorf("a description change must be rejected, got %v", resp.Diagnostics)
	}
	if resp := run(plan("renamed", "Terraform Tests")); !resp.Diagnostics.HasError() {
		t.Error("a name change must be rejected")
	}

	// Portkey is unaffected.
	pk, _ := client.NewClient("https://x", "k")
	r.client = pk
	if resp := run(plan("renamed", "changed")); resp.Diagnostics.HasError() {
		t.Errorf("Portkey mode must allow name changes: %v", resp.Diagnostics)
	}
}
