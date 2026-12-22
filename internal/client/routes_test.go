package client

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

const ws = "11111111-1111-4111-8111-111111111111"

func TestResolveURL_AIRS(t *testing.T) {
	c := &Client{BaseURL: "https://api.example", Mode: ModeAIRS}
	const admin = "https://api.example/ai_gw/admin/v2"
	const wsp = "https://api.example/ai_gw/v2"

	inWS := WithScope(context.Background(), Scope{WorkspaceID: ws})
	svc := WithScope(inWS, Scope{APIKeySubType: "service"})
	bg := context.Background()

	cases := []struct {
		name   string
		ctx    context.Context
		method string
		path   string
		want   string
	}{
		// organisation-level
		{"workspaces list drops /admin", bg, "GET", "/admin/workspaces", admin + "/workspaces"},
		{"workspace by id", bg, "PUT", "/admin/workspaces/abc", admin + "/workspaces/abc"},
		{"integration", bg, "GET", "/integrations/openai", admin + "/integrations/openai"},
		{"integration access", bg, "PUT", "/integrations/openai/workspaces", admin + "/integrations/openai/workspaces"},
		{"workspace integration by id gets scope", inWS, "GET", "/integrations/openai", wsp + "/integrations/openai?workspace_id=" + ws},
		{"workspace integration create is routed by scope", inWS, "POST", "/integrations", wsp + "/integrations"},
		{"organisation integration create", bg, "POST", "/integrations", admin + "/integrations"},
		{"workspace mcp integration by id gets scope", inWS, "DELETE", "/mcp-integrations/m1", wsp + "/mcp-integrations/m1?workspace_id=" + ws},
		{"workspace mcp integration create is routed by scope", inWS, "POST", "/mcp-integrations", wsp + "/mcp-integrations"},
		{"secret reference", bg, "GET", "/secret-references?page_size=20", admin + "/secret-references?page_size=20"},
		{"mcp integration org", bg, "GET", "/mcp-integrations/x", admin + "/mcp-integrations/x"},
		{"org guardrail create", bg, "POST", "/guardrails", admin + "/guardrails"},
		{"org guardrail by id", bg, "GET", "/guardrails/g1", admin + "/guardrails/g1"},

		// workspace-level
		{"mcp integration list in workspace", bg, "GET", "/mcp-integrations?workspace_id=" + ws, wsp + "/mcp-integrations?workspace_id=" + ws},
		{"workspace guardrail list", bg, "GET", "/guardrails?workspace_id=" + ws, wsp + "/guardrails?workspace_id=" + ws},
		{"workspace guardrail by id gets scope", inWS, "GET", "/guardrails/g1", wsp + "/guardrails/g1?workspace_id=" + ws},
		{"workspace guardrail create keeps body ws", inWS, "POST", "/guardrails", wsp + "/guardrails"},
		{"config create", inWS, "POST", "/configs", wsp + "/configs"},
		{"config list", bg, "GET", "/configs?workspace_id=" + ws, wsp + "/configs?workspace_id=" + ws},
		{"config by slug gets scope", inWS, "GET", "/configs/pc-x", wsp + "/configs/pc-x?workspace_id=" + ws},
		{"config delete gets scope", inWS, "DELETE", "/configs/pc-x", wsp + "/configs/pc-x?workspace_id=" + ws},
		{"explicit workspace wins", inWS, "GET", "/configs/pc-x?workspace_id=other", wsp + "/configs/pc-x?workspace_id=other"},
		{"provider by id", bg, "GET", "/providers/p1?workspace_id=" + ws, wsp + "/providers/p1?workspace_id=" + ws},
		{"provider update gets scope", inWS, "PUT", "/providers/p1", wsp + "/providers/p1?workspace_id=" + ws},
		{"usage policy by id", inWS, "GET", "/policies/usage-limits/u1", wsp + "/policies/usage-limits/u1?workspace_id=" + ws},
		{"rate policy list", bg, "GET", "/policies/rate-limits?workspace_id=" + ws, wsp + "/policies/rate-limits?workspace_id=" + ws},

		// API keys
		{"api key create", bg, "POST", "/api-keys/workspace/service", wsp + "/api-keys/service"},
		{"api key create user", bg, "POST", "/api-keys/workspace/user", wsp + "/api-keys/user"},
		{"api key by id", svc, "GET", "/api-keys/k1", wsp + "/api-keys/service/k1?workspace_id=" + ws},
		{"api key rotate", svc, "POST", "/api-keys/k1/rotate", wsp + "/api-keys/service/k1/rotate?workspace_id=" + ws},
		{"api key list", WithScope(bg, Scope{APIKeySubType: "user"}), "GET", "/api-keys?workspace_id=" + ws, wsp + "/api-keys/user?workspace_id=" + ws},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := c.resolveURL(tc.ctx, tc.method, tc.path)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.want {
				t.Errorf("\n got %s\nwant %s", got, tc.want)
			}
		})
	}
}

func TestResolveURL_AIRSUnsupported(t *testing.T) {
	c := &Client{BaseURL: "https://api.example", Mode: ModeAIRS}
	for _, path := range []string{
		"/admin/users", "/admin/users/invites", "/admin/workspaces/w/users/u",
		"/prompts", "/prompts/partials/x", "/collections",
		"/virtual-keys", "/logs", "/",
		"/api-keys/organisation/service",
		"https://api.example/v2/admin/organisation/defaults",
		"https://api.example/scim/workspaces",
	} {
		_, err := c.resolveURL(context.Background(), "GET", path)
		var ue *UnsupportedError
		if !errors.As(err, &ue) {
			t.Errorf("%s: want UnsupportedError, got %v", path, err)
		}
	}
}

