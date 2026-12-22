package provider

import (
	"context"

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
