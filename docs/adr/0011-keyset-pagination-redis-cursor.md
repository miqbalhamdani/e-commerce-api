# 0011 — Public `page`/`limit` pagination, keyset internals with a Redis cursor map

- **Status:** Accepted
- **Date:** 2026-08-11
- **Traceability:** cross-feature contract **item 11**; ruling **R9** (second bullet); `e-commerce-api/product/cursor.go:61–68`, `product/cursor_test.go:62`, `product/store_test.go:942–950`

## Context

`docs/03-API-Spec.md` gives products a page-numbered list API. Deep OFFSET
paging degrades badly on a large catalog, but changing the public contract to
opaque cursors would break the documented API and the paging UI.

## Decision

**The API keeps `page`/`limit`.** Internally the store uses **keyset**
pagination, with a Redis page-cursor map at `prod:cur:{org}:{filterKey}`,
TTL 120s (`product/cursor.go:68`). A bounded `OFFSET` is the self-healing cold
path when the cursor is missing or expired, so an evicted key costs latency, not
correctness.

`total` is computed with a **scalar subquery**, not `count(*) OVER ()` — R9
records that the window form is *silently wrong* under a keyset predicate,
because the window sees only the keyset-filtered rows.

Free-text search sits behind a `Searcher` seam that returns **ordered IDs plus a
total only**. Hydration stays in Postgres under RLS. `tags` are not matched by
free-text `q` (R9). There is **no product-row caching**.

## Consequences

- A future Meilisearch swap changes no response shape, and a leaked ID from the
  search index degrades to a missing row rather than a data disclosure, because
  hydration is still RLS-scoped.
- Cursor keys are org-prefixed and asserted to be so (`cursor_test.go:62`), and
  a test checks that one org's operations never create keys under another's
  prefix (`store_test.go:942–950`).
- Redis is a performance dependency here, not a correctness one — unlike the
  upload intent in ADR 0008, which is correctness-critical.
- The 120s TTL means a user idling mid-list falls back to OFFSET on resume.
