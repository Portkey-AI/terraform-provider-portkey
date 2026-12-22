package provider

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/provider"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
	"github.com/portkey-ai/terraform-provider-portkey/internal/client"
)

// configure runs the provider's Configure with the given attribute values
// (unset attributes are null) and returns the response.
func configure(t *testing.T, attrs map[string]string) *provider.ConfigureResponse {
	t.Helper()
	for _, k := range []string{"PORTKEY_API_KEY", "PORTKEY_CLIENT_ID", "PORTKEY_CLIENT_SECRET", "PORTKEY_TSG_ID", "PORTKEY_AUTH_URL", "PORTKEY_BASE_URL", "PORTKEY_MAX_RETRIES"} {
		t.Setenv(k, "")
	}

	p := &portkeyProvider{version: "test"}
	var sresp provider.SchemaResponse
	p.Schema(context.Background(), provider.SchemaRequest{}, &sresp)

	objType := sresp.Schema.Type().TerraformType(context.Background()).(tftypes.Object)
	vals := map[string]tftypes.Value{}
	for name, typ := range objType.AttributeTypes {
		if v, ok := attrs[name]; ok {
			vals[name] = tftypes.NewValue(typ, v)
		} else {
			vals[name] = tftypes.NewValue(typ, nil)
		}
	}

	req := provider.ConfigureRequest{Config: tfsdk.Config{
		Schema: sresp.Schema,
		Raw:    tftypes.NewValue(objType, vals),
	}}
	resp := &provider.ConfigureResponse{}
	p.Configure(context.Background(), req, resp)
	return resp
}

func tokenOK(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"access_token":"t","expires_in":900}`))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestConfigure_APIKeyUnchanged(t *testing.T) {
	resp := configure(t, map[string]string{"api_key": "k"})
	if resp.Diagnostics.HasError() {
		t.Fatalf("unexpected errors: %v", resp.Diagnostics)
	}
	c := resp.ResourceData.(*client.Client)
	if c.Mode != client.ModePortkey || c.BaseURL != client.DefaultPortkeyBaseURL {
		t.Errorf("mode=%q base=%q", c.Mode, c.BaseURL)
	}
}

func TestConfigure_ServiceAccount(t *testing.T) {
	srv := tokenOK(t)
	resp := configure(t, map[string]string{
		"client_id": "a", "client_secret": "b", "tsg_id": "1", "auth_url": srv.URL,
	})
	if resp.Diagnostics.HasError() {
		t.Fatalf("unexpected errors: %v", resp.Diagnostics)
	}
	c := resp.ResourceData.(*client.Client)
	if c.Mode != client.ModeAIRS || c.BaseURL != client.DefaultAIRSBaseURL {
		t.Errorf("mode=%q base=%q", c.Mode, c.BaseURL)
	}
}

func TestConfigure_ServiceAccountBaseURLOverride(t *testing.T) {
	srv := tokenOK(t)
	resp := configure(t, map[string]string{
		"client_id": "a", "client_secret": "b", "tsg_id": "1", "auth_url": srv.URL, "base_url": "https://qa.example",
	})
	if c := resp.ResourceData.(*client.Client); c.BaseURL != "https://qa.example" {
		t.Errorf("base=%q", c.BaseURL)
	}
}

func TestConfigure_InvalidCombinations(t *testing.T) {
	cases := []struct {
		name  string
		attrs map[string]string
		want  string
	}{
		{"both", map[string]string{"api_key": "k", "client_id": "a", "client_secret": "b", "tsg_id": "1"}, "not both"},
		{"partial", map[string]string{"client_id": "a", "tsg_id": "1"}, "requires all of client_id, client_secret and tsg_id"},
		{"none", map[string]string{}, "Missing Portkey API Key"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp := configure(t, tc.attrs)
			if !resp.Diagnostics.HasError() {
				t.Fatal("expected an error")
			}
			var all string
			for _, d := range resp.Diagnostics {
				all += d.Summary() + " " + d.Detail()
			}
			if !strings.Contains(all, tc.want) {
				t.Errorf("want %q in %q", tc.want, all)
			}
		})
	}
}

func TestConfigure_RejectedServiceAccountFailsEarly(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"invalid_scope"}`))
	}))
	defer srv.Close()

	resp := configure(t, map[string]string{
		"client_id": "a", "client_secret": "topsecret", "tsg_id": "1", "auth_url": srv.URL,
	})
	if !resp.Diagnostics.HasError() {
		t.Fatal("expected bad credentials to fail at configure time")
	}
	for _, d := range resp.Diagnostics {
		if strings.Contains(d.Detail(), "topsecret") {
			t.Fatalf("diagnostic leaks the client secret: %s", d.Detail())
		}
	}
}
