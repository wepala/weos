---
title: MCP Tools
parent: Reference
layout: default
nav_order: 4
---

# MCP Tools

The WeOS MCP server exposes tools organized into four service groups. All tools use JSON Schema for input validation and return structured JSON output.

**Server details:**
- Name: `weos`
- Title: `WeOS MCP Server`
- Version: whatever `weos --version` prints for the binary you are running
- Transport: stdio

The handshake and the CLI read one value from the same binary, so a client always
sees what that binary reports: the tag it was stamped with, or `dev` — plus the
commit where the Go toolchain recorded one — for a build that cannot name a
release. Inside a binary that embeds WeOS, such as mini-me-weos or finexity, the
version reported is the WeOS dependency that binary was built against, not the
wrapper's own tag.

## Server Instructions

MCP lets a server hand a connecting client standing instructions in its answer to
`initialize`. WeOS itself sends none. A binary that embeds WeOS adds its own from an
`init()`:

```go
func init() {
    cli.RegisterMCPInstructions(`Call "orders_due" at the start of a conversation.`)
}
```

- The text is sent over stdio and over HTTP. It is one text per process, the same for
  every caller.
- Several blocks are joined in the order they were registered, one blank line apart.
  Blank text is ignored, and white space around a block is removed.
- With nothing registered, the answer carries no `instructions` field.
- Register before `cli.Execute()`. A block registered after the server is built does
  not reach that server, and logs one warning.
- Put nothing sensitive in the text. On an instance with neither OAuth nor a trusted
  issuer, a password-only one included, `/api/mcp` answers `initialize` before anybody
  signs in, so any client that can reach it can read the text.
- There is no length limit and no check for duplicates. Keep the text short: a
  connected model may carry it through a whole conversation.

Whether a client shows the text to its model is the client's choice. The built-in
assistant does not.

## Update Answers

`person_update`, `organization_update` and `resource_update` answer with the changed record,
as the matching `_get` tool does, when the caller may read it. A caller who may change the
record and not read it, such as an account owner changing another member's member-private
record, gets `{id}` alone. The change was made in both cases.

## Person Tools

Service name: `person`

### `person_create`

Create a new person.

**Input:**

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| `given_name` | string | Yes | First name |
| `family_name` | string | Yes | Last name |
| `email` | string | Yes | Email address |

**Output:** PersonOutput (id, given_name, family_name, name, email, status, created_at)

### `person_get`

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| `id` | string | Yes | Person URN |

### `person_list`

| Field | Type | Required | Default | Description |
|-------|------|----------|---------|-------------|
| `cursor` | string | No | | Pagination cursor |
| `limit` | int | No | 20 | Max items (1-100) |

**Output:** `{data: PersonOutput[], cursor: string, has_more: bool}`

### `person_update`

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| `id` | string | Yes | Person URN |
| `given_name` | string | Yes | First name |
| `family_name` | string | Yes | Last name |
| `email` | string | No | Email address |
| `avatar_url` | string | No | Avatar image URL |
| `status` | string | No | `"active"` or `"archived"` |

### `person_delete`

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| `id` | string | Yes | Person URN |

**Output:** `{success: bool}`

---

## Organization Tools

Service name: `organization`

### `organization_create`

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| `name` | string | Yes | Display name |
| `slug` | string | Yes | URL-safe identifier |

**Output:** OrganizationOutput (id, name, slug, description, url, logo_url, status, created_at)

### `organization_get`

| Field | Type | Required |
|-------|------|----------|
| `id` | string | Yes |

### `organization_list`

| Field | Type | Required | Default |
|-------|------|----------|---------|
| `cursor` | string | No | |
| `limit` | int | No | 20 |

### `organization_update`

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| `id` | string | Yes | Organization URN |
| `name` | string | Yes | Display name |
| `slug` | string | No | URL slug |
| `description` | string | No | Description |
| `url` | string | No | Website URL |
| `logo_url` | string | No | Logo image URL |
| `status` | string | No | `"active"` or `"archived"` |

### `organization_delete`

| Field | Type | Required |
|-------|------|----------|
| `id` | string | Yes |

---

## Resource Type Tools

Service name: `resource-type`

### `resource_type_create`

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| `name` | string | Yes | Display name |
| `slug` | string | Yes | URL-safe identifier |
| `description` | string | No | Description |
| `context` | object | No | JSON-LD context |
| `schema` | object | No | JSON Schema for validation |

**Output:** ResourceTypeOutput (id, name, slug, description, context, schema, status, created_at)

### `resource_type_get`

| Field | Type | Required |
|-------|------|----------|
| `id` | string | Yes |

### `resource_type_list`

| Field | Type | Required | Default | Description |
|-------|------|----------|---------|-------------|
| `cursor` | string | No | | Pagination cursor |
| `limit` | int | No | 20 | Max items (1-100) |
| `includeAll` | bool | No | false | Include value objects and abstract types |

### `resource_type_update`

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| `id` | string | Yes | Resource type URN |
| `name` | string | Yes | Display name |
| `slug` | string | No | URL slug |
| `description` | string | No | Description |
| `context` | object | No | JSON-LD context |
| `schema` | object | No | JSON Schema |
| `status` | string | No | `"active"` or `"archived"` |

### `resource_type_delete`

| Field | Type | Required |
|-------|------|----------|
| `id` | string | Yes |

### `resource_type_preset_list`

No input required.

**Output:** `{presets: [{name, description, types: [slug]}]}`

### `resource_type_preset_install`

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| `name` | string | Yes | Preset name (core, website, events, tasks, knowledge, ecommerce, meal-planning) |
| `update` | bool | No | Update existing types instead of skipping |

**Output:** `{created: [slug], updated: [slug], skipped: [slug]}`

---

## Resource Tools

Service name: `resource`

### `resource_create`

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| `type_slug` | string | Yes | Resource type slug |
| `data` | object | Yes | Resource data (JSON matching the type's schema) |

**Output:** ResourceOutput (id, type_slug, data, status, created_at)

### `resource_get`

| Field | Type | Required |
|-------|------|----------|
| `id` | string | Yes |

### `resource_list`

| Field | Type | Required | Default | Description |
|-------|------|----------|---------|-------------|
| `type_slug` | string | Yes | | Resource type slug |
| `cursor` | string | No | | Pagination cursor |
| `limit` | int | No | 20 | Max items (1-100) |
| `sort_by` | string | No | | Column name to sort by |
| `sort_order` | string | No | | `"asc"` or `"desc"` |

### `resource_update`

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| `id` | string | Yes | Resource URN |
| `data` | object | Yes | Updated resource data |

### `resource_delete`

| Field | Type | Required |
|-------|------|----------|
| `id` | string | Yes |

---

## Pagination

All list operations use cursor-based pagination:

```json
{
  "data": [...],
  "cursor": "eyJpZCI6Imxhc3QtaWQifQ==",
  "has_more": true
}
```

Pass the `cursor` value from the response as the `cursor` parameter in the next request to get the next page. When `has_more` is `false`, there are no more results.
