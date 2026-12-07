---
title: Create a Behavior
parent: How-to Guides
layout: default
nav_order: 9
---

# Create a Behavior

This guide walks through creating a custom behavior that attaches domain logic to a resource type. We will build a behavior for a "blog-post" type that auto-generates a URL slug from the title.

## Prerequisites

- A working WeOS development environment (`make build` succeeds)
- A preset that defines the resource type you want to add behavior to (see [Creating a Preset]({% link _tutorials/creating-a-preset.md %}))

> **Note:** This guide uses the module import path `github.com/wepala/weos/v3/...`, which matches the `go.mod` declaration (`module github.com/wepala/weos/v3`).

## 1. Create the Behavior Struct

In your preset package (e.g. `application/presets/blog/`), create a struct that embeds `entities.DefaultBehavior` and overrides the hooks you need. All imports use the module path from `go.mod` (currently `weos/v3`):

```go
package blog

import (
    "context"
    "encoding/json"
    "fmt"
    "strings"

    "github.com/wepala/weos/v3/domain/entities"
)

type blogPostBehavior struct {
    entities.DefaultBehavior
}
```

Embedding `DefaultBehavior` means every hook you do not override is a no-op pass-through.

## 2. Implement the Hooks

Override only the hooks your behavior requires. For auto-generating a URL slug:

```go
func (b *blogPostBehavior) BeforeCreate(
    ctx context.Context, data json.RawMessage, rt *entities.ResourceType,
) (json.RawMessage, error) {
    return injectSlug(data)
}

func (b *blogPostBehavior) BeforeUpdate(
    ctx context.Context, _ *entities.Resource, data json.RawMessage, rt *entities.ResourceType,
) (json.RawMessage, error) {
    return injectSlug(data)
}

func injectSlug(data json.RawMessage) (json.RawMessage, error) {
    var m map[string]any
    if err := json.Unmarshal(data, &m); err != nil {
        return nil, fmt.Errorf("invalid blog post data: %w", err)
    }
    if title, ok := m["title"].(string); ok && m["urlSlug"] == nil {
        m["urlSlug"] = strings.ToLower(strings.ReplaceAll(title, " ", "-"))
    }
    return json.Marshal(m)
}
```

### Hook Selection Guide

| When you need to... | Use this hook |
|---------------------|---------------|
| Transform or enrich input data | `BeforeCreate` / `BeforeUpdate` |
| Validate business rules before commit | `BeforeCreateCommit` / `BeforeUpdateCommit` |
| Prevent deletion based on a condition | `BeforeDelete` |
| Trigger side effects after persistence | `AfterCreate` / `AfterUpdate` / `AfterDelete` |

## 3. Register the Behavior in the Preset

In your preset's `Register` function, include the behavior in the `Behaviors` map keyed by the resource type slug:

```go
package blog

import (
    "github.com/wepala/weos/v3/application"
    "github.com/wepala/weos/v3/domain/entities"
)

func Register(registry *application.PresetRegistry) {
    registry.MustAdd(application.PresetDefinition{
        Name:        "blog",
        Description: "Blog content types",
        Types: []application.PresetResourceType{
            application.NewPresetType("BlogPost", "blog-post",
                "A blog post",
                `{"@vocab": "https://schema.org/"}`,
                `{
                    "type": "object",
                    "properties": {
                        "title":   {"type": "string"},
                        "urlSlug": {"type": "string"},
                        "body":    {"type": "string"}
                    },
                    "required": ["title"]
                }`,
            ),
        },
        Behaviors: map[string]application.BehaviorFactory{
            "blog-post": application.StaticBehavior(&blogPostBehavior{}),
        },
    })
}
```

The slug key (`"blog-post"`) must match the resource type's slug exactly.

`Behaviors` is a map of **factory functions**, not pre-built instances. Factories are
invoked at startup, after the dependency injection container is wired, so a behavior
can close over real repositories and loggers. For a behavior with no service
dependencies (like the one above), `application.StaticBehavior` wraps a plain instance.

