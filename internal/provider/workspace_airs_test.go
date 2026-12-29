package provider

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/types"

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

// Regression guard for the routing introduced earlier in the stack (the client
// now sets the scope itself); it is kept here because it caught a real failure
// when a configuration was first applied against a tenant.
//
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

func TestWorkspaceResource_AIRS_ModifyPlan(t *testing.T) {
	str := func(v string) tftypes.Value { return tftypes.NewValue(tftypes.String, v) }
	null := tftypes.NewValue(tftypes.String, nil)
	unknown := tftypes.NewValue(tftypes.String, tftypes.UnknownValue)

	_, sresp := newWorkspaceResource(airsClientFailingOnRequests(t))
	object := func(name, desc, icon tftypes.Value) tftypes.Value {
		return workspaceRaw(t, sresp, map[string]tftypes.Value{"id": str("w"), "name": name, "description": desc, "icon": icon})
	}
	// The workspace as it exists: a name and a description, no icon.
	existing := object(str("tf-test"), str("Terraform Tests"), null)

	run := func(airs bool, state, plan tftypes.Value) *resource.ModifyPlanResponse {
		// Adopting an icon looks the workspace up to see which icon it really
		// has; nothing else in these cases reaches the API.
		c, _ := airsServing(t, func(r *http.Request) (int, string) {
			if r.Method != http.MethodGet {
				t.Errorf("unexpected API request: %s %s", r.Method, r.URL)
			}
			return 200, `{"id":"w","name":"tf-test","slug":"ws","description":"Terraform Tests",` +
				`"created_at":"2026-01-01T00:00:00.000Z","last_updated_at":"2026-01-01T00:00:00.000Z","is_default":0}`
		})
		if !airs {
			c, _ = client.NewClient("https://x", "k")
		}
		r, _ := newWorkspaceResource(c)
		req := resource.ModifyPlanRequest{
			State: tfsdk.State{Schema: sresp.Schema, Raw: state},
			Plan:  tfsdk.Plan{Schema: sresp.Schema, Raw: plan},
		}
		resp := &resource.ModifyPlanResponse{Plan: req.Plan}
		r.ModifyPlan(context.Background(), req, resp)
		return resp
	}

	cases := []struct {
		name     string
		plan     tftypes.Value
		wantErr  string // substring of the summary; "" means no error
		wantHint string // substring of the detail
	}{
		{"unchanged", object(str("tf-test"), str("Terraform Tests"), null), "", ""},
		{"description changed", object(str("tf-test"), str("changed"), null), "description is managed in Strata Cloud Manager", "update your configuration"},
		{"name changed", object(str("renamed"), str("Terraform Tests"), null), "name is managed in Strata Cloud Manager", ""},
		{"description removed from configuration", object(str("tf-test"), null, null), "description is managed in Strata Cloud Manager", `description = "Terraform Tests"`},
		{"description set to empty", object(str("tf-test"), str(""), null), "description is managed in Strata Cloud Manager", `description = "Terraform Tests"`},
		{"description not known yet", object(str("tf-test"), unknown, null), "", ""},
		{"name not known yet", object(unknown, str("Terraform Tests"), null), "", ""},
		// AIRS honours the icon (checked against a live tenant), so it must not be blocked.
		{"icon added", object(str("tf-test"), str("Terraform Tests"), str("🧪")), "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp := run(true, existing, tc.plan)
			if tc.wantErr == "" {
				if resp.Diagnostics.HasError() {
					t.Fatalf("must plan cleanly: %v", resp.Diagnostics)
				}
				return
			}
			if !resp.Diagnostics.HasError() || !strings.Contains(resp.Diagnostics[0].Summary(), tc.wantErr) {
				t.Fatalf("want an error containing %q, got %v", tc.wantErr, resp.Diagnostics)
			}
			if !strings.Contains(resp.Diagnostics[0].Detail(), tc.wantHint) {
				t.Errorf("detail %q should contain %q", resp.Diagnostics[0].Detail(), tc.wantHint)
			}
			if strings.Contains(resp.Diagnostics[0].Detail(), "terraform refresh") {
				t.Errorf("terraform refresh updates state, not configuration, so it must not be suggested")
			}
		})
	}

	t.Run("null and empty description are the same", func(t *testing.T) {
		noDesc := object(str("tf-test"), null, null)
		if resp := run(true, noDesc, object(str("tf-test"), str(""), null)); resp.Diagnostics.HasError() {
			t.Errorf("null -> \"\" is no change: %v", resp.Diagnostics)
		}
	})
	t.Run("creating is not checked", func(t *testing.T) {
		if resp := run(true, tftypes.NewValue(existing.Type(), nil), object(str("x"), str("y"), null)); resp.Diagnostics.HasError() {
			t.Errorf("create must not be rejected here: %v", resp.Diagnostics)
		}
	})
	t.Run("destroying is not checked", func(t *testing.T) {
		if resp := run(true, existing, tftypes.NewValue(existing.Type(), nil)); resp.Diagnostics.HasError() {
			t.Errorf("destroy must not be rejected here: %v", resp.Diagnostics)
		}
	})
	t.Run("Portkey allows name and description changes", func(t *testing.T) {
		if resp := run(false, existing, object(str("renamed"), str("changed"), null)); resp.Diagnostics.HasError() {
			t.Errorf("Portkey mode must allow it: %v", resp.Diagnostics)
		}
	})
}

