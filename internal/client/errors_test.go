package client

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Real response bodies captured verbatim from Prisma AIRS (QA and production),
// including the two that do not come from the API itself: the gateway's plain
// {"error":"Forbidden"} and the HTML "Cannot GET" page.
const (
	airsAB08          = `{"success":false,"data":{"message":"Resource not found. Please try again.","errorCode":"AB08","request_id":"r"}}`
	airsAB02          = `{"success":false,"data":{"message":"Invalid request. Please check and try again.","errorCode":"AB02","request_id":"r"}}`
	airsAB03          = `{"success":false,"data":{"message":"You do not have enough permissions to execute this request","errorCode":"AB03","request_id":"r"}}`
	airsAuthzDenied   = `{"error":{"code":"AUTHZ_DENIED","message":"Access denied.","message_id":"m"}}`
	airsPlainForbid   = `{"error":"Forbidden"}`
	airsCannotGetHTML = "<!DOCTYPE html><html><body><pre>Cannot GET /ai_gw/v2/secret-references</pre></body></html>"
)

func TestIsNotFoundAndIsMissing_AIRS(t *testing.T) {
	cases := []struct {
		name        string
		status      int
		body        string
		wantMissing bool
	}{
		{"404 AB08 is a deleted resource", 404, airsAB08, true},
		{"404 AB02 is a bad request, not a deleted resource", 404, airsAB02, false},
		{"AB08 body on a 403 is still not a deleted resource", 403, airsAB08, false},
		{"AB08 body on a 400 is still not a deleted resource", 400, airsAB08, false},
		{"404 HTML route miss", 404, airsCannotGetHTML, false},
		{"404 with no body", 404, "", false},
		{"403 AB03 is a permission problem", 403, airsAB03, false},
		{"403 gateway AUTHZ_DENIED is a permission problem", 403, airsAuthzDenied, false},
		{"403 plain Forbidden is not assumed to mean deleted", 403, airsPlainForbid, false},
		{"500", 500, "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := fmt.Errorf("wrapped: %w", &APIError{StatusCode: tc.status, Body: tc.body, Mode: ModeAIRS})
			if got := IsMissing(err); got != tc.wantMissing {
				t.Errorf("IsMissing = %v, want %v", got, tc.wantMissing)
			}
			if got := IsNotFound(err); got != tc.wantMissing {
				t.Errorf("IsNotFound = %v, want %v (AIRS must be as strict as IsMissing)", got, tc.wantMissing)
			}
		})
	}
}