func TestResolveURL_AIRSAPIKeyNeedsSubType(t *testing.T) {
	c := &Client{BaseURL: "https://api.example", Mode: ModeAIRS}
	_, err := c.resolveURL(context.Background(), "GET", "/api-keys/k1")
	var ue *UnsupportedError
	if err == nil || errors.As(err, &ue) || !strings.Contains(err.Error(), "sub type") {
		t.Fatalf("want a plain error mentioning the sub type, got %v", err)
	}
}

func TestResolveURL_AIRSAPIKeyRejectsInvalidSubType(t *testing.T) {
	c := &Client{BaseURL: "https://api.example", Mode: ModeAIRS}
	bad := WithScope(context.Background(), Scope{APIKeySubType: "../admin"})
	if _, err := c.resolveURL(bad, "GET", "/api-keys/k1"); err == nil {
		t.Error("a sub type other than service or user must be rejected")
	}
	if _, err := c.resolveURL(context.Background(), "POST", "/api-keys/workspace/admin"); err == nil {
		t.Error("a create with an unknown sub type must be rejected")
	}
}

func TestResolveURL_AIRSRejectsDotSegments(t *testing.T) {
	c := &Client{BaseURL: "https://api.example", Mode: ModeAIRS}
	for _, p := range []string{"/configs/../admin/workspaces", "/configs/./x", "/integrations/.."} {
		if _, err := c.resolveURL(context.Background(), "GET", p); err == nil {
			t.Errorf("%s should be rejected", p)
		}
	}
}

func TestResolveURL_AIRSIgnoresTrailingSlashOnBaseURL(t *testing.T) {
	for _, base := range []string{"https://api.example", "https://api.example/", "https://api.example//"} {
		c := &Client{BaseURL: base, Mode: ModeAIRS}
		got, err := c.resolveURL(context.Background(), "GET", "/secret-references")
		const want = "https://api.example/ai_gw/admin/v2/secret-references"
		if err != nil || got != want {
			t.Errorf("base %q: got %q err=%v, want %q", base, got, err, want)
		}
	}
}

func TestUnsupportedError_Message(t *testing.T) {
	err := &UnsupportedError{Path: "/prompts", Reason: "not exposed"}
	if got := err.Error(); got != "/prompts is not supported by Prisma AIRS: not exposed" {
		t.Errorf("message = %q", got)
	}
}

func TestWithScope_NonEmptyFieldsOverrideAndEmptyOnesKeep(t *testing.T) {
	ctx := WithScope(context.Background(), Scope{WorkspaceID: "w1", APIKeySubType: "service"})
	ctx = WithScope(ctx, Scope{APIKeySubType: "user"}) // replaces one field, keeps the other
	if got := scopeFrom(ctx); got.WorkspaceID != "w1" || got.APIKeySubType != "user" {
		t.Errorf("scope = %+v, want workspace w1 and sub type user", got)
	}
	ctx = WithScope(ctx, Scope{WorkspaceID: "w2"})
	if got := scopeFrom(ctx); got.WorkspaceID != "w2" || got.APIKeySubType != "user" {
		t.Errorf("scope = %+v, want workspace w2 and sub type user", got)
	}
}

func TestResolveURL_PortkeyUnchanged(t *testing.T) {
	c := &Client{BaseURL: "https://api.portkey.ai/v1", Mode: ModePortkey}
	ctx := WithScope(context.Background(), Scope{WorkspaceID: ws, APIKeySubType: "service"})
	for path, want := range map[string]string{
		"/admin/workspaces":       "https://api.portkey.ai/v1/admin/workspaces",
		"/configs/pc-x":           "https://api.portkey.ai/v1/configs/pc-x", // scope must not leak into Portkey requests
		"/api-keys/k1":            "https://api.portkey.ai/v1/api-keys/k1",
		"https://other.test/v2/x": "https://other.test/v2/x",
	} {
		got, err := c.resolveURL(ctx, "GET", path)
		if err != nil || got != want {
			t.Errorf("%s: got %q err=%v, want %q", path, got, err, want)
		}
	}
}

func TestListIntegrations_FollowsPages(t *testing.T) {
	const total = 243
	var pages []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pages = append(pages, r.URL.RawQuery)
		size, _ := strconv.Atoi(r.URL.Query().Get("page_size"))
		cur, _ := strconv.Atoi(r.URL.Query().Get("current_page"))
		var items []string
		for i := cur * size; i < total && i < (cur+1)*size; i++ {
			items = append(items, fmt.Sprintf(`{"id":"i%d","slug":"s%d"}`, i, i))
		}
		_, _ = fmt.Fprintf(w, `{"object":"list","total":%d,"data":[%s]}`, total, strings.Join(items, ","))
	}))
	defer srv.Close()

	c := newTestClient(t, srv.URL)
	got, err := c.ListIntegrations(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != total || len(pages) != 3 {
		t.Fatalf("got %d integrations over %d requests (%v), want %d over 3", len(got), len(pages), pages, total)
	}
	if got[0].ID != "i0" || got[total-1].ID != "i242" {
		t.Errorf("order/contents wrong: first=%s last=%s", got[0].ID, got[total-1].ID)
	}
}
