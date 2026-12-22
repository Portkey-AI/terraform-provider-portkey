---
page_title: "Prisma AIRS"
subcategory: ""
description: |-
  Using the provider with Prisma AIRS AI Gateway: authentication, supported resources and differences from Portkey.
---

# Prisma AIRS

The provider can manage Prisma AIRS AI Gateway as well as Portkey. The two use the same resources, but Prisma AIRS
authenticates differently and does not expose every API.

## Authentication

Create a service account in Strata Cloud Manager and give it a role at the tenant (for example `superuser`). Then
configure the provider with the service account instead of `api_key`:

```terraform
provider "portkey" {
  client_id     = var.client_id     # or PORTKEY_CLIENT_ID
  client_secret = var.client_secret # or PORTKEY_CLIENT_SECRET
  tsg_id        = var.tsg_id        # or PORTKEY_TSG_ID
}
```

Set either `api_key` or the three service account values, never both. The provider requests an access token (valid for
15 minutes), reuses it, and refreshes it shortly before it expires. If the credentials are wrong, or the service
account has no role at the tenant, the provider fails when it is configured.

`base_url` defaults to `https://api.apps.paloaltonetworks.com` and `auth_url` to
`https://auth.apps.paloaltonetworks.com/oauth2/access_token`. Override them to target a non-production environment.

## Supported resources

| Resource | Prisma AIRS |
|---|---|
| `portkey_workspace` | **Import only** (see below) |
| `portkey_workspace_defaults`, `portkey_workspace_security_settings` | Supported. Guardrails in `workspace_defaults` are **UUIDs**, not slugs. |
| `portkey_integration`, `portkey_integration_workspace_access`, `portkey_integration_model_access` | Supported |
| `portkey_mcp_integration`, `..._workspace_access`, `..._capabilities` | Supported at organisation level. A workspace-level `portkey_mcp_integration` has not been verified. |
| `portkey_secret_reference` | Supported |
| `portkey_guardrail` | Supported, organisation-level and workspace-level |
| `portkey_config`, `portkey_provider`, `portkey_usage_limits_policy`, `portkey_rate_limits_policy` | Supported |
| `portkey_api_key` | Workspace keys only; scopes are limited to `completions.write`, `logs.write`, `prompts.render`, `mcp.invoke`, `agents.invoke` |
| `portkey_user`, `portkey_users`, `portkey_user_invite`, `portkey_workspace_member` | Not available: managed in Strata Cloud Manager |
| `portkey_prompt`, `portkey_prompt_partial`, `portkey_prompt_collection` (and data sources) | Not available |
| `portkey_organisation_defaults`, `portkey_scim_workspace_mapping` (and data sources) | Not available |

Using an unavailable resource fails at plan time with an explanatory message.

## Workspaces

Workspaces are created and deleted in Strata Cloud Manager. To manage one with Terraform, create it there and import it:

```terraform
import {
  to = portkey_workspace.team
  id = "<workspace-uuid>"
}

resource "portkey_workspace" "team" {
  name        = "team"
  description = "Managed in Strata Cloud Manager"
}
```

- `terraform destroy` removes the workspace from state only, with a warning. It is not deleted.
- Changing `name`, `description` or `icon` is rejected at plan time: Prisma AIRS ignores those changes made through
  the API. Change them in Strata Cloud Manager.

## Other differences

- Use the workspace **UUID**, not the slug, in `workspace_id`.
- The by-ID data sources (`portkey_config`, `portkey_guardrail`, the two policies and `portkey_api_key`) need
  `workspace_id` (and `sub_type` for keys).
- Importing a `portkey_api_key` is not supported.