// Destroying a workspace on AIRS only forgets it. When the user asked for a
// cascade with force_delete, the warning has to say it did not happen and what
// that leaves behind; without force_delete it should stay short.
func TestWorkspaceResource_AIRS_DestroyWarningSaysWhenForceDeleteWasIgnored(t *testing.T) {
	warn := func(forceDelete bool) string {
		r, sresp := newWorkspaceResource(airsClientFailingOnRequests(t))
		state := tfsdk.State{Schema: sresp.Schema, Raw: workspaceRaw(t, sresp, map[string]tftypes.Value{
			"id": tftypes.NewValue(tftypes.String, "w"), "name": tftypes.NewValue(tftypes.String, "tf-test"),
			"force_delete": tftypes.NewValue(tftypes.Bool, forceDelete),
		})}
		resp := &resource.DeleteResponse{State: state}
		r.Delete(context.Background(), resource.DeleteRequest{State: state}, resp)
		if resp.Diagnostics.HasError() || len(resp.Diagnostics) != 1 {
			t.Fatalf("want exactly one warning, got %v", resp.Diagnostics)
		}
		return resp.Diagnostics[0].Detail()
	}

	if d := warn(true); !strings.Contains(d, "force_delete was ignored") || !strings.Contains(d, "still exist") {
		t.Errorf("with force_delete the warning must say it was ignored and what remains: %q", d)
	}
	if d := warn(false); strings.Contains(d, "force_delete") {
		t.Errorf("without force_delete the warning should not mention it: %q", d)
	}
}

