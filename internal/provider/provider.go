package provider

import (
	"context"
	"errors"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/provider"
	"github.com/hashicorp/terraform-plugin-framework/provider/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/portkey-ai/terraform-provider-portkey/internal/client"
)

// Ensure the implementation satisfies the expected interfaces.
var (
	_ provider.Provider = &portkeyProvider{}
)

// New is a helper function to simplify provider server and testing implementation.
func New(version string) func() provider.Provider {
	return func() provider.Provider {
		return &portkeyProvider{
			version: version,
		}
	}
}

// portkeyProvider is the provider implementation.
type portkeyProvider struct {
	// version is set to the provider version on release, "dev" when the
	// provider is built and ran locally, and "test" when running acceptance
	// testing.
	version string
}

// portkeyProviderModel maps provider schema data to a Go type.
type portkeyProviderModel struct {
	APIKey       types.String `tfsdk:"api_key"`
	ClientID     types.String `tfsdk:"client_id"`
	ClientSecret types.String `tfsdk:"client_secret"`
	TSGID        types.String `tfsdk:"tsg_id"`
	AuthURL      types.String `tfsdk:"auth_url"`
	BaseURL      types.String `tfsdk:"base_url"`
	MaxRetries   types.Int64  `tfsdk:"max_retries"`
}

// Metadata returns the provider type name.
func (p *portkeyProvider) Metadata(_ context.Context, _ provider.MetadataRequest, resp *provider.MetadataResponse) {
	resp.TypeName = "portkey"
	resp.Version = p.version
}

// Schema defines the provider-level schema for configuration data.
func (p *portkeyProvider) Schema(_ context.Context, _ provider.SchemaRequest, resp *provider.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: "Interact with Portkey Admin API for managing workspaces, users, and organization resources. " +
			"Authenticate with either an admin `api_key` (Portkey) or a Strata Cloud Manager service account " +
			"(`client_id`, `client_secret`, `tsg_id`) for Prisma AIRS.",
		Attributes: map[string]schema.Attribute{
			"api_key": schema.StringAttribute{
				Description: "Admin API key for Portkey. Can also be set via PORTKEY_API_KEY environment variable. Cannot be combined with service account credentials.",
				Optional:    true,
				Sensitive:   true,
			},
			"client_id": schema.StringAttribute{
				Description: "Prisma AIRS service account client ID. Can also be set via PORTKEY_CLIENT_ID. Requires client_secret and tsg_id.",
				Optional:    true,
			},
			"client_secret": schema.StringAttribute{
				Description: "Prisma AIRS service account client secret. Can also be set via PORTKEY_CLIENT_SECRET.",
				Optional:    true,
				Sensitive:   true,
			},
			"tsg_id": schema.StringAttribute{
				Description: "Tenant service group (TSG) ID the access token is scoped to. Can also be set via PORTKEY_TSG_ID.",
				Optional:    true,
			},
			"auth_url": schema.StringAttribute{
				Description: "OAuth2 token endpoint for service account auth. Defaults to " + client.DefaultAIRSAuthURL + ". Must be https (plain http only for loopback). Can also be set via PORTKEY_AUTH_URL; override for non-production environments.",
				Optional:    true,
			},
			"base_url": schema.StringAttribute{
				Description: "Base URL for the API. Defaults to " + client.DefaultPortkeyBaseURL + " with an api_key, or " + client.DefaultAIRSBaseURL + " with service account credentials. Can be set via PORTKEY_BASE_URL for self-hosted deployments.",
				Optional:    true,
			},
			"max_retries": schema.Int64Attribute{
				Description: "Maximum number of retries for transient HTTP failures (network errors, 429 and 5xx responses), including the Prisma AIRS access token request. " +
					"Must be a non-negative integer. Defaults to 4 (5 attempts total). Set to 0 to disable retries. " +
					"Can also be set via the PORTKEY_MAX_RETRIES environment variable.",
				Optional: true,
			},
		},
	}
}

