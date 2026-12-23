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
	"github.com/hashicorp/terraform-plugin-go/tftypes"
	"github.com/portkey-ai/terraform-provider-portkey/internal/client"
)

const testWorkspaceID = "11111111-1111-4111-8111-111111111111"

// airsRecorder returns an AIRS client wired to a server that records every
// request line and answers 500 (ending each flow after the first request).
func airsRecorder(t *testing.T) (*client.Client, func() []string) {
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
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(token.Close)
	t.Cleanup(api.Close)
	c, err := client.NewClientWithConfig(client.ClientConfig{BaseURL: api.URL, ClientID: "a", ClientSecret: "b", TSGID: "1", AuthURL: token.URL, MaxRetries: new(int)})
	if err != nil {
		t.Fatal(err)
	}
	return c, func() []string { mu.Lock(); defer mu.Unlock(); return append([]string(nil), reqs...) }
}

// rawFor builds an object for the schema with every attribute null except the
// ones given.
func rawFor(t *testing.T, s resource.SchemaResponse, attrs map[string]string) tftypes.Value {
	t.Helper()
	objType := s.Schema.Type().TerraformType(context.Background()).(tftypes.Object)
	vals := map[string]tftypes.Value{}
	for name, typ := range objType.AttributeTypes {
		if v, ok := attrs[name]; ok {
			vals[name] = tftypes.NewValue(typ, v)
		} else {
			vals[name] = tftypes.NewValue(typ, nil)
		}
	}
	return tftypes.NewValue(objType, vals)
}

// Each workspace-scoped resource must hand its workspace to the client on
// by-ID calls. Without it Prisma AIRS answers 404 AB02 (or sends the call to
// the organisation API), and nothing else in the suite would notice: the
// router and the resources are tested separately.
func TestResources_PassTheirWorkspaceToTheClientOnDelete(t *testing.T) {
	ws := testWorkspaceID
	cases := []struct {
		name  string
		build func(c *client.Client) resource.Resource
		attrs map[string]string
		want  string
	}{
		{"config", func(c *client.Client) resource.Resource { return &configResource{client: c} },
			map[string]string{"id": "i", "slug": "pc-x", "workspace_id": ws},
			"DELETE /ai_gw/v2/configs/pc-x?workspace_id=" + ws},
		{"workspace guardrail", func(c *client.Client) resource.Resource { return &guardrailResource{client: c} },
			map[string]string{"id": "i", "slug": "pg-x", "workspace_id": ws},
			"DELETE /ai_gw/v2/guardrails/pg-x?workspace_id=" + ws},
		{"organisation guardrail", func(c *client.Client) resource.Resource { return &guardrailResource{client: c} },
			map[string]string{"id": "i", "slug": "pg-x"},
			"DELETE /ai_gw/admin/v2/guardrails/pg-x"},
		{"usage limits policy", func(c *client.Client) resource.Resource { return &usageLimitsPolicyResource{client: c} },
			map[string]string{"id": "p1", "workspace_id": ws},
			"DELETE /ai_gw/v2/policies/usage-limits/p1?workspace_id=" + ws},
		{"rate limits policy", func(c *client.Client) resource.Resource { return &rateLimitsPolicyResource{client: c} },
			map[string]string{"id": "p1", "workspace_id": ws},
			"DELETE /ai_gw/v2/policies/rate-limits/p1?workspace_id=" + ws},
		{"api key", func(c *client.Client) resource.Resource { return &apiKeyResource{client: c} },
			map[string]string{"id": "k1", "workspace_id": ws, "sub_type": "service", "type": "workspace"},
			"DELETE /ai_gw/v2/api-keys/service/k1?workspace_id=" + ws},
		{"workspace integration", func(c *client.Client) resource.Resource { return &integrationResource{client: c} },
			map[string]string{"id": "i", "slug": "int-x", "workspace_id": ws},
			"DELETE /ai_gw/v2/integrations/int-x?workspace_id=" + ws},
		{"organisation integration", func(c *client.Client) resource.Resource { return &integrationResource{client: c} },
			map[string]string{"id": "i", "slug": "int-x"},
			"DELETE /ai_gw/admin/v2/integrations/int-x"},
		{"workspace mcp integration", func(c *client.Client) resource.Resource { return &mcpIntegrationResource{client: c} },
			map[string]string{"id": "m1", "workspace_id": ws},
			"DELETE /ai_gw/v2/mcp-integrations/m1?workspace_id=" + ws},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, requests := airsRecorder(t)
			r := tc.build(c)
			var sresp resource.SchemaResponse
			r.Schema(context.Background(), resource.SchemaRequest{}, &sresp)
			state := tfsdk.State{Schema: sresp.Schema, Raw: rawFor(t, sresp, tc.attrs)}

			r.Delete(context.Background(), resource.DeleteRequest{State: state}, &resource.DeleteResponse{State: state})

			got := requests()
			if len(got) == 0 || got[0] != tc.want {
				t.Errorf("first request = %v, want %s", got, tc.want)
			}
		})
	}
}

// The same contract for reads, which is where drift detection happens.
func TestResources_PassTheirWorkspaceToTheClientOnRead(t *testing.T) {
	ws := testWorkspaceID
	cases := []struct {
		name  string
		build func(c *client.Client) resource.Resource
		attrs map[string]string
		want  string
	}{
		{"config", func(c *client.Client) resource.Resource { return &configResource{client: c} },
			map[string]string{"id": "i", "slug": "pc-x", "workspace_id": ws},
			"GET /ai_gw/v2/configs/pc-x?workspace_id=" + ws},
		{"api key", func(c *client.Client) resource.Resource { return &apiKeyResource{client: c} },
			map[string]string{"id": "k1", "workspace_id": ws, "sub_type": "user", "type": "workspace"},
			"GET /ai_gw/v2/api-keys/user/k1?workspace_id=" + ws},
		{"usage limits policy", func(c *client.Client) resource.Resource { return &usageLimitsPolicyResource{client: c} },
			map[string]string{"id": "p1", "workspace_id": ws},
			"GET /ai_gw/v2/policies/usage-limits/p1?workspace_id=" + ws},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, requests := airsRecorder(t)
			r := tc.build(c)
			var sresp resource.SchemaResponse
			r.Schema(context.Background(), resource.SchemaRequest{}, &sresp)
			state := tfsdk.State{Schema: sresp.Schema, Raw: rawFor(t, sresp, tc.attrs)}

			r.Read(context.Background(), resource.ReadRequest{State: state}, &resource.ReadResponse{State: state})

			if got := requests(); len(got) == 0 || got[0] != tc.want || !strings.HasPrefix(got[0], "GET ") {
				t.Errorf("first request = %v, want %s", got, tc.want)
			}
		})
	}
}
