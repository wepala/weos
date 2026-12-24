---
title: API Endpoints
parent: Reference
layout: default
nav_order: 3
---

# API Endpoints

All API routes are prefixed with `/api`. Non-API paths serve the embedded SPA frontend.

## Public Endpoints

### Health

| Method | Path | Response |
|--------|------|----------|
| GET | `/api/health` | `{"status": "ok"}` |

### Authentication (OAuth mode)

| Method | Path | Description |
|--------|------|-------------|
| GET | `/api/auth/login` | Redirect to Google sign-in |
| GET | `/api/auth/callback` | OAuth callback handler |
| GET | `/api/auth/me` | Current user profile |
| POST | `/api/auth/logout` | End session |

In development mode (no OAuth), `/api/auth/me` returns a dev user based on the `X-Dev-Agent` header (default: `admin@weos.dev`).

## Resource Types

| Method | Path | Description | Request Body |
|--------|------|-------------|-------------|
| POST | `/api/resource-types` | Create a resource type | `{name, slug, context?}` |
| GET | `/api/resource-types` | List resource types | Query: `cursor`, `limit` (default 20), `includeAll` |
| GET | `/api/resource-types/:id` | Get a resource type | |
| PUT | `/api/resource-types/:id` | Update a resource type | `{name?, slug?, description?, context?, schema?, status?}` |
| DELETE | `/api/resource-types/:id` | Delete a resource type | |

**Response format:**
```json
{
  "id": "urn:type:blog-post",
  "name": "Blog Post",
  "slug": "blog-post",
  "description": "A blog post entry",
  "context": {"@vocab": "https://schema.org/", "@type": "BlogPosting"},
  "schema": {"type": "object", "properties": {...}},
  "status": "active",
  "created_at": "2026-04-05T12:00:00Z"
}
```

## Resource Type Presets

| Method | Path | Description |
|--------|------|-------------|
| GET | `/api/resource-types/presets` | List available presets |
| POST | `/api/resource-types/presets/:name` | Install a preset (query: `update=true` to sync existing types) |

**Install response:**
```json
{
  "created": ["menu", "menu-item"],
  "updated": [],
  "skipped": []
}
```

## Dynamic Resources

Resources are accessed under `/api` with their type slug:

| Method | Path | Description | Request Body |
|--------|------|-------------|-------------|
| POST | `/api/:typeSlug` | Create a resource | JSON data matching the type's schema |
| GET | `/api/:typeSlug` | List resources | Query: `cursor`, `limit`, `sort_by`, `sort_order`, `_filter[field][op]=value` |
| GET | `/api/:typeSlug/:id` | Get a resource | |
| PUT | `/api/:typeSlug/:id` | Update a resource | JSON data |
| DELETE | `/api/:typeSlug/:id` | Delete a resource | |

**Query parameters for list:**

| Parameter | Description | Example |
|-----------|-------------|---------|
| `cursor` | Pagination cursor from previous response | |
| `limit` | Items per page (default: 20) | `?limit=50` |
| `sort_by` | Column to sort by | `?sort_by=created_at` |
| `sort_order` | `asc` or `desc` | `?sort_order=desc` |
| `_filter[field][op]` | Filter by field with operator | `?_filter[status][eq]=active` |
| `filter_field` + `filter_value` | Simple field filter | `?filter_field=status&filter_value=active` |

**Response format:**
```json
{
  "id": "urn:task:abc123",
  "type_slug": "task",
  "data": {"@graph": [...]},
  "status": "active",
  "created_at": "2026-04-05T12:00:00Z"
}
```

**List response:**
```json
{
  "data": [...],
  "cursor": "next-page-token",
  "has_more": true
}
```

Supports `Accept: application/ld+json` header for JSON-LD responses.

A `PUT` that succeeds, here and on `/api/persons` and `/api/organizations`, answers `200` with the record to a caller who may read it, and `204` with no body to a caller who may change the record and not read it. That is, for example, an owner or admin changing another member's record of a type declared member-private, once the account fence is armed.

## Persons

| Method | Path | Description | Request Body |
|--------|------|-------------|-------------|
| POST | `/api/persons` | Create a person | `{given_name, family_name, email?}` |
| GET | `/api/persons` | List persons | Query: `cursor`, `limit` |
| GET | `/api/persons/:id` | Get a person | |
| PUT | `/api/persons/:id` | Update a person | `{given_name?, family_name?, email?, avatar_url?, status?}` |
| DELETE | `/api/persons/:id` | Delete a person | |

**Response format:**
```json
{
  "id": "urn:person:abc123",
  "given_name": "Jane",
  "family_name": "Smith",
  "name": "Jane Smith",
  "email": "jane@example.com",
  "avatar_url": "",
  "status": "active",
  "created_at": "2026-04-05T12:00:00Z"
}
```

The `name` field is auto-computed from `given_name` + `family_name`.

A `PUT` that leaves `status` out keeps the stored one.

## Organizations

| Method | Path | Description | Request Body |
|--------|------|-------------|-------------|
| POST | `/api/organizations` | Create an organization | `{name, slug}` |
| GET | `/api/organizations` | List organizations | Query: `cursor`, `limit` |
| GET | `/api/organizations/:id` | Get an organization | |
| GET | `/api/organizations/:id/members` | List organization members | Query: `cursor`, `limit` |
| PUT | `/api/organizations/:id` | Update an organization | `{name?, slug?, description?, url?, logo_url?, status?}` |
| DELETE | `/api/organizations/:id` | Delete an organization | |

## Users (Admin)

