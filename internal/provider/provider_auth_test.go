package provider

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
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
	return configureWith(t, attrs, nil, nil)
}

// configureWith also sets environment variables and marks attributes unknown.
func configureWith(t *testing.T, attrs, env map[string]string, unknown []string) *provider.ConfigureResponse {
	t.Helper()
	for _, k := range []string{"PORTKEY_API_KEY", "PORTKEY_CLIENT_ID", "PORTKEY_CLIENT_SECRET", "PORTKEY_TSG_ID", "PORTKEY_AUTH_URL", "PORTKEY_BASE_URL", "PORTKEY_MAX_RETRIES"} {
		t.Setenv(k, "")
	}
	for k, v := range env {
		t.Setenv(k, v)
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
	for _, name := range unknown {
		vals[name] = tftypes.NewValue(objType.AttributeTypes[name], tftypes.UnknownValue)
	}

	req := provider.ConfigureRequest{Config: tfsdk.Config{
		Schema: sresp.Schema,
		Raw:    tftypes.NewValue(objType, vals),
	}}
	resp := &provider.ConfigureResponse{}
	p.Configure(context.Background(), req, resp)
	return resp
}

// diagText concatenates every diagnostic's summary and detail.
func diagText(resp *provider.ConfigureResponse) string {
	var all string
	for _, d := range resp.Diagnostics {
		all += d.Summary() + " " + d.Detail() + "\n"
	}
	return all
}

func tokenOK(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"access_token":"t","expires_in":900}`))
	}))
	t.Cleanup(srv.Close)
	return srv
}

// tokenSeen is what a token endpoint received.
type tokenSeen struct{ clientID, secret, scope string }

// tokenRecorder is a token endpoint that records the credentials and scope it is
// sent (decoding the Basic header as an RFC 6749 server does), so a test can
// tell whose credentials were actually used, not just that some were.
func tokenRecorder(t *testing.T) (*httptest.Server, func() []tokenSeen) {
	t.Helper()
	var mu sync.Mutex
	var seen []tokenSeen
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u, p, _ := r.BasicAuth()
		id, _ := url.QueryUnescape(u)
		secret, _ := url.QueryUnescape(p)
		_ = r.ParseForm()
		mu.Lock()
		seen = append(seen, tokenSeen{id, secret, r.PostForm.Get("scope")})
		mu.Unlock()
		_, _ = w.Write([]byte(`{"access_token":"t","expires_in":900}`))
	}))
	t.Cleanup(srv.Close)
	return srv, func() []tokenSeen { mu.Lock(); defer mu.Unlock(); return append([]tokenSeen(nil), seen...) }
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
	if resp.Diagnostics.HasError() {
		t.Fatalf("unexpected errors: %v", resp.Diagnostics)
	}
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
		if strings.Contains(d.Detail(), "topsecret") || strings.Contains(d.Summary(), "topsecret") {
			t.Fatalf("diagnostic leaks the client secret: %s / %s", d.Summary(), d.Detail())
		}
	}
	if !strings.Contains(diagText(resp), "invalid_scope") {
		t.Errorf("the token server's reason should reach the user: %s", diagText(resp))
	}
}

func TestConfigure_EnvironmentVariables(t *testing.T) {
	srv := tokenOK(t)

	t.Run("service account from env only", func(t *testing.T) {
		rec, seen := tokenRecorder(t)
		resp := configureWith(t, nil, map[string]string{
			"PORTKEY_CLIENT_ID": "env-id", "PORTKEY_CLIENT_SECRET": "env-secret", "PORTKEY_TSG_ID": "777", "PORTKEY_AUTH_URL": rec.URL,
		}, nil)
		if resp.Diagnostics.HasError() {
			t.Fatalf("unexpected errors: %v", resp.Diagnostics)
		}
		if c := resp.ResourceData.(*client.Client); c.Mode != client.ModeAIRS {
			t.Errorf("mode=%q", c.Mode)
		}
		want := tokenSeen{"env-id", "env-secret", "tsg_id:777"}
		if got := seen(); len(got) != 1 || got[0] != want {
			t.Errorf("the token endpoint received %v, want exactly %v: each PORTKEY_* variable must be the one used", got, want)
		}
	})

	t.Run("API key from env only", func(t *testing.T) {
		resp := configureWith(t, nil, map[string]string{"PORTKEY_API_KEY": "k"}, nil)
		if resp.Diagnostics.HasError() {
			t.Fatalf("unexpected errors: %v", resp.Diagnostics)
		}
		if c := resp.ResourceData.(*client.Client); c.Mode != client.ModePortkey {
			t.Errorf("mode=%q", c.Mode)
		}
	})

	t.Run("each variable is actually read", func(t *testing.T) {
		// Dropping any one of the four must make the credentials incomplete.
		full := map[string]string{"PORTKEY_CLIENT_ID": "a", "PORTKEY_CLIENT_SECRET": "b", "PORTKEY_TSG_ID": "1"}
		for omit := range full {
			env := map[string]string{"PORTKEY_AUTH_URL": srv.URL}
			for k, v := range full {
				if k != omit {
					env[k] = v
				}
			}
			if resp := configureWith(t, nil, env, nil); !resp.Diagnostics.HasError() {
				t.Errorf("without %s the credentials are incomplete and Configure must fail", omit)
			}
		}
	})

	t.Run("PORTKEY_AUTH_URL is honoured", func(t *testing.T) {
		// Point it at a server that rejects: if the variable were ignored the
		// production URL would be used and this would not fail the same way.
		bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"invalid_scope"}`))
		}))
		defer bad.Close()
		resp := configureWith(t, nil, map[string]string{
			"PORTKEY_CLIENT_ID": "a", "PORTKEY_CLIENT_SECRET": "b", "PORTKEY_TSG_ID": "1", "PORTKEY_AUTH_URL": bad.URL,
		}, nil)
		if !strings.Contains(diagText(resp), "invalid_scope") {
			t.Errorf("expected the token server's error, got %s", diagText(resp))
		}
	})

	t.Run("PORTKEY_BASE_URL is used", func(t *testing.T) {
		resp := configureWith(t, nil, map[string]string{
			"PORTKEY_CLIENT_ID": "a", "PORTKEY_CLIENT_SECRET": "b", "PORTKEY_TSG_ID": "1",
			"PORTKEY_AUTH_URL": srv.URL, "PORTKEY_BASE_URL": "https://gw.paloaltonetworks.com",
		}, nil)
		if c := resp.ResourceData.(*client.Client); c.BaseURL != "https://gw.paloaltonetworks.com" {
			t.Errorf("base=%q", c.BaseURL)
		}
	})
}

