package provider

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/portkey-ai/terraform-provider-portkey/internal/client"
)

// Prisma AIRS bodies, captured verbatim from the service.
const (
	airsBodyAB08        = `{"success":false,"data":{"message":"Resource not found. Please try again.","errorCode":"AB08","request_id":"r"}}`
	airsBodyAB02        = `{"success":false,"data":{"message":"Invalid request. Please check and try again.","errorCode":"AB02","request_id":"r"}}`
	airsBodyAB03        = `{"success":false,"data":{"message":"You do not have enough permissions to execute this request","errorCode":"AB03","request_id":"r"}}`
	airsBodyAuthzDenied = `{"error":{"code":"AUTHZ_DENIED","message":"Access denied.","message_id":"m"}}`
)

// clientAnswering returns a client (AIRS or Portkey) whose API always answers
// with the given status and body.
func clientAnswering(t *testing.T, airs bool, status int, body string) *client.Client {
	t.Helper()
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(api.Close)
	cfg := client.ClientConfig{BaseURL: api.URL, MaxRetries: new(int)}
	if airs {
		token := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"access_token":"t","expires_in":900}`))
		}))
		t.Cleanup(token.Close)
		cfg.ClientID, cfg.ClientSecret, cfg.TSGID, cfg.AuthURL = "a", "b", "1", token.URL
	} else {
		cfg.APIKey = "k"
	}
	c, err := client.NewClientWithConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

type readCase struct {
	name  string
	build func(c *client.Client) resource.Resource
	attrs map[string]string
}

// readOutcome runs the resource's real Read and reports whether it removed
// itself from state and whether it returned an error.
func readOutcome(t *testing.T, c readCase, client *client.Client) (removed, errored bool) {
	t.Helper()
	r := c.build(client)
	var sresp resource.SchemaResponse
	r.Schema(context.Background(), resource.SchemaRequest{}, &sresp)
	state := tfsdk.State{Schema: sresp.Schema, Raw: rawFor(t, sresp, c.attrs)}
	resp := &resource.ReadResponse{State: state}
	r.Read(context.Background(), resource.ReadRequest{State: state}, resp)
	return resp.State.Raw.IsNull(), resp.Diagnostics.HasError()
}

// airsReadResponses is how Prisma AIRS answers a refresh, and what each must do
// to state.
var airsReadResponses = []struct {
	name        string
	status      int
	body        string
	wantRemoved bool
}{
	{"404 AB08 means deleted: state is removed", 404, airsBodyAB08, true},
	{"404 AB02 is a bad request: state is kept", 404, airsBodyAB02, false},
	{"403 AB03 is a permission problem: state is kept", 403, airsBodyAB03, false},
	{"403 gateway AUTHZ_DENIED: state is kept", 403, airsBodyAuthzDenied, false},
	{"500 that mentions not found: state is kept", 500, `{"message":"upstream route not found"}`, false},
	{"400 that mentions not found: state is kept", 400, `{"data":{"message":"workspace not found","errorCode":"AB01"}}`, false},
}

// The migrated resources are the ones that decide, on every refresh, whether a
// resource still exists. Getting this wrong makes Terraform forget a live
// resource and plan to recreate it, so each is checked against the exact
// responses Prisma AIRS gives for a missing resource, a permission problem and
// a malformed request. They only had acceptance tests before, which do not run
// in CI.
func TestMigratedResources_ReadClassifiesAIRSResponses(t *testing.T) {
	ws := testWorkspaceID
	resources := []readCase{
		{"mcp_integration", func(c *client.Client) resource.Resource { return &mcpIntegrationResource{client: c} },
			map[string]string{"id": "m1", "name": "m"}},
		{"mcp_integration_workspace_access", func(c *client.Client) resource.Resource { return &mcpIntegrationWorkspaceAccessResource{client: c} },
			map[string]string{"id": "m1/" + ws, "mcp_integration_id": "m1", "workspace_id": ws}},
		{"mcp_integration_capabilities", func(c *client.Client) resource.Resource { return &mcpIntegrationCapabilitiesResource{client: c} },
			map[string]string{"id": "m1", "mcp_integration_id": "m1"}},
		{"provider", func(c *client.Client) resource.Resource { return &providerResource{client: c} },
			map[string]string{"id": "p1", "workspace_id": ws, "name": "p"}},
		{"secret_reference", func(c *client.Client) resource.Resource { return &secretReferenceResource{client: c} },
			map[string]string{"id": "s1", "slug": "s1", "name": "s"}},
	}
	for _, res := range resources {
		for _, rsp := range airsReadResponses {
			t.Run(res.name+"/"+rsp.name, func(t *testing.T) {
				removed, errored := readOutcome(t, res, clientAnswering(t, true, rsp.status, rsp.body))
				if removed != rsp.wantRemoved {
					t.Errorf("removed from state = %v, want %v", removed, rsp.wantRemoved)
				}
				if errored == rsp.wantRemoved {
					t.Errorf("returned an error = %v, want %v", errored, !rsp.wantRemoved)
				}
			})
		}
	}
}

// The workspace-access resource also looks the workspace up in a list; finding
// nothing there is a real "gone", in either mode.
func TestMcpWorkspaceAccess_ReadRemovesStateWhenWorkspaceIsNotInTheList(t *testing.T) {
	c := readCase{"mcp_integration_workspace_access", func(c *client.Client) resource.Resource { return &mcpIntegrationWorkspaceAccessResource{client: c} },
		map[string]string{"id": "m1/w1", "mcp_integration_id": "m1", "workspace_id": "w1"}}
	for _, airs := range []bool{true, false} {
		removed, errored := readOutcome(t, c, clientAnswering(t, airs, 200, `{"workspaces":[{"id":"someone-else"}]}`))
		if !removed || errored {
			t.Errorf("airs=%v: removed=%v errored=%v, want removed without an error", airs, removed, errored)
		}
	}
}

// Prompt collections do not exist on AIRS, so this resource is checked in
// Portkey mode: a strict 404 removes it, a 403 must not.
func TestPromptCollection_ReadUsesStrict404OnPortkey(t *testing.T) {
	c := readCase{"prompt_collection", func(c *client.Client) resource.Resource { return &promptCollectionResource{client: c} },
		map[string]string{"id": "c1", "name": "c"}}
	if removed, errored := readOutcome(t, c, clientAnswering(t, false, 404, `{"errorCode":"AB08"}`)); !removed || errored {
		t.Errorf("404: removed=%v errored=%v, want removed", removed, errored)
	}
	if removed, errored := readOutcome(t, c, clientAnswering(t, false, 403, airsBodyAB03)); removed || !errored {
		t.Errorf("403: removed=%v errored=%v, want kept with an error", removed, errored)
	}
}

// airsAccessAPI serves the calls the two access resources make on Delete: a
// lookup that succeeds (so the resource goes on to write), then a write that
// answers with the given status and body. It records what was received.
func airsAccessAPI(t *testing.T, writeStatus int, writeBody string) (*client.Client, func() []string) {
	t.Helper()
	return airsServing(t, func(r *http.Request) (int, string) {
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/workspaces"):
			return 200, `{"workspaces":[{"id":"` + testWorkspaceID + `","enabled":true}]}`
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/models"):
			return 200, `{"allow_all_models":false,"models":[{"slug":"m","enabled":true,"is_custom":false},{"slug":"custom-m","enabled":true,"is_custom":true}]}`
		default: // PUT /workspaces, PUT /models, DELETE /models
			return writeStatus, writeBody
		}
	})
}

// A failed write must reach the user. The lookup before it succeeds here, so
// these reach the write handlers, where the error text "not found" once let a
// 400 pass as "already gone". The previous version of this test failed at the
// lookup and so could not tell.
func TestAccessResources_DeleteDoesNotSwallowAIRSWriteErrors(t *testing.T) {
	ws := testWorkspaceID
	cases := []struct {
		name      string
		build     func(c *client.Client) resource.Resource
		attrs     map[string]string
		wantWrite string // the request that must have been attempted
	}{
		{"integration workspace access", func(c *client.Client) resource.Resource { return &integrationWorkspaceAccessResource{client: c} },
			map[string]string{"id": "int/" + ws, "integration_id": "int", "workspace_id": ws},
			"PUT /ai_gw/admin/v2/integrations/int/workspaces"},
		{"integration model access (built-in model)", func(c *client.Client) resource.Resource { return &integrationModelAccessResource{client: c} },
			map[string]string{"id": "int/m", "integration_id": "int", "model_slug": "m"},
			"PUT /ai_gw/admin/v2/integrations/int/models"},
		{"integration model access (custom model)", func(c *client.Client) resource.Resource { return &integrationModelAccessResource{client: c} },
			map[string]string{"id": "int/custom-m", "integration_id": "int", "model_slug": "custom-m"},
			"DELETE /ai_gw/admin/v2/integrations/int/models"},
	}
	deleteOutcome := func(t *testing.T, c readCase, status int, body string) (attempted []string, errored bool) {
		api, requests := airsAccessAPI(t, status, body)
		r := c.build(api)
		var sresp resource.SchemaResponse
		r.Schema(context.Background(), resource.SchemaRequest{}, &sresp)
		state := tfsdk.State{Schema: sresp.Schema, Raw: rawFor(t, sresp, c.attrs)}
		resp := &resource.DeleteResponse{State: state}
		r.Delete(context.Background(), resource.DeleteRequest{State: state}, resp)
		return requests(), resp.Diagnostics.HasError()
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rc := readCase{tc.name, tc.build, tc.attrs}

			// The write fails with a body that merely mentions "not found".
			got, errored := deleteOutcome(t, rc, 400, `{"data":{"message":"workspace not found","errorCode":"AB01"}}`)
			wrote := false
			for _, req := range got {
				if strings.HasPrefix(req, tc.wantWrite) {
					wrote = true
				}
			}
			if !wrote {
				t.Fatalf("the write was never attempted, so this proves nothing: requests = %v, want one starting %q", got, tc.wantWrite)
			}
			if !errored {
				t.Error("a 400 on the write must be reported, not swallowed as already deleted")
			}

			// A genuine 404 AB08 on the write does mean it is already gone.
			if _, errored := deleteOutcome(t, rc, 404, airsBodyAB08); errored {
				t.Error("a 404 AB08 on the write means it is already gone, which is success")
			}
		})
	}
}

// The integration workspace lookup first tries the ID as given, then resolves a
// UUID to its slug. A failure in that second step has to be reported as what it
// is; only a confirmed absence may count as "not found".
func TestIntegrationWorkspaceAccess_ReadClassifiesAWorkspaceLookupFailure(t *testing.T) {
	ws := testWorkspaceID
	build := func(c *client.Client) resource.Resource { return &integrationWorkspaceAccessResource{client: c} }
	attrs := map[string]string{"id": "int/" + ws, "integration_id": "int", "workspace_id": ws}

	read := func(lookupStatus int, lookupBody string) (removed, errored bool) {
		c, _ := airsServing(t, func(r *http.Request) (int, string) {
			if strings.Contains(r.URL.Path, "/integrations/int/workspaces") {
				return 200, `{"workspaces":[{"id":"some-other-slug","enabled":true}]}` // the UUID is not in the list
			}
			return lookupStatus, lookupBody // GET /workspaces/{uuid}
		})
		return readOutcome(t, readCase{"integration_workspace_access", build, attrs}, c)
	}

	for _, tc := range []struct {
		name        string
		status      int
		body        string
		wantRemoved bool
	}{
		{"workspace confirmed missing (404 AB08): the access is gone", 404, airsBodyAB08, true},
		{"permission denied (403 AUTHZ_DENIED): state is kept", 403, airsBodyAuthzDenied, false},
		{"out of scope (403 AB03): state is kept", 403, airsBodyAB03, false},
		{"bad request (404 AB02): state is kept", 404, airsBodyAB02, false},
		{"server error: state is kept", 500, `{"message":"boom"}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			removed, errored := read(tc.status, tc.body)
			if removed != tc.wantRemoved || errored == tc.wantRemoved {
				t.Errorf("removed=%v errored=%v, want removed=%v", removed, errored, tc.wantRemoved)
			}
		})
	}
}