## 3a. Inject Application Services

If your behavior needs a repository or logger, write a real factory instead of
`StaticBehavior`. The factory receives a populated `application.BehaviorServices`:

| Field | Type | Use for |
|---|---|---|
| `Resources` | `repositories.ResourceRepository` | reading other resources (queries, lookups) |
| `Triples` | `repositories.TripleRepository` | reading relationships between resources |
| `ResourceTypes` | `repositories.ResourceTypeRepository` | loading a type's schema/context (e.g. to call `application.EdgeValue`) |
| `Logger` | `entities.Logger` | structured logging |
| `Writer` | `application.ResourceWriter` | **creating, updating, or deleting other resources** through the full service pipeline; it also offers `application.ResourceBatchWriter` for [writing many at once](#writing-many-resources-at-once) |

Example (showing imports):

```go
import (
    "github.com/wepala/weos/v3/application"
    "github.com/wepala/weos/v3/domain/entities"
    "github.com/wepala/weos/v3/domain/repositories"
)

type blogPostBehavior struct {
    entities.DefaultBehavior
    resources repositories.ResourceRepository
    logger    entities.Logger
}

func newBlogPostBehavior(s application.BehaviorServices) entities.ResourceBehavior {
    return &blogPostBehavior{resources: s.Resources, logger: s.Logger}
}

// In Register():
Behaviors: map[string]application.BehaviorFactory{
    "blog-post": newBlogPostBehavior,
},
```

The factory is called once, at startup, by `application.ProvideResourceBehaviorRegistry`.

### Creating or updating other resources

When a hook needs to write *other* resources (not just transform the current
one), use `services.Writer`. It is a `ResourceWriter` that forwards to the real
`ResourceService`, so writes go through schema validation, JSON-LD graph
assembly, triple extraction, event recording, UnitOfWork commit, and nested
behavior dispatch — i.e. creating a resource from a behavior runs that
resource's own behaviors in turn.

Example: a `comment` behavior that bumps a `replyCount` on the parent post:

```go
type commentBehavior struct {
    entities.DefaultBehavior
    writer    application.ResourceWriter
    resources repositories.ResourceRepository
    types     repositories.ResourceTypeRepository
    logger    entities.Logger
}

func newCommentBehavior(s application.BehaviorServices) entities.ResourceBehavior {
    return &commentBehavior{
        writer:    s.Writer,
        resources: s.Resources,
        types:     s.ResourceTypes,
        logger:    s.Logger,
    }
}

func (b *commentBehavior) AfterCreate(ctx context.Context, r *entities.Resource) error {
    commentType, err := b.types.FindBySlug(ctx, r.TypeSlug())
    if err != nil {
        return err
    }
    postID := application.EdgeValue(r.Data(), commentType.Context(), "postId")
    if postID == "" {
        return nil
    }
    post, err := b.resources.FindByID(ctx, postID)
    if err != nil {
        return err
    }
    // Build newData by round-tripping post.Data() through json.Unmarshal /
    // json.Marshal and incrementing the replyCount field. Preserve `@id` and
    // `@context` on the result — Update revalidates the full JSON-LD graph
    // and will reject a payload that has lost them.
    _, err = b.writer.Update(ctx, application.UpdateResourceCommand{
        ID:   post.GetID(),
        Data: newData,
    })
    return err
}
```

Behavior cascades are bounded: `ResourceService` caps the nesting depth
(see `maxBehaviorRecursionDepth` in `application/resource_service.go`) to
catch accidental cycles. If you hit that limit, you probably have a loop —
check that two behaviors aren't triggering each other indefinitely.

### Writing many resources at once

A hook that expands one resource into many — a schedule into its occurrences, an
import into its rows — can write them as a **batch**. Call
`application.WriteBatch` with the same `services.Writer`:

```go
// AfterCreate expands the schedule. The create has already committed, and an
// error returned from an After hook is only logged — the caller of the create
// is told it succeeded — so the hook records the outcome ON the schedule.
func (b *scheduleBehavior) AfterCreate(ctx context.Context, r *entities.Resource) error {
    return b.expand(ctx, r)
}

// expand writes the occurrences the schedule does not have yet. It can be
// called again after a failure or a restart: it skips what is already written.
func (b *scheduleBehavior) expand(ctx context.Context, r *entities.Resource) error {
    missing := b.missingOccurrences(ctx, r) // your own: all of them, less the ones already written
    res, err := application.WriteBatch(ctx, b.writer, len(missing),
        func(ctx context.Context, w application.ResourceWriter, i int) error {
            _, err := w.Create(ctx, application.CreateResourceCommand{
                TypeSlug: "occurrence",
                Data:     missing[i],
            })
            return err
        })
    // res.Written occurrences are committed, whether err is nil or not.
    status := "complete"
    if err != nil {
        status = "partial" // the rest are not written
    }
    // Your own: the schedule's data with its expansion fields set — the status,
    // how many are written, and err's text. A user sees them on the schedule,
    // and so does the code that calls expand again.
    _, updateErr := b.writer.Update(ctx, application.UpdateResourceCommand{
        ID:   r.GetID(),
        Data: withExpansion(r, status, res.Written, err),
    })
    return errors.Join(err, updateErr) // logged by the service
}
```

Declare the fields the hook writes (`expansionStatus`, say) in the schedule's
schema. Set the status to `pending` in `BeforeCreate`, so that a schedule
whose expansion never finished says so too — see the crash rule below.

Every write still runs its own behaviors, schema validation and events. What
changes is how they are committed: the items are written in chunks
(`application.DefaultBatchChunkSize`, or `application.WithBatchChunkSize(n)`),
and each chunk — its event appends **and** its synchronous projections — is one
database transaction instead of several per resource. On a small host that is
about half the CPU of the same writes made one by one.

Rules a batch must keep (see `application.ResourceBatchWriter` for the full
contract):

- **A read inside the batch does not see the batch's own writes.** Only *leaf*
  writes belong in a batch: writes whose behaviors read nothing the same batch
  writes. Write a resource at most once per batch, and do not make one item
  depend on reading another item of the same batch.
- **A chunk is all or nothing; the batch is not.** If anything in a chunk fails
  — a write, a behavior, a projection — that whole chunk is rolled back and no
  subscriber ever sees its events. Chunks committed before it stay committed.
  The error is an `*application.BatchError` naming the chunk and the item, and
  `BatchResult.Written` says how many items are written, so the hook can retry
  the rest or take the written ones back.
- **An error from an After hook reaches nobody.** The service logs it and the
  write that ran the hook still reports success. A batch started from
  `AfterCreate` that stops half-way must therefore leave a record a user or a
  later call can read, as the example does.
- **A crash leaves no error at all.** If the process dies in the middle of a
  batch, the chunks it had committed stay committed, the open chunk is rolled
  back by the database, and no `BatchError` exists anywhere. A retry of the
  whole expansion would write the committed items a second time. So a retry
  must either skip the items already written (the example's
  `missingOccurrences`) or make writes that are safe to repeat.
- **An entity returned by a write of a rolled-back chunk is spent.** Its events
  were cleared when they were appended, and the append was rolled back. Do not
  write it again; load the resource again first.
- **A conflict on a stale row is repaired after the rollback.** When an update
  or a delete in a chunk conflicts because the resource's read row was behind
  the event store, the chunk rolls back, the row is repaired, and
  `BatchError.Repaired` lists the resource. Rebuild the batch from the repaired
  rows and run it again.
- **After hooks run after the chunk commits**, in write order.
- **Make the writes on the goroutine the item function is called on**, with the
  `ctx` and the writer it is given.
- **Any write made inside a chunk must use the chunk's transaction.** That
  includes a `Before` hook of a resource type written in the batch, and a
  synchronous event handler. Writes through `services.Writer` do so by
  themselves when they are given the hook's `ctx`, and so do the writes of
  `services.Resources` and `services.Triples`. `services.ResourceTypes` does
  not join a transaction: do not save a resource type from a hook that can run
  inside a batch. Code that opens its own transaction on the database waits for
  the lock its own chunk holds: on SQLite it stalls for the busy timeout (15
  seconds) and then fails with "database is locked". Take the handle from
  `subscriptions.TxFromContext(ctx)` when that is not nil.
- **Before hooks run while the chunk holds the database's writer.** On SQLite
  every other write waits for the whole chunk, and nothing bounds how long a
  chunk's hooks may take. Keep slow work — a network call — out of the `Before`
  hooks of a type that is written in batches, or pass a smaller
  `WithBatchChunkSize`.

`WriteBatch` works with any `ResourceWriter`. When the writer or the database
cannot batch (a test fake, an in-memory SQLite database, a database handle
whose connection pool is limited to one connection), it makes the same
writes one by one and reports `BatchResult.Batched == false`, so the hook needs
no second code path. The server logs one line at start-up saying whether write
batches are available on its database, and each chunk logs its size and
duration.

`WriteBatch` refuses a context that carries a database transaction it did not
open — the context a background subscriber's handler runs under, or one you
attached a transaction to yourself. It returns `ErrWriteBatchInTransaction`
and writes nothing: a resource written under such a transaction would get its
events and no resource row. Call it under a context without that transaction.
A batch started inside another batch is fine: its writes join the open chunk.

#### A synchronous event handler and a batch

One by one, a synchronous handler runs after its event is committed. Inside a
chunk it runs **before** the commit, in the chunk's transaction, and the chunk
may still roll back. Two rules follow for a handler registered on the
synchronous dispatcher:

- Its database writes go through a repository under the handler's `ctx`, so
  they join the chunk's transaction and commit or roll back with it.
- An effect outside the database — dropping a cache, marking an in-memory
  registry dirty — goes through `application.AfterWriteCommit(ctx, fn)`. It
  runs `fn` at once outside a chunk and after the commit inside one, and never
  for a chunk that rolls back. Made directly, the effect would run for writes
  no reader can see yet.

A synchronous handler must not write a resource through the resource service:
inside a chunk that fails the chunk.

## 4. Register the Preset

Add your preset to the `RegisterAll` function in `application/presets/register.go`, which is where all built-in presets are registered. This function is called by `presets.NewDefaultRegistry()`, which is used by the CLI (`internal/cli/di.go`, `internal/cli/serve.go`) and the MCP server:

```go
import "github.com/wepala/weos/v3/application/presets/blog"

func RegisterAll(registry *application.PresetRegistry) {
    core.Register(registry)
    // ...existing presets...
    blog.Register(registry)  // add your preset here
}
```

## 5. Test the Behavior

Write a unit test that calls the behavior hooks directly:

```go
func TestBlogPostBehavior_InjectsSlug(t *testing.T) {
    b := &blogPostBehavior{}
    input := json.RawMessage(`{"title": "My First Post"}`)

    output, err := b.BeforeCreate(context.Background(), input, nil)
    require.NoError(t, err)

    var m map[string]any
    require.NoError(t, json.Unmarshal(output, &m))
    assert.Equal(t, "my-first-post", m["urlSlug"])
}
```

Run with:

```bash
go test -v -run TestBlogPostBehavior ./application/presets/blog/
```

## Real-World Example

The core preset's `personBehavior` (`application/presets/core/preset.go`) computes a full `name` field by concatenating `givenName` and `familyName`. It overrides `BeforeCreate` and `BeforeUpdate` — the same pattern shown above.

## Further Reading

- [Behaviors (Explanation)]({% link _explanation/behaviors.md %}) — architectural rationale and the Type Object pattern
- [Creating a Preset]({% link _tutorials/creating-a-preset.md %}) — how to bundle resource types and behaviors into a preset
