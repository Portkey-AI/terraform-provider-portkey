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
`https://auth.apps.paloaltonetworks.com/oauth2/access_token`. Override them to target a non-production environment. Both must use `https` (plain `http` is accepted only for loopback addresses), because the client secret and the access token are sent to them. The token request does not follow redirects.

## Supported resources

"Tested" means create, update, delete and a clean follow-up plan were run against a Prisma AIRS tenant. "Routes
exist" means the Prisma AIRS API exposes the endpoints the resource uses, but writes have not been verified yet, so
treat them as experimental and test in a non-production tenant first.

| Resource | Prisma AIRS |
|---|---|
| `portkey_workspace` | Tested, **import only** (see below) |
| `portkey_config`, `portkey_provider`, `portkey_usage_limits_policy` | Tested |
| `portkey_integration`, `portkey_integration_workspace_access` | Tested, including workspace-level integrations (`workspace_id` set) |
| `portkey_guardrail` | Tested, organisation-level and workspace-level |
| `portkey_api_key` | Tested for workspace **service** keys. Workspace keys only; scopes are limited to `completions.write`, `logs.write`, `prompts.render`, `mcp.invoke`, `agents.invoke`. `user` keys are untested. |
| `portkey_rate_limits_policy` | Routes exist |
| `portkey_workspace_defaults`, `portkey_workspace_security_settings` | Tested. Guardrails in `workspace_defaults` are **UUIDs**, not slugs (reference `portkey_guardrail.x.id`). Your organisation controls which security setting sections workspaces may override; changing a flag in a blocked section fails with `Workspace override is not enabled for the following section(s)`. |
| `portkey_integration_model_access` | Routes exist, and work with workspace-level integrations too: the organisation API finds an integration by slug, and reading, adding and removing model settings on a workspace-level one was checked directly against the API (tenant-level service account). It has no `workspace_id`, so a service account limited to one workspace is not supported. |
| `portkey_mcp_integration`, `..._workspace_access`, `..._capabilities` | Routes exist, at organisation and workspace level. A create is rejected by the tenant's allowed-hosts policy unless the MCP server's host is allowed. Full create/update/delete has not been verified. `..._capabilities` is tested with organisation-level MCP integrations; a workspace-level one could not be created in the test tenant, so it has not been tried. It has no `workspace_id`, so a service account limited to one workspace is not supported. |
| `portkey_secret_reference` | Routes exist |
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

- `terraform destroy` removes the workspace from state only, with a warning. It is not deleted, and `force_delete` is ignored: nothing inside the workspace is deleted either. Resources in your configuration are still destroyed through their own entries.
- Changing `name` or `description` is rejected at plan time: Prisma AIRS ignores those changes made through the
  API. Change them in Strata Cloud Manager and make the configuration match. Removing `description` from the
  configuration counts as a change, so after importing a workspace that has a description, set it to the same value.
  The `icon` can be managed here.

## Other differences

- Use the workspace **UUID**, not the slug, in `workspace_id`.
- The by-ID data sources (`portkey_config`, the two policies and `portkey_api_key`) need `workspace_id` (and
  `sub_type` for keys). `portkey_guardrail` takes it only for a workspace-level guardrail; leave it unset to read an
  organisation-level one. With a Portkey API key these attributes cannot be set.
- Importing: see below. Prisma AIRS looks most objects up inside a workspace, so their import IDs start with the workspace UUID.

## Importing

With Prisma AIRS authentication, objects that live inside a workspace are looked up by workspace as well as identifier, so
the import ID carries both:

| Resource | Import ID |
|---|---|
| `portkey_workspace` | `<workspace-id>` |
| `portkey_config`, `portkey_usage_limits_policy`, `portkey_rate_limits_policy` | `<workspace-id>:<id-or-slug>` (required) |
| `portkey_api_key` | `<workspace-id>:<service or user>:<api-key-id>` (required) |
| `portkey_guardrail`, `portkey_integration`, `portkey_mcp_integration` | `<workspace-id>:<id-or-slug>` for a workspace-level one; just `<id-or-slug>` for an organisation-level one |

```shell
terraform import portkey_config.example 6f1c2d3e-0000-4000-8000-000000000000:pc-my-config
terraform import portkey_api_key.example 6f1c2d3e-0000-4000-8000-000000000000:service:3b7e9a10-0000-4000-8000-000000000000
```

Using the bare form where the workspace is required fails with the format to use. With a Portkey API key the bare form
is unchanged.

### After importing

Importing reads the object as the API reports it, which differs from how you would normally write it in two cases.
Run `terraform plan` after an import and expect this:

- **`portkey_guardrail`: set `failOnError` in each check.** The API reports `failOnError = true` on every check, and a
  configuration that leaves it out would plan to remove it. Applying that stores nothing, and the guardrail then reads
  back as `false`, which fails open. Write `failOnError = true` (or the value you want) in each check before applying.
- **`portkey_integration`: ignore `ai_provider_id` and expect `key`.** The API reports the provider as a UUID where the
  configuration says its name (`openai`), which would force a replacement; add
  `lifecycle { ignore_changes = [ai_provider_id] }`. The API never returns the secret `key`, so the plan also shows it
  being set; that is an in-place update.

Workspaces, configs, both policy types and API keys adopt with no changes.