// An imported workspace that already has an icon reports its name with the
// emoji prefix, and state keeps that name until the user opts in to icon
// management. Opting in is not a rename. Whether the prefix is the icon is
// decided by the icon the API reports, not the one in the plan.
func TestWorkspaceResource_AIRS_ModifyPlan_AdoptingTheIconOfAnImportedWorkspace(t *testing.T) {
	str := func(v string) tftypes.Value { return tftypes.NewValue(tftypes.String, v) }
	null := tftypes.NewValue(tftypes.String, nil)

	// plan reports whether the update was rejected, for a workspace the API
	// says has apiIcon.
	plan := func(apiIcon string, name, icon tftypes.Value) bool {
		c, _ := airsServing(t, func(*http.Request) (int, string) {
			return 200, `{"id":"w","name":"🧪 team","slug":"ws","icon":"` + apiIcon + `","description":"d",` +
				`"created_at":"2026-01-01T00:00:00.000Z","last_updated_at":"2026-01-01T00:00:00.000Z","is_default":0}`
		})
		r, sresp := newWorkspaceResource(c)
		object := func(name, icon tftypes.Value) tftypes.Value {
			return workspaceRaw(t, sresp, map[string]tftypes.Value{"id": str("w"), "name": name, "description": str("d"), "icon": icon})
		}
		// As imported: the name is exactly what the API reported, and no icon is in state.
		req := resource.ModifyPlanRequest{
			State: tfsdk.State{Schema: sresp.Schema, Raw: object(str("🧪 team"), null)},
			Plan:  tfsdk.Plan{Schema: sresp.Schema, Raw: object(name, icon)},
		}
		resp := &resource.ModifyPlanResponse{Plan: req.Plan}
		r.ModifyPlan(context.Background(), req, resp)
		return resp.Diagnostics.HasError()
	}

	// The workspace really has the icon 🧪.
	if plan("🧪", str("team"), str("🧪")) {
		t.Error("name = \"team\" with icon = \"🧪\" only adopts the icon of a workspace called \"🧪 team\"; it is not a rename")
	}
	if !plan("🧪", str("other"), str("🧪")) {
		t.Error("a different name with the icon is still a rename and must be rejected")
	}
	if plan("🧪", str("🧪 team"), null) {
		t.Error("leaving the name as imported, with no icon configured, is no change")
	}
	if !plan("🧪", str("team"), null) {
		t.Error("without an icon in the plan the prefixed name is the name, so \"team\" is a rename")
	}
	if !plan("🧪", str("team"), str("🔥")) {
		t.Error("a different icon does not account for the prefix, so this is a rename")
	}

	// The workspace has no icon: the emoji is just the start of its name.
	if plan("", str("🧪 team"), str("🧪")) {
		t.Error("setting only the icon of a workspace named \"🧪 team\" that has no icon must be accepted")
	}
	if !plan("", str("team"), str("🧪")) {
		t.Error("\"team\" is a rename of a workspace named \"🧪 team\" that has no icon, and AIRS would ignore it")
	}
}

// Dropping a managed icon from the configuration keeps the icon on the
// workspace and brings its prefix back into the name. That is a change of
// representation, not a rename.
func TestWorkspaceResource_AIRS_ModifyPlan_DroppingAManagedIcon(t *testing.T) {
	str := func(v string) tftypes.Value { return tftypes.NewValue(tftypes.String, v) }
	null := tftypes.NewValue(tftypes.String, nil)
	r, sresp := newWorkspaceResource(airsClientFailingOnRequests(t))
	object := func(name string, icon tftypes.Value) tftypes.Value {
		return workspaceRaw(t, sresp, map[string]tftypes.Value{"id": str("w"), "name": str(name), "description": str("d"), "icon": icon})
	}
	rejected := func(name string) bool {
		req := resource.ModifyPlanRequest{
			State: tfsdk.State{Schema: sresp.Schema, Raw: object("team", str("🧪"))},
			Plan:  tfsdk.Plan{Schema: sresp.Schema, Raw: object(name, null)},
		}
		resp := &resource.ModifyPlanResponse{Plan: req.Plan}
		r.ModifyPlan(context.Background(), req, resp)
		return resp.Diagnostics.HasError()
	}
	if rejected("🧪 team") {
		t.Error("removing icon and writing the prefixed name describes the same workspace")
	}
	if !rejected("🧪 other") {
		t.Error("a different name is still a rename")
	}
	if !rejected("🔥 team") {
		t.Error("a different emoji is not the icon the workspace has")
	}
}

