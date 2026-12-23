package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/hashicorp/go-retryablehttp"
	"github.com/hashicorp/terraform-plugin-log/tflog"
)

// JSONNull is a pre-encoded JSON null value for clearing fields via the API.
// Use this with json.RawMessage fields to explicitly send "field": null.
var JSONNull = json.RawMessage("null")

// Retry configuration for transient failures against the Portkey Admin API.
// The defaults apply to every request made through doRequest and cover
// network errors, connection resets, and 5xx responses (except 501). 4xx
// responses are returned to the caller immediately (except 429, which is
// retried per retryablehttp.DefaultRetryPolicy).
const (
	defaultRetryMax       = 4
	defaultRetryWaitMin   = 500 * time.Millisecond
	defaultRetryWaitMax   = 5 * time.Second
	defaultRequestTimeout = 30 * time.Second
)

// Client manages communication with the Portkey Admin API
type Client struct {
	BaseURL    string
	APIKey     string
	Mode       Mode
	HTTPClient *http.Client

	auth authenticator
}

// ClientConfig controls how the Portkey API client connects and retries.
//
// MaxRetries == nil uses the package default (defaultRetryMax). A non-nil
// pointer to 0 disables retries (single attempt). Negative values are
// clamped to 0.
//
// Named ClientConfig (rather than Config) to avoid collision with the
// existing Config type representing Portkey gateway configurations.
//
// Authentication: set APIKey (Portkey), or ClientID, ClientSecret and TSGID
// (Prisma AIRS service account), but not both. AuthURL overrides the token
// endpoint for non-production Prisma AIRS environments.
type ClientConfig struct {
	BaseURL      string
	APIKey       string
	ClientID     string
	ClientSecret string
	TSGID        string
	AuthURL      string
	MaxRetries   *int
}

// NewClient creates a new Portkey API client with default retry settings.
// Equivalent to NewClientWithConfig(ClientConfig{BaseURL: baseURL, APIKey: apiKey}).
func NewClient(baseURL, apiKey string) (*Client, error) {
	return NewClientWithConfig(ClientConfig{
		BaseURL: baseURL,
		APIKey:  apiKey,
	})
}

// NewClientWithConfig creates a new Portkey API client. The returned
// HTTP client transparently retries requests that fail with network
// errors or transient 5xx responses using hashicorp/go-retryablehttp's
// default retry policy with exponential backoff.
//
// Retry attempts (attempt > 0) are emitted via terraform-plugin-log's
// tflog at Debug level using each request's context, so they appear
// under TF_LOG=DEBUG with the proper Terraform operation context.
func NewClientWithConfig(cfg ClientConfig) (*Client, error) {
	if cfg.BaseURL == "" {
		return nil, fmt.Errorf("base URL cannot be empty")
	}

	retryMax := defaultRetryMax
	if cfg.MaxRetries != nil {
		retryMax = *cfg.MaxRetries
		if retryMax < 0 {
			retryMax = 0
		}
	}

	var (
		mode Mode
		auth authenticator
	)
	hasSA := cfg.ClientID != "" || cfg.ClientSecret != "" || cfg.TSGID != ""
	switch {
	case cfg.APIKey != "" && hasSA:
		return nil, fmt.Errorf("set either an API key or service account credentials (client ID, client secret, TSG ID), not both")
	case cfg.APIKey != "":
		mode, auth = ModePortkey, apiKeyAuth{key: cfg.APIKey}
	case hasSA:
		if cfg.ClientID == "" || cfg.ClientSecret == "" || cfg.TSGID == "" {
			return nil, fmt.Errorf("service account auth requires client ID, client secret and TSG ID")
		}
		authURL := cfg.AuthURL
		if authURL == "" {
			authURL = DefaultAIRSAuthURL
		}
		if err := requireHTTPS("auth_url", authURL, "the client secret"); err != nil {
			return nil, err
		}
		// The access token goes to the API on every request, so the API URL needs
		// the same protection as the token endpoint. API key mode is unchanged:
		// self-hosted Portkey gateways may legitimately use plain http.
		if err := requireHTTPS("base_url", cfg.BaseURL, "the access token"); err != nil {
			return nil, err
		}
		mode = ModeAIRS
		auth = newServiceAccountAuth(cfg.ClientID, cfg.ClientSecret, cfg.TSGID, authURL, retryMax)
	default:
		return nil, fmt.Errorf("API key cannot be empty")
	}

	retryClient := retryablehttp.NewClient()
	retryClient.RetryMax = retryMax
	retryClient.RetryWaitMin = defaultRetryWaitMin
	retryClient.RetryWaitMax = defaultRetryWaitMax
	retryClient.HTTPClient.Timeout = defaultRequestTimeout
	// The request is built once, so a retry would resend the credential it was
	// first given. With an access token that can expire between attempts (slow
	// attempts plus backoff can outlast the refresh margin), apply it again.
	retryClient.PrepareRetry = func(req *http.Request) error { return auth.apply(req.Context(), req) }
	// Silence retryablehttp's default stderr logger; retry visibility
	// is provided by RequestLogHook below, which uses each request's
	// context for tflog so messages appear under TF_LOG=DEBUG with the
	// correct Terraform operation context (rather than untagged stderr).
	retryClient.Logger = nil
	retryClient.RequestLogHook = func(_ retryablehttp.Logger, req *http.Request, attempt int) {
		if attempt > 0 {
			tflog.Debug(req.Context(), "retrying portkey API request", map[string]interface{}{
				"method":  req.Method,
				"path":    req.URL.Path,
				"attempt": attempt,
			})
		}
	}
	// Return the final response on retry exhaustion instead of nil, so
	// doRequest can surface the real status code and body in its error
	// (e.g. "API request failed with status 503: ...") rather than a
	// generic "giving up after N attempt(s)" message.
	retryClient.ErrorHandler = retryablehttp.PassthroughErrorHandler

	// Go resends Authorization on a same-host redirect, including from https to
	// http, which would put the access token on the wire in clear text despite
	// the https check on base_url. In service account mode a redirect may not
	// leave https; API key mode keeps the behaviour it has always had. The
	// inner client follows redirects itself, so it needs the check as well as
	// the wrapper.
	httpClient := retryClient.StandardClient()
	if mode == ModeAIRS {
		retryClient.HTTPClient.CheckRedirect = refuseHTTPSDowngrade
		httpClient.CheckRedirect = refuseHTTPSDowngrade
	}

	return &Client{
		BaseURL:    cfg.BaseURL,
		APIKey:     cfg.APIKey,
		Mode:       mode,
		HTTPClient: httpClient,
		auth:       auth,
	}, nil
}

// APIError represents a non-2xx response from the Portkey Admin API. Callers
// can use errors.As to inspect the StatusCode and apply per-status handling
// (e.g. treating 403/404 on a Read as missing-resource for state
// reconciliation).
//
// Body is the raw response body so callers can extract Portkey's structured
// errorCode (AB01, AB03, AB07, AB08, etc.) when they need finer-grained
// behaviour.
type APIError struct {
	StatusCode int
	Body       string
	// Mode is the API the response came from. The zero value is treated as
	// Portkey, which keeps APIErrors built without a client (e.g. in tests)
	// behaving as they always have.
	Mode Mode
}

func (e *APIError) Error() string {
	return fmt.Sprintf("API request failed with status %d: %s", e.StatusCode, e.Body)
}

// ErrorCode returns the structured errorCode from the response body
// (AB01, AB03, AB08, ...), or "" when the body has none. Portkey nests it
// under "data"; a top-level errorCode is accepted too.
func (e *APIError) ErrorCode() string {
	var b struct {
		ErrorCode string `json:"errorCode"`
		Data      struct {
			ErrorCode string `json:"errorCode"`
		} `json:"data"`
	}
	if json.Unmarshal([]byte(e.Body), &b) != nil {
		return ""
	}
	if b.Data.ErrorCode != "" {
		return b.Data.ErrorCode
	}
	return b.ErrorCode
}

// ErrNotFound marks a lookup that completed but found nothing, as opposed to
// an API error. The client returns it (wrapped) when it lists a collection and
// the item is not in it. Match it with IsMissing, not by message text.
var ErrNotFound = errors.New("not found")

type notFoundErr struct{ msg string }

func (e *notFoundErr) Error() string        { return e.msg }
func (e *notFoundErr) Is(target error) bool { return target == ErrNotFound }

// notFoundError builds an ErrNotFound-matching error with a formatted message.
func notFoundError(format string, args ...interface{}) error {
	return &notFoundErr{msg: fmt.Sprintf(format, args...)}
}

// IsMissing reports whether the error means the requested resource does not
// exist: Portkey answers 404; Prisma AIRS answers 404 with errorCode AB08. A
// lookup that found nothing in a list (ErrNotFound) counts too.
//
// On Prisma AIRS a 404 with any other code (AB02 "invalid request", an HTML
// "Cannot GET" page) means the request itself was wrong, for example a missing
// workspace_id, and is deliberately not treated as a deleted resource.
func IsMissing(err error) bool {
	if errors.Is(err, ErrNotFound) {
		return true
	}
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusNotFound {
		return false
	}
	if apiErr.Mode == ModeAIRS {
		return apiErr.ErrorCode() == "AB08"
	}
	return true
}

// IsGone is IsMissing plus Portkey's long-standing leniency: on the Portkey API
// an error whose text says "not found" also counts, whatever its status, which
// some resources rely on when deleting or reading after out-of-band changes.
// Prisma AIRS gets no such leniency, because an error body that merely mentions
// "not found" must not drop a live resource from state or turn a failed write
// into a silent success.
func IsGone(err error) bool {
	if IsMissing(err) {
		return true
	}
	var apiErr *APIError
	if errors.As(err, &apiErr) && apiErr.Mode != ModeAIRS {
		return strings.Contains(apiErr.Error(), "not found")
	}
	return false
}

// IsNotFound reports whether a Read should treat the resource as gone so
// Terraform can reconcile state.
//
// Portkey returns 404 for some endpoints and 403 (errorCode AB03) for others
// when a referenced resource was deleted out-of-band, so both count.
//
// Prisma AIRS is stricter. Its 403s are permission or routing problems (the
// gateway's AUTHZ_DENIED for a route that is not exposed, AB03 for a workspace
// outside the caller's scope), never a deleted resource, and treating them as
// one would drop live resources from state. Only 404 AB08 counts there.
func IsNotFound(err error) bool {
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		return false
	}
	if apiErr.Mode == ModeAIRS {
		return IsMissing(err)
	}
	return apiErr.StatusCode == http.StatusNotFound ||
		apiErr.StatusCode == http.StatusForbidden
}

// doRequest performs an HTTP request
func (c *Client) doRequest(ctx context.Context, method, path string, body interface{}) ([]byte, error) {
	var reqBody io.Reader
	if body != nil {
		jsonBody, err := json.Marshal(body)
		if err != nil {
			return nil, fmt.Errorf("error marshaling request body: %w", err)
		}
		reqBody = bytes.NewBuffer(jsonBody)
	}

	// Portkey mode accepts an absolute URL (used by endpoints that build their
	// own full URL, e.g. the SCIM workspace mapping endpoints); AIRS mode
	// rejects them as unsupported. resolveURL decides.
	url, err := c.resolveURL(ctx, method, path)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, method, url, reqBody)
	if err != nil {
		return nil, fmt.Errorf("error creating request: %w", err)
	}

	req.Header.Set("Content-Type", "application/json")
	auth := c.auth
	if auth == nil {
		// Clients built without NewClientWithConfig (e.g. struct literals in tests).
		auth = apiKeyAuth{key: c.APIKey}
	}
	if err := auth.apply(ctx, req); err != nil {
		return nil, err
	}

	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("error making request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("error reading response body: %w", err)
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, &APIError{
			StatusCode: resp.StatusCode,
			Body:       string(respBody),
			Mode:       c.Mode,
		}
	}

	return respBody, nil
}

// WorkspaceDefaults represents the defaults configuration for a workspace
// as returned by GET /admin/workspaces/{id} and accepted by Create.
//
// GET returns guardrails as plain string arrays — slugs under admin-API-key
// auth (see albus getAWorkspace controller), UUIDs for system users. Writes
// (via UpdateWorkspaceDefaults) accept either UUIDs or slugs.
type WorkspaceDefaults struct {
	Metadata         map[string]string `json:"metadata,omitempty"`
	InputGuardrails  []string          `json:"input_guardrails,omitempty"`
	OutputGuardrails []string          `json:"output_guardrails,omitempty"`
}

// UpdateWorkspaceDefaults is the write-side of workspace defaults used by
// UpdateWorkspaceRequest. Input/OutputGuardrails use json.RawMessage so
// callers can distinguish three states:
//   - nil:             field omitted → preserve existing guardrails
//   - marshaled `[]`:  clears all guardrails
//   - marshaled array: replaces guardrails with the given IDs/slugs
//
// Metadata is passed through unchanged.
type UpdateWorkspaceDefaults struct {
	Metadata         map[string]string `json:"metadata,omitempty"`
	InputGuardrails  json.RawMessage   `json:"input_guardrails,omitempty"`
	OutputGuardrails json.RawMessage   `json:"output_guardrails,omitempty"`
}

// Workspace represents a Portkey workspace
type Workspace struct {
	ID               string                            `json:"id"`
	Slug             string                            `json:"slug,omitempty"`
	Name             string                            `json:"name"`
	Icon             string                            `json:"icon,omitempty"`
	Description      string                            `json:"description,omitempty"`
	Defaults         *WorkspaceDefaults                `json:"defaults,omitempty"`
	RateLimits       []IntegrationWorkspaceRateLimits  `json:"rate_limits,omitempty"`
	UsageLimits      []IntegrationWorkspaceUsageLimits `json:"usage_limits,omitempty"`
	SecuritySettings *WorkspaceSecuritySettings        `json:"security_settings,omitempty"`
	CreatedAt        time.Time                         `json:"created_at"`
	UpdatedAt        time.Time                         `json:"last_updated_at"`
}

// WorkspaceSecuritySettings represents the per-workspace role-permission bag
// exposed by GET/PUT /admin/workspaces/{id} (where {id} is the workspace UUID
// accepted by Client.GetWorkspace / Client.UpdateWorkspace). The Portkey API
// requires the FULL object on PUT (sparse updates return 400 AB01); callers
// must always merge user-supplied overrides on top of the current API values
// before writing. All fields are camelCase on the wire to match the API
// contract.
type WorkspaceSecuritySettings struct {
	MembersViewLogs                   bool `json:"membersViewLogs"`
	ManagersUpdateWs                  bool `json:"managersUpdateWs"`
	ManagersViewLogs                  bool `json:"managersViewLogs"`
	MembersViewAllData                bool `json:"membersViewAllData"`
	MembersViewApiKeys                bool `json:"membersViewApiKeys"`
	MembersViewConfigs                bool `json:"membersViewConfigs"`
	MembersViewPrompts                bool `json:"membersViewPrompts"`
	ManagersViewAllData               bool `json:"managersViewAllData"`
	ManagersViewApiKeys               bool `json:"managersViewApiKeys"`
	ManagersViewConfigs               bool `json:"managersViewConfigs"`
	ManagersViewPrompts               bool `json:"managersViewPrompts"`
	MembersWriteApiKeys               bool `json:"membersWriteApiKeys"`
	MembersWriteConfigs               bool `json:"membersWriteConfigs"`
	MembersWritePrompts               bool `json:"membersWritePrompts"`
	ManagersWriteApiKeys              bool `json:"managersWriteApiKeys"`
	ManagersWriteConfigs              bool `json:"managersWriteConfigs"`
	ManagersWritePrompts              bool `json:"managersWritePrompts"`
	ManagersWriteWsUsers              bool `json:"managersWriteWsUsers"`
	MembersViewAnalytics              bool `json:"membersViewAnalytics"`
	ManagersViewAnalytics             bool `json:"managersViewAnalytics"`
	MembersViewGuardrails             bool `json:"membersViewGuardrails"`
	ManagersViewGuardrails            bool `json:"managersViewGuardrails"`
	MembersViewLogMetadata            bool `json:"membersViewLogMetadata"`
	MembersViewVirtualKeys            bool `json:"membersViewVirtualKeys"`
	MembersWriteGuardrails            bool `json:"membersWriteGuardrails"`
	ManagersViewLogMetadata           bool `json:"managersViewLogMetadata"`
	ManagersViewVirtualKeys           bool `json:"managersViewVirtualKeys"`
	ManagersWriteGuardrails           bool `json:"managersWriteGuardrails"`
	ManagersWriteMcpServers           bool `json:"managersWriteMcpServers"`
	MembersWriteVirtualKeys           bool `json:"membersWriteVirtualKeys"`
	ManagersWriteVirtualKeys          bool `json:"managersWriteVirtualKeys"`
	OrganisationAdminsViewLogs        bool `json:"organisationAdminsViewLogs"`
	ManagersWriteWsIntegrations       bool `json:"managersWriteWsIntegrations"`
	ManagersWriteWsMcpIntegrations    bool `json:"managersWriteWsMcpIntegrations"`
	OrganisationAdminsViewLogMetadata bool `json:"organisationAdminsViewLogMetadata"`
}

