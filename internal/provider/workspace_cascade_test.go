package provider

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/portkey-ai/terraform-provider-portkey/internal/client"
)

// The force_delete cascade lists and deletes what a workspace holds. On Prisma
// AIRS there are no prompts or prompt partials, and asking for them is an error
// rather than an empty list, which would fail the whole cascade even when there
// is nothing to delete.
func TestDeleteDependentResources_AIRSSkipsPromptsAndPartials(t *testing.T) {
	c, requests := airsServing(t, func(r *http.Request) (int, string) {
		return 200, `{"object":"list","total":0,"data":[]}`
	})
	r := &workspaceResource{client: c}

	if err := r.deleteDependentResources(context.Background(), testWorkspaceID); err != nil {
		t.Fatalf("an empty workspace must cascade cleanly on AIRS: %v", err)
	}
	var listed []string
	for _, req := range requests() {
		listed = append(listed, req)
		if strings.Contains(req, "/prompts") || strings.Contains(req, "/collections") {
			t.Errorf("AIRS has no prompts, but the cascade asked for them: %s", req)
		}
	}
	// It still clears everything AIRS does have.
	for _, want := range []string{"/ai_gw/v2/configs?", "/guardrails?", "/providers?"} {
		found := false
		for _, req := range listed {
			if strings.Contains(req, want) {
				found = true
			}
		}
		if !found {
			t.Errorf("the cascade never looked at %q: %v", want, listed)
		}
	}
}

// Portkey is unchanged: it does have prompts and partials to clean up.
func TestDeleteDependentResources_PortkeyStillCleansPrompts(t *testing.T) {
	var asked []string
	c, _ := clientForPortkeyRecording(t, &asked)
	r := &workspaceResource{client: c}
	_ = r.deleteDependentResources(context.Background(), testWorkspaceID)

	joined := strings.Join(asked, "|")
	if !strings.Contains(joined, "/prompts") {
		t.Errorf("Portkey must still list prompts in the cascade, requests: %v", asked)
	}
}

// clientForPortkeyRecording returns a Portkey-mode client whose API records the
// path of every request into *asked and answers with an empty list.
func clientForPortkeyRecording(t *testing.T, asked *[]string) (*client.Client, func()) {
	t.Helper()
	var mu sync.Mutex
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		*asked = append(*asked, r.URL.Path)
		mu.Unlock()
		_, _ = w.Write([]byte(`{"object":"list","total":0,"data":[]}`))
	}))
	t.Cleanup(api.Close)
	c, err := client.NewClientWithConfig(client.ClientConfig{BaseURL: api.URL, APIKey: "k", MaxRetries: new(int)})
	if err != nil {
		t.Fatal(err)
	}
	return c, api.Close
}