// Configure prepares a Portkey API client for data sources and resources.
func (p *portkeyProvider) Configure(ctx context.Context, req provider.ConfigureRequest, resp *provider.ConfigureResponse) {
	// Retrieve provider data from configuration
	var config portkeyProviderModel
	diags := req.Config.Get(ctx, &config)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}

	// If practitioner provided a configuration value for any of the
	// attributes, it must be a known value.

	if config.APIKey.IsUnknown() {
		resp.Diagnostics.AddAttributeError(
			path.Root("api_key"),
			"Unknown Portkey API Key",
			"The provider cannot create the Portkey API client as there is an unknown configuration value for the Portkey API key. "+
				"Either target apply the source of the value first, set the value statically in the configuration, or use the PORTKEY_API_KEY environment variable.",
		)
	}

	// A slice, not a map, so diagnostics come out in a stable order.
	for _, attr := range []struct {
		name string
		v    types.String
	}{
		{"client_id", config.ClientID},
		{"client_secret", config.ClientSecret},
		{"tsg_id", config.TSGID},
		{"auth_url", config.AuthURL},
	} {
		name, v := attr.name, attr.v
		if v.IsUnknown() {
			resp.Diagnostics.AddAttributeError(
				path.Root(name),
				"Unknown Portkey "+name,
				"The provider cannot create the API client as there is an unknown configuration value for "+name+". "+
					"Either target apply the source of the value first, set the value statically in the configuration, or use the matching PORTKEY_* environment variable.",
			)
		}
	}

	if config.BaseURL.IsUnknown() {
		resp.Diagnostics.AddAttributeError(
			path.Root("base_url"),
			"Unknown Portkey API Base URL",
			"The provider cannot create the Portkey API client as there is an unknown configuration value for the Portkey API base URL. "+
				"Either target apply the source of the value first, set the value statically in the configuration, or use the PORTKEY_BASE_URL environment variable.",
		)
	}

	if config.MaxRetries.IsUnknown() {
		resp.Diagnostics.AddAttributeError(
			path.Root("max_retries"),
			"Unknown Portkey Max Retries",
			"The provider cannot create the Portkey API client as there is an unknown configuration value for max_retries. "+
				"Either target apply the source of the value first, set the value statically in the configuration, or use the PORTKEY_MAX_RETRIES environment variable.",
		)
	}

	if resp.Diagnostics.HasError() {
		return
	}

	// Default values to environment variables, but override
	// with Terraform configuration value if set.

	apiKey := os.Getenv("PORTKEY_API_KEY")
	baseURL := os.Getenv("PORTKEY_BASE_URL")
	clientID := os.Getenv("PORTKEY_CLIENT_ID")
	clientSecret := os.Getenv("PORTKEY_CLIENT_SECRET")
	tsgID := os.Getenv("PORTKEY_TSG_ID")
	authURL := os.Getenv("PORTKEY_AUTH_URL")
	// nil means "no override; use client package default". A pointer to 0
	// is a deliberate "disable retries" — distinguishing this from the
	// unset/default case is the reason maxRetries is *int rather than int.
	var maxRetries *int
	if envMaxRetries := os.Getenv("PORTKEY_MAX_RETRIES"); envMaxRetries != "" {
		parsed, err := strconv.Atoi(envMaxRetries)
		if err != nil || parsed < 0 {
			resp.Diagnostics.AddAttributeError(
				path.Root("max_retries"),
				"Invalid PORTKEY_MAX_RETRIES",
				"PORTKEY_MAX_RETRIES must be a non-negative integer. Got: "+envMaxRetries,
			)
		} else {
			maxRetries = &parsed
		}
	}

	if !config.APIKey.IsNull() {
		apiKey = config.APIKey.ValueString()
	}

	if !config.ClientID.IsNull() {
		clientID = config.ClientID.ValueString()
	}
	if !config.ClientSecret.IsNull() {
		clientSecret = config.ClientSecret.ValueString()
	}
	if !config.TSGID.IsNull() {
		tsgID = config.TSGID.ValueString()
	}
	if !config.AuthURL.IsNull() {
		authURL = config.AuthURL.ValueString()
	}

	baseURLFromEnv := baseURL != ""
	if !config.BaseURL.IsNull() {
		baseURL = config.BaseURL.ValueString()
		baseURLFromEnv = false
	}

	if !config.MaxRetries.IsNull() {
		v := config.MaxRetries.ValueInt64()
		if v < 0 {
			resp.Diagnostics.AddAttributeError(
				path.Root("max_retries"),
				"Invalid max_retries",
				"max_retries must be a non-negative integer.",
			)
		} else {
			iv := int(v)
			maxRetries = &iv
		}
	}

	// If any of the expected configurations are missing, return
	// errors with provider-specific guidance.

	hasServiceAccount := clientID != "" || clientSecret != "" || tsgID != ""

	switch {
	case apiKey != "" && hasServiceAccount:
		resp.Diagnostics.AddError(
			"Conflicting Portkey credentials",
			"Set either api_key (Portkey) or the service account credentials client_id, client_secret and tsg_id (Prisma AIRS), not both. "+
				"Check the PORTKEY_API_KEY, PORTKEY_CLIENT_ID, PORTKEY_CLIENT_SECRET and PORTKEY_TSG_ID environment variables as well as the provider block.",
		)
	case apiKey == "" && !hasServiceAccount:
		resp.Diagnostics.AddAttributeError(
			path.Root("api_key"),
			"Missing Portkey API Key",
			"The provider cannot create the Portkey API client as there is a missing or empty value for the Portkey API key. "+
				"Set the api_key value in the configuration or use the PORTKEY_API_KEY environment variable. "+
				"If either is already set, ensure the value is not empty. "+
				"For Prisma AIRS, set client_id, client_secret and tsg_id instead.",
		)
	case apiKey == "" && (clientID == "" || clientSecret == "" || tsgID == ""):
		resp.Diagnostics.AddError(
			"Incomplete service account credentials",
			"Prisma AIRS authentication requires all of client_id, client_secret and tsg_id "+
				"(or PORTKEY_CLIENT_ID, PORTKEY_CLIENT_SECRET and PORTKEY_TSG_ID).",
		)
	}

	if baseURL == "" {
		if hasServiceAccount {
			baseURL = client.DefaultAIRSBaseURL
		} else {
			baseURL = client.DefaultPortkeyBaseURL
		}
	}

	if hasServiceAccount && !isPaloAltoHost(baseURL) {
		source := "the base_url setting"
		if baseURLFromEnv {
			source = "the PORTKEY_BASE_URL environment variable (is it left over from using Portkey?)"
		}
		resp.Diagnostics.AddWarning(
			"base_url is not a Palo Alto Networks host",
			"Service account credentials are in use, and requests, including the access token, will be sent to "+baseURL+
				", taken from "+source+". For Prisma AIRS this is normally under paloaltonetworks.com. "+
				"Unset PORTKEY_BASE_URL or set base_url if that is not intended.",
		)
	}
	if apiKey != "" && authURL != "" {
		resp.Diagnostics.AddAttributeWarning(
			path.Root("auth_url"),
			"auth_url is ignored with api_key",
			"auth_url only applies to service account authentication, and api_key is set, so it has no effect.",
		)
	}

	if resp.Diagnostics.HasError() {
		return
	}

	// Create a new Portkey client using the configuration values
	apiClient, err := client.NewClientWithConfig(client.ClientConfig{
		BaseURL:      baseURL,
		APIKey:       apiKey,
		ClientID:     clientID,
		ClientSecret: clientSecret,
		TSGID:        tsgID,
		AuthURL:      authURL,
		MaxRetries:   maxRetries,
	})
	if err != nil {
		resp.Diagnostics.AddError(
			"Unable to Create Portkey API Client",
			"An unexpected error occurred when creating the Portkey API client. "+
				"If the error is not clear, please contact the provider developers.\n\n"+
				"Portkey Client Error: "+err.Error(),
		)
		return
	}

	if err := apiClient.VerifyAuth(ctx); err != nil {
		var authErr *client.AuthError
		if errors.As(err, &authErr) && authErr.RejectedCredentials() {
			resp.Diagnostics.AddError(
				"Unable to Authenticate",
				"The authentication service rejected the service account credentials. "+
					"Check client_id, client_secret and tsg_id, and that the service account has a role at that tenant.\n\n"+
					"Error: "+err.Error(),
			)
		} else {
			resp.Diagnostics.AddError(
				"Unable to Reach the Authentication Service",
				"Could not get an access token. The credentials may be fine: this looks like a network problem, "+
					"an outage, or an auth_url that is not the token endpoint. Check connectivity and auth_url "+
					"(currently "+authURL+") before changing credentials.\n\n"+
					"Error: "+err.Error(),
			)
		}
		return
	}

	// Make the Portkey client available during DataSource and Resource
	// type Configure methods.
	resp.DataSourceData = apiClient
	resp.ResourceData = apiClient
}