// CreateWorkspaceRequest represents the request to create a workspace
type CreateWorkspaceRequest struct {
	Name        string                            `json:"name"`
	Icon        string                            `json:"icon,omitempty"`
	Description string                            `json:"description,omitempty"`
	Defaults    *WorkspaceDefaults                `json:"defaults,omitempty"`
	RateLimits  []IntegrationWorkspaceRateLimits  `json:"rate_limits,omitempty"`
	UsageLimits []IntegrationWorkspaceUsageLimits `json:"usage_limits,omitempty"`
}

// UpdateWorkspaceRequest represents the request to update a workspace.
// UsageLimits and RateLimits use json.RawMessage for three-state semantics:
//   - nil: field omitted from JSON (no change to existing limits)
//   - client.JSONNull: sends "usage_limits": null (clears limits)
//   - marshaled JSON: sends the new limits array
//
// Icon uses json.RawMessage for three-state semantics (same pattern as limits):
//   - nil: field omitted from JSON (no change to existing icon)
//   - json.RawMessage(`""`): sends "icon": "" (clears icon)
//   - json.RawMessage(`"🚪"`): sends "icon": "🚪" (sets icon)
//
// We cannot use *string with omitempty because Go's json encoder treats
// a pointer to "" as empty, omitting the field — which prevents clearing.
type UpdateWorkspaceRequest struct {
	Name             string                     `json:"name,omitempty"`
	Icon             json.RawMessage            `json:"icon,omitempty"`
	Description      string                     `json:"description,omitempty"`
	Defaults         *UpdateWorkspaceDefaults   `json:"defaults,omitempty"`
	RateLimits       json.RawMessage            `json:"rate_limits,omitempty"`
	UsageLimits      json.RawMessage            `json:"usage_limits,omitempty"`
	SecuritySettings *WorkspaceSecuritySettings `json:"security_settings,omitempty"`
}

// CreateWorkspace creates a new workspace
func (c *Client) CreateWorkspace(ctx context.Context, req CreateWorkspaceRequest) (*Workspace, error) {
	respBody, err := c.doRequest(ctx, http.MethodPost, "/admin/workspaces", req)
	if err != nil {
		return nil, err
	}

	var workspace Workspace
	if err := json.Unmarshal(respBody, &workspace); err != nil {
		return nil, fmt.Errorf("error unmarshaling response: %w", err)
	}

	return &workspace, nil
}

// GetWorkspace retrieves a workspace by ID
func (c *Client) GetWorkspace(ctx context.Context, id string) (*Workspace, error) {
	respBody, err := c.doRequest(ctx, http.MethodGet, "/admin/workspaces/"+id, nil)
	if err != nil {
		return nil, err
	}

	var workspace Workspace
	if err := json.Unmarshal(respBody, &workspace); err != nil {
		return nil, fmt.Errorf("error unmarshaling response: %w", err)
	}

	return &workspace, nil
}

// ListWorkspaces retrieves all workspaces
func (c *Client) ListWorkspaces(ctx context.Context) ([]Workspace, error) {
	respBody, err := c.doRequest(ctx, http.MethodGet, "/admin/workspaces", nil)
	if err != nil {
		return nil, err
	}

	var response struct {
		Data []Workspace `json:"data"`
	}
	if err := json.Unmarshal(respBody, &response); err != nil {
		return nil, fmt.Errorf("error unmarshaling response: %w", err)
	}

	return response.Data, nil
}

// UpdateWorkspace updates a workspace
func (c *Client) UpdateWorkspace(ctx context.Context, id string, req UpdateWorkspaceRequest) (*Workspace, error) {
	_, err := c.doRequest(ctx, http.MethodPut, "/admin/workspaces/"+id, req)
	if err != nil {
		return nil, err
	}

	// Fetch updated workspace details since update returns empty response
	workspace, err := c.GetWorkspace(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("workspace updated but failed to retrieve details: %w", err)
	}

	return workspace, nil
}

// DeleteWorkspace deletes a workspace. The API requires the workspace name
// in the request body as a confirmation mechanism.
func (c *Client) DeleteWorkspace(ctx context.Context, id string, name string) error {
	body := struct {
		Name string `json:"name"`
	}{Name: name}
	_, err := c.doRequest(ctx, http.MethodDelete, "/admin/workspaces/"+id, body)
	return err
}

