package provider

import (
	"context"
	"sort"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/portkey-ai/terraform-provider-portkey/internal/client"
)

// Every resource and data source is classified here, in exactly one of two
// lists, and the test below fails for any that is in neither: adding one forces
// a decision about whether Prisma AIRS exposes it.
//
// unsupportedOnAIRS are those the Prisma AIRS Admin API does not expose; they
// must call rejectOnAIRS so using one fails at plan time.
var unsupportedOnAIRS = map[string]bool{
	"portkey_user": true, "portkey_users": true, "portkey_user_invite": true, "portkey_workspace_member": true,
	"portkey_prompt": true, "portkey_prompts": true, "portkey_prompt_partial": true, "portkey_prompt_partials": true,
	"portkey_prompt_collection": true, "portkey_prompt_collections": true,
	"portkey_organisation_defaults":   true,
	"portkey_scim_workspace_mapping":  true,
	"portkey_scim_workspace_mappings": true,
}

// supportedOnAIRS are those that work with Prisma AIRS (see
// docs/guides/prisma-airs.md for which have been verified against a live
// tenant). They must not reject AIRS.
var supportedOnAIRS = map[string]bool{
	"portkey_api_key":                          true,
	"portkey_api_keys":                         true,
	"portkey_config":                           true,
	"portkey_configs":                          true,
	"portkey_guardrail":                        true,
	"portkey_guardrails":                       true,
	"portkey_integration":                      true,
	"portkey_integration_model_access":         true,
	"portkey_integration_models":               true,
	"portkey_integration_workspace_access":     true,
	"portkey_integration_workspaces":           true,
	"portkey_integrations":                     true,
	"portkey_mcp_integration":                  true,
	"portkey_mcp_integration_capabilities":     true,
	"portkey_mcp_integration_workspace_access": true,
	"portkey_mcp_integrations":                 true,
	"portkey_provider":                         true,
	"portkey_providers":                        true,
	"portkey_rate_limits_policies":             true,
	"portkey_rate_limits_policy":               true,
	"portkey_secret_reference":                 true,
	"portkey_secret_references":                true,
	"portkey_usage_limits_policies":            true,
	"portkey_usage_limits_policy":              true,
	"portkey_workspace":                        true,
	"portkey_workspace_defaults":               true,
	"portkey_workspace_security_settings":      true,
	"portkey_workspaces":                       true,
}

func airsClient(t *testing.T) *client.Client {
	t.Helper()
	c, err := client.NewClientWithConfig(client.ClientConfig{BaseURL: "https://x", ClientID: "a", ClientSecret: "b", TSGID: "1", AuthURL: "https://x/token"})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestAIRSMode_RejectsUnsupportedResourcesAndDataSources(t *testing.T) {
	ctx := context.Background()
	p := &portkeyProvider{version: "test"}
	airs := airsClient(t)
	portkey, _ := client.NewClient("https://x", "k")

	var rejected, supported, allNames []string

	for _, newRes := range p.Resources(ctx) {
		r := newRes()
		var mresp resource.MetadataResponse
		r.Metadata(ctx, resource.MetadataRequest{ProviderTypeName: "portkey"}, &mresp)
		for _, mode := range []struct {
			c    *client.Client
			airs bool
		}{{airs, true}, {portkey, false}} {
			var resp resource.ConfigureResponse
			r.(resource.ResourceWithConfigure).Configure(ctx, resource.ConfigureRequest{ProviderData: mode.c}, &resp)
			wantErr := mode.airs && unsupportedOnAIRS[mresp.TypeName]
			if resp.Diagnostics.HasError() != wantErr {
				t.Errorf("resource %s (airs=%v): error=%v, want %v", mresp.TypeName, mode.airs, resp.Diagnostics.HasError(), wantErr)
			}
			if mode.airs {
				allNames = append(allNames, mresp.TypeName)
				if wantErr {
					rejected = append(rejected, mresp.TypeName)
				} else {
					supported = append(supported, mresp.TypeName)
				}
			}
		}
	}

	for _, newDS := range p.DataSources(ctx) {
		d := newDS()
		var mresp datasource.MetadataResponse
		d.Metadata(ctx, datasource.MetadataRequest{ProviderTypeName: "portkey"}, &mresp)
		for _, mode := range []struct {
			c    *client.Client
			airs bool
		}{{airs, true}, {portkey, false}} {
			var resp datasource.ConfigureResponse
			d.(datasource.DataSourceWithConfigure).Configure(ctx, datasource.ConfigureRequest{ProviderData: mode.c}, &resp)
			wantErr := mode.airs && unsupportedOnAIRS[mresp.TypeName]
			if resp.Diagnostics.HasError() != wantErr {
				t.Errorf("data source %s (airs=%v): error=%v, want %v", mresp.TypeName, mode.airs, resp.Diagnostics.HasError(), wantErr)
			}
			if mode.airs {
				allNames = append(allNames, mresp.TypeName)
				if wantErr {
					rejected = append(rejected, mresp.TypeName)
				}
			}
		}
	}

	// Every registered name is classified exactly once, and every classified
	// name is registered.
	registered := map[string]bool{}
	for _, n := range allNames {
		registered[n] = true
	}
	for n := range registered {
		inU, inS := unsupportedOnAIRS[n], supportedOnAIRS[n]
		if inU == inS {
			t.Errorf("%s must be listed in exactly one of unsupportedOnAIRS and supportedOnAIRS (unsupported=%v supported=%v)", n, inU, inS)
		}
	}
	for n := range supportedOnAIRS {
		if !registered[n] {
			t.Errorf("%s is listed as supported but nothing with that name is registered", n)
		}
	}

	// Every name in the table must correspond to something that is registered.
	sort.Strings(rejected)
	got := map[string]bool{}
	for _, n := range rejected {
		got[n] = true
	}
	for n := range unsupportedOnAIRS {
		if !got[n] {
			t.Errorf("%s is listed as unsupported but no registered resource or data source with that name rejected AIRS", n)
		}
	}
	t.Logf("rejected on AIRS (%d): %v", len(rejected), rejected)
	t.Logf("resources supported on AIRS (%d): %v", len(supported), supported)
}
