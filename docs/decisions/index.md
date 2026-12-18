---
title: Architecture Decision Records
layout: default
nav_order: 6
has_children: true
---

# Architecture Decision Records

Architecture Decision Records (ADRs) capture significant technical decisions made during the development of WeOS. Each record describes the context, options evaluated, and the rationale behind the chosen approach.

| ADR | Status | Date |
|-----|--------|------|
| [Event Handler Data Availability]({% link decisions/event-handler-data-availability.md %}) | Accepted (Option 5) | 2026-04-04 |
| [Transaction ID and Projection Consolidation]({% link decisions/transaction-id-and-projection-consolidation.md %}) | Accepted (Implemented) | 2026-04-04 |
| [Injecting Services into ResourceBehavior]({% link decisions/behavior-service-injection.md %}) | Accepted (Implemented) | 2026-04-07 |
| [Cross-Resource Writes from ResourceBehavior Hooks]({% link decisions/behavior-resource-writer.md %}) | Accepted (Implemented) | 2026-04-07 |
| [Admin Index Override for Thin-Wrap Binaries]({% link decisions/admin-index-override.md %}) | Proposed | 2026-04-14 |
| [Cross-Preset Link Definitions]({% link decisions/cross-preset-link-definitions.md %}) | Accepted (Implemented) | 2026-04-19 |
| [Projection Schema Migration]({% link decisions/projection-schema-migration.md %}) | Accepted (Implemented) | 2026-08-06 |
| [A Projection Clears an Omitted Property]({% link decisions/projection-clears-omitted-properties.md %}) | Accepted (Implemented) | 2026-08-30 |
| [Release Tag Scheme]({% link decisions/release-tag-scheme.md %}) | Accepted | 2026-08-31 |
| [What Core Carries for WeHungry — the Food Types, a Folder per Account, and Erasure of an Account]({% link decisions/wehungry-food-types-uploads-and-account-erasure.md %}) | Accepted | 2026-09-10 |
| [Trusted-Issuer Login Assertion]({% link decisions/trusted-issuer-login-assertion.md %}) | Proposed | 2026-09-12 |
| [Door-Initiated Token Revocation]({% link decisions/door-initiated-token-revocation.md %}) | Proposed | 2026-09-16 |
| [An Account Erasure Participant]({% link decisions/account-erasure-participant.md %}) | Accepted (Implemented) | 2026-09-17 |
| [An MCP Filter Can Read the Stored Document]({% link decisions/mcp-filter-reads-document-property.md %}) | Accepted (Implemented) | 2026-10-26 |
| [A PostgreSQL Lexical Index, and a Type Filter on Lexical Search]({% link decisions/postgres-lexical-index.md %}) | Accepted (Implemented) | 2026-11-11 |
| [An Any-Word Match Mode on Lexical Search]({% link decisions/lexical-any-word-match.md %}) | Accepted (Implemented) | 2026-11-12 |
| [An Ownerless Resource Is Given Its Owner Through the Event Stream]({% link decisions/resource-account-assigned.md %}) | Accepted (Implemented) | 2026-11-13 |
| [A Synchronous Projection Runs Detached From the Request, Under a Time Bound, and Logs Its Failure]({% link decisions/synchronous-projection-detached-and-bounded.md %}) | Accepted (Implemented) | 2026-12-01 |
| [Memory Consolidation Checkpoints At-Least-Once, So Its Model Call Does Not Hold the SQLite Writer]({% link decisions/consolidation-checkpoints-at-least-once.md %}) | Accepted (Implemented) | 2026-12-04 |
| [A Batch of Resource Writes Shares One Transaction per Chunk, With Its Projections]({% link decisions/resource-write-batch.md %}) | Accepted (Implemented) | 2026-12-05 |
| [The Upload Bucket Is the Store of Record, and the Local Upload Folder Is a Read-Through Cache]({% link decisions/uploads-bucket-is-store-of-record.md %}) | Accepted (Implemented) | 2026-12-18 |