func TestConfigure_ConfigBeatsEnvironment(t *testing.T) {
	rec, seen := tokenRecorder(t)
	resp := configureWith(t,
		map[string]string{"client_id": "cfg-id", "client_secret": "cfg-secret", "tsg_id": "1", "auth_url": rec.URL},
		map[string]string{"PORTKEY_CLIENT_ID": "env-id", "PORTKEY_CLIENT_SECRET": "env-secret", "PORTKEY_TSG_ID": "999", "PORTKEY_AUTH_URL": "https://unused.invalid/token"}, nil)
	if resp.Diagnostics.HasError() {
		t.Fatalf("unexpected errors: %v", resp.Diagnostics)
	}
	want := tokenSeen{"cfg-id", "cfg-secret", "tsg_id:1"}
	if got := seen(); len(got) != 1 || got[0] != want {
		t.Errorf("the token endpoint received %v, want exactly %v: the provider block must win over every environment variable", got, want)
	}

	// Per attribute: an attribute left out of the block still comes from the environment.
	rec2, seen2 := tokenRecorder(t)
	configureWith(t,
		map[string]string{"client_id": "cfg-id", "auth_url": rec2.URL},
		map[string]string{"PORTKEY_CLIENT_SECRET": "env-secret", "PORTKEY_TSG_ID": "999"}, nil)
	if got := seen2(); len(got) != 1 || got[0] != (tokenSeen{"cfg-id", "env-secret", "tsg_id:999"}) {
		t.Errorf("mixed sources: the token endpoint received %v", got)
	}
}