// A description cleared outside Terraform must not linger in state: the API
// reports it empty, and keeping the old value would hide that and, on AIRS,
// leave a plan that cannot be made to match.
func TestWorkspaceResource_Read_RefreshesAClearedDescription(t *testing.T) {
	ws := testWorkspaceID
	body := func(desc string) string {
		return `{"id":"` + ws + `","name":"tf-test","slug":"ws-tf","description":"` + desc + `",` +
			`"created_at":"2026-01-01T00:00:00.000Z","last_updated_at":"2026-01-01T00:00:00.000Z","is_default":0}`
	}
	read := func(t *testing.T, airs bool, apiDesc string, state *string) types.String {
		t.Helper()
		var c *client.Client
		if airs {
			c, _ = airsServing(t, func(*http.Request) (int, string) { return 200, body(apiDesc) })
		} else {
			var err error
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(body(apiDesc))) }))
			t.Cleanup(api.Close)
			if c, err = client.NewClientWithConfig(client.ClientConfig{BaseURL: api.URL, APIKey: "k", MaxRetries: new(int)}); err != nil {
				t.Fatal(err)
			}
		}
		r, sresp := newWorkspaceResource(c)
		attrs := map[string]tftypes.Value{"id": tftypes.NewValue(tftypes.String, ws), "name": tftypes.NewValue(tftypes.String, "tf-test")}
		if state != nil {
			attrs["description"] = tftypes.NewValue(tftypes.String, *state)
		}
		st := tfsdk.State{Schema: sresp.Schema, Raw: workspaceRaw(t, sresp, attrs)}
		resp := &resource.ReadResponse{State: st}
		r.Read(context.Background(), resource.ReadRequest{State: st}, resp)
		if resp.Diagnostics.HasError() {
			t.Fatalf("read failed: %v", resp.Diagnostics)
		}
		var got types.String
		resp.State.GetAttribute(context.Background(), path.Root("description"), &got)
		return got
	}
	old, empty := "old description", ""

	for _, airs := range []bool{true, false} {
		if got := read(t, airs, "", &old); !got.IsNull() {
			t.Errorf("airs=%v: a description cleared remotely must leave state, got %q", airs, got.ValueString())
		}
		if got := read(t, airs, "", &empty); got.IsNull() || got.ValueString() != "" {
			t.Errorf("airs=%v: an empty description the user wrote must stay \"\", got %v", airs, got)
		}
		if got := read(t, airs, "", nil); !got.IsNull() {
			t.Errorf("airs=%v: no description stays null, got %q", airs, got.ValueString())
		}
		if got := read(t, airs, "from the API", &old); got.ValueString() != "from the API" {
			t.Errorf("airs=%v: a real description is taken from the API, got %q", airs, got.ValueString())
		}
	}
}

// Once icon management is adopted, state already holds the name without the
// icon. An emoji that is part of the real name must not be mistaken for the
// icon prefix when the icon changes.
func TestWorkspaceResource_AIRS_ModifyPlan_ChangingTheIconOfAWorkspaceWhoseNameHasAnEmoji(t *testing.T) {
	str := func(v string) tftypes.Value { return tftypes.NewValue(tftypes.String, v) }
	r, sresp := newWorkspaceResource(airsClientFailingOnRequests(t))
	object := func(name, icon string) tftypes.Value {
		return workspaceRaw(t, sresp, map[string]tftypes.Value{"id": str("w"), "name": str(name), "description": str("d"), "icon": str(icon)})
	}
	// The workspace is really called "🧪 team", and its managed icon is 🔥 (so the
	// API reports "🔥 🧪 team" and state holds the stripped "🧪 team").
	managed := object("🧪 team", "🔥")

	plan := func(name, icon string) bool { // reports whether it was rejected
		req := resource.ModifyPlanRequest{
			State: tfsdk.State{Schema: sresp.Schema, Raw: managed},
			Plan:  tfsdk.Plan{Schema: sresp.Schema, Raw: object(name, icon)},
		}
		resp := &resource.ModifyPlanResponse{Plan: req.Plan}
		r.ModifyPlan(context.Background(), req, resp)
		return resp.Diagnostics.HasError()
	}

	if plan("🧪 team", "🧪") {
		t.Error("changing only the icon, to one that matches the emoji in the name, is not a rename")
	}
	if plan("🧪 team", "🌟") {
		t.Error("changing only the icon is not a rename")
	}
	if !plan("team", "🧪") {
		t.Error("dropping the emoji from the name is a rename, and must still be rejected")
	}
}
