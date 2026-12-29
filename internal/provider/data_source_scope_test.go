package provider

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
	"github.com/portkey-ai/terraform-provider-portkey/internal/client"
)

// dsRun reads a data source with the given configuration and returns the
// response plus the requests the API received.
func dsRun(t *testing.T, build func(c *client.Client) datasource.DataSource, airs bool, attrs map[string]string, apiBody string) (*datasource.ReadResponse, []string) {
	t.Helper()
	var mu sync.Mutex
	var reqs []string
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		reqs = append(reqs, r.Method+" "+r.URL.RequestURI())
		mu.Unlock()
		if apiBody == "" {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		_, _ = w.Write([]byte(apiBody))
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

	d := build(c)
	var sresp datasource.SchemaResponse
	d.Schema(context.Background(), datasource.SchemaRequest{}, &sresp)
	objType := sresp.Schema.Type().TerraformType(context.Background()).(tftypes.Object)
	vals := map[string]tftypes.Value{}
	for name, typ := range objType.AttributeTypes {
		if v, ok := attrs[name]; ok {
			vals[name] = tftypes.NewValue(typ, v)
		} else {
			vals[name] = tftypes.NewValue(typ, nil)
		}
	}
	req := datasource.ReadRequest{Config: tfsdk.Config{Schema: sresp.Schema, Raw: tftypes.NewValue(objType, vals)}}
	resp := &datasource.ReadResponse{State: tfsdk.State{Schema: sresp.Schema}}
	d.Read(context.Background(), req, resp)

	mu.Lock()
	defer mu.Unlock()
	return resp, append([]string(nil), reqs...)
}

// The by-ID data sources are inputs-scoped on Prisma AIRS (a lookup needs a
// workspace) and must not accept a workspace with a Portkey key, where the API
// ignores it. Each check is exercised on the real Read.
func TestDataSources_WorkspaceScope(t *testing.T) {
	ws := testWorkspaceID
	type ds struct {
		name        string
		build       func(c *client.Client) datasource.DataSource
		idAttrs     map[string]string // the lookup key
		airsPath    string            // expected first request on AIRS with workspace
		portkeyPath string
		extraAIRS   map[string]string // attributes AIRS needs besides workspace_id
		needsWS     bool
	}
	sources := []ds{
		{"config", func(c *client.Client) datasource.DataSource { return &configDataSource{client: c} },
			map[string]string{"slug": "pc-x"}, "GET /ai_gw/v2/configs/pc-x?workspace_id=" + ws, "GET /configs/pc-x", nil, true},
		{"usage limits policy", func(c *client.Client) datasource.DataSource { return &usageLimitsPolicyDataSource{client: c} },
			map[string]string{"id": "p1"}, "GET /ai_gw/v2/policies/usage-limits/p1?workspace_id=" + ws, "GET /policies/usage-limits/p1", nil, true},
		{"rate limits policy", func(c *client.Client) datasource.DataSource { return &rateLimitsPolicyDataSource{client: c} },
			map[string]string{"id": "p1"}, "GET /ai_gw/v2/policies/rate-limits/p1?workspace_id=" + ws, "GET /policies/rate-limits/p1", nil, true},
		{"api key", func(c *client.Client) datasource.DataSource { return &apiKeyDataSource{client: c} },
			map[string]string{"id": "k1"}, "GET /ai_gw/v2/api-keys/service/k1?workspace_id=" + ws, "GET /api-keys/k1", map[string]string{"sub_type": "service"}, true},
		{"guardrail", func(c *client.Client) datasource.DataSource { return &guardrailDataSource{client: c} },
			map[string]string{"slug": "pg-x"}, "GET /ai_gw/v2/guardrails/pg-x?workspace_id=" + ws, "GET /guardrails/pg-x", nil, false},
	}
	merge := func(maps ...map[string]string) map[string]string {
		out := map[string]string{}
		for _, m := range maps {
			for k, v := range m {
				out[k] = v
			}
		}
		return out
	}

	for _, s := range sources {
		t.Run(s.name+"/AIRS with a workspace is scoped to it", func(t *testing.T) {
			_, reqs := dsRun(t, s.build, true, merge(s.idAttrs, s.extraAIRS, map[string]string{"workspace_id": ws}), "")
			if len(reqs) == 0 || reqs[0] != s.airsPath {
				t.Errorf("first request = %v, want %s", reqs, s.airsPath)
			}
		})
		t.Run(s.name+"/AIRS without a workspace", func(t *testing.T) {
			resp, reqs := dsRun(t, s.build, true, merge(s.idAttrs, s.extraAIRS), "")
			if s.needsWS {
				if !resp.Diagnostics.HasError() || !strings.Contains(resp.Diagnostics[0].Summary(), "workspace_id is required") || len(reqs) != 0 {
					t.Errorf("want a workspace_id error and no request, got %v / %v", resp.Diagnostics, reqs)
				}
				return
			}
			// Organisation level exists too: it goes to the organisation API.
			if len(reqs) == 0 || !strings.HasPrefix(reqs[0], "GET /ai_gw/admin/v2/guardrails/pg-x") || strings.Contains(reqs[0], "workspace_id") {
				t.Errorf("an organisation-level lookup must use the organisation API, got %v", reqs)
			}
			for _, d := range resp.Diagnostics {
				if strings.Contains(d.Summary(), "required") {
					t.Errorf("workspace_id must be optional here: %v", d)
				}
			}
		})
		t.Run(s.name+"/Portkey rejects a workspace", func(t *testing.T) {
			resp, reqs := dsRun(t, s.build, false, merge(s.idAttrs, map[string]string{"workspace_id": ws}), "")
			if !resp.Diagnostics.HasError() || !strings.Contains(resp.Diagnostics[0].Summary(), "only used with Prisma AIRS") || len(reqs) != 0 {
				t.Errorf("want a clear error and no request, got %v / %v", resp.Diagnostics, reqs)
			}
		})
		t.Run(s.name+"/Portkey without a workspace is unchanged", func(t *testing.T) {
			_, reqs := dsRun(t, s.build, false, s.idAttrs, "")
			if len(reqs) == 0 || reqs[0] != s.portkeyPath {
				t.Errorf("first request = %v, want %s", reqs, s.portkeyPath)
			}
		})
	}
}

func TestAPIKeyDataSource_AIRSNeedsSubTypeAndKeepsTheConfiguredValues(t *testing.T) {
	build := func(c *client.Client) datasource.DataSource { return &apiKeyDataSource{client: c} }

	resp, reqs := dsRun(t, build, true, map[string]string{"id": "k1", "workspace_id": testWorkspaceID}, "")
	if !resp.Diagnostics.HasError() || !strings.Contains(resp.Diagnostics[0].Summary(), "sub_type is required") || len(reqs) != 0 {
		t.Errorf("want a sub_type error and no request, got %v / %v", resp.Diagnostics, reqs)
	}

	// The API reports the workspace in another form (and a different sub type); the
	// values the user wrote must come back unchanged or Terraform rejects the read.
	body := `{"id":"k1","name":"n","type":"workspace-svc","workspace_id":"ws-slug-form","status":"active"}`
	resp, _ = dsRun(t, build, true, map[string]string{"id": "k1", "workspace_id": testWorkspaceID, "sub_type": "service"}, body)
	if resp.Diagnostics.HasError() {
		t.Fatalf("unexpected errors: %v", resp.Diagnostics)
	}
	var ws, sub string
	resp.State.GetAttribute(context.Background(), path.Root("workspace_id"), &ws)
	resp.State.GetAttribute(context.Background(), path.Root("sub_type"), &sub)
	if ws != testWorkspaceID || sub != "service" {
		t.Errorf("state workspace_id=%q sub_type=%q, want the configured values", ws, sub)
	}
}

// The API may report the workspace in another form than the one the user wrote
// (slug versus UUID). Terraform rejects a data source that hands back a
// different value for something the user configured, so the configured one has
// to survive. This needs a successful response: with an error response Read
// stops before that step, which is why it was previously unguarded.
func TestDataSources_KeepTheConfiguredWorkspaceWhenTheAPIReportsAnotherForm(t *testing.T) {
	ws := testWorkspaceID
	cases := []struct {
		name  string
		build func(c *client.Client) datasource.DataSource
		attrs map[string]string
		body  string
	}{
		{"config", func(c *client.Client) datasource.DataSource { return &configDataSource{client: c} },
			map[string]string{"slug": "pc-x"},
			`{"id":"c1","name":"n","slug":"pc-x","workspace_id":"ws-slug-form","config":{"retry":{"attempts":1}}}`},
		{"guardrail", func(c *client.Client) datasource.DataSource { return &guardrailDataSource{client: c} },
			map[string]string{"slug": "pg-x"},
			`{"id":"g1","name":"n","slug":"pg-x","workspace_id":"ws-slug-form","checks":[{"id":"default.wordCount"}],"actions":{"onFail":"log"}}`},
		{"usage limits policy", func(c *client.Client) datasource.DataSource { return &usageLimitsPolicyDataSource{client: c} },
			map[string]string{"id": "p1"},
			`{"id":"p1","name":"n","type":"cost","workspace_id":"ws-slug-form","status":"active","credit_limit":1,"conditions":[],"group_by":[]}`},
		{"rate limits policy", func(c *client.Client) datasource.DataSource { return &rateLimitsPolicyDataSource{client: c} },
			map[string]string{"id": "p1"},
			`{"id":"p1","name":"n","type":"requests","unit":"rpm","value":1,"workspace_id":"ws-slug-form","status":"active","conditions":[],"group_by":[]}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			attrs := map[string]string{"workspace_id": ws}
			for k, v := range tc.attrs {
				attrs[k] = v
			}
			resp, reqs := dsRun(t, tc.build, true, attrs, tc.body)
			if resp.Diagnostics.HasError() {
				t.Fatalf("unexpected errors (requests %v): %v", reqs, resp.Diagnostics)
			}
			var got string
			resp.State.GetAttribute(context.Background(), path.Root("workspace_id"), &got)
			if got != ws {
				t.Errorf("state workspace_id = %q, want the configured %q (the API said ws-slug-form)", got, ws)
			}
		})
	}
}

// With a Portkey key neither attribute is an input, so sub_type alone must be
// rejected too; otherwise the preserve step would write an unchecked value into
// state over what the API reported.
func TestAPIKeyDataSource_PortkeyRejectsSubTypeAlone(t *testing.T) {
	build := func(c *client.Client) datasource.DataSource { return &apiKeyDataSource{client: c} }
	resp, reqs := dsRun(t, build, false, map[string]string{"id": "k1", "sub_type": "service"}, "")
	if !resp.Diagnostics.HasError() || !strings.Contains(resp.Diagnostics[0].Summary(), "only used with Prisma AIRS") || len(reqs) != 0 {
		t.Errorf("want a clear error and no request, got %v / %v", resp.Diagnostics, reqs)
	}
}

// With Prisma AIRS an empty string counts as missing. With a Portkey API key
// it is still a value the user wrote, and the data sources would keep it in
// place of what the API reports, so it is rejected like any other.
func TestDataSources_EmptyWorkspaceID(t *testing.T) {
	build := func(c *client.Client) datasource.DataSource { return &configDataSource{client: c} }
	resp, reqs := dsRun(t, build, false, map[string]string{"slug": "pc-x", "workspace_id": ""}, "")
	if !resp.Diagnostics.HasError() || !strings.Contains(resp.Diagnostics[0].Summary(), "only used with Prisma AIRS") || len(reqs) != 0 {
		t.Errorf("an empty workspace_id must be rejected on Portkey: %v / %v", resp.Diagnostics, reqs)
	}
	resp, reqs = dsRun(t, build, true, map[string]string{"slug": "pc-x", "workspace_id": ""}, "")
	if !resp.Diagnostics.HasError() || !strings.Contains(resp.Diagnostics[0].Summary(), "workspace_id is required") || len(reqs) != 0 {
		t.Errorf("on AIRS an empty workspace_id is missing: %v / %v", resp.Diagnostics, reqs)
	}
}

func TestAPIKeyDataSource_PortkeyRejectsEmptySubType(t *testing.T) {
	build := func(c *client.Client) datasource.DataSource { return &apiKeyDataSource{client: c} }
	resp, reqs := dsRun(t, build, false, map[string]string{"id": "k1", "sub_type": ""}, "")
	if !resp.Diagnostics.HasError() || !strings.Contains(resp.Diagnostics[0].Summary(), "only used with Prisma AIRS") || len(reqs) != 0 {
		t.Errorf("an empty sub_type must be rejected on Portkey: %v / %v", resp.Diagnostics, reqs)
	}
}
