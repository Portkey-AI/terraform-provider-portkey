package provider

import (
	"context"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/portkey-ai/terraform-provider-portkey/internal/client"
)

// importResult runs a resource's ImportState on an empty state and returns the
// string attributes it set, plus any error text.
func importResult(t *testing.T, build func(c *client.Client) resource.ResourceWithImportState, airs bool, id string, attrs ...string) (map[string]string, string) {
	t.Helper()
	var c *client.Client
	if airs {
		c, _ = airsRecorder(t)
	} else {
		var err error
		if c, err = client.NewClient("https://x", "k"); err != nil {
			t.Fatal(err)
		}
	}
	r := build(c)
	var sresp resource.SchemaResponse
	r.(resource.Resource).Schema(context.Background(), resource.SchemaRequest{}, &sresp)
	resp := &resource.ImportStateResponse{State: tfsdk.State{Schema: sresp.Schema, Raw: rawFor(t, sresp, nil)}}
	r.ImportState(context.Background(), resource.ImportStateRequest{ID: id}, resp)

	got := map[string]string{}
	for _, a := range attrs {
		var v types.String
		resp.State.GetAttribute(context.Background(), path.Root(a), &v)
		got[a] = v.ValueString()
	}
	var errText string
	for _, d := range resp.Diagnostics {
		errText += d.Summary() + " " + d.Detail() + "\n"
	}
	return got, errText
}

// Prisma AIRS looks workspace-scoped objects up inside a workspace, so the first
// read after an import needs the workspace as well as the identifier. Without it
// the read fails (or, for a workspace guardrail, goes to the organisation API),
// which made these resources impossible to adopt.
func TestImportState_WorkspaceQualifiedIDs(t *testing.T) {
	ws := testWorkspaceID
	type resCase struct {
		name            string
		build           func(c *client.Client) resource.ResourceWithImportState
		idAttr          string
		bareOnAIRSWorks bool // an organisation-level form exists
	}
	cases := []resCase{
		{"config", func(c *client.Client) resource.ResourceWithImportState { return &configResource{client: c} }, "slug", false},
		{"usage limits policy", func(c *client.Client) resource.ResourceWithImportState { return &usageLimitsPolicyResource{client: c} }, "id", false},
		{"rate limits policy", func(c *client.Client) resource.ResourceWithImportState { return &rateLimitsPolicyResource{client: c} }, "id", false},
		{"guardrail", func(c *client.Client) resource.ResourceWithImportState { return &guardrailResource{client: c} }, "slug", true},
		{"integration", func(c *client.Client) resource.ResourceWithImportState { return &integrationResource{client: c} }, "slug", true},
		{"mcp integration", func(c *client.Client) resource.ResourceWithImportState { return &mcpIntegrationResource{client: c} }, "id", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, airs := range []bool{true, false} {
				got, errText := importResult(t, tc.build, airs, ws+":obj-1", "workspace_id", tc.idAttr)
				if errText != "" || got["workspace_id"] != ws || got[tc.idAttr] != "obj-1" {
					t.Errorf("airs=%v qualified: workspace_id=%q %s=%q err=%q", airs, got["workspace_id"], tc.idAttr, got[tc.idAttr], errText)
				}
			}

			// The bare form: what Portkey has always taken, and the organisation-level
			// object where one exists. It is an error where the object only exists
			// in a workspace and the API needs to know which.
			got, errText := importResult(t, tc.build, false, "obj-1", "workspace_id", tc.idAttr)
			if errText != "" || got[tc.idAttr] != "obj-1" || got["workspace_id"] != "" {
				t.Errorf("Portkey bare: %v err=%q", got, errText)
			}
			got, errText = importResult(t, tc.build, true, "obj-1", "workspace_id", tc.idAttr)
			if tc.bareOnAIRSWorks {
				if errText != "" || got[tc.idAttr] != "obj-1" || got["workspace_id"] != "" {
					t.Errorf("AIRS bare (organisation level): %v err=%q", got, errText)
				}
			} else if !strings.Contains(errText, "<workspace_id>:") || got[tc.idAttr] != "" {
				t.Errorf("AIRS bare must be refused with the format to use, got err=%q attrs=%v", errText, got)
			}

			for _, bad := range []string{":obj-1", ws + ":", ws + ":a:b"} {
				if _, errText := importResult(t, tc.build, true, bad, tc.idAttr); !strings.Contains(errText, "Invalid import ID") {
					t.Errorf("%q should be rejected as malformed, got %q", bad, errText)
				}
			}
		})
	}
}

func TestImportState_APIKey(t *testing.T) {
	ws := testWorkspaceID
	build := func(c *client.Client) resource.ResourceWithImportState { return &apiKeyResource{client: c} }

	got, errText := importResult(t, build, true, ws+":service:key-1", "workspace_id", "sub_type", "id")
	if errText != "" || got["workspace_id"] != ws || got["sub_type"] != "service" || got["id"] != "key-1" {
		t.Errorf("AIRS qualified: %v err=%q", got, errText)
	}
	got, _ = importResult(t, build, true, ws+":user:key-2", "sub_type", "id")
	if got["sub_type"] != "user" || got["id"] != "key-2" {
		t.Errorf("user keys too: %v", got)
	}

	// A Portkey key is found by ID alone.
	got, errText = importResult(t, build, false, "key-1", "workspace_id", "id")
	if errText != "" || got["id"] != "key-1" || got["workspace_id"] != "" {
		t.Errorf("Portkey bare: %v err=%q", got, errText)
	}
	// On AIRS the bare form cannot work: both the workspace and the key type are needed.
	if _, errText = importResult(t, build, true, "key-1", "id"); !strings.Contains(errText, "<workspace_id>:<sub_type>:<api_key_id>") {
		t.Errorf("AIRS bare must be refused with the format to use, got %q", errText)
	}
	for _, bad := range []string{ws + ":bogus:key-1", ws + ":key-1", ":service:key-1", ws + ":service:", ws + ":service:key:1"} {
		if _, errText := importResult(t, build, true, bad, "id"); !strings.Contains(errText, "Invalid import ID") {
			t.Errorf("%q should be rejected as malformed, got %q", bad, errText)
		}
	}
}