func TestConfigure_EnvAndConfigCredentialsConflict(t *testing.T) {
	// A Portkey key left in the shell plus service account values in HCL.
	resp := configureWith(t,
		map[string]string{"client_id": "a", "client_secret": "b", "tsg_id": "1"},
		map[string]string{"PORTKEY_API_KEY": "k"}, nil)
	text := diagText(resp)
	if !resp.Diagnostics.HasError() || !strings.Contains(text, "not both") || !strings.Contains(text, "PORTKEY_API_KEY") {
		t.Errorf("want a conflict error naming the environment variable, got %q", text)
	}
}

func TestConfigure_UnknownValuesReportedInStableOrder(t *testing.T) {
	resp := configureWith(t, nil, nil, []string{"auth_url", "client_id", "tsg_id", "client_secret"})
	var names []string
	for _, d := range resp.Diagnostics {
		names = append(names, strings.TrimPrefix(d.Summary(), "Unknown Portkey "))
	}
	want := []string{"client_id", "client_secret", "tsg_id", "auth_url"}
	if strings.Join(names, ",") != strings.Join(want, ",") {
		t.Errorf("order = %v, want %v", names, want)
	}
}

func TestProviderSchema_SecretsAreSensitive(t *testing.T) {
	p := &portkeyProvider{version: "test"}
	var sresp provider.SchemaResponse
	p.Schema(context.Background(), provider.SchemaRequest{}, &sresp)
	for _, name := range []string{"api_key", "client_secret"} {
		attr, ok := sresp.Schema.Attributes[name]
		if !ok || !attr.IsSensitive() {
			t.Errorf("%s must be Sensitive so it is redacted in plans and logs", name)
		}
	}
	for _, name := range []string{"client_id", "tsg_id", "auth_url", "base_url"} {
		if sresp.Schema.Attributes[name].IsSensitive() {
			t.Errorf("%s should not be Sensitive", name)
		}
	}
}

func TestConfigure_AuthFailureWordingMatchesCause(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
		want   string
		notIn  string
	}{
		{"bad credentials", 400, `{"error":"invalid_scope","error_description":"no access to TSG 1"}`, "rejected the service account credentials", "network problem"},
		{"outage", 503, `<html>maintenance</html>`, "network problem", "rejected the service account credentials"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()
			resp := configureWith(t, map[string]string{
				"client_id": "a", "client_secret": "topsecret", "tsg_id": "1", "auth_url": srv.URL,
			}, map[string]string{"PORTKEY_MAX_RETRIES": "0"}, nil)
			text := diagText(resp)
			if !strings.Contains(text, tc.want) || strings.Contains(text, tc.notIn) {
				t.Errorf("want %q and not %q in:\n%s", tc.want, tc.notIn, text)
			}
			if strings.Contains(text, "topsecret") {
				t.Errorf("diagnostic leaks the client secret")
			}
		})
	}
	// The token server's own reason must reach the user.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(400)
		_, _ = w.Write([]byte(`{"error":"invalid_scope"}`))
	}))
	defer srv.Close()
	resp := configure(t, map[string]string{"client_id": "a", "client_secret": "s", "tsg_id": "1", "auth_url": srv.URL})
	if !strings.Contains(diagText(resp), "invalid_scope") {
		t.Errorf("the token server's error code should appear in the diagnostic: %s", diagText(resp))
	}
}