| Method | Path | Description | Request Body |
|--------|------|-------------|-------------|
| GET | `/api/users` | List one page of the members of the caller's account, with their role in it | Query: `cursor`, `limit` |
| GET | `/api/users/:id` | Get a member of the caller's account (404 for anyone else) | |
| PUT | `/api/users/:id` | Update a member of the caller's account (name, role in that account; 404 for anyone else) | `{name?, role?}` |

All three routes require the owner or admin role in the account the caller acts in. A session or
token that names no active account is refused with `401` and the code `unscoped_session`; the routes
never choose one of the caller's accounts for them.

`PUT /api/users/:id` refuses a role change that would leave the account with no owner — demoting
the only owner, the caller included — with `400` and the code `last_owner_required`. Nothing in the
request is saved, the name included. Add a second owner first, then change the first one's role.

**Upgrading an existing instance.** Before these routes were scoped to the caller's account, a role
change made by an owner or admin of any account was saved into the instance's first account, and
those memberships are still honored. Run `weos account audit-members` against the server's
database to list them; see [CLI Commands](cli.md#weos-account-audit-members) for what it lists and
how to remove a row. The command changes nothing.

`GET /api/users` is paginated. A page holds 100 members unless `limit` names another size, and never
more than 500; a larger `limit` is cut to 500. Members are ordered by id. The response carries
`cursor` and `has_more`: while `has_more` is `true`, send `cursor` back as `?cursor=` to get the next
page.

## Settings

### Sidebar

| Method | Path | Description |
|--------|------|-------------|
| GET | `/api/settings/sidebar` | Get sidebar configuration (query: `role` for role-specific view) |
| PUT | `/api/settings/sidebar` | Update sidebar configuration |

**Sidebar format:**
```json
{
  "hidden_slugs": ["web-page-element"],
  "menu_groups": {
    "Content": ["article", "blog-post"],
    "Structure": ["web-site", "web-page"]
  }
}
```

### Roles

| Method | Path | Description |
|--------|------|-------------|
| GET | `/api/settings/roles` | Get role list |
| PUT | `/api/settings/roles` | Update role list: `{roles: ["admin", "editor", "viewer"]}` |

### Role Access

| Method | Path | Description |
|--------|------|-------------|
| GET | `/api/settings/role-access` | Get role-to-resource access map |
| PUT | `/api/settings/role-access` | Update role-to-resource access map |

## Impersonation (Admin)

| Method | Path | Description | Request Body |
|--------|------|-------------|-------------|
| POST | `/api/admin/impersonate` | Start impersonating a user | `{agent_id}` |
| POST | `/api/admin/stop-impersonation` | Stop impersonating | |
| GET | `/api/admin/impersonation-status` | Check impersonation status | |

An owner or admin may impersonate a member of the account they act in. An impersonation is judged on every request; one that no longer passes is refused with `403` and the code `impersonation_target_not_member`, and its cookie is cleared, so the next request is the caller's own.

With `ACCOUNT_IMPERSONATION=off` nobody may. `POST /api/admin/impersonate` answers every signed-in caller `403` with the code `impersonation_disabled`, before it looks at their role or at the person named, and sets no cookie. An impersonation already under way ends at its next request, which is refused with `403` and the code `impersonation_target_not_member`, as one that no longer passes; the person need not have left the account. A request to start another is refused with that code too, and the one after it gets `impersonation_disabled`. `GET /api/auth/me` is not refused: it clears the cookie and answers for the person signed in. Stopping one still works. See [Environment Variables]({% link _reference/environment-variables.md %}).

## Resource Permissions

| Method | Path | Description | Request Body |
|--------|------|-------------|-------------|
| POST | `/api/:typeSlug/:id/permissions` | Grant permissions | `{agent_id, actions[]}` |
| GET | `/api/:typeSlug/:id/permissions` | List permissions | |
| DELETE | `/api/:typeSlug/:id/permissions/:agentId` | Revoke permissions | |

Once the account fence is armed (`ACCOUNT_MODE` `single` or `shared`, and no record names no account), a grant never carries a read across accounts. So `POST` refuses a grantee who is not a member of the record's account, and any grant on a record the instance owns, with `422` and the code `grantee_not_in_account`. Off mode, and an instance whose fence is not armed yet, accept the grant as before.

The permissions on a record are managed by its creator and by the owners and admins of its account. Once the fence is armed, a record of a type declared member-private is the exception:

- Only its creator manages them. Anybody else, the account's owners and admins included, gets `404`, the answer a read of the record gives them. A person who reads the record by a grant gets `403`.
- **An account adoption is the one other way a read is granted.** An operator who runs [`weos maintenance adopt-account`]({% link _reference/cli.md %}#weos-maintenance-adopt-account) with `--write` moves the records of an account that has no members, and gives the owner or admin named by `--agent` a read grant on each one, a member-private record included.
- A grant made before the fence armed, or before this rule, keeps opening the record, whoever made it. The creator can list the grants and revoke one.
- The account's owners and admins still change and delete the record.
- A record that names no creator stays open to the account's owners and admins: they read it and manage its permissions. Adopting old records (`weos maintenance assign-owner --sole-account`) gives them an account and not a creator, so a record that named no creator before still names none.
- **When a creator leaves the account**, nobody is left who can grant a read of their member-private records. The account's owners and admins can delete them, and cannot read them without a grant made earlier. Have the member grant the read, or export what the account must keep, before you remove them.

## Error Responses

| Status | Meaning |
|--------|---------|
| 400 | Bad request (validation error) |
| 401 | Not authenticated |
| 403 | Not authorized (insufficient role/permissions) |
| 404 | Resource not found |
| 500 | Internal server error |

Error response format:
```json
{
  "message": "resource not found"
}
```