// DataSources defines the data sources implemented in the provider.
func (p *portkeyProvider) DataSources(_ context.Context) []func() datasource.DataSource {
	return []func() datasource.DataSource{
		NewWorkspaceDataSource,
		NewWorkspacesDataSource,
		NewUserDataSource,
		NewUsersDataSource,
		NewIntegrationDataSource,
		NewIntegrationsDataSource,
		NewIntegrationWorkspacesDataSource,
		NewIntegrationModelsDataSource,
		NewAPIKeyDataSource,
		NewAPIKeysDataSource,
		NewProviderDataSource,
		NewProvidersDataSource,
		NewConfigDataSource,
		NewConfigsDataSource,
		NewPromptDataSource,
		NewPromptsDataSource,
		NewPromptPartialDataSource,
		NewPromptPartialsDataSource,
		NewPromptCollectionDataSource,
		NewPromptCollectionsDataSource,
		NewGuardrailDataSource,
		NewGuardrailsDataSource,
		NewUsageLimitsPolicyDataSource,
		NewUsageLimitsPoliciesDataSource,
		NewRateLimitsPolicyDataSource,
		NewRateLimitsPoliciesDataSource,
		NewMcpIntegrationDataSource,
		NewMcpIntegrationsDataSource,
		NewSecretReferenceDataSource,
		NewSecretReferencesDataSource,
		NewScimWorkspaceMappingsDataSource,
	}
}