func TestConfigure_WarnsWhenTokenWouldGoToNonPaloAltoHost(t *testing.T) {
	srv := tokenOK(t)
	sa := map[string]string{"client_id": "a", "client_secret": "b", "tsg_id": "1", "auth_url": srv.URL}

	// Inherited from the environment, as when PORTKEY_BASE_URL is left over from Portkey use.
	resp := configureWith(t, sa, map[string]string{"PORTKEY_BASE_URL": "https://portkey.internal.example/v1"}, nil)
	if resp.Diagnostics.HasError() {
		t.Fatalf("a warning, not an error, is expected: %v", resp.Diagnostics)
	}
	if text := diagText(resp); !strings.Contains(text, "portkey.internal.example") || !strings.Contains(text, "PORTKEY_BASE_URL") {
		t.Errorf("want a warning naming the host and the env var, got %q", text)
	}

	// The same host set explicitly names the setting instead.
	withCfg := map[string]string{"client_id": "a", "client_secret": "b", "tsg_id": "1", "auth_url": srv.URL, "base_url": "https://gw.example"}
	if text := diagText(configure(t, withCfg)); !strings.Contains(text, "base_url setting") {
		t.Errorf("want the warning to point at the base_url setting, got %q", text)
	}

	// No warning for the default or a paloaltonetworks.com host.
	for _, base := range []string{"", "https://api.example.paloaltonetworks.com"} {
		attrs := map[string]string{"client_id": "a", "client_secret": "b", "tsg_id": "1", "auth_url": srv.URL}
		if base != "" {
			attrs["base_url"] = base
		}
		if len(configure(t, attrs).Diagnostics) != 0 {
			t.Errorf("base %q must not warn", base)
		}
	}
}

func TestConfigure_WarnsWhenAuthURLIsIgnored(t *testing.T) {
	resp := configure(t, map[string]string{"api_key": "k", "auth_url": "https://auth.example/token"})
	if resp.Diagnostics.HasError() || !strings.Contains(diagText(resp), "auth_url is ignored") {
		t.Errorf("want a warning only, got %v", resp.Diagnostics)
	}
}

func TestConfigure_RejectsInsecureAuthURL(t *testing.T) {
	resp := configure(t, map[string]string{"client_id": "a", "client_secret": "b", "tsg_id": "1", "auth_url": "http://auth.example.com/token"})
	if !resp.Diagnostics.HasError() || !strings.Contains(diagText(resp), "https") {
		t.Errorf("a non-loopback http auth_url must be rejected: %v", resp.Diagnostics)
	}
}

// With service account credentials the access token goes to base_url on every
// request, so plain http is refused even for a Palo Alto host (a hostname check
// alone would let http://api.apps.paloaltonetworks.com through). An API key
// against a self-hosted gateway on plain http is unchanged.
func TestConfigure_ServiceAccountRefusesPlainHTTPBaseURL(t *testing.T) {
	srv := tokenOK(t)
	sa := func(base string) map[string]string {
		return map[string]string{"client_id": "a", "client_secret": "b", "tsg_id": "1", "auth_url": srv.URL, "base_url": base}
	}
	for _, base := range []string{"http://api.apps.paloaltonetworks.com", "http://gw.example.com"} {
		resp := configure(t, sa(base))
		if !resp.Diagnostics.HasError() || !strings.Contains(diagText(resp), "base_url must use https") {
			t.Errorf("%s: want a base_url https error, got %q", base, diagText(resp))
		}
	}
	if resp := configure(t, sa("https://api.apps.paloaltonetworks.com")); resp.Diagnostics.HasError() {
		t.Errorf("https must be accepted: %v", resp.Diagnostics)
	}
	if resp := configure(t, map[string]string{"api_key": "k", "base_url": "http://gateway.internal:8787/v1"}); resp.Diagnostics.HasError() {
		t.Errorf("API key mode must keep allowing plain http: %v", resp.Diagnostics)
	}
}
