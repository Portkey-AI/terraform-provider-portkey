package client

import (
	"context"
	"fmt"
	"net/url"
	"strings"
)

// Prisma AIRS exposes the Admin API under two prefixes: organisation-level
// resources under adminPrefix, and workspace-scoped resources (which always
// need a workspace_id) under workspacePrefix.
const (
	airsAdminPrefix     = "/ai_gw/admin/v2"
	airsWorkspacePrefix = "/ai_gw/v2"
)

// Scope carries request context that Prisma AIRS needs but the Portkey API
// does not, so by-ID client methods keep their signatures. Portkey mode
// ignores it.
type Scope struct {
	// WorkspaceID is the workspace UUID the resource lives in. AIRS requires it
	// on by-ID calls to workspace-scoped resources.
	WorkspaceID string
	// APIKeySubType is "service" or "user"; AIRS puts it in the API key path.
	APIKeySubType string
}

type scopeKey struct{}

// WithScope returns a context carrying s. Empty fields keep any value already
// on ctx.
func WithScope(ctx context.Context, s Scope) context.Context {
	cur := scopeFrom(ctx)
	if s.WorkspaceID != "" {
		cur.WorkspaceID = s.WorkspaceID
	}
	if s.APIKeySubType != "" {
		cur.APIKeySubType = s.APIKeySubType
	}
	return context.WithValue(ctx, scopeKey{}, cur)
}

func scopeFrom(ctx context.Context) Scope {
	s, _ := ctx.Value(scopeKey{}).(Scope)
	return s
}

// UnsupportedError is returned in Prisma AIRS mode for an API that Prisma AIRS
// does not expose.
type UnsupportedError struct{ Path, Reason string }

func (e *UnsupportedError) Error() string {
	return fmt.Sprintf("%s is not supported by Prisma AIRS: %s", e.Path, e.Reason)
}

// resolveURL turns a Portkey-style API path into the request URL for the
// client's mode.
func (c *Client) resolveURL(ctx context.Context, method, path string) (string, error) {
	isAbsolute := strings.HasPrefix(path, "http://") || strings.HasPrefix(path, "https://")

	if c.Mode != ModeAIRS {
		// Absolute URLs are used by endpoints that build their own (organisation
		// defaults, SCIM workspace mappings).
		if isAbsolute {
			return path, nil
		}
		return c.BaseURL + path, nil
	}

	if isAbsolute {
		// Only endpoints that build their own URL pass one, and those (today:
		// organisation defaults and SCIM workspace mappings) have no AIRS API.
		return "", &UnsupportedError{Path: path, Reason: "this endpoint has no Prisma AIRS equivalent"}
	}
	prefix, rest, err := airsRoute(ctx, method, path)
	if err != nil {
		return "", err
	}
	return strings.TrimRight(c.BaseURL, "/") + prefix + rest, nil
}

// airsRoute maps a Portkey path (with optional query) to the Prisma AIRS
// prefix and path.
func airsRoute(ctx context.Context, method, path string) (prefix, rest string, err error) {
	rawPath, rawQuery, _ := strings.Cut(path, "?")
	query, err := url.ParseQuery(rawQuery)
	if err != nil {
		return "", "", fmt.Errorf("invalid query in %q: %w", path, err)
	}
	segs := strings.Split(strings.Trim(rawPath, "/"), "/")
	for _, seg := range segs {
		if seg == "." || seg == ".." {
			return "", "", fmt.Errorf("invalid path %q", rawPath)
		}
	}
	scope := scopeFrom(ctx)

	// ensureWorkspace adds workspace_id from the scope when the caller didn't
	// pass one. Collection endpoints (list/create) already carry it explicitly.
	// POST bodies carry workspace_id themselves, so creates are left alone.
	ensureWorkspace := func() {
		if query.Get("workspace_id") == "" && scope.WorkspaceID != "" && method != "POST" {
			query.Set("workspace_id", scope.WorkspaceID)
		}
	}
	build := func(p string) string {
		if len(query) == 0 {
			return p
		}
		return p + "?" + query.Encode()
	}

	switch segs[0] {
	case "admin":
		// Only /admin/workspaces exists; AIRS serves it without the /admin segment.
		if len(segs) >= 2 && len(segs) <= 3 && segs[1] == "workspaces" {
			return airsAdminPrefix, build("/" + strings.Join(segs[1:], "/")), nil
		}
		return "", "", &UnsupportedError{Path: rawPath, Reason: "users, invites and workspace members are managed in Strata Cloud Manager"}

	case "secret-references":
		return airsAdminPrefix, build("/" + strings.Join(segs, "/")), nil

	case "integrations", "mcp-integrations", "guardrails":
		// Each exists at organisation level and inside a workspace, under the
		// same path; the presence of a workspace decides which API serves it.
		// The scope counts even on POST, where the workspace is in the body and
		// so is not added to the query: the organisation API rejects a
		// workspace_id in the body.
		ensureWorkspace()
		if query.Get("workspace_id") != "" || scope.WorkspaceID != "" {
			return airsWorkspacePrefix, build("/" + strings.Join(segs, "/")), nil
		}
		return airsAdminPrefix, build("/" + strings.Join(segs, "/")), nil

	case "configs", "providers", "policies":
		if len(segs) > 1 {
			ensureWorkspace()
		}
		return airsWorkspacePrefix, build(rawPath), nil

	case "api-keys":
		return airsAPIKeyRoute(scope, segs, query, build)
	}

	return "", "", &UnsupportedError{Path: rawPath, Reason: unsupportedReason(segs[0])}
}

// airsAPIKeyRoute maps Portkey's /api-keys/{type}/{subType} and /api-keys/{id}
// paths to AIRS's /api-keys/{subType}[/{id}], which only has workspace keys.
func airsAPIKeyRoute(scope Scope, segs []string, query url.Values, build func(string) string) (string, string, error) {
	// Create: /api-keys/{organisation|workspace}/{service|user}
	if len(segs) == 3 && (segs[1] == "organisation" || segs[1] == "workspace") {
		if segs[1] == "organisation" {
			return "", "", &UnsupportedError{Path: "/" + strings.Join(segs, "/"), Reason: "only workspace API keys exist"}
		}
		if segs[2] != "service" && segs[2] != "user" {
			return "", "", fmt.Errorf("invalid API key sub type %q: must be service or user", segs[2])
		}
		return airsWorkspacePrefix, build("/api-keys/" + segs[2]), nil
	}

	sub := scope.APIKeySubType
	if sub == "" {
		return "", "", fmt.Errorf("API key sub type (service or user) is required for %q in Prisma AIRS mode", "/"+strings.Join(segs, "/"))
	}
	if sub != "service" && sub != "user" {
		return "", "", fmt.Errorf("invalid API key sub type %q: must be service or user", sub)
	}
	if query.Get("workspace_id") == "" && scope.WorkspaceID != "" {
		query.Set("workspace_id", scope.WorkspaceID)
	}
	// List: /api-keys ; by ID: /api-keys/{id}[/rotate]
	return airsWorkspacePrefix, build("/api-keys/" + sub + strings.TrimPrefix("/"+strings.Join(segs, "/"), "/api-keys")), nil
}

func unsupportedReason(first string) string {
	switch first {
	case "prompts", "collections":
		return "prompts, partials and collections are not exposed"
	default:
		return "no equivalent route"
	}
}