// config, guardrail and both policy resources used to fail a refresh outright
// when the object had been deleted elsewhere. They now drop it from state, but
// only on a genuine "deleted" answer.
func TestWorkspaceScopedResources_ReadClassifiesAIRSResponses(t *testing.T) {
	ws := testWorkspaceID
	resources := []readCase{
		{"config", func(c *client.Client) resource.Resource { return &configResource{client: c} },
			map[string]string{"id": "i", "slug": "pc-x", "workspace_id": ws, "name": "n"}},
		{"workspace guardrail", func(c *client.Client) resource.Resource { return &guardrailResource{client: c} },
			map[string]string{"id": "i", "slug": "pg-x", "workspace_id": ws, "name": "n"}},
		{"usage limits policy", func(c *client.Client) resource.Resource { return &usageLimitsPolicyResource{client: c} },
			map[string]string{"id": "p1", "workspace_id": ws}},
		{"rate limits policy", func(c *client.Client) resource.Resource { return &rateLimitsPolicyResource{client: c} },
			map[string]string{"id": "p1", "workspace_id": ws}},
	}
	for _, res := range resources {
		for _, rsp := range airsReadResponses {
			t.Run(res.name+"/"+rsp.name, func(t *testing.T) {
				removed, errored := readOutcome(t, res, clientAnswering(t, true, rsp.status, rsp.body))
				if removed != rsp.wantRemoved {
					t.Errorf("removed from state = %v, want %v", removed, rsp.wantRemoved)
				}
				if errored == rsp.wantRemoved {
					t.Errorf("returned an error = %v, want %v", errored, !rsp.wantRemoved)
				}
			})
		}
	}
}