// User represents a Portkey user
type User struct {
	ID        string    `json:"id"`
	Email     string    `json:"email"`
	Role      string    `json:"role"`
	Status    string    `json:"status"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// GetUser retrieves a user by ID
func (c *Client) GetUser(ctx context.Context, id string) (*User, error) {
	respBody, err := c.doRequest(ctx, http.MethodGet, "/admin/users/"+id, nil)
	if err != nil {
		return nil, err
	}

	var user User
	if err := json.Unmarshal(respBody, &user); err != nil {
		return nil, fmt.Errorf("error unmarshaling response: %w", err)
	}

	return &user, nil
}

// ListUsersOptions captures optional query parameters for GET /admin/users.
//
// PageSize/CurrentPage map to the API's pageSize/currentPage query params
// (note: camelCase, matching the OpenAPI spec). Role and Email are optional
// server-side filters.
type ListUsersOptions struct {
	PageSize    int
	CurrentPage int
	Role        string
	Email       string
}

// ListUsersResponse is the full response from GET /admin/users.
type ListUsersResponse struct {
	Object string `json:"object"`
	Total  int    `json:"total"`
	Data   []User `json:"data"`
}

// ListUsersPaginated retrieves users from the Portkey Admin API with optional
// pagination and filter parameters. Callers auto-paginate by incrementing
// opts.CurrentPage until the returned page is shorter than opts.PageSize.
//
// The query parameter names use the camelCase form documented in the Portkey
// OpenAPI spec ("pageSize"/"currentPage"); other list endpoints in this
// codebase use snake_case so they are intentionally not abstracted into a
// shared helper.
func (c *Client) ListUsersPaginated(ctx context.Context, opts ListUsersOptions) (*ListUsersResponse, error) {
	path := "/admin/users"
	var params []string
	if opts.PageSize > 0 {
		params = append(params, fmt.Sprintf("pageSize=%d", opts.PageSize))
	}
	if opts.CurrentPage > 0 {
		params = append(params, fmt.Sprintf("currentPage=%d", opts.CurrentPage))
	}
	if opts.Role != "" {
		params = append(params, "role="+url.QueryEscape(opts.Role))
	}
	if opts.Email != "" {
		params = append(params, "email="+url.QueryEscape(opts.Email))
	}
	if len(params) > 0 {
		path += "?" + strings.Join(params, "&")
	}

	respBody, err := c.doRequest(ctx, http.MethodGet, path, nil)
	if err != nil {
		return nil, err
	}

	var response ListUsersResponse
	if err := json.Unmarshal(respBody, &response); err != nil {
		return nil, fmt.Errorf("error unmarshaling response: %w", err)
	}

	return &response, nil
}

// UpdateUserRequest represents the request to update a user
type UpdateUserRequest struct {
	Role string `json:"role,omitempty"`
}

// UpdateUser updates a user
func (c *Client) UpdateUser(ctx context.Context, id string, req UpdateUserRequest) (*User, error) {
	respBody, err := c.doRequest(ctx, http.MethodPut, "/admin/users/"+id, req)
	if err != nil {
		return nil, err
	}

	var user User
	if err := json.Unmarshal(respBody, &user); err != nil {
		return nil, fmt.Errorf("error unmarshaling response: %w", err)
	}

	return &user, nil
}

// DeleteUser removes a user
func (c *Client) DeleteUser(ctx context.Context, id string) error {
	_, err := c.doRequest(ctx, http.MethodDelete, "/admin/users/"+id, nil)
	return err
}

// WorkspaceMember represents a workspace member
type WorkspaceMember struct {
	ID          string    `json:"id"`
	UserID      string    `json:"user_id,omitempty"`
	WorkspaceID string    `json:"workspace_id,omitempty"`
	Role        string    `json:"role"`
	Email       string    `json:"email,omitempty"`
	FirstName   string    `json:"first_name,omitempty"`
	LastName    string    `json:"last_name,omitempty"`
	CreatedAt   time.Time `json:"created_at"`
}

// normalizeWorkspaceMember ensures consistent field values
func normalizeWorkspaceMember(member *WorkspaceMember) {
	// If ID is not set, use UserID
	if member.ID == "" && member.UserID != "" {
		member.ID = member.UserID
	}
	// Strip "ws-" prefix from role if present
	member.Role = strings.TrimPrefix(member.Role, "ws-")
}

// workspaceUserItem represents a user in the add users request
type workspaceUserItem struct {
	ID   string `json:"id"`
	Role string `json:"role"`
}

// addWorkspaceUsersRequest represents the request to add users to a workspace
type addWorkspaceUsersRequest struct {
	Users []workspaceUserItem `json:"users"`
}

// AddWorkspaceMemberRequest represents the request to add a workspace member
type AddWorkspaceMemberRequest struct {
	UserID string `json:"user_id"`
	Role   string `json:"role"`
}

// AddWorkspaceMember adds a member to a workspace
func (c *Client) AddWorkspaceMember(ctx context.Context, workspaceID string, req AddWorkspaceMemberRequest) (*WorkspaceMember, error) {
	// The API expects { users: [{ id, role }] } format
	addReq := addWorkspaceUsersRequest{
		Users: []workspaceUserItem{
			{
				ID:   req.UserID,
				Role: req.Role,
			},
		},
	}

	path := fmt.Sprintf("/admin/workspaces/%s/users", workspaceID)
	_, err := c.doRequest(ctx, http.MethodPost, path, addReq)
	if err != nil {
		return nil, err
	}

	// The add endpoint doesn't return member details, so we need to fetch them
	member, err := c.GetWorkspaceMember(ctx, workspaceID, req.UserID)
	if err != nil {
		return nil, fmt.Errorf("user added but failed to retrieve details: %w", err)
	}

	return member, nil
}

// GetWorkspaceMember retrieves a workspace member
func (c *Client) GetWorkspaceMember(ctx context.Context, workspaceID, userID string) (*WorkspaceMember, error) {
	path := fmt.Sprintf("/admin/workspaces/%s/users/%s", workspaceID, userID)
	respBody, err := c.doRequest(ctx, http.MethodGet, path, nil)
	if err != nil {
		return nil, err
	}

	var member WorkspaceMember
	if err := json.Unmarshal(respBody, &member); err != nil {
		return nil, fmt.Errorf("error unmarshaling response: %w", err)
	}

	// API getMember endpoint doesn't return id field, use the queried userID
	if member.ID == "" {
		member.ID = userID
	}
	normalizeWorkspaceMember(&member)
	return &member, nil
}

// ListWorkspaceMembers retrieves all members of a workspace
func (c *Client) ListWorkspaceMembers(ctx context.Context, workspaceID string) ([]WorkspaceMember, error) {
	path := fmt.Sprintf("/admin/workspaces/%s/users", workspaceID)
	respBody, err := c.doRequest(ctx, http.MethodGet, path, nil)
	if err != nil {
		return nil, err
	}

	var response struct {
		Data []WorkspaceMember `json:"data"`
	}
	if err := json.Unmarshal(respBody, &response); err != nil {
		return nil, fmt.Errorf("error unmarshaling response: %w", err)
	}

	// Normalize all members
	for i := range response.Data {
		normalizeWorkspaceMember(&response.Data[i])
	}

	return response.Data, nil
}

// UpdateWorkspaceMemberRequest represents the request to update a workspace member
type UpdateWorkspaceMemberRequest struct {
	Role string `json:"role"`
}

// UpdateWorkspaceMember updates a workspace member's role
func (c *Client) UpdateWorkspaceMember(ctx context.Context, workspaceID, userID string, req UpdateWorkspaceMemberRequest) (*WorkspaceMember, error) {
	path := fmt.Sprintf("/admin/workspaces/%s/users/%s", workspaceID, userID)
	_, err := c.doRequest(ctx, http.MethodPut, path, req)
	if err != nil {
		return nil, err
	}

	// Fetch updated member details
	member, err := c.GetWorkspaceMember(ctx, workspaceID, userID)
	if err != nil {
		return nil, fmt.Errorf("role updated but failed to retrieve details: %w", err)
	}

	return member, nil
}

// RemoveWorkspaceMember removes a member from a workspace
func (c *Client) RemoveWorkspaceMember(ctx context.Context, workspaceID, userID string) error {
	path := fmt.Sprintf("/admin/workspaces/%s/users/%s", workspaceID, userID)
	_, err := c.doRequest(ctx, http.MethodDelete, path, nil)
	return err
}

// UserInvite represents a user invitation
type UserInvite struct {
	ID         string                   `json:"id"`
	Email      string                   `json:"email"`
	Role       string                   `json:"role"`
	Status     string                   `json:"status"`
	Workspaces []WorkspaceInviteDetails `json:"workspaces,omitempty"`
	CreatedAt  time.Time                `json:"created_at"`
	ExpiresAt  time.Time                `json:"expires_at"`
}

// WorkspaceInviteDetails represents workspace details in an invitation
type WorkspaceInviteDetails struct {
	ID   string `json:"id"`
	Role string `json:"role"`
}

// CreateUserInviteRequest represents the request to invite a user
type CreateUserInviteRequest struct {
	Email                  string                   `json:"email"`
	Role                   string                   `json:"role"`
	Workspaces             []WorkspaceInviteDetails `json:"workspaces,omitempty"`
	WorkspaceAPIKeyDetails *APIKeyDetails           `json:"workspace_api_key_details,omitempty"`
}

// APIKeyDetails represents API key configuration for user invites
type APIKeyDetails struct {
	Scopes []string `json:"scopes"`
}

// InviteUser sends an invitation to a user
func (c *Client) InviteUser(ctx context.Context, req CreateUserInviteRequest) (*UserInvite, error) {
	respBody, err := c.doRequest(ctx, http.MethodPost, "/admin/users/invites", req)
	if err != nil {
		return nil, err
	}

	var invite UserInvite
	if err := json.Unmarshal(respBody, &invite); err != nil {
		return nil, fmt.Errorf("error unmarshaling response: %w", err)
	}

	return &invite, nil
}

// GetUserInvite retrieves a user invitation by ID
func (c *Client) GetUserInvite(ctx context.Context, id string) (*UserInvite, error) {
	respBody, err := c.doRequest(ctx, http.MethodGet, "/admin/users/invites/"+id, nil)
	if err != nil {
		return nil, err
	}

	var invite UserInvite
	if err := json.Unmarshal(respBody, &invite); err != nil {
		return nil, fmt.Errorf("error unmarshaling response: %w", err)
	}

	return &invite, nil
}

// ListUserInvites retrieves all user invitations
func (c *Client) ListUserInvites(ctx context.Context) ([]UserInvite, error) {
	respBody, err := c.doRequest(ctx, http.MethodGet, "/admin/users/invites", nil)
	if err != nil {
		return nil, err
	}

	var response struct {
		Data []UserInvite `json:"data"`
	}
	if err := json.Unmarshal(respBody, &response); err != nil {
		return nil, fmt.Errorf("error unmarshaling response: %w", err)
	}

	return response.Data, nil
}

// DeleteUserInvite deletes a user invitation
func (c *Client) DeleteUserInvite(ctx context.Context, id string) error {
	_, err := c.doRequest(ctx, http.MethodDelete, "/admin/users/invites/"+id, nil)
	return err
}

// SecretMapping describes a dynamic credential resolution directive that tells
// Portkey to read a secret from a configured portkey_secret_reference at
// request time instead of from the integration's stored config.
//
// TargetField is the destination field on the integration:
//   - "key" (populates the integration's provider API key), or
//   - "configurations.<field>" (e.g. "configurations.aws_secret_access_key").
//
// SecretReferenceID is a UUID or slug of a Portkey secret reference that must
// belong to the same organisation and be accessible by the workspace.
//
// SecretKey optionally overrides the secret_key defined on the referenced
// secret reference (used to pick a specific field out of a multi-value
// secret payload).
//
// ValueFormat controls how the resolved secret is interpreted before being
// injected into TargetField. Accepted values are "string" (default; leave the
// value as-is) or "json" (parse a JSON-encoded string payload into an object).
// "json" is required for object-valued target fields such as
// configurations.vertex_service_account_json when the secret store returns
// the value as a JSON-encoded string.
type SecretMapping struct {
	TargetField       string  `json:"target_field"`
	SecretReferenceID string  `json:"secret_reference_id"`
	SecretKey         *string `json:"secret_key,omitempty"`
	ValueFormat       *string `json:"value_format,omitempty"`
}

// Integration represents a Portkey integration (connection to an AI provider)
type Integration struct {
	ID             string                 `json:"id"`
	Slug           string                 `json:"slug"`
	Name           string                 `json:"name"`
	AIProviderID   string                 `json:"ai_provider_id"`
	Description    string                 `json:"description,omitempty"`
	Status         string                 `json:"status"`
	MaskedKey      string                 `json:"masked_key,omitempty"`
	Configurations map[string]interface{} `json:"configurations,omitempty"`
	CreatedAt      time.Time              `json:"created_at"`
	UpdatedAt      time.Time              `json:"last_updated_at"`
	Type           string                 `json:"type,omitempty"`
	WorkspaceID    string                 `json:"workspace_id,omitempty"`
	SecretMappings []SecretMapping        `json:"secret_mappings,omitempty"`
}

// CreateIntegrationRequest represents the request to create an integration.
//
// SecretMappings is a pointer-to-slice so that callers can distinguish three
// states on the wire: (a) omit the field entirely (nil pointer → omitempty),
// (b) send an explicit empty array to clear all mappings (&[]{}), or (c) send
// a concrete list of mappings.
type CreateIntegrationRequest struct {
	Name           string                 `json:"name"`
	Slug           string                 `json:"slug,omitempty"`
	AIProviderID   string                 `json:"ai_provider_id"`
	Key            string                 `json:"key,omitempty"`
	Description    string                 `json:"description,omitempty"`
	Configurations map[string]interface{} `json:"configurations,omitempty"`
	WorkspaceID    string                 `json:"workspace_id,omitempty"`
	SecretMappings *[]SecretMapping       `json:"secret_mappings,omitempty"`
}

// UpdateIntegrationRequest represents the request to update an integration.
// See CreateIntegrationRequest for the SecretMappings pointer semantics.
type UpdateIntegrationRequest struct {
	Name           string                 `json:"name,omitempty"`
	Key            string                 `json:"key,omitempty"`
	Description    string                 `json:"description,omitempty"`
	Configurations map[string]interface{} `json:"configurations,omitempty"`
	SecretMappings *[]SecretMapping       `json:"secret_mappings,omitempty"`
}

// CreateIntegrationResponse represents the response from creating an integration
type CreateIntegrationResponse struct {
	ID   string `json:"id"`
	Slug string `json:"slug"`
}

// CreateIntegration creates a new integration
func (c *Client) CreateIntegration(ctx context.Context, req CreateIntegrationRequest) (*CreateIntegrationResponse, error) {
	// The workspace is in the body, so Prisma AIRS needs it on the scope to pick
	// the workspace-level API over the organisation-level one.
	ctx = WithScope(ctx, Scope{WorkspaceID: req.WorkspaceID})
	respBody, err := c.doRequest(ctx, http.MethodPost, "/integrations", req)
	if err != nil {
		return nil, err
	}

	var response CreateIntegrationResponse
	if err := json.Unmarshal(respBody, &response); err != nil {
		return nil, fmt.Errorf("error unmarshaling response: %w", err)
	}

	return &response, nil
}

// GetIntegration retrieves an integration by slug
func (c *Client) GetIntegration(ctx context.Context, slug string) (*Integration, error) {
	respBody, err := c.doRequest(ctx, http.MethodGet, "/integrations/"+slug, nil)
	if err != nil {
		return nil, err
	}

	var integration Integration
	if err := json.Unmarshal(respBody, &integration); err != nil {
		return nil, fmt.Errorf("error unmarshaling response: %w", err)
	}

	return &integration, nil
}

// ListIntegrations retrieves all integrations
func (c *Client) ListIntegrations(ctx context.Context) ([]Integration, error) {
	// The API returns at most one page (100 by default) per request and reports
	// the overall total, so follow pages until everything has been collected.
	const pageSize = 100
	const maxPages = 1000 // guard against a server that never reports an end

	var all []Integration
	var firstOfPrevious string
	for page := 0; page < maxPages; page++ {
		respBody, err := c.doRequest(ctx, http.MethodGet,
			fmt.Sprintf("/integrations?page_size=%d&current_page=%d", pageSize, page), nil)
		if err != nil {
			return nil, err
		}

		var response struct {
			Total *int          `json:"total"`
			Data  []Integration `json:"data"`
		}
		if err := json.Unmarshal(respBody, &response); err != nil {
			return nil, fmt.Errorf("error unmarshaling response: %w", err)
		}

		// A server that ignores current_page answers every request with the same
		// page; stop rather than collect it a thousand times over.
		if page > 0 && len(response.Data) > 0 && response.Data[0].ID == firstOfPrevious {
			return nil, fmt.Errorf("listing integrations: the server returned the same page twice (page %d); it may not support pagination", page)
		}
		if len(response.Data) > 0 {
			firstOfPrevious = response.Data[0].ID
		}

		all = append(all, response.Data...)
		if len(response.Data) < pageSize || (response.Total != nil && len(all) >= *response.Total) {
			return all, nil
		}
	}
	return nil, fmt.Errorf("listing integrations did not finish after %d pages", maxPages)
}

// UpdateIntegration updates an integration
func (c *Client) UpdateIntegration(ctx context.Context, slug string, req UpdateIntegrationRequest) (*Integration, error) {
	_, err := c.doRequest(ctx, http.MethodPut, "/integrations/"+slug, req)
	if err != nil {
		return nil, err
	}

	// Fetch updated integration details
	return c.GetIntegration(ctx, slug)
}

// DeleteIntegration deletes an integration
func (c *Client) DeleteIntegration(ctx context.Context, slug string) error {
	_, err := c.doRequest(ctx, http.MethodDelete, "/integrations/"+slug, nil)
	return err
}

// APIKeyDefaults represents the defaults configuration for an API key (used in Create requests).
type APIKeyDefaults struct {
	Metadata            map[string]string `json:"metadata,omitempty"`
	ConfigID            string            `json:"config_id,omitempty"`
	AllowConfigOverride *bool             `json:"allow_config_override,omitempty"`
}

// UpdateAPIKeyDefaults represents the defaults in an Update (PUT) request.
// ConfigID uses json.RawMessage for three-state semantics:
//   - nil:              field omitted → no change to the existing binding
//   - client.JSONNull:  sends "config_id": null → removes the pinned config
//   - marshaled string: sends the new config UUID
type UpdateAPIKeyDefaults struct {
	ConfigID            json.RawMessage   `json:"config_id,omitempty"`
	AllowConfigOverride *bool             `json:"allow_config_override,omitempty"`
	Metadata            map[string]string `json:"metadata,omitempty"`
}

// APIKey represents a Portkey API key
type APIKey struct {
	ID             string          `json:"id"`
	Key            string          `json:"key,omitempty"` // Only returned on creation
	Name           string          `json:"name"`
	Description    string          `json:"description,omitempty"`
	Type           string          `json:"type"` // organisation-service, workspace-service, workspace-user
	OrganisationID string          `json:"organisation_id"`
	WorkspaceID    string          `json:"workspace_id,omitempty"`
	UserID         string          `json:"user_id,omitempty"`
	Status         string          `json:"status"`
	CreationMode   string          `json:"creation_mode,omitempty"`
	RateLimits     []RateLimit     `json:"rate_limits,omitempty"`
	UsageLimits    *UsageLimits    `json:"usage_limits,omitempty"`
	Scopes         []string        `json:"scopes,omitempty"`
	Defaults       *APIKeyDefaults `json:"defaults,omitempty"`
	AlertEmails    []string        `json:"alert_emails,omitempty"`
	// AllowConfigOverride is returned as a top-level integer by the API (null/0/1),
	// separate from the Defaults struct which is used only for write operations.
	AllowConfigOverride *int            `json:"allow_config_override"`
	ExpiresAt           *time.Time      `json:"expires_at,omitempty"`
	LastResetAt         *time.Time      `json:"last_reset_at,omitempty"`
	RotationPolicy      *RotationPolicy `json:"rotation_policy,omitempty"`
	CreatedAt           time.Time       `json:"created_at"`
	UpdatedAt           time.Time       `json:"last_updated_at"`
}

// RateLimit represents a rate limit configuration
type RateLimit struct {
	Type  string `json:"type"` // requests
	Unit  string `json:"unit"` // rpm, rpd
	Value int    `json:"value"`
}

// UsageLimits represents usage limit configuration for API keys.
// CreditLimit and AlertThreshold use float64 because the API spec defines them
// as "number/float" — this avoids JSON unmarshal failures when the API returns
// values like 10.0 (a float JSON literal that cannot be decoded into *int).
type UsageLimits struct {
	Type              string   `json:"type,omitempty"` // "tokens" or "cost"
	CreditLimit       *float64 `json:"credit_limit,omitempty"`
	AlertThreshold    *float64 `json:"alert_threshold,omitempty"`
	PeriodicReset     string   `json:"periodic_reset,omitempty"`      // "monthly" or "weekly"
	PeriodicResetDays *int     `json:"periodic_reset_days,omitempty"` // 1–365, alternative to PeriodicReset
	NextUsageResetAt  string   `json:"next_usage_reset_at,omitempty"` // ISO8601 datetime
}

// RotationPolicy configures automatic API key rotation.
type RotationPolicy struct {
	RotationPeriod        string `json:"rotation_period,omitempty"`          // "weekly" or "monthly"
	NextRotationAt        string `json:"next_rotation_at,omitempty"`         // ISO8601 datetime
	KeyTransitionPeriodMs *int   `json:"key_transition_period_ms,omitempty"` // minimum 1800000 (30 min)
}

// CreateAPIKeyRequest represents the request to create an API key
type CreateAPIKeyRequest struct {
	Name           string          `json:"name"`
	Description    string          `json:"description,omitempty"`
	WorkspaceID    string          `json:"workspace_id,omitempty"`
	UserID         string          `json:"user_id,omitempty"` // Required for user sub-type
	RateLimits     []RateLimit     `json:"rate_limits,omitempty"`
	UsageLimits    *UsageLimits    `json:"usage_limits,omitempty"`
	Scopes         []string        `json:"scopes,omitempty"`
	Defaults       *APIKeyDefaults `json:"defaults,omitempty"`
	AlertEmails    []string        `json:"alert_emails,omitempty"`
	ExpiresAt      string          `json:"expires_at,omitempty"`
	RotationPolicy *RotationPolicy `json:"rotation_policy,omitempty"`
}

// CreateAPIKeyResponse represents the response from creating an API key
type CreateAPIKeyResponse struct {
	ID     string `json:"id"`
	Key    string `json:"key"`
	Object string `json:"object"`
}

// UpdateAPIKeyRequest represents the request to update an API key.
// All fields are optional — only send what you want to change.
//
// Fields using json.RawMessage support three-state semantics:
//   - nil:             field omitted from JSON → no change to existing value
//   - client.JSONNull: sends "field": null    → clears/removes the value
//   - marshaled JSON:  sends the new value
type UpdateAPIKeyRequest struct {
	Name        string                `json:"name,omitempty"`
	Description string                `json:"description,omitempty"`
	RateLimits  json.RawMessage       `json:"rate_limits,omitempty"`
	UsageLimits json.RawMessage       `json:"usage_limits,omitempty"`
	Scopes      []string              `json:"scopes,omitempty"`
	Defaults    *UpdateAPIKeyDefaults `json:"defaults,omitempty"`
	// AlertEmails is three-state: nil = no change, JSONNull = clear all emails, array = set new list.
	AlertEmails json.RawMessage `json:"alert_emails,omitempty"`
	// ExpiresAt is three-state: nil = no change, JSONNull = clear expiry, string = set new expiry.
	ExpiresAt json.RawMessage `json:"expires_at,omitempty"`
	// ResetUsage triggers a usage counter reset when true. Not persisted by the API.
	ResetUsage     *bool           `json:"reset_usage,omitempty"`
	RotationPolicy *RotationPolicy `json:"rotation_policy,omitempty"`
}

// CreateAPIKey creates a new API key
// keyType: "organisation" or "workspace"
// subType: "service" or "user"
func (c *Client) CreateAPIKey(ctx context.Context, keyType, subType string, req CreateAPIKeyRequest) (*CreateAPIKeyResponse, error) {
	path := fmt.Sprintf("/api-keys/%s/%s", keyType, subType)
	respBody, err := c.doRequest(ctx, http.MethodPost, path, req)
	if err != nil {
		return nil, err
	}

	var response CreateAPIKeyResponse
	if err := json.Unmarshal(respBody, &response); err != nil {
		return nil, fmt.Errorf("error unmarshaling response: %w", err)
	}

	return &response, nil
}

// GetAPIKey retrieves an API key by ID
func (c *Client) GetAPIKey(ctx context.Context, id string) (*APIKey, error) {
	respBody, err := c.doRequest(ctx, http.MethodGet, "/api-keys/"+id, nil)
	if err != nil {
		return nil, err
	}

	var apiKey APIKey
	if err := json.Unmarshal(respBody, &apiKey); err != nil {
		return nil, fmt.Errorf("error unmarshaling response: %w", err)
	}

	return &apiKey, nil
}

// ListAPIKeys retrieves all API keys
func (c *Client) ListAPIKeys(ctx context.Context, workspaceID string) ([]APIKey, error) {
	if c.Mode == ModeAIRS {
		if workspaceID == "" {
			return nil, fmt.Errorf("workspace_id is required to list API keys with Prisma AIRS")
		}
		// AIRS lists service and user keys on separate endpoints.
		var all []APIKey
		for _, sub := range []string{"service", "user"} {
			keys, err := c.listAPIKeys(WithScope(ctx, Scope{APIKeySubType: sub}), workspaceID)
			if err != nil {
				return nil, fmt.Errorf("listing %s API keys: %w", sub, err)
			}
			all = append(all, keys...)
		}
		return all, nil
	}
	return c.listAPIKeys(ctx, workspaceID)
}

func (c *Client) listAPIKeys(ctx context.Context, workspaceID string) ([]APIKey, error) {
	path := "/api-keys"
	if workspaceID != "" {
		path = fmt.Sprintf("/api-keys?workspace_id=%s", workspaceID)
	}

	respBody, err := c.doRequest(ctx, http.MethodGet, path, nil)
	if err != nil {
		return nil, err
	}

	var response struct {
		Data []APIKey `json:"data"`
	}
	if err := json.Unmarshal(respBody, &response); err != nil {
		return nil, fmt.Errorf("error unmarshaling response: %w", err)
	}

	return response.Data, nil
}

// UpdateAPIKey updates an API key
func (c *Client) UpdateAPIKey(ctx context.Context, id string, req UpdateAPIKeyRequest) (*APIKey, error) {
	_, err := c.doRequest(ctx, http.MethodPut, "/api-keys/"+id, req)
	if err != nil {
		return nil, err
	}

	// Fetch updated API key details
	return c.GetAPIKey(ctx, id)
}

// DeleteAPIKey deletes an API key
func (c *Client) DeleteAPIKey(ctx context.Context, id string) error {
	_, err := c.doRequest(ctx, http.MethodDelete, "/api-keys/"+id, nil)
	return err
}

// RotateAPIKeyRequest represents the request body for the on-demand rotate
// endpoint (POST /api-keys/{id}/rotate). All fields are optional — when the
// request body is empty, the API uses its default transition period.
type RotateAPIKeyRequest struct {
	// KeyTransitionPeriodMs controls how long the previous key value remains
	// valid after rotation. Per the Portkey API spec the minimum is 1,800,000
	// milliseconds (30 minutes); the API rejects smaller values.
	KeyTransitionPeriodMs *int `json:"key_transition_period_ms,omitempty"`
}

// RotateAPIKeyResponse represents the API response from rotating an API key.
// The response always includes the new key value; KeyTransitionExpiresAt is
// populated when the API has scheduled the cut-off for the previous key.
type RotateAPIKeyResponse struct {
	ID                     string `json:"id"`
	Key                    string `json:"key"`
	KeyTransitionExpiresAt string `json:"key_transition_expires_at,omitempty"`
}

// RotateAPIKey performs an on-demand rotation of the API key identified by id.
// On success the returned RotateAPIKeyResponse contains the new key value;
// the previous key remains valid for the configured transition period.
//
// When req is nil the request body is omitted, letting the API apply its
// default transition period. When KeyTransitionPeriodMs is non-nil it is sent
// in the body and must be at least 1,800,000 (30 minutes) per the API spec.
func (c *Client) RotateAPIKey(ctx context.Context, id string, req *RotateAPIKeyRequest) (*RotateAPIKeyResponse, error) {
	path := fmt.Sprintf("/api-keys/%s/rotate", id)

	var body interface{}
	if req != nil {
		body = req
	}

	respBody, err := c.doRequest(ctx, http.MethodPost, path, body)
	if err != nil {
		return nil, err
	}

	var response RotateAPIKeyResponse
	if err := json.Unmarshal(respBody, &response); err != nil {
		return nil, fmt.Errorf("error unmarshaling response: %w", err)
	}

	return &response, nil
}

// Provider represents a Portkey provider (virtual key)
type Provider struct {
	ID            string                 `json:"id"`
	Slug          string                 `json:"slug"`
	Name          string                 `json:"name"`
	AIProviderID  string                 `json:"ai_provider_name,omitempty"`
	IntegrationID string                 `json:"integration_id,omitempty"`
	WorkspaceID   string                 `json:"workspace_id,omitempty"`
	Status        string                 `json:"status"`
	Note          string                 `json:"note,omitempty"`
	ModelConfig   map[string]interface{} `json:"model_config,omitempty"`
	RateLimits    []RateLimit            `json:"rate_limits,omitempty"`
	UsageLimits   *UsageLimits           `json:"usage_limits,omitempty"`
	CreatedAt     time.Time              `json:"created_at"`
	ExpiresAt     *time.Time             `json:"expires_at,omitempty"`
}

// CreateProviderRequest represents the request to create a provider
type CreateProviderRequest struct {
	Name          string                 `json:"name"`
	Slug          string                 `json:"slug,omitempty"`
	WorkspaceID   string                 `json:"workspace_id"`
	IntegrationID string                 `json:"integration_id"`
	Note          string                 `json:"note,omitempty"`
	ModelConfig   map[string]interface{} `json:"model_config,omitempty"`
	RateLimits    []RateLimit            `json:"rate_limits,omitempty"`
	UsageLimits   *UsageLimits           `json:"usage_limits,omitempty"`
}

// CreateProviderResponse represents the response from creating a provider
type CreateProviderResponse struct {
	ID     string `json:"id"`
	Slug   string `json:"slug"`
	Object string `json:"object"`
}

// UpdateProviderRequest represents the request to update a provider
type UpdateProviderRequest struct {
	Name        string                 `json:"name,omitempty"`
	WorkspaceID string                 `json:"workspace_id"`
	Note        string                 `json:"note,omitempty"`
	ModelConfig map[string]interface{} `json:"model_config,omitempty"`
	RateLimits  []RateLimit            `json:"rate_limits,omitempty"`
	UsageLimits *UsageLimits           `json:"usage_limits,omitempty"`
}

// CreateProvider creates a new provider
func (c *Client) CreateProvider(ctx context.Context, req CreateProviderRequest) (*CreateProviderResponse, error) {
	respBody, err := c.doRequest(ctx, http.MethodPost, "/providers", req)
	if err != nil {
		return nil, err
	}

	var response CreateProviderResponse
	if err := json.Unmarshal(respBody, &response); err != nil {
		return nil, fmt.Errorf("error unmarshaling response: %w", err)
	}

	return &response, nil
}

// GetProvider retrieves a provider by ID
func (c *Client) GetProvider(ctx context.Context, id, workspaceID string) (*Provider, error) {
	path := fmt.Sprintf("/providers/%s?workspace_id=%s", id, workspaceID)
	respBody, err := c.doRequest(ctx, http.MethodGet, path, nil)
	if err != nil {
		return nil, err
	}

	var provider Provider
	if err := json.Unmarshal(respBody, &provider); err != nil {
		return nil, fmt.Errorf("error unmarshaling response: %w", err)
	}

	return &provider, nil
}

// ListProviders retrieves all providers for a workspace
func (c *Client) ListProviders(ctx context.Context, workspaceID string) ([]Provider, error) {
	path := "/providers"
	if workspaceID != "" {
		path = fmt.Sprintf("/providers?workspace_id=%s", workspaceID)
	}

	respBody, err := c.doRequest(ctx, http.MethodGet, path, nil)
	if err != nil {
		return nil, err
	}

	var response struct {
		Data []Provider `json:"data"`
	}
	if err := json.Unmarshal(respBody, &response); err != nil {
		return nil, fmt.Errorf("error unmarshaling response: %w", err)
	}

	return response.Data, nil
}

// ListAllProviders fetches all providers (virtual keys) for a workspace by
// paginating through all pages. While the API returns all results when
// pagination params are omitted, using explicit pagination is more resilient
// to future backend changes.
func (c *Client) ListAllProviders(ctx context.Context, workspaceID string) ([]Provider, error) {
	const pageSize = 50
	var all []Provider

	for page := 0; ; page++ {
		params := []string{
			fmt.Sprintf("current_page=%d", page),
			fmt.Sprintf("page_size=%d", pageSize),
		}
		if workspaceID != "" {
			params = append(params, "workspace_id="+workspaceID)
		}
		path := "/providers?" + strings.Join(params, "&")

		respBody, err := c.doRequest(ctx, http.MethodGet, path, nil)
		if err != nil {
			return nil, err
		}

		var response struct {
			Data       []Provider `json:"data"`
			TotalCount int        `json:"total_count"`
		}
		if err := json.Unmarshal(respBody, &response); err != nil {
			return nil, fmt.Errorf("error unmarshaling response: %w", err)
		}

		all = append(all, response.Data...)

		if len(all) >= response.TotalCount || len(response.Data) < pageSize {
			break
		}
	}

	return all, nil
}

// UpdateProvider updates a provider
func (c *Client) UpdateProvider(ctx context.Context, id string, req UpdateProviderRequest) (*Provider, error) {
	_, err := c.doRequest(ctx, http.MethodPut, "/providers/"+id, req)
	if err != nil {
		return nil, err
	}

	// Fetch updated provider details
	return c.GetProvider(ctx, id, req.WorkspaceID)
}

// DeleteProvider deletes a provider
func (c *Client) DeleteProvider(ctx context.Context, id, workspaceID string) error {
	path := fmt.Sprintf("/providers/%s?workspace_id=%s", id, workspaceID)
	_, err := c.doRequest(ctx, http.MethodDelete, path, nil)
	return err
}

// Config represents a Portkey config
type Config struct {
	ID             string                 `json:"id"`
	Slug           string                 `json:"slug"`
	Name           string                 `json:"name"`
	Config         map[string]interface{} `json:"-"` // Parsed config map
	ConfigRaw      string                 `json:"-"` // Raw config string
	WorkspaceID    string                 `json:"workspace_id"`
	OrganisationID string                 `json:"organisation_id"`
	IsDefault      int                    `json:"is_default"`
	Status         string                 `json:"status"`
	OwnerID        string                 `json:"owner_id,omitempty"`
	UpdatedBy      string                 `json:"updated_by,omitempty"`
	Format         string                 `json:"format,omitempty"`
	Type           string                 `json:"type,omitempty"`
	VersionID      string                 `json:"version_id,omitempty"`
	CreatedAt      time.Time              `json:"created_at"`
	UpdatedAt      time.Time              `json:"last_updated_at"`
}

// CreateConfigRequest represents the request to create a config.
//
// Note: is_default is deliberately absent. The Portkey /configs endpoint
// silently drops the field on both POST and PUT, and prior to its
// removal this struct carried it as `json:"isDefault"` — serialising a
// value the API discarded, then reading back `is_default: 0` and
// tripping the plugin-framework's post-apply consistency check as
// "produced an unexpected new value: .is_default: was cty.True, but now
// cty.False". Keeping the field out of the struct is what makes that
// regression class impossible to reintroduce.
type CreateConfigRequest struct {
	Name        string                 `json:"name"`
	Config      map[string]interface{} `json:"config"`
	WorkspaceID string                 `json:"workspace_id,omitempty"`
}

// CreateConfigResponse represents the response from creating a config
type CreateConfigResponse struct {
	ID        string `json:"id"`
	Slug      string `json:"slug"`
	VersionID string `json:"version_id"`
}

// UpdateConfigRequest represents the request to update a config
type UpdateConfigRequest struct {
	Name   string                 `json:"name,omitempty"`
	Config map[string]interface{} `json:"config,omitempty"`
	Status string                 `json:"status,omitempty"`
}

// UpdateConfigResponse represents the response from updating a config
type UpdateConfigResponse struct {
	VersionID string `json:"version_id"`
}

// CreateConfig creates a new config
func (c *Client) CreateConfig(ctx context.Context, req CreateConfigRequest) (*CreateConfigResponse, error) {
	respBody, err := c.doRequest(ctx, http.MethodPost, "/configs", req)
	if err != nil {
		return nil, err
	}

	var response CreateConfigResponse
	if err := json.Unmarshal(respBody, &response); err != nil {
		return nil, fmt.Errorf("error unmarshaling response: %w", err)
	}

	return &response, nil
}

// configAPIResponse is used for unmarshaling API responses with flexible config field
type configAPIResponse struct {
	ID             string      `json:"id"`
	Slug           string      `json:"slug"`
	Name           string      `json:"name"`
	Config         interface{} `json:"config"` // Can be string or object
	WorkspaceID    string      `json:"workspace_id"`
	OrganisationID string      `json:"organisation_id"`
	IsDefault      int         `json:"is_default"`
	Status         string      `json:"status"`
	OwnerID        string      `json:"owner_id,omitempty"`
	UpdatedBy      string      `json:"updated_by,omitempty"`
	Format         string      `json:"format,omitempty"`
	Type           string      `json:"type,omitempty"`
	VersionID      string      `json:"version_id,omitempty"`
	CreatedAt      time.Time   `json:"created_at"`
	UpdatedAt      time.Time   `json:"last_updated_at"`
}

// GetConfig retrieves a config by slug
func (c *Client) GetConfig(ctx context.Context, slug string) (*Config, error) {
	respBody, err := c.doRequest(ctx, http.MethodGet, "/configs/"+slug, nil)
	if err != nil {
		return nil, err
	}

	var apiResp configAPIResponse
	if err := json.Unmarshal(respBody, &apiResp); err != nil {
		return nil, fmt.Errorf("error unmarshaling response: %w", err)
	}

	config := &Config{
		ID:             apiResp.ID,
		Slug:           apiResp.Slug,
		Name:           apiResp.Name,
		WorkspaceID:    apiResp.WorkspaceID,
		OrganisationID: apiResp.OrganisationID,
		IsDefault:      apiResp.IsDefault,
		Status:         apiResp.Status,
		OwnerID:        apiResp.OwnerID,
		UpdatedBy:      apiResp.UpdatedBy,
		Format:         apiResp.Format,
		Type:           apiResp.Type,
		VersionID:      apiResp.VersionID,
		CreatedAt:      apiResp.CreatedAt,
		UpdatedAt:      apiResp.UpdatedAt,
	}

	// Handle config field which can be a string (JSON) or object
	switch v := apiResp.Config.(type) {
	case string:
		config.ConfigRaw = v
		// Parse string to map
		var configMap map[string]interface{}
		if err := json.Unmarshal([]byte(v), &configMap); err == nil {
			config.Config = configMap
		}
	case map[string]interface{}:
		config.Config = v
		// Convert to string
		if configBytes, err := json.Marshal(v); err == nil {
			config.ConfigRaw = string(configBytes)
		}
	}

	return config, nil
}

// ListConfigs retrieves all configs. Not paginated: the /configs endpoint
// ignores page_size and always returns the full set in a single response.
func (c *Client) ListConfigs(ctx context.Context, workspaceID string) ([]Config, error) {
	path := "/configs"
	if workspaceID != "" {
		path = fmt.Sprintf("/configs?workspace_id=%s", workspaceID)
	}

	respBody, err := c.doRequest(ctx, http.MethodGet, path, nil)
	if err != nil {
		return nil, err
	}

	var response struct {
		Data []Config `json:"data"`
	}
	if err := json.Unmarshal(respBody, &response); err != nil {
		return nil, fmt.Errorf("error unmarshaling response: %w", err)
	}

	return response.Data, nil
}

// UpdateConfig updates a config
func (c *Client) UpdateConfig(ctx context.Context, slug string, req UpdateConfigRequest) (*UpdateConfigResponse, error) {
	respBody, err := c.doRequest(ctx, http.MethodPut, "/configs/"+slug, req)
	if err != nil {
		return nil, err
	}

	var response UpdateConfigResponse
	if err := json.Unmarshal(respBody, &response); err != nil {
		return nil, fmt.Errorf("error unmarshaling response: %w", err)
	}

	return &response, nil
}

// DeleteConfig deletes a config
func (c *Client) DeleteConfig(ctx context.Context, slug string) error {
	_, err := c.doRequest(ctx, http.MethodDelete, "/configs/"+slug, nil)
	return err
}

// Prompt represents a Portkey prompt
type Prompt struct {
	ID                       string                 `json:"id"`
	Slug                     string                 `json:"slug"`
	Name                     string                 `json:"name"`
	CollectionID             string                 `json:"collection_id"`
	String                   string                 `json:"string"`
	Parameters               map[string]interface{} `json:"parameters,omitempty"`
	Model                    string                 `json:"model,omitempty"`
	VirtualKey               string                 `json:"virtual_key,omitempty"`
	Functions                []interface{}          `json:"functions,omitempty"`
	Tools                    []interface{}          `json:"tools,omitempty"`
	ToolChoice               interface{}            `json:"tool_choice,omitempty"`
	TemplateMetadata         map[string]interface{} `json:"template_metadata,omitempty"`
	IsRawTemplate            int                    `json:"is_raw_template"`
	PromptVersion            int                    `json:"prompt_version"`
	PromptVersionID          string                 `json:"prompt_version_id,omitempty"`
	PromptVersionStatus      string                 `json:"prompt_version_status,omitempty"`
	PromptVersionDescription string                 `json:"prompt_version_description,omitempty"`
	Status                   string                 `json:"status"`
	CreatedAt                time.Time              `json:"created_at"`
	UpdatedAt                time.Time              `json:"last_updated_at"`
}

// CreatePromptRequest represents the request to create a prompt
type CreatePromptRequest struct {
	Name               string                 `json:"name"`
	CollectionID       string                 `json:"collection_id"`
	String             string                 `json:"string"`
	Parameters         map[string]interface{} `json:"parameters"`
	Model              string                 `json:"model,omitempty"`
	VirtualKey         string                 `json:"virtual_key"`
	VersionDescription string                 `json:"version_description,omitempty"`
	TemplateMetadata   map[string]interface{} `json:"template_metadata,omitempty"`
}

// CreatePromptResponse represents the response from creating a prompt
type CreatePromptResponse struct {
	ID        string `json:"id"`
	Slug      string `json:"slug"`
	VersionID string `json:"version_id"`
}

// UpdatePromptRequest represents the request to update a prompt.
// Note: parameters, model, virtual_key, and is_raw_template use non-omitempty
// tags or pointer types to ensure they're included in version-creating updates.
// The API requires these fields when creating a new version.
type UpdatePromptRequest struct {
	Name               string                 `json:"name,omitempty"`
	CollectionID       string                 `json:"collection_id,omitempty"`
	String             string                 `json:"string,omitempty"`
	Parameters         map[string]interface{} `json:"parameters"`
	Model              string                 `json:"model,omitempty"`
	VirtualKey         string                 `json:"virtual_key,omitempty"`
	VersionDescription string                 `json:"version_description,omitempty"`
	TemplateMetadata   map[string]interface{} `json:"template_metadata,omitempty"`
	IsRawTemplate      *int                   `json:"is_raw_template,omitempty"`
}

// UpdatePromptResponse represents the response from updating a prompt
type UpdatePromptResponse struct {
	ID              string `json:"id,omitempty"`
	Slug            string `json:"slug,omitempty"`
	PromptVersionID string `json:"prompt_version_id,omitempty"`
}

// CreatePrompt creates a new prompt
func (c *Client) CreatePrompt(ctx context.Context, req CreatePromptRequest) (*CreatePromptResponse, error) {
	respBody, err := c.doRequest(ctx, http.MethodPost, "/prompts", req)
	if err != nil {
		return nil, err
	}

	var response CreatePromptResponse
	if err := json.Unmarshal(respBody, &response); err != nil {
		return nil, fmt.Errorf("error unmarshaling response: %w", err)
	}

	return &response, nil
}

// GetPrompt retrieves a prompt by slug or ID
func (c *Client) GetPrompt(ctx context.Context, slugOrID string, version string) (*Prompt, error) {
	path := "/prompts/" + slugOrID
	if version != "" {
		path += "?version=" + version
	}

	respBody, err := c.doRequest(ctx, http.MethodGet, path, nil)
	if err != nil {
		return nil, err
	}

	var prompt Prompt
	if err := json.Unmarshal(respBody, &prompt); err != nil {
		return nil, fmt.Errorf("error unmarshaling response: %w", err)
	}

	return &prompt, nil
}

// ListPrompts retrieves all prompts
func (c *Client) ListPrompts(ctx context.Context, workspaceID, collectionID string) ([]Prompt, error) {
	path := "/prompts"
	params := []string{}
	if workspaceID != "" {
		params = append(params, "workspace_id="+workspaceID)
	}
	if collectionID != "" {
		params = append(params, "collection_id="+collectionID)
	}
	if len(params) > 0 {
		path += "?" + strings.Join(params, "&")
	}

	respBody, err := c.doRequest(ctx, http.MethodGet, path, nil)
	if err != nil {
		return nil, err
	}

	var response struct {
		Data []Prompt `json:"data"`
	}
	if err := json.Unmarshal(respBody, &response); err != nil {
		return nil, fmt.Errorf("error unmarshaling response: %w", err)
	}

	return response.Data, nil
}

// ListAllPrompts fetches all prompts for a workspace by paginating through
// all pages. While the API returns all results when pagination params are
// omitted, using explicit pagination is more resilient to future backend
// changes.
func (c *Client) ListAllPrompts(ctx context.Context, workspaceID string) ([]Prompt, error) {
	const pageSize = 100
	var all []Prompt

	for page := 0; ; page++ {
		params := []string{
			fmt.Sprintf("current_page=%d", page),
			fmt.Sprintf("page_size=%d", pageSize),
		}
		if workspaceID != "" {
			params = append(params, "workspace_id="+workspaceID)
		}
		path := "/prompts?" + strings.Join(params, "&")

		respBody, err := c.doRequest(ctx, http.MethodGet, path, nil)
		if err != nil {
			return nil, err
		}

		var response struct {
			Data  []Prompt `json:"data"`
			Total int      `json:"total"`
		}
		if err := json.Unmarshal(respBody, &response); err != nil {
			return nil, fmt.Errorf("error unmarshaling response: %w", err)
		}

		all = append(all, response.Data...)

		if len(all) >= response.Total || len(response.Data) < pageSize {
			break
		}
	}

	return all, nil
}

// UpdatePrompt updates a prompt
func (c *Client) UpdatePrompt(ctx context.Context, slugOrID string, req UpdatePromptRequest) (*UpdatePromptResponse, error) {
	respBody, err := c.doRequest(ctx, http.MethodPut, "/prompts/"+slugOrID, req)
	if err != nil {
		return nil, err
	}

	var response UpdatePromptResponse
	if err := json.Unmarshal(respBody, &response); err != nil {
		// Name-only updates return empty JSON {}
		return &UpdatePromptResponse{}, nil
	}

	return &response, nil
}

// PromptVersionListEntry represents a single version in the versions list response.
type PromptVersionListEntry struct {
	ID            string `json:"id"` // prompt_version_id
	PromptVersion int    `json:"prompt_version"`
}

// ListPromptVersions lists all versions of a prompt, sorted newest-first.
func (c *Client) ListPromptVersions(ctx context.Context, slugOrID string) ([]PromptVersionListEntry, error) {
	respBody, err := c.doRequest(ctx, http.MethodGet, "/prompts/"+slugOrID+"/versions", nil)
	if err != nil {
		return nil, err
	}

	var response struct {
		Data []PromptVersionListEntry `json:"data"`
	}
	if err := json.Unmarshal(respBody, &response); err != nil {
		return nil, fmt.Errorf("error unmarshaling versions response: %w", err)
	}

	return response.Data, nil
}

// MakePromptVersionDefault makes a specific version the default
func (c *Client) MakePromptVersionDefault(ctx context.Context, slugOrID string, version int) error {
	req := map[string]int{"version": version}
	_, err := c.doRequest(ctx, http.MethodPut, "/prompts/"+slugOrID+"/makeDefault", req)
	return err
}

// DeletePrompt deletes a prompt
func (c *Client) DeletePrompt(ctx context.Context, slugOrID string) error {
	_, err := c.doRequest(ctx, http.MethodDelete, "/prompts/"+slugOrID, nil)
	return err
}

// PromptPartial represents a Portkey prompt partial
type PromptPartial struct {
	ID                         string    `json:"id"`
	Slug                       string    `json:"slug"`
	Name                       string    `json:"name"`
	String                     string    `json:"string"`
	Status                     string    `json:"status"`
	Version                    int       `json:"version"`
	PromptPartialVersionID     string    `json:"prompt_partial_version_id,omitempty"`
	PromptPartialVersionStatus string    `json:"prompt_partial_version_status,omitempty"`
	VersionDescription         string    `json:"version_description,omitempty"`
	CollectionID               string    `json:"collection_id,omitempty"`
	CreatedAt                  time.Time `json:"created_at"`
	UpdatedAt                  time.Time `json:"last_updated_at"`
}

// CreatePromptPartialRequest represents the request to create a prompt partial
type CreatePromptPartialRequest struct {
	Name               string `json:"name"`
	String             string `json:"string"`
	WorkspaceID        string `json:"workspace_id,omitempty"`
	VersionDescription string `json:"version_description,omitempty"`
}

// CreatePromptPartialResponse represents the response from creating a prompt partial
type CreatePromptPartialResponse struct {
	ID        string `json:"id"`
	Slug      string `json:"slug"`
	VersionID string `json:"version_id"`
}

// UpdatePromptPartialRequest represents the request to update a prompt partial
type UpdatePromptPartialRequest struct {
	Name               string `json:"name,omitempty"`
	String             string `json:"string,omitempty"`
	VersionDescription string `json:"version_description,omitempty"`
}

// UpdatePromptPartialResponse represents the response from updating a prompt partial
type UpdatePromptPartialResponse struct {
	ID                     string `json:"id,omitempty"`
	Slug                   string `json:"slug,omitempty"`
	PromptPartialVersionID string `json:"prompt_partial_version_id,omitempty"`
}

// CreatePromptPartial creates a new prompt partial
func (c *Client) CreatePromptPartial(ctx context.Context, req CreatePromptPartialRequest) (*CreatePromptPartialResponse, error) {
	respBody, err := c.doRequest(ctx, http.MethodPost, "/prompts/partials", req)
	if err != nil {
		return nil, err
	}

	var response CreatePromptPartialResponse
	if err := json.Unmarshal(respBody, &response); err != nil {
		return nil, fmt.Errorf("error unmarshaling response: %w", err)
	}

	return &response, nil
}

// GetPromptPartial retrieves a prompt partial by slug or ID
func (c *Client) GetPromptPartial(ctx context.Context, slugOrID string, version string) (*PromptPartial, error) {
	path := "/prompts/partials/" + slugOrID
	if version != "" {
		path += "?version=" + version
	}

	respBody, err := c.doRequest(ctx, http.MethodGet, path, nil)
	if err != nil {
		return nil, err
	}

	var partial PromptPartial
	if err := json.Unmarshal(respBody, &partial); err != nil {
		return nil, fmt.Errorf("error unmarshaling response: %w", err)
	}

	return &partial, nil
}

// ListPromptPartials retrieves all prompt partials. Not paginated: the
// /prompts/partials endpoint ignores page_size and always returns the full set.
func (c *Client) ListPromptPartials(ctx context.Context, workspaceID string) ([]PromptPartial, error) {
	path := "/prompts/partials"
	if workspaceID != "" {
		path += "?workspace_id=" + workspaceID
	}

	respBody, err := c.doRequest(ctx, http.MethodGet, path, nil)
	if err != nil {
		return nil, err
	}

	var response struct {
		Data []PromptPartial `json:"data"`
	}
	if err := json.Unmarshal(respBody, &response); err != nil {
		return nil, fmt.Errorf("error unmarshaling response: %w", err)
	}

	return response.Data, nil
}

// UpdatePromptPartial updates a prompt partial
func (c *Client) UpdatePromptPartial(ctx context.Context, slugOrID string, req UpdatePromptPartialRequest) (*UpdatePromptPartialResponse, error) {
	respBody, err := c.doRequest(ctx, http.MethodPut, "/prompts/partials/"+slugOrID, req)
	if err != nil {
		return nil, err
	}

	var response UpdatePromptPartialResponse
	if err := json.Unmarshal(respBody, &response); err != nil {
		// Name-only updates may return empty JSON {}
		return &UpdatePromptPartialResponse{}, nil
	}

	return &response, nil
}

// PromptPartialVersionListEntry represents a single version in the versions list response.
type PromptPartialVersionListEntry struct {
	PromptPartialVersionID string `json:"prompt_partial_version_id"`
	Version                int    `json:"version"`
}

// ListPromptPartialVersions lists all versions of a prompt partial, sorted newest-first.
func (c *Client) ListPromptPartialVersions(ctx context.Context, slugOrID string) ([]PromptPartialVersionListEntry, error) {
	respBody, err := c.doRequest(ctx, http.MethodGet, "/prompts/partials/"+slugOrID+"/versions", nil)
	if err != nil {
		return nil, err
	}

	var response struct {
		Data []PromptPartialVersionListEntry `json:"data"`
	}
	if err := json.Unmarshal(respBody, &response); err != nil {
		return nil, fmt.Errorf("error unmarshaling versions response: %w", err)
	}

	return response.Data, nil
}

// MakePromptPartialVersionDefault makes a specific version the default
func (c *Client) MakePromptPartialVersionDefault(ctx context.Context, slugOrID string, version int) error {
	req := map[string]int{"version": version}
	_, err := c.doRequest(ctx, http.MethodPut, "/prompts/partials/"+slugOrID+"/makeDefault", req)
	return err
}

// DeletePromptPartial deletes a prompt partial
func (c *Client) DeletePromptPartial(ctx context.Context, slugOrID string) error {
	_, err := c.doRequest(ctx, http.MethodDelete, "/prompts/partials/"+slugOrID, nil)
	return err
}

// Guardrail represents a Portkey guardrail
type Guardrail struct {
	ID             string                 `json:"id"`
	Slug           string                 `json:"slug"`
	Name           string                 `json:"name"`
	OrganisationID string                 `json:"organisation_id,omitempty"`
	WorkspaceID    string                 `json:"workspace_id,omitempty"`
	Checks         []GuardrailCheck       `json:"checks"`
	Actions        map[string]interface{} `json:"actions"`
	Status         string                 `json:"status"`
	VersionID      string                 `json:"version_id,omitempty"`
	OwnerID        string                 `json:"owner_id,omitempty"`
	UpdatedBy      string                 `json:"updated_by,omitempty"`
	CreatedAt      time.Time              `json:"created_at"`
	UpdatedAt      time.Time              `json:"last_updated_at"`
}

// GuardrailCheck represents a check in a guardrail
type GuardrailCheck struct {
	ID         string                 `json:"id"`
	IsEnabled  *bool                  `json:"is_enabled,omitempty"`
	Parameters map[string]interface{} `json:"parameters,omitempty"`
}

// CreateGuardrailRequest represents the request to create a guardrail
type CreateGuardrailRequest struct {
	Name           string                 `json:"name"`
	WorkspaceID    string                 `json:"workspace_id,omitempty"`
	OrganisationID string                 `json:"organisation_id,omitempty"`
	Checks         []GuardrailCheck       `json:"checks"`
	Actions        map[string]interface{} `json:"actions"`
}

// CreateGuardrailResponse represents the response from creating a guardrail
type CreateGuardrailResponse struct {
	ID        string `json:"id"`
	Slug      string `json:"slug"`
	VersionID string `json:"version_id"`
}

// UpdateGuardrailRequest represents the request to update a guardrail
type UpdateGuardrailRequest struct {
	Name    string                 `json:"name,omitempty"`
	Checks  []GuardrailCheck       `json:"checks,omitempty"`
	Actions map[string]interface{} `json:"actions,omitempty"`
}

// CreateGuardrail creates a new guardrail
func (c *Client) CreateGuardrail(ctx context.Context, req CreateGuardrailRequest) (*CreateGuardrailResponse, error) {
	// The workspace is in the body, so Prisma AIRS needs it on the scope to pick
	// the workspace-level API over the organisation-level one.
	ctx = WithScope(ctx, Scope{WorkspaceID: req.WorkspaceID})
	respBody, err := c.doRequest(ctx, http.MethodPost, "/guardrails", req)
	if err != nil {
		return nil, err
	}

	var response CreateGuardrailResponse
	if err := json.Unmarshal(respBody, &response); err != nil {
		return nil, fmt.Errorf("error unmarshaling response: %w", err)
	}

	return &response, nil
}

// GetGuardrail retrieves a guardrail by slug or ID
func (c *Client) GetGuardrail(ctx context.Context, slugOrID string) (*Guardrail, error) {
	respBody, err := c.doRequest(ctx, http.MethodGet, "/guardrails/"+slugOrID, nil)
	if err != nil {
		return nil, err
	}

	var guardrail Guardrail
	if err := json.Unmarshal(respBody, &guardrail); err != nil {
		return nil, fmt.Errorf("error unmarshaling response: %w", err)
	}

	return &guardrail, nil
}

// ListGuardrails retrieves all guardrails
func (c *Client) ListGuardrails(ctx context.Context, workspaceID string) ([]Guardrail, error) {
	path := "/guardrails"
	if workspaceID != "" {
		path = fmt.Sprintf("/guardrails?workspace_id=%s", workspaceID)
	}

	respBody, err := c.doRequest(ctx, http.MethodGet, path, nil)
	if err != nil {
		return nil, err
	}

	var response struct {
		Data []Guardrail `json:"data"`
	}
	if err := json.Unmarshal(respBody, &response); err != nil {
		return nil, fmt.Errorf("error unmarshaling response: %w", err)
	}

	return response.Data, nil
}

// ListAllGuardrails fetches all guardrails for a workspace by paginating
// through all pages. The guardrails API always paginates (default page_size=100),
// so callers that need the complete set must iterate pages.
func (c *Client) ListAllGuardrails(ctx context.Context, workspaceID string) ([]Guardrail, error) {
	const pageSize = 100
	var all []Guardrail

	for page := 0; ; page++ {
		path := fmt.Sprintf("/guardrails?current_page=%d&page_size=%d", page, pageSize)
		if workspaceID != "" {
			path += "&workspace_id=" + workspaceID
		}

		respBody, err := c.doRequest(ctx, http.MethodGet, path, nil)
		if err != nil {
			return nil, err
		}

		var response struct {
			Data  []Guardrail `json:"data"`
			Total int         `json:"total"`
		}
		if err := json.Unmarshal(respBody, &response); err != nil {
			return nil, fmt.Errorf("error unmarshaling response: %w", err)
		}

		all = append(all, response.Data...)

		if len(all) >= response.Total || len(response.Data) < pageSize {
			break
		}
	}

	return all, nil
}

// UpdateGuardrail updates a guardrail
func (c *Client) UpdateGuardrail(ctx context.Context, slugOrID string, req UpdateGuardrailRequest) (*Guardrail, error) {
	_, err := c.doRequest(ctx, http.MethodPut, "/guardrails/"+slugOrID, req)
	if err != nil {
		return nil, err
	}

	// Fetch updated guardrail details
	return c.GetGuardrail(ctx, slugOrID)
}

// DeleteGuardrail deletes a guardrail
func (c *Client) DeleteGuardrail(ctx context.Context, slugOrID string) error {
	_, err := c.doRequest(ctx, http.MethodDelete, "/guardrails/"+slugOrID, nil)
	return err
}

// OrganisationGuardrailRef is a guardrail reference as returned by
// GET /v2/admin/organisation/defaults. Unlike workspace defaults, which
// return plain string arrays, the organisation endpoint enriches each
// entry with both the guardrail UUID and its slug.
type OrganisationGuardrailRef struct {
	ID   string `json:"id"`
	Slug string `json:"slug"`
}

// OrganisationDefaults represents the organisation-level default guardrails
// returned by GET /v2/admin/organisation/defaults. The organisation is
// derived from the Admin API key used for the request, so there is no
// organisation identifier in the request or the response.
type OrganisationDefaults struct {
	Object           string                     `json:"object,omitempty"`
	InputGuardrails  []OrganisationGuardrailRef `json:"input_guardrails"`
	OutputGuardrails []OrganisationGuardrailRef `json:"output_guardrails"`
}

// UpdateOrganisationDefaultsRequest is the write-side of organisation
// defaults. Input/OutputGuardrails use json.RawMessage so callers can
// distinguish three states, matching UpdateWorkspaceDefaults:
//   - nil:             field omitted → preserve existing guardrails
//   - marshaled `[]`:  clears all guardrails
//   - marshaled array: replaces guardrails with the given IDs/slugs
//
// The API requires at least one of the two fields to be present, so
// callers must not send a request with both set to nil.
type UpdateOrganisationDefaultsRequest struct {
	InputGuardrails  json.RawMessage `json:"input_guardrails,omitempty"`
	OutputGuardrails json.RawMessage `json:"output_guardrails,omitempty"`
}

// organisationDefaultsURL returns the absolute URL for the organisation
// defaults endpoints. These live under /v2 while the rest of the Admin API
// used by this provider lives under /v1, and the configured BaseURL is
// expected to end with /v1 (the provider default and most self-hosted
// setups), so the version suffix is swapped rather than appended.
func (c *Client) organisationDefaultsURL() string {
	base := strings.TrimSuffix(strings.TrimSuffix(c.BaseURL, "/"), "/v1")
	return strings.TrimSuffix(base, "/") + "/v2/admin/organisation/defaults"
}

// GetOrganisationDefaults retrieves the organisation-level default
// guardrails for the organisation owning the configured Admin API key.
func (c *Client) GetOrganisationDefaults(ctx context.Context) (*OrganisationDefaults, error) {
	respBody, err := c.doRequest(ctx, http.MethodGet, c.organisationDefaultsURL(), nil)
	if err != nil {
		return nil, err
	}

	var defaults OrganisationDefaults
	if err := json.Unmarshal(respBody, &defaults); err != nil {
		return nil, fmt.Errorf("error unmarshaling response: %w", err)
	}

	return &defaults, nil
}

// UpdateOrganisationDefaults updates the organisation-level default
// guardrails. The API returns an empty object on success, so the current
// state is re-fetched and returned.
func (c *Client) UpdateOrganisationDefaults(ctx context.Context, req UpdateOrganisationDefaultsRequest) (*OrganisationDefaults, error) {
	if _, err := c.doRequest(ctx, http.MethodPut, c.organisationDefaultsURL(), req); err != nil {
		return nil, err
	}

	return c.GetOrganisationDefaults(ctx)
}

// PolicyCondition represents a condition in a policy.
// Value and Excludes use json.RawMessage because the API accepts both
// a single string (e.g. "key1") and an array of strings (e.g. ["key1","key2"]).
type PolicyCondition struct {
	Key      string          `json:"key"`
	Value    json.RawMessage `json:"value"`
	Excludes json.RawMessage `json:"excludes,omitempty"`
}

// PolicyGroupBy represents a group by field in a policy
type PolicyGroupBy struct {
	Key string `json:"key"`
}

// UsageLimitsPolicy represents a Portkey usage limits policy
type UsageLimitsPolicy struct {
	ID                string            `json:"id"`
	Name              string            `json:"name,omitempty"`
	Conditions        []PolicyCondition `json:"conditions"`
	GroupBy           []PolicyGroupBy   `json:"group_by"`
	Type              string            `json:"type"`
	CreditLimit       float64           `json:"credit_limit"`
	AlertThreshold    *float64          `json:"alert_threshold,omitempty"`
	PeriodicReset     string            `json:"periodic_reset,omitempty"`
	PeriodicResetDays *int              `json:"periodic_reset_days,omitempty"`
	NextUsageResetAt  string            `json:"next_usage_reset_at,omitempty"`
	Status            string            `json:"status"`
	WorkspaceID       string            `json:"workspace_id"`
	OrganisationID    string            `json:"organisation_id"`
	CreatedAt         time.Time         `json:"created_at"`
	UpdatedAt         time.Time         `json:"last_updated_at"`
}

// CreateUsageLimitsPolicyRequest represents the request to create a usage limits policy
type CreateUsageLimitsPolicyRequest struct {
	Name              string            `json:"name,omitempty"`
	WorkspaceID       string            `json:"workspace_id,omitempty"`
	OrganisationID    string            `json:"organisation_id,omitempty"`
	Conditions        []PolicyCondition `json:"conditions"`
	GroupBy           []PolicyGroupBy   `json:"group_by"`
	Type              string            `json:"type"`
	CreditLimit       float64           `json:"credit_limit"`
	AlertThreshold    *float64          `json:"alert_threshold,omitempty"`
	PeriodicReset     string            `json:"periodic_reset,omitempty"`
	PeriodicResetDays *int              `json:"periodic_reset_days,omitempty"`
}

// UpdateUsageLimitsPolicyRequest represents the request to update a usage limits policy.
//
// The Portkey API treats an omitted field as "leave unchanged" and an explicit null as
// "clear", so the field types below are chosen to express that distinction:
//
//   - AlertThreshold has no omitempty: a nil pointer marshals to null and clears the
//     threshold. The API accepts null here (optional({nullable: true})).
//   - PeriodicReset and PeriodicResetDays are json.RawMessage so they can be omitted
//     (nil), cleared (the literal "null"), or set. They are only sent when they
//     actually change: the API recomputes next_usage_reset_at whenever a reset field is
//     present, and for periodic_reset_days that recomputation is "now + N days", so
//     re-sending an unchanged value on every apply would push the reset date forward
//     indefinitely.
//   - Name keeps omitempty. The API rejects a null name (plain .optional()), so the
//     field cannot be cleared and must be omitted instead.
//   - Conditions has no omitempty, matching CreateUsageLimitsPolicyRequest. With
//     omitempty a zero-length slice would be dropped, so an update from a populated
//     array to [] would leave the server's targeting live while the provider recorded
//     the empty array in state. Sending "conditions":[] instead surfaces the API's own
//     rejection (the endpoint requires isArray({min: 1})) rather than diverging
//     silently. The resource always populates this field.
type UpdateUsageLimitsPolicyRequest struct {
	Name              string            `json:"name,omitempty"`
	Conditions        []PolicyCondition `json:"conditions"`
	CreditLimit       *float64          `json:"credit_limit,omitempty"`
	AlertThreshold    *float64          `json:"alert_threshold"`
	PeriodicReset     json.RawMessage   `json:"periodic_reset,omitempty"`
	PeriodicResetDays json.RawMessage   `json:"periodic_reset_days,omitempty"`
	Status            string            `json:"status,omitempty"`
}

// CreateUsageLimitsPolicyResponse represents the response from creating a usage limits policy
type CreateUsageLimitsPolicyResponse struct {
	ID string `json:"id"`
}

// CreateUsageLimitsPolicy creates a new usage limits policy
func (c *Client) CreateUsageLimitsPolicy(ctx context.Context, req CreateUsageLimitsPolicyRequest) (*CreateUsageLimitsPolicyResponse, error) {
	respBody, err := c.doRequest(ctx, http.MethodPost, "/policies/usage-limits", req)
	if err != nil {
		return nil, err
	}

	var response CreateUsageLimitsPolicyResponse
	if err := json.Unmarshal(respBody, &response); err != nil {
		return nil, fmt.Errorf("error unmarshaling response: %w", err)
	}

	return &response, nil
}

// GetUsageLimitsPolicy retrieves a usage limits policy by ID
func (c *Client) GetUsageLimitsPolicy(ctx context.Context, id string) (*UsageLimitsPolicy, error) {
	respBody, err := c.doRequest(ctx, http.MethodGet, "/policies/usage-limits/"+id, nil)
	if err != nil {
		return nil, err
	}

	var policy UsageLimitsPolicy
	if err := json.Unmarshal(respBody, &policy); err != nil {
		return nil, fmt.Errorf("error unmarshaling response: %w", err)
	}

	return &policy, nil
}

// ListUsageLimitsPolicies retrieves all usage limits policies
func (c *Client) ListUsageLimitsPolicies(ctx context.Context, workspaceID string) ([]UsageLimitsPolicy, error) {
	path := "/policies/usage-limits"
	if workspaceID != "" {
		path = fmt.Sprintf("/policies/usage-limits?workspace_id=%s", workspaceID)
	}

	respBody, err := c.doRequest(ctx, http.MethodGet, path, nil)
	if err != nil {
		return nil, err
	}

	var response struct {
		Data []UsageLimitsPolicy `json:"data"`
	}
	if err := json.Unmarshal(respBody, &response); err != nil {
		return nil, fmt.Errorf("error unmarshaling response: %w", err)
	}

	return response.Data, nil
}

// UpdateUsageLimitsPolicy updates a usage limits policy
func (c *Client) UpdateUsageLimitsPolicy(ctx context.Context, id string, req UpdateUsageLimitsPolicyRequest) (*UsageLimitsPolicy, error) {
	_, err := c.doRequest(ctx, http.MethodPut, "/policies/usage-limits/"+id, req)
	if err != nil {
		return nil, err
	}

	return c.GetUsageLimitsPolicy(ctx, id)
}

// DeleteUsageLimitsPolicy deletes a usage limits policy
func (c *Client) DeleteUsageLimitsPolicy(ctx context.Context, id string) error {
	_, err := c.doRequest(ctx, http.MethodDelete, "/policies/usage-limits/"+id, nil)
	return err
}

// RateLimitsPolicy represents a Portkey rate limits policy
type RateLimitsPolicy struct {
	ID             string            `json:"id"`
	Name           string            `json:"name,omitempty"`
	Conditions     []PolicyCondition `json:"conditions"`
	GroupBy        []PolicyGroupBy   `json:"group_by"`
	Type           string            `json:"type"`
	Unit           string            `json:"unit"`
	Value          float64           `json:"value"`
	Status         string            `json:"status"`
	WorkspaceID    string            `json:"workspace_id"`
	OrganisationID string            `json:"organisation_id"`
	CreatedAt      time.Time         `json:"created_at"`
	UpdatedAt      time.Time         `json:"last_updated_at"`
}

// CreateRateLimitsPolicyRequest represents the request to create a rate limits policy
type CreateRateLimitsPolicyRequest struct {
	Name           string            `json:"name,omitempty"`
	WorkspaceID    string            `json:"workspace_id,omitempty"`
	OrganisationID string            `json:"organisation_id,omitempty"`
	Conditions     []PolicyCondition `json:"conditions"`
	GroupBy        []PolicyGroupBy   `json:"group_by"`
	Type           string            `json:"type"`
	Unit           string            `json:"unit"`
	Value          float64           `json:"value"`
}

// UpdateRateLimitsPolicyRequest represents the request to update a rate limits policy
type UpdateRateLimitsPolicyRequest struct {
	Name       string            `json:"name,omitempty"`
	Conditions []PolicyCondition `json:"conditions"`
	Unit       string            `json:"unit,omitempty"`
	Value      *float64          `json:"value,omitempty"`
	Status     string            `json:"status,omitempty"`
}

// CreateRateLimitsPolicyResponse represents the response from creating a rate limits policy
type CreateRateLimitsPolicyResponse struct {
	ID string `json:"id"`
}

// CreateRateLimitsPolicy creates a new rate limits policy
func (c *Client) CreateRateLimitsPolicy(ctx context.Context, req CreateRateLimitsPolicyRequest) (*CreateRateLimitsPolicyResponse, error) {
	respBody, err := c.doRequest(ctx, http.MethodPost, "/policies/rate-limits", req)
	if err != nil {
		return nil, err
	}

	var response CreateRateLimitsPolicyResponse
	if err := json.Unmarshal(respBody, &response); err != nil {
		return nil, fmt.Errorf("error unmarshaling response: %w", err)
	}

	return &response, nil
}

// GetRateLimitsPolicy retrieves a rate limits policy by ID
func (c *Client) GetRateLimitsPolicy(ctx context.Context, id string) (*RateLimitsPolicy, error) {
	respBody, err := c.doRequest(ctx, http.MethodGet, "/policies/rate-limits/"+id, nil)
	if err != nil {
		return nil, err
	}

	var policy RateLimitsPolicy
	if err := json.Unmarshal(respBody, &policy); err != nil {
		return nil, fmt.Errorf("error unmarshaling response: %w", err)
	}

	return &policy, nil
}

// ListRateLimitsPolicies retrieves all rate limits policies
func (c *Client) ListRateLimitsPolicies(ctx context.Context, workspaceID string) ([]RateLimitsPolicy, error) {
	path := "/policies/rate-limits"
	if workspaceID != "" {
		path = fmt.Sprintf("/policies/rate-limits?workspace_id=%s", workspaceID)
	}

	respBody, err := c.doRequest(ctx, http.MethodGet, path, nil)
	if err != nil {
		return nil, err
	}

	var response struct {
		Data []RateLimitsPolicy `json:"data"`
	}
	if err := json.Unmarshal(respBody, &response); err != nil {
		return nil, fmt.Errorf("error unmarshaling response: %w", err)
	}

	return response.Data, nil
}

// UpdateRateLimitsPolicy updates a rate limits policy
func (c *Client) UpdateRateLimitsPolicy(ctx context.Context, id string, req UpdateRateLimitsPolicyRequest) (*RateLimitsPolicy, error) {
	_, err := c.doRequest(ctx, http.MethodPut, "/policies/rate-limits/"+id, req)
	if err != nil {
		return nil, err
	}

	return c.GetRateLimitsPolicy(ctx, id)
}

// DeleteRateLimitsPolicy deletes a rate limits policy
func (c *Client) DeleteRateLimitsPolicy(ctx context.Context, id string) error {
	_, err := c.doRequest(ctx, http.MethodDelete, "/policies/rate-limits/"+id, nil)
	return err
}

// IntegrationWorkspaceUsageLimits represents usage limits for a workspace integration
type IntegrationWorkspaceUsageLimits struct {
	Type           string `json:"type,omitempty"`            // "cost" or "tokens"
	CreditLimit    *int   `json:"credit_limit,omitempty"`    // Credit limit value
	AlertThreshold *int   `json:"alert_threshold,omitempty"` // Alert threshold percentage
	PeriodicReset  string `json:"periodic_reset,omitempty"`  // "monthly" or "weekly"
}

// IntegrationWorkspaceRateLimits represents rate limits for a workspace integration
type IntegrationWorkspaceRateLimits struct {
	Type  string `json:"type,omitempty"`  // "requests" or "tokens"
	Unit  string `json:"unit,omitempty"`  // "rpd", "rph", "rpm"
	Value *int   `json:"value,omitempty"` // Limit value
}

// IntegrationWorkspace represents workspace access configuration for an integration
type IntegrationWorkspace struct {
	ID          string                            `json:"id"`
	Enabled     bool                              `json:"enabled"`
	UsageLimits []IntegrationWorkspaceUsageLimits `json:"usage_limits,omitempty"`
	RateLimits  []IntegrationWorkspaceRateLimits  `json:"rate_limits,omitempty"`
}

// IntegrationWorkspacesResponse represents the response from listing integration workspaces
type IntegrationWorkspacesResponse struct {
	Total      int                    `json:"total"`
	Workspaces []IntegrationWorkspace `json:"workspaces"`
}

// WorkspaceUpdateRequest represents a single workspace update in a bulk request
type WorkspaceUpdateRequest struct {
	ID          string                            `json:"id"`
	Enabled     bool                              `json:"enabled"`
	UsageLimits []IntegrationWorkspaceUsageLimits `json:"usage_limits,omitempty"`
	RateLimits  []IntegrationWorkspaceRateLimits  `json:"rate_limits,omitempty"`
	ResetUsage  bool                              `json:"reset_usage,omitempty"`
}

// GlobalWorkspaceAccess represents global workspace access settings
type GlobalWorkspaceAccess struct {
	Enabled     bool                              `json:"enabled"`
	UsageLimits []IntegrationWorkspaceUsageLimits `json:"usage_limits,omitempty"`
	RateLimits  []IntegrationWorkspaceRateLimits  `json:"rate_limits,omitempty"`
}

// BulkUpdateWorkspacesRequest represents the request to bulk update workspace access
type BulkUpdateWorkspacesRequest struct {
	Workspaces                      []WorkspaceUpdateRequest `json:"workspaces,omitempty"`
	GlobalWorkspaceAccess           *GlobalWorkspaceAccess   `json:"global_workspace_access,omitempty"`
	OverrideExistingWorkspaceAccess bool                     `json:"override_existing_workspace_access,omitempty"`
}

// GetIntegrationWorkspaces retrieves workspace access for an integration
func (c *Client) GetIntegrationWorkspaces(ctx context.Context, integrationSlug string) (*IntegrationWorkspacesResponse, error) {
	path := fmt.Sprintf("/integrations/%s/workspaces", integrationSlug)
	respBody, err := c.doRequest(ctx, http.MethodGet, path, nil)
	if err != nil {
		return nil, err
	}

	var response IntegrationWorkspacesResponse
	if err := json.Unmarshal(respBody, &response); err != nil {
		return nil, fmt.Errorf("error unmarshaling response: %w", err)
	}

	return &response, nil
}

// GetIntegrationWorkspace retrieves a specific workspace's access for an integration
func (c *Client) GetIntegrationWorkspace(ctx context.Context, integrationSlug, workspaceID string) (*IntegrationWorkspace, error) {
	workspaces, err := c.GetIntegrationWorkspaces(ctx, integrationSlug)
	if err != nil {
		return nil, err
	}

	// First try direct match (handles cases where workspaceID is already a slug)
	for _, ws := range workspaces.Workspaces {
		if ws.ID == workspaceID {
			return &ws, nil
		}
	}

	// If no direct match and workspaceID looks like a UUID, try to get workspace slug
	// UUID format: xxxxxxxx-xxxx-xxxx-xxxx-xxxxxxxxxxxx (36 chars with dashes)
	if len(workspaceID) == 36 && strings.Count(workspaceID, "-") == 4 {
		workspace, err := c.GetWorkspace(ctx, workspaceID)
		if err != nil {
			// On Prisma AIRS only a confirmed absence counts as "not found". A
			// permission denial, a routing problem or a network error says nothing
			// about whether the workspace exists, and turning it into ErrNotFound
			// would make a refresh drop the resource from state and a destroy
			// report success without disabling anything. Portkey keeps its
			// long-standing fallback.
			if c.Mode == ModeAIRS && !IsMissing(err) {
				return nil, fmt.Errorf("looking up workspace %s for integration %s: %w", workspaceID, integrationSlug, err)
			}
			return nil, notFoundError("workspace %s not found for integration %s", workspaceID, integrationSlug)
		}

		// Search again using the workspace slug
		for _, ws := range workspaces.Workspaces {
			if ws.ID == workspace.Slug {
				return &ws, nil
			}
		}
	}

	return nil, notFoundError("workspace %s not found for integration %s", workspaceID, integrationSlug)
}

// UpdateIntegrationWorkspaces bulk updates workspace access for an integration
func (c *Client) UpdateIntegrationWorkspaces(ctx context.Context, integrationSlug string, req BulkUpdateWorkspacesRequest) error {
	path := fmt.Sprintf("/integrations/%s/workspaces", integrationSlug)
	_, err := c.doRequest(ctx, http.MethodPut, path, req)
	return err
}

// UpdateIntegrationWorkspace updates a single workspace's access for an integration
func (c *Client) UpdateIntegrationWorkspace(ctx context.Context, integrationSlug string, workspace WorkspaceUpdateRequest) error {
	req := BulkUpdateWorkspacesRequest{
		Workspaces: []WorkspaceUpdateRequest{workspace},
	}
	return c.UpdateIntegrationWorkspaces(ctx, integrationSlug, req)
}

// TokenPrice represents a token price configuration
type TokenPrice struct {
	Price float64 `json:"price"`
}

// PayAsYouGoPricing represents pay-as-you-go pricing configuration
type PayAsYouGoPricing struct {
	RequestToken         *TokenPrice `json:"request_token,omitempty"`
	ResponseToken        *TokenPrice `json:"response_token,omitempty"`
	CacheReadInputToken  *TokenPrice `json:"cache_read_input_token,omitempty"`
	CacheWriteInputToken *TokenPrice `json:"cache_write_input_token,omitempty"`
}

// ModelPricingConfig represents pricing configuration for a model
type ModelPricingConfig struct {
	Type       string             `json:"type"` // "static" or other pricing types
	PayAsYouGo *PayAsYouGoPricing `json:"pay_as_you_go,omitempty"`
}

// FlexBool is a boolean type that tolerates the Portkey API returning
// is_custom / is_finetune as a JSON number (1), a JSON string ("false"),
// or a proper JSON boolean.  It implements encoding/json.Unmarshaler so
// json.Unmarshal handles all three representations transparently.
type FlexBool bool

// UnmarshalJSON implements encoding/json.Unmarshaler.
func (f *FlexBool) UnmarshalJSON(data []byte) error {
	// Try JSON boolean first: true / false
	var b bool
	if err := json.Unmarshal(data, &b); err == nil {
		*f = FlexBool(b)
		return nil
	}
	// Try JSON number: 1 / 0
	var n float64
	if err := json.Unmarshal(data, &n); err == nil {
		*f = FlexBool(n != 0)
		return nil
	}
	// Try JSON string: "false" / "true" / "0" / "1" / ""
	var s string
	if err := json.Unmarshal(data, &s); err == nil {
		*f = FlexBool(s != "false" && s != "0" && s != "")
		return nil
	}
	return fmt.Errorf("cannot unmarshal %s into FlexBool", string(data))
}

// MarshalJSON implements encoding/json.Marshaler so the value round-trips
// as a plain JSON boolean.
func (f FlexBool) MarshalJSON() ([]byte, error) {
	return json.Marshal(bool(f))
}

// IntegrationModel represents a model available through an integration
type IntegrationModel struct {
	Slug          string              `json:"slug"`
	Enabled       bool                `json:"enabled"`
	IsCustom      FlexBool            `json:"is_custom,omitempty"`
	IsFinetune    FlexBool            `json:"is_finetune,omitempty"`
	BaseModelSlug string              `json:"base_model_slug,omitempty"`
	PricingConfig *ModelPricingConfig `json:"pricing_config,omitempty"`
}

// IntegrationModelsResponse represents the response from listing integration models
type IntegrationModelsResponse struct {
	AllowAllModels bool               `json:"allow_all_models"`
	Models         []IntegrationModel `json:"models"`
}

// BulkUpdateModelsRequest represents the request to bulk update model access
type BulkUpdateModelsRequest struct {
	AllowAllModels *bool              `json:"allow_all_models,omitempty"`
	Models         []IntegrationModel `json:"models"`
}

// GetIntegrationModels retrieves all models for an integration
func (c *Client) GetIntegrationModels(ctx context.Context, integrationSlug string) (*IntegrationModelsResponse, error) {
	path := fmt.Sprintf("/integrations/%s/models", integrationSlug)
	respBody, err := c.doRequest(ctx, http.MethodGet, path, nil)
	if err != nil {
		return nil, err
	}

	var response IntegrationModelsResponse
	if err := json.Unmarshal(respBody, &response); err != nil {
		return nil, fmt.Errorf("error unmarshaling response: %w", err)
	}

	return &response, nil
}

// GetIntegrationModel retrieves a specific model's access for an integration
func (c *Client) GetIntegrationModel(ctx context.Context, integrationSlug, modelSlug string) (*IntegrationModel, error) {
	models, err := c.GetIntegrationModels(ctx, integrationSlug)
	if err != nil {
		return nil, err
	}

	for _, m := range models.Models {
		if m.Slug == modelSlug {
			return &m, nil
		}
	}

	return nil, notFoundError("model %s not found for integration %s", modelSlug, integrationSlug)
}

// UpdateIntegrationModels bulk updates model access for an integration
func (c *Client) UpdateIntegrationModels(ctx context.Context, integrationSlug string, req BulkUpdateModelsRequest) error {
	path := fmt.Sprintf("/integrations/%s/models", integrationSlug)
	_, err := c.doRequest(ctx, http.MethodPut, path, req)
	return err
}

// UpdateIntegrationModel updates a single model's access for an integration using GET-modify-PUT pattern
func (c *Client) UpdateIntegrationModel(ctx context.Context, integrationSlug string, model IntegrationModel) error {
	req := BulkUpdateModelsRequest{
		Models: []IntegrationModel{model},
	}
	return c.UpdateIntegrationModels(ctx, integrationSlug, req)
}

// DeleteIntegrationModels deletes custom models from an integration.
//
// Portkey Admin API contract for DELETE /integrations/{slug}/models is to
// pass the model slugs as a comma-separated `slugs` query parameter (see
// https://docs.portkey.ai/docs/api-reference/admin-api/control-plane/integrations/models/delete-custom-model).
// The previous body-based shape (`{"models":[...]}`) is rejected by the
// server with `400 AB01 Validation failed: Invalid value` on the `slugs`
// query param, which surfaces as a Terraform apply failure that then
// blocks every subsequent apply against the same integration state until
// a human intervenes.
//
// modelSlugs is joined with a literal `,` and URL-escaped once. Go's
// url.QueryEscape encodes the literal comma to `%2C`, so the resulting
// wire query is `slugs=slug1%2Cslug2`. The server URL-decodes and then
// splits on `,`. Escaping each slug separately and joining with a
// literal `,` would produce a different wire string (`slugs=slug1,slug2`)
// but the same decoded value on the server side. Slugs containing
// commas are unsupported by the Admin API and are not defended against
// here.
func (c *Client) DeleteIntegrationModels(ctx context.Context, integrationSlug string, modelSlugs []string) error {
	path := fmt.Sprintf(
		"/integrations/%s/models?slugs=%s",
		integrationSlug,
		url.QueryEscape(strings.Join(modelSlugs, ",")),
	)
	_, err := c.doRequest(ctx, http.MethodDelete, path, nil)
	return err
}

// ============================================================================
// Prompt Collections
// ============================================================================

// PromptCollection represents a Portkey prompt collection
type PromptCollection struct {
	ID                 string `json:"id"`
	Name               string `json:"name"`
	WorkspaceID        string `json:"workspace_id"`
	Slug               string `json:"slug,omitempty"`
	ParentCollectionID string `json:"parent_collection_id,omitempty"`
	IsDefault          int    `json:"is_default"`
	Status             string `json:"status"`
	CreatedAt          string `json:"created_at"`
	LastUpdatedAt      string `json:"last_updated_at"`
}

// CreatePromptCollectionRequest represents the request to create a prompt collection
type CreatePromptCollectionRequest struct {
	Name               string `json:"name"`
	WorkspaceID        string `json:"workspace_id"`
	ParentCollectionID string `json:"parent_collection_id,omitempty"`
}

// CreatePromptCollectionResponse represents the response from creating a prompt collection
type CreatePromptCollectionResponse struct {
	ID   string `json:"id"`
	Slug string `json:"slug"`
}

// UpdatePromptCollectionRequest represents the request to update a prompt collection
type UpdatePromptCollectionRequest struct {
	Name string `json:"name,omitempty"`
}

// CreatePromptCollection creates a new prompt collection
func (c *Client) CreatePromptCollection(ctx context.Context, req CreatePromptCollectionRequest) (*CreatePromptCollectionResponse, error) {
	respBody, err := c.doRequest(ctx, http.MethodPost, "/collections", req)
	if err != nil {
		return nil, err
	}

	var response CreatePromptCollectionResponse
	if err := json.Unmarshal(respBody, &response); err != nil {
		return nil, fmt.Errorf("error unmarshaling response: %w", err)
	}

	return &response, nil
}

// GetPromptCollection retrieves a prompt collection by ID
func (c *Client) GetPromptCollection(ctx context.Context, id string) (*PromptCollection, error) {
	respBody, err := c.doRequest(ctx, http.MethodGet, "/collections/"+id, nil)
	if err != nil {
		return nil, err
	}

	var collection PromptCollection
	if err := json.Unmarshal(respBody, &collection); err != nil {
		return nil, fmt.Errorf("error unmarshaling response: %w", err)
	}

	return &collection, nil
}

// ListPromptCollections retrieves all prompt collections, optionally filtered by workspace
func (c *Client) ListPromptCollections(ctx context.Context, workspaceID string) ([]PromptCollection, error) {
	path := "/collections"
	if workspaceID != "" {
		path = fmt.Sprintf("/collections?workspace_id=%s", workspaceID)
	}

	respBody, err := c.doRequest(ctx, http.MethodGet, path, nil)
	if err != nil {
		return nil, err
	}

	var response struct {
		Data  []PromptCollection `json:"data"`
		Total int                `json:"total"`
	}
	if err := json.Unmarshal(respBody, &response); err != nil {
		return nil, fmt.Errorf("error unmarshaling response: %w", err)
	}

	return response.Data, nil
}

// UpdatePromptCollection updates a prompt collection
func (c *Client) UpdatePromptCollection(ctx context.Context, id string, req UpdatePromptCollectionRequest) (*PromptCollection, error) {
	_, err := c.doRequest(ctx, http.MethodPut, "/collections/"+id, req)
	if err != nil {
		return nil, err
	}

	// Fetch updated collection details since update may return empty response
	collection, err := c.GetPromptCollection(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("collection updated but failed to retrieve details: %w", err)
	}

	return collection, nil
}

// DeletePromptCollection deletes a prompt collection
func (c *Client) DeletePromptCollection(ctx context.Context, id string) error {
	_, err := c.doRequest(ctx, http.MethodDelete, "/collections/"+id, nil)
	return err
}

// ============================================================================
// MCP Integrations
// ============================================================================

// McpIntegration represents a Portkey MCP integration (org-level MCP server registration)
type McpIntegration struct {
	ID                    string `json:"id"`
	Slug                  string `json:"slug"`
	Name                  string `json:"name"`
	Description           string `json:"description,omitempty"`
	URL                   string `json:"url"`
	AuthType              string `json:"auth_type"`
	Transport             string `json:"transport"`
	Configurations        any    `json:"configurations,omitempty"`
	WorkspaceID           string `json:"workspace_id,omitempty"`
	Type                  string `json:"type,omitempty"`
	Status                string `json:"status,omitempty"`
	OwnerID               string `json:"owner_id,omitempty"`
	CreatedAt             string `json:"created_at,omitempty"`
	LastUpdatedAt         string `json:"last_updated_at,omitempty"`
	GlobalWorkspaceAccess any    `json:"global_workspace_access,omitempty"`
}

// CreateMcpIntegrationRequest represents the request to create an MCP integration
type CreateMcpIntegrationRequest struct {
	Name           string `json:"name"`
	Slug           string `json:"slug,omitempty"`
	Description    string `json:"description,omitempty"`
	URL            string `json:"url"`
	AuthType       string `json:"auth_type"`
	Transport      string `json:"transport"`
	Configurations any    `json:"configurations,omitempty"`
	WorkspaceID    string `json:"workspace_id,omitempty"`
}

// CreateMcpIntegrationResponse represents the response from creating an MCP integration
type CreateMcpIntegrationResponse struct {
	ID   string `json:"id"`
	Slug string `json:"slug"`
}

// UpdateMcpIntegrationRequest represents the request to update an MCP integration
type UpdateMcpIntegrationRequest struct {
	Name           string `json:"name,omitempty"`
	Description    string `json:"description,omitempty"`
	URL            string `json:"url,omitempty"`
	AuthType       string `json:"auth_type,omitempty"`
	Transport      string `json:"transport,omitempty"`
	Configurations any    `json:"configurations,omitempty"`
}

// CreateMcpIntegration creates a new MCP integration
func (c *Client) CreateMcpIntegration(ctx context.Context, req CreateMcpIntegrationRequest) (*CreateMcpIntegrationResponse, error) {
	// The workspace is in the body, so Prisma AIRS needs it on the scope to pick
	// the workspace-level API over the organisation-level one.
	ctx = WithScope(ctx, Scope{WorkspaceID: req.WorkspaceID})
	respBody, err := c.doRequest(ctx, http.MethodPost, "/mcp-integrations", req)
	if err != nil {
		return nil, err
	}

	var response CreateMcpIntegrationResponse
	if err := json.Unmarshal(respBody, &response); err != nil {
		return nil, fmt.Errorf("error unmarshaling response: %w", err)
	}

	return &response, nil
}

// GetMcpIntegration retrieves an MCP integration by ID or slug
func (c *Client) GetMcpIntegration(ctx context.Context, id string) (*McpIntegration, error) {
	respBody, err := c.doRequest(ctx, http.MethodGet, "/mcp-integrations/"+id, nil)
	if err != nil {
		return nil, err
	}

	var integration McpIntegration
	if err := json.Unmarshal(respBody, &integration); err != nil {
		return nil, fmt.Errorf("error unmarshaling response: %w", err)
	}

	return &integration, nil
}

// ListMcpIntegrations retrieves all MCP integrations, optionally filtered by workspace
func (c *Client) ListMcpIntegrations(ctx context.Context, workspaceID string) ([]McpIntegration, error) {
	path := "/mcp-integrations"
	if workspaceID != "" {
		path = fmt.Sprintf("/mcp-integrations?workspace_id=%s", workspaceID)
	}

	respBody, err := c.doRequest(ctx, http.MethodGet, path, nil)
	if err != nil {
		return nil, err
	}

	var response struct {
		Data []McpIntegration `json:"data"`
	}
	if err := json.Unmarshal(respBody, &response); err != nil {
		return nil, fmt.Errorf("error unmarshaling response: %w", err)
	}

	return response.Data, nil
}

// UpdateMcpIntegration updates an MCP integration
func (c *Client) UpdateMcpIntegration(ctx context.Context, id string, req UpdateMcpIntegrationRequest) (*McpIntegration, error) {
	_, err := c.doRequest(ctx, http.MethodPut, "/mcp-integrations/"+id, req)
	if err != nil {
		return nil, err
	}

	return c.GetMcpIntegration(ctx, id)
}

// DeleteMcpIntegration deletes an MCP integration
func (c *Client) DeleteMcpIntegration(ctx context.Context, id string) error {
	_, err := c.doRequest(ctx, http.MethodDelete, "/mcp-integrations/"+id, nil)
	return err
}

// ============================================================================
// MCP Capabilities (shared types for integration capabilities)
// ============================================================================

// McpCapability represents a capability (tool/resource/prompt) in an MCP integration or server
type McpCapability struct {
	Name    string `json:"name"`
	Type    string `json:"type"`
	Enabled bool   `json:"enabled"`
}

// McpCapabilitiesUpdateRequest represents the request to update capabilities
type McpCapabilitiesUpdateRequest struct {
	Capabilities []McpCapability `json:"capabilities"`
}

// GetMcpIntegrationCapabilities retrieves capabilities for an MCP integration
func (c *Client) GetMcpIntegrationCapabilities(ctx context.Context, id string) ([]McpCapability, error) {
	path := fmt.Sprintf("/mcp-integrations/%s/capabilities", id)
	respBody, err := c.doRequest(ctx, http.MethodGet, path, nil)
	if err != nil {
		return nil, err
	}

	var response struct {
		Data []McpCapability `json:"data"`
	}
	if err := json.Unmarshal(respBody, &response); err != nil {
		return nil, fmt.Errorf("error unmarshaling response: %w", err)
	}

	return response.Data, nil
}

// UpdateMcpIntegrationCapabilities updates capabilities for an MCP integration
func (c *Client) UpdateMcpIntegrationCapabilities(ctx context.Context, id string, capabilities []McpCapability) error {
	path := fmt.Sprintf("/mcp-integrations/%s/capabilities", id)
	req := McpCapabilitiesUpdateRequest{Capabilities: capabilities}
	_, err := c.doRequest(ctx, http.MethodPut, path, req)
	return err
}

// ============================================================================
// MCP Integration Workspace Access
// ============================================================================

// McpIntegrationWorkspace represents workspace access for an MCP integration
type McpIntegrationWorkspace struct {
	WorkspaceID string `json:"id"`
	Enabled     bool   `json:"enabled"`
}

// McpIntegrationWorkspacesResponse represents the response from listing MCP integration workspaces
type McpIntegrationWorkspacesResponse struct {
	Workspaces []McpIntegrationWorkspace `json:"workspaces"`
}

// McpIntegrationWorkspaceUpdate represents an update to workspace access
type McpIntegrationWorkspaceUpdate struct {
	WorkspaceID string `json:"id"`
	Enabled     bool   `json:"enabled"`
}

// McpIntegrationWorkspacesUpdateRequest represents the request to update workspace access
type McpIntegrationWorkspacesUpdateRequest struct {
	Workspaces []McpIntegrationWorkspaceUpdate `json:"workspaces"`
}

// GetMcpIntegrationWorkspaces retrieves workspace access for an MCP integration
func (c *Client) GetMcpIntegrationWorkspaces(ctx context.Context, id string) ([]McpIntegrationWorkspace, error) {
	path := fmt.Sprintf("/mcp-integrations/%s/workspaces", id)
	respBody, err := c.doRequest(ctx, http.MethodGet, path, nil)
	if err != nil {
		return nil, err
	}

	var response McpIntegrationWorkspacesResponse
	if err := json.Unmarshal(respBody, &response); err != nil {
		return nil, fmt.Errorf("error unmarshaling response: %w", err)
	}

	return response.Workspaces, nil
}

// GetMcpIntegrationWorkspace retrieves a specific workspace's access for an MCP integration
func (c *Client) GetMcpIntegrationWorkspace(ctx context.Context, id, workspaceID string) (*McpIntegrationWorkspace, error) {
	workspaces, err := c.GetMcpIntegrationWorkspaces(ctx, id)
	if err != nil {
		return nil, err
	}

	for _, ws := range workspaces {
		if ws.WorkspaceID == workspaceID {
			return &ws, nil
		}
	}

	return nil, notFoundError("workspace %s not found for MCP integration %s", workspaceID, id)
}

// UpdateMcpIntegrationWorkspace updates a single workspace's access for an MCP integration
func (c *Client) UpdateMcpIntegrationWorkspace(ctx context.Context, id string, update McpIntegrationWorkspaceUpdate) error {
	path := fmt.Sprintf("/mcp-integrations/%s/workspaces", id)
	req := McpIntegrationWorkspacesUpdateRequest{
		Workspaces: []McpIntegrationWorkspaceUpdate{update},
	}
	_, err := c.doRequest(ctx, http.MethodPut, path, req)
	return err
}

// SecretReferenceAuthConfig is the polymorphic auth_config payload shipped to the API.
// The provider builds this from the typed nested auth blocks in the Terraform schema
// and injects the appropriate discriminator key (aws_auth_type / azure_auth_mode /
// vault_auth_type). The API may return it on GET with sensitive fields masked.
type SecretReferenceAuthConfig map[string]interface{}

// SecretReference represents a Portkey secret reference to an external secret manager.
type SecretReference struct {
	ID                 string                    `json:"id"`
	Slug               string                    `json:"slug"`
	OrganisationID     string                    `json:"organisation_id,omitempty"`
	Name               string                    `json:"name"`
	Description        string                    `json:"description,omitempty"`
	ManagerType        string                    `json:"manager_type"`
	SecretPath         string                    `json:"secret_path"`
	SecretKey          string                    `json:"secret_key,omitempty"`
	AllowAllWorkspaces bool                      `json:"allow_all_workspaces"`
	AllowedWorkspaces  []string                  `json:"allowed_workspaces,omitempty"`
	Tags               map[string]string         `json:"tags,omitempty"`
	Status             string                    `json:"status,omitempty"`
	CreatedBy          string                    `json:"created_by,omitempty"`
	CreatedAt          time.Time                 `json:"created_at,omitempty"`
	UpdatedAt          time.Time                 `json:"last_updated_at,omitempty"`
	AuthConfig         SecretReferenceAuthConfig `json:"auth_config,omitempty"`
	Object             string                    `json:"object,omitempty"`
}

// CreateSecretReferenceRequest is the body for POST /secret-references.
type CreateSecretReferenceRequest struct {
	Name               string                    `json:"name"`
	Slug               string                    `json:"slug,omitempty"`
	Description        string                    `json:"description,omitempty"`
	ManagerType        string                    `json:"manager_type"`
	AuthConfig         SecretReferenceAuthConfig `json:"auth_config"`
	SecretPath         string                    `json:"secret_path"`
	SecretKey          string                    `json:"secret_key,omitempty"`
	AllowAllWorkspaces *bool                     `json:"allow_all_workspaces,omitempty"`
	AllowedWorkspaces  []string                  `json:"allowed_workspaces,omitempty"`
	Tags               map[string]string         `json:"tags,omitempty"`
	OrganisationID     string                    `json:"organisation_id,omitempty"`
}

// UpdateSecretReferenceRequest is the body for PUT /secret-references/{id}.
// On the API side, auth_config is merged with the existing config and validated
// against the existing manager_type (so manager_type is effectively immutable).
// allowed_workspaces replaces existing mappings and implicitly sets
// allow_all_workspaces = false.
//
// SecretKey uses json.RawMessage for three-state semantics:
//   - nil: field omitted (server merge keeps current value)
//   - client.JSONNull: sends "secret_key": null (clears the field)
//   - marshalled string: sends "secret_key": "value"
type UpdateSecretReferenceRequest struct {
	Name               string                    `json:"name,omitempty"`
	Description        string                    `json:"description,omitempty"`
	AuthConfig         SecretReferenceAuthConfig `json:"auth_config,omitempty"`
	SecretPath         string                    `json:"secret_path,omitempty"`
	SecretKey          json.RawMessage           `json:"secret_key,omitempty"`
	AllowAllWorkspaces *bool                     `json:"allow_all_workspaces,omitempty"`
	AllowedWorkspaces  []string                  `json:"allowed_workspaces,omitempty"`
	Tags               map[string]string         `json:"tags,omitempty"`
}

// CreateSecretReferenceResponse is the response from POST /secret-references.
type CreateSecretReferenceResponse struct {
	ID     string `json:"id"`
	Slug   string `json:"slug"`
	Object string `json:"object"`
}

// ListSecretReferencesOptions captures optional query parameters for list.
type ListSecretReferencesOptions struct {
	ManagerType string
	Search      string
	CurrentPage int
	PageSize    int
}

// ListSecretReferencesResponse is the response from GET /secret-references.
type ListSecretReferencesResponse struct {
	Object string            `json:"object"`
	Total  int               `json:"total"`
	Data   []SecretReference `json:"data"`
}

// CreateSecretReference creates a new secret reference.
func (c *Client) CreateSecretReference(ctx context.Context, req CreateSecretReferenceRequest) (*CreateSecretReferenceResponse, error) {
	respBody, err := c.doRequest(ctx, http.MethodPost, "/secret-references", req)
	if err != nil {
		return nil, err
	}

	var response CreateSecretReferenceResponse
	if err := json.Unmarshal(respBody, &response); err != nil {
		return nil, fmt.Errorf("error unmarshaling response: %w", err)
	}

	return &response, nil
}

// GetSecretReference retrieves a secret reference by UUID or slug.
func (c *Client) GetSecretReference(ctx context.Context, idOrSlug string) (*SecretReference, error) {
	respBody, err := c.doRequest(ctx, http.MethodGet, "/secret-references/"+idOrSlug, nil)
	if err != nil {
		return nil, err
	}

	var secretRef SecretReference
	if err := json.Unmarshal(respBody, &secretRef); err != nil {
		return nil, fmt.Errorf("error unmarshaling response: %w", err)
	}

	return &secretRef, nil
}

// UpdateSecretReference updates a secret reference by UUID or slug. Returns the
// refreshed object by re-fetching, since PUT returns an empty object.
func (c *Client) UpdateSecretReference(ctx context.Context, idOrSlug string, req UpdateSecretReferenceRequest) (*SecretReference, error) {
	_, err := c.doRequest(ctx, http.MethodPut, "/secret-references/"+idOrSlug, req)
	if err != nil {
		return nil, err
	}
	return c.GetSecretReference(ctx, idOrSlug)
}

// DeleteSecretReference deletes a secret reference by UUID or slug.
func (c *Client) DeleteSecretReference(ctx context.Context, idOrSlug string) error {
	_, err := c.doRequest(ctx, http.MethodDelete, "/secret-references/"+idOrSlug, nil)
	return err
}

// ListSecretReferences retrieves all secret references, optionally filtered.
func (c *Client) ListSecretReferences(ctx context.Context, opts ListSecretReferencesOptions) (*ListSecretReferencesResponse, error) {
	path := "/secret-references"
	params := []string{}
	if opts.ManagerType != "" {
		params = append(params, "manager_type="+opts.ManagerType)
	}
	if opts.Search != "" {
		params = append(params, "search="+opts.Search)
	}
	if opts.CurrentPage > 0 {
		params = append(params, fmt.Sprintf("current_page=%d", opts.CurrentPage))
	}
	if opts.PageSize > 0 {
		params = append(params, fmt.Sprintf("page_size=%d", opts.PageSize))
	}
	if len(params) > 0 {
		path += "?" + strings.Join(params, "&")
	}

	respBody, err := c.doRequest(ctx, http.MethodGet, path, nil)
	if err != nil {
		return nil, err
	}

	var response ListSecretReferencesResponse
	if err := json.Unmarshal(respBody, &response); err != nil {
		return nil, fmt.Errorf("error unmarshaling response: %w", err)
	}

	return &response, nil
}

// ScimWorkspaceMapping represents a SCIM-group → workspace + role binding
// returned by the Portkey SCIM Workspace Mappings Admin API.
type ScimWorkspaceMapping struct {
	ID          string `json:"id"`
	WorkspaceID string `json:"workspace_id"`
	ScimGroup   string `json:"scim_group,omitempty"`
	ScimGroupID string `json:"scim_group_id,omitempty"`
	Role        string `json:"role"`
}

// CreateScimWorkspaceMappingRequest is the body for the SCIM Workspace
// Mappings create endpoint. Exactly one of ScimGroupID or ScimGroupName must
// be set; the API enforces the oneOf and rejects requests that violate it.
type CreateScimWorkspaceMappingRequest struct {
	WorkspaceID   string `json:"workspace_id"`
	Role          string `json:"role"`
	ScimGroupID   string `json:"scim_group_id,omitempty"`
	ScimGroupName string `json:"scim_group_name,omitempty"`
}

// scimWorkspacesURL returns the absolute URL for the SCIM workspace mappings
// endpoints. SCIM endpoints live under /v1/scim/*, alongside the rest of the
// Admin API. The configured BaseURL is expected to end with /v1 (the provider
// default and most self-hosted setups), so the SCIM path is appended directly.
func (c *Client) scimWorkspacesURL(suffix string) string {
	return c.BaseURL + "/scim/workspaces" + suffix
}

// CreateScimWorkspaceMapping creates a SCIM-group → workspace mapping.
func (c *Client) CreateScimWorkspaceMapping(ctx context.Context, req CreateScimWorkspaceMappingRequest) (*ScimWorkspaceMapping, error) {
	respBody, err := c.doRequest(ctx, http.MethodPost, c.scimWorkspacesURL(""), req)
	if err != nil {
		return nil, err
	}

	var mapping ScimWorkspaceMapping
	if err := json.Unmarshal(respBody, &mapping); err != nil {
		return nil, fmt.Errorf("error unmarshaling response: %w", err)
	}

	return &mapping, nil
}

// ListScimWorkspaceMappingsOptions captures the optional filters supported
// by the SCIM workspace mappings list endpoint. Empty fields are omitted
// from the query string.
type ListScimWorkspaceMappingsOptions struct {
	WorkspaceID string
	ScimGroupID string
	Role        string
}

// scimWorkspaceMappingsPageSize is the page size used when listing SCIM
// workspace mappings. The endpoint caps each response at a server-side
// default (100) and exposes the rest via the zero-indexed `page` parameter;
// requesting an explicit page_size keeps the paging math predictable.
const scimWorkspaceMappingsPageSize = 100

// ListScimWorkspaceMappings retrieves SCIM workspace mappings, optionally
// filtered by workspace, group, or role.
//
// The endpoint IS paginated: it returns at most `page_size` items (default
// 100) per response, with the remainder reachable via the zero-indexed
// `page` query parameter and the running `total_count`. This method walks
// every page and returns the full set. Fetching only the first page silently
// drops mappings past position 100 — which made Read/import report otherwise
// healthy mappings as "non-existent" once an org crossed 100 mappings.
func (c *Client) ListScimWorkspaceMappings(ctx context.Context, opts ListScimWorkspaceMappingsOptions) ([]ScimWorkspaceMapping, error) {
	var filters []string
	if opts.WorkspaceID != "" {
		filters = append(filters, "workspace_id="+url.QueryEscape(opts.WorkspaceID))
	}
	if opts.ScimGroupID != "" {
		filters = append(filters, "scim_group_id="+url.QueryEscape(opts.ScimGroupID))
	}
	if opts.Role != "" {
		filters = append(filters, "role="+url.QueryEscape(opts.Role))
	}

	var all []ScimWorkspaceMapping
	for page := 0; ; page++ {
		params := append([]string(nil), filters...)
		params = append(params,
			fmt.Sprintf("page_size=%d", scimWorkspaceMappingsPageSize),
			fmt.Sprintf("page=%d", page),
		)
		query := "?" + strings.Join(params, "&")

		respBody, err := c.doRequest(ctx, http.MethodGet, c.scimWorkspacesURL(query), nil)
		if err != nil {
			return nil, err
		}

		// The list endpoint returns items under the "mappings" key (not "data",
		// which is the convention for other Admin API list endpoints). Accept
		// both defensively in case Portkey ever normalizes the response shape.
		var response struct {
			Mappings   []ScimWorkspaceMapping `json:"mappings"`
			Data       []ScimWorkspaceMapping `json:"data"`
			TotalCount int                    `json:"total_count"`
		}
		if err := json.Unmarshal(respBody, &response); err != nil {
			return nil, fmt.Errorf("error unmarshaling response: %w", err)
		}

		batch := response.Mappings
		if len(batch) == 0 {
			batch = response.Data
		}
		all = append(all, batch...)

		// Stop once the last page is consumed: a short/empty page means there
		// is no more data, and a known total_count lets us stop without an
		// extra empty round-trip when the final page is exactly full.
		if len(batch) < scimWorkspaceMappingsPageSize {
			break
		}
		if response.TotalCount > 0 && len(all) >= response.TotalCount {
			break
		}
	}

	return all, nil
}

// DeleteScimWorkspaceMapping archives a SCIM workspace mapping by mapping ID.
// Per the API contract, this does not delete the underlying SCIM group or
// workspace.
func (c *Client) DeleteScimWorkspaceMapping(ctx context.Context, id string) error {
	_, err := c.doRequest(ctx, http.MethodDelete, c.scimWorkspacesURL("/"+id), nil)
	return err
}

// requireHTTPS checks that a URL that will receive credentials is https. Plain
// http is allowed only for loopback addresses, which keeps local test servers
// working. what names the setting in the error ("auth_url", "base_url").
func requireHTTPS(what, raw, sent string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return fmt.Errorf("%s %q is not a valid URL", what, raw)
	}
	if u.Scheme == "https" {
		return nil
	}
	host := u.Hostname()
	if u.Scheme == "http" && (host == "localhost" || net.ParseIP(host).IsLoopback()) {
		return nil
	}
	return fmt.Errorf("%s must use https (%s is sent to it); got %q", what, sent, u.Scheme+"://"+u.Host)
}

// refuseHTTPSDowngrade is an http.Client CheckRedirect that follows redirects
// but never lets a request that started on https continue over plain http.
func refuseHTTPSDowngrade(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("stopped after 10 redirects")
	}
	if len(via) > 0 && via[0].URL.Scheme == "https" && req.URL.Scheme != "https" {
		return fmt.Errorf("refusing to follow a redirect from https to %s: the request carries an access token", req.URL.Scheme)
	}
	return nil
}