// Resources defines the resources implemented in the provider.
func (p *portkeyProvider) Resources(_ context.Context) []func() resource.Resource {
	return []func() resource.Resource{
		NewWorkspaceResource,
		NewWorkspaceDefaultsResource,
		NewOrganisationDefaultsResource,
		NewWorkspaceMemberResource,
		NewWorkspaceSecuritySettingsResource,
		NewUserInviteResource,
		NewIntegrationResource,
		NewIntegrationWorkspaceAccessResource,
		NewIntegrationModelAccessResource,
		NewAPIKeyResource,
		NewProviderResource,
		NewConfigResource,
		NewPromptResource,
		NewPromptPartialResource,
		NewPromptCollectionResource,
		NewGuardrailResource,
		NewUsageLimitsPolicyResource,
		NewRateLimitsPolicyResource,
		NewMcpIntegrationResource,
		NewMcpIntegrationWorkspaceAccessResource,
		NewMcpIntegrationCapabilitiesResource,
		NewSecretReferenceResource,
		NewScimWorkspaceMappingResource,
	}
}

// isPaloAltoHost reports whether baseURL points at Palo Alto Networks, where
// Prisma AIRS is served. Loopback is accepted so local test servers do not
// warn. Unparseable URLs are treated as not matching.
func isPaloAltoHost(baseURL string) bool {
	u, err := url.Parse(baseURL)
	if err != nil {
		return false
	}
	h := strings.ToLower(u.Hostname())
	return h == "paloaltonetworks.com" || strings.HasSuffix(h, ".paloaltonetworks.com") || net.ParseIP(h).IsLoopback()
}
