package provider

import (
	"context"
	"fmt"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/portkey-ai/terraform-provider-portkey/internal/client"
)

// inWorkspace returns ctx carrying the workspace a resource lives in. Prisma
// AIRS requires workspace_id on by-ID calls; Portkey ignores it. An empty
// workspace (organisation-level resources) leaves ctx unchanged.
func inWorkspace(ctx context.Context, workspaceID string) context.Context {
	return client.WithScope(ctx, client.Scope{WorkspaceID: workspaceID})
}

// inWorkspaceKey is inWorkspace plus the API key sub type ("service" or
// "user"), which Prisma AIRS puts in the API key path.
func inWorkspaceKey(ctx context.Context, workspaceID, subType string) context.Context {
	return client.WithScope(ctx, client.Scope{WorkspaceID: workspaceID, APIKeySubType: subType})
}

// importWorkspaceScoped imports a resource that lives in a workspace.
//
// Prisma AIRS looks these up inside a workspace, so the first read after an
// import needs the workspace as well as the identifier. Accepted forms:
//
//	<workspace_id>:<id>   sets workspace_id and the identifier attribute
//	<id>                  sets the identifier only (what Portkey has always taken)
//
// workspaceRequiredOnAIRS is true for resources that only exist inside a
// workspace; with Prisma AIRS authentication the bare form is then an error
// that says what to use, instead of a read that fails or goes to the wrong API.
// Resources that also exist at organisation level (guardrails, integrations)
// leave it false, and the bare form means the organisation-level one.
func importWorkspaceScoped(ctx context.Context, c *client.Client, req resource.ImportStateRequest, resp *resource.ImportStateResponse, idAttr, noun string, workspaceRequiredOnAIRS bool) {
	if ws, id, qualified := strings.Cut(req.ID, ":"); qualified {
		if ws == "" || id == "" || strings.Contains(id, ":") {
			resp.Diagnostics.AddError("Invalid import ID", fmt.Sprintf("Use \"<workspace_id>:<%s>\"; got %q.", noun, req.ID))
			return
		}
		resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("workspace_id"), ws)...)
		resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root(idAttr), id)...)
		return
	}
	if workspaceRequiredOnAIRS && c != nil && c.Mode == client.ModeAIRS {
		resp.Diagnostics.AddError(
			"Import needs the workspace",
			fmt.Sprintf("With Prisma AIRS authentication a %s is looked up inside its workspace. Import it as \"<workspace_id>:<%s>\", using the workspace UUID.", noun, noun),
		)
		return
	}
	resource.ImportStatePassthroughID(ctx, path.Root(idAttr), req, resp)
}

// importAPIKey imports an API key as "<workspace_id>:<sub_type>:<id>", where
// sub_type is service or user. Prisma AIRS keeps the two kinds on separate
// endpoints and looks them up inside a workspace, so all three are needed; with
// a Portkey API key the bare "<id>" still works.
func importAPIKey(ctx context.Context, c *client.Client, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	if strings.Contains(req.ID, ":") {
		parts := strings.Split(req.ID, ":")
		if len(parts) != 3 || parts[0] == "" || parts[2] == "" || (parts[1] != "service" && parts[1] != "user") {
			resp.Diagnostics.AddError("Invalid import ID", fmt.Sprintf("Use \"<workspace_id>:<sub_type>:<api_key_id>\" where sub_type is service or user; got %q.", req.ID))
			return
		}
		resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("workspace_id"), parts[0])...)
		resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("sub_type"), parts[1])...)
		resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), parts[2])...)
		return
	}
	if c != nil && c.Mode == client.ModeAIRS {
		resp.Diagnostics.AddError(
			"Import needs the workspace and key type",
			"With Prisma AIRS authentication an API key is looked up inside its workspace and key type. Import it as \"<workspace_id>:<sub_type>:<api_key_id>\", where sub_type is service or user.",
		)
		return
	}
	resource.ImportStatePassthroughID(ctx, path.Root("id"), req, resp)
}

// rejectOnAIRS adds an error when a resource or data source that Prisma AIRS
// does not expose is used with service account credentials, so the failure is
// a clear plan-time message rather than a rejected request at apply time.
func rejectOnAIRS(c *client.Client, name, reason string, diags *diag.Diagnostics) {
	if c == nil || c.Mode != client.ModeAIRS {
		return
	}
	diags.AddError(
		name+" is not supported with Prisma AIRS",
		reason+" Remove it from the configuration, or use api_key authentication against the Portkey API.",
	)
}

// checkDataSourceScope validates workspace_id (and sub_type, for API keys) on
// the by-ID data sources.
//
// With Prisma AIRS authentication these are inputs: lookups are scoped to a
// workspace, so workspace_id is required unless the data source also exists at
// organisation level (guardrails). With a Portkey API key they were never
// inputs, and the API ignores them, so accepting one would only echo back a
// workspace the object might not be in; they are rejected instead.
//
// It returns false if an error was added.
func checkDataSourceScope(c *client.Client, dataSource string, workspaceID types.String, subType *types.String, workspaceRequired bool, diags *diag.Diagnostics) bool {
	set := func(v types.String) bool { return !v.IsNull() && !v.IsUnknown() && v.ValueString() != "" }

	if c.Mode != client.ModeAIRS {
		// Any value the user wrote counts, including "": the data sources keep
		// what was configured, so an empty string would replace the workspace or
		// sub type the API reported with nothing.
		given := func(v types.String) bool { return !v.IsNull() && !v.IsUnknown() }
		if given(workspaceID) || (subType != nil && given(*subType)) {
			diags.AddError(
				"workspace_id and sub_type are only used with Prisma AIRS",
				dataSource+" ignores workspace_id and sub_type when authenticating with a Portkey API key, so they cannot be set. Remove them.",
			)
			return false
		}
		return true
	}

	if workspaceRequired && !set(workspaceID) {
		diags.AddError(
			"workspace_id is required",
			"With Prisma AIRS authentication, "+dataSource+" lookups need workspace_id (the workspace UUID).",
		)
		return false
	}
	if subType != nil && !set(*subType) {
		diags.AddError(
			"sub_type is required",
			"With Prisma AIRS authentication, "+dataSource+" lookups need sub_type (service or user).",
		)
		return false
	}
	return true
}