func TestIsMissing_Portkey(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"not an API error", errors.New("network down"), false},
		{"404 with AB08", &APIError{StatusCode: 404, Body: airsAB08}, true},
		{"404 with AB02 still counts, as before", &APIError{StatusCode: 404, Body: airsAB02}, true},
		{"404 empty body", &APIError{StatusCode: 404}, true},
		{"403 is not missing for the strict check", &APIError{StatusCode: 403, Body: airsAB03}, false},
		{"500", &APIError{StatusCode: 500}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsMissing(tc.err); got != tc.want {
				t.Errorf("IsMissing = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestAPIError_ErrorCodePrefersTheNestedCode(t *testing.T) {
	both := `{"errorCode":"TOP","data":{"errorCode":"NESTED"}}`
	if got := (&APIError{Body: both}).ErrorCode(); got != "NESTED" {
		t.Errorf("with both present ErrorCode = %q, want the nested one (that is where the API puts it)", got)
	}
	if got := (&APIError{Body: `{"errorCode":"TOP","data":{}}`}).ErrorCode(); got != "TOP" {
		t.Errorf("with only a top-level code ErrorCode = %q, want TOP", got)
	}
}

func TestAPIError_ErrorCode(t *testing.T) {
	for body, want := range map[string]string{
		airsAB08:               "AB08",
		`{"errorCode":"AB03"}`: "AB03",
		airsAuthzDenied:        "",
		airsCannotGetHTML:      "",
		"":                     "",
	} {
		if got := (&APIError{Body: body}).ErrorCode(); got != want {
			t.Errorf("ErrorCode(%q) = %q, want %q", body, got, want)
		}
	}
}

// doRequest must tag errors with the client's mode so classification is right.
func TestDoRequest_TagsAPIErrorWithMode(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(airsAB02))
	}))
	defer srv.Close()
	ts := newTokenServer(t, 900, http.StatusOK)

	airs, err := NewClientWithConfig(ClientConfig{BaseURL: srv.URL, ClientID: "a", ClientSecret: "b", TSGID: "1", AuthURL: ts.URL})
	if err != nil {
		t.Fatal(err)
	}
	_, err = airs.doRequest(context.Background(), http.MethodGet, "/configs/x", nil)
	if err == nil || IsNotFound(err) || IsMissing(err) {
		t.Fatalf("AIRS 404 AB02 must be a hard error, got %v (notFound=%v)", err, IsNotFound(err))
	}

	pk, err := NewClientWithConfig(ClientConfig{BaseURL: srv.URL, APIKey: "k"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = pk.doRequest(context.Background(), http.MethodGet, "/configs/x", nil)
	if !IsNotFound(err) {
		t.Fatalf("Portkey 404 must still be not-found, got %v", err)
	}
}

// A list-then-search lookup that finds nothing is "missing" in either mode, and
// must be recognised by type, not by its message text.
func TestIsMissing_RecognisesNotFoundSentinel(t *testing.T) {
	err := notFoundError("workspace %s not found for integration %s", "w", "i")
	if err.Error() != "workspace w not found for integration i" {
		t.Errorf("message changed: %q", err.Error())
	}
	for name, e := range map[string]error{"bare": err, "wrapped": fmt.Errorf("lookup: %w", err)} {
		if !IsMissing(e) || !IsGone(e) || !errors.Is(e, ErrNotFound) {
			t.Errorf("%s: not recognised as missing", name)
		}
	}
	if IsMissing(errors.New("workspace w not found for integration i")) {
		t.Error("a plain error that only mentions 'not found' must not match")
	}
}

// IsGone keeps Portkey's leniency but must never extend it to Prisma AIRS.
func TestIsGone(t *testing.T) {
	notFoundBody := `{"success":false,"data":{"message":"Workspace not found","errorCode":"AB01"}}`
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"Portkey 404", &APIError{StatusCode: 404, Mode: ModePortkey}, true},
		{"Portkey 400 whose body says not found (legacy leniency)", &APIError{StatusCode: 400, Body: notFoundBody, Mode: ModePortkey}, true},
		{"Portkey 500 whose body says not found (legacy leniency)", &APIError{StatusCode: 500, Body: notFoundBody}, true},
		{"Portkey 400 without it", &APIError{StatusCode: 400, Body: `{"errorCode":"AB01"}`}, false},
		{"AIRS 404 AB08", &APIError{StatusCode: 404, Body: airsAB08, Mode: ModeAIRS}, true},
		{"AIRS 400 whose body says not found", &APIError{StatusCode: 400, Body: notFoundBody, Mode: ModeAIRS}, false},
		{"AIRS 403 whose body says not found", &APIError{StatusCode: 403, Body: `{"data":{"message":"Secret not found"}}`, Mode: ModeAIRS}, false},
		{"AIRS 500 whose body says not found", &APIError{StatusCode: 500, Body: notFoundBody, Mode: ModeAIRS}, false},
		{"AIRS 404 AB02", &APIError{StatusCode: 404, Body: airsAB02, Mode: ModeAIRS}, false},
		{"sentinel in either mode", notFoundError("x not found"), true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsGone(tc.err); got != tc.want {
				t.Errorf("IsGone = %v, want %v", got, tc.want)
			}
		})
	}
}

// GetIntegrationWorkspace resolves a workspace UUID to its slug when the UUID is
// not in the integration's list. A failure of that lookup is "not found" only
// where that has always been the answer (Portkey) or where the workspace is
// confirmed missing (AIRS 404 AB08).
func TestGetIntegrationWorkspace_LookupFailure(t *testing.T) {
	const uuid = "11111111-1111-4111-8111-111111111111"
	serve := func(lookupStatus int, lookupBody string) *recorder {
		return newRecorder(t, func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/integrations/int/workspaces") {
				_, _ = w.Write([]byte(`{"workspaces":[{"id":"some-other-slug","enabled":true}]}`))
				return
			}
			w.WriteHeader(lookupStatus)
			_, _ = w.Write([]byte(lookupBody))
		})
	}

	t.Run("AIRS", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			status      int
			body        string
			wantMissing bool
		}{
			{"workspace confirmed missing", 404, airsAB08, true},
			{"permission denied by the gateway", 403, airsAuthzDenied, false},
			{"workspace out of scope", 403, airsAB03, false},
			{"bad request", 404, airsAB02, false},
			{"server error", 500, `{"message":"boom"}`, false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				rec := serve(tc.status, tc.body)
				_, err := airsClientFor(t, rec.URL).GetIntegrationWorkspace(context.Background(), "int", uuid)
				if err == nil || IsMissing(err) != tc.wantMissing {
					t.Fatalf("err=%v IsMissing=%v, want IsMissing=%v", err, IsMissing(err), tc.wantMissing)
				}
				var apiErr *APIError
				if !tc.wantMissing && !errors.As(err, &apiErr) {
					t.Errorf("the underlying API error must be preserved, got %v", err)
				}
			})
		}
	})

	t.Run("Portkey keeps its fallback", func(t *testing.T) {
		for _, status := range []int{403, 404, 500} {
			rec := serve(status, `{"errorCode":"AB03"}`)
			_, err := newTestClient(t, rec.URL).GetIntegrationWorkspace(context.Background(), "int", uuid)
			if !IsMissing(err) {
				t.Errorf("Portkey %d on the lookup must still read as not found, got %v", status, err)
			}
		}
	})
}
