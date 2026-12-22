package client

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

// Real response bodies observed from Prisma AIRS (QA and production).
const (
	airsAB08         = `{"success":false,"data":{"message":"Resource not found. Please try again.","errorCode":"AB08","request_id":"r"}}`
	airsAB02         = `{"success":false,"data":{"message":"Invalid request. Please check and try again.","errorCode":"AB02","request_id":"r"}}`
	airsAB03         = `{"success":false,"data":{"message":"You do not have enough permissions to execute this request","errorCode":"AB03","request_id":"r"}}`
	airsAuthzDenied  = `{"error":{"code":"AUTHZ_DENIED","message":"Access denied.","message_id":"m"}}`
	airsPlainForbid  = `{"error":"Forbidden"}`
	airsCannotGetHTM = "<!DOCTYPE html><html><body><pre>Cannot GET /ai_gw/v2/secret-references</pre></body></html>"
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
		{"404 HTML route miss", 404, airsCannotGetHTM, false},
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

func TestAPIError_ErrorCode(t *testing.T) {
	for body, want := range map[string]string{
		airsAB08:               "AB08",
		`{"errorCode":"AB03"}`: "AB03",
		airsAuthzDenied:        "",
		airsCannotGetHTM:       "",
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

	airs, _ := NewClientWithConfig(ClientConfig{BaseURL: srv.URL, ClientID: "a", ClientSecret: "b", TSGID: "1", AuthURL: ts.URL})
	_, err := airs.doRequest(context.Background(), http.MethodGet, "/configs/x", nil)
	if err == nil || IsNotFound(err) || IsMissing(err) {
		t.Fatalf("AIRS 404 AB02 must be a hard error, got %v (notFound=%v)", err, IsNotFound(err))
	}

	pk, _ := NewClientWithConfig(ClientConfig{BaseURL: srv.URL, APIKey: "k"})
	_, err = pk.doRequest(context.Background(), http.MethodGet, "/configs/x", nil)
	if !IsNotFound(err) {
		t.Fatalf("Portkey 404 must still be not-found, got %v", err)
	}
}
