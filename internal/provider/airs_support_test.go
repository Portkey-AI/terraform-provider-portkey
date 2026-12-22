package provider

import (
	"context"
	"sort"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/portkey-ai/terraform-provider-portkey/internal/client"
)

// unsupportedOnAIRS lists every resource and data source the Prisma AIRS Admin
// API does not expose. Anything not listed here must work in AIRS mode, so
// adding a resource without deciding which side it is on shows up as a failure
// of the "supported" assertions below.
var unsupportedOnAIRS = map[string]bool{
	"portkey_user": true, "portkey_users": true, "portkey_user_invite": true, "portkey_workspace_member": true,
	"portkey_prompt": true, "portkey_prompts": true, "portkey_prompt_partial": true, "portkey_prompt_partials": true,
	"portkey_prompt_collection": true, "portkey_prompt_collections": true,
	"portkey_organisation_defaults":   true,
	"portkey_scim_workspace_mapping":  true,
	"portkey_scim_workspace_mappings": true,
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

	var rejected, supported []string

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
			if mode.airs && wantErr {
				rejected = append(rejected, mresp.TypeName)
			}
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
