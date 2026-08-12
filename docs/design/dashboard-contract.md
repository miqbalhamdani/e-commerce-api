# `dashboard` — Feature Contract

**Status:** Implemented (wave 3). Package `github.com/escape/e-commerce-api/dashboard`.
**Audience:** phase-3 frontend, and the wave-3 backends that must invalidate its cache
(csv-import-export, billing, team-settings).

> This file is the interface. Code against it. **Phase 3 must never read the Go
> source.** If something you need is missing here, that is a bug in this file —
> say so rather than reading around it.

Read alongside `auth-tenancy-contract.md` (envelope, identity, RBAC, Redis
namespacing). Everything in it is law here.

**No migration.** This feature owns no table, adds no column and adds no index.
`testutil.TenantTables` is unchanged — confirmed, not assumed: there is no new
RLS table to append, and `migrations/` still ends at `0004_product_images.sql`.
Migrations `0005` and `0006` belong to csv-import and billing respectively.

---

## 1. The endpoint

| Method | Path | Role | Success |
|---|---|---|---|
| GET | `/v1/dashboard/stats` | admin, manager, viewer | 200 |

- **No query parameters.** Not paginated, no `meta`, no `limit`. The feed is a
  fixed 20. Unknown query strings are ignored — `?limit=abc` is a 200, not a
  400. **This endpoint can never return 400.**
- Mounted in the authenticated group **without `ReadOnlyGuard`**: a `past_due`
  organization must still be able to look at its own dashboard.
- `RequireRole` is a flat allowlist with no hierarchy.
- Rate limit: the standard 100/min/user from the group. No feature-specific
  limiter.

Errors: `401`, `403` (role not in the allowlist), `429`, `500`, `503`. That is
the whole list. Cross-tenant access is structurally impossible here (there is no
id to address), and where it could arise — an activity row pointing at another
org's entity — it renders as deleted, never as 403.

### 1.1 Response — 200

```jsonc
{
  "totals":             { "products": 342, "categories": 18 },
  "products_by_status": { "draft": 20, "active": 300, "archived": 22 },
  "recent_activity": [
    { "id": "9f1d…",
      "entity_type": "product",
      "entity_id": "3a2b…",
      "entity_name": "Blue Cotton T-Shirt",
      "entity_deleted": false,
      "action": "updated",
      "user": { "id": "77c1…", "full_name": "Jane Doe" },
      "created_at": "2026-08-11T08:45:00Z" }
  ]
}
```

| Field | Type | Guarantee |
|---|---|---|
| `totals.products` | int | **every** product row, archived included. `draft + active + archived` always equals it exactly. Asserted on every step of DASH-T01. |
| `totals.categories` | int | every category row. |
| `products_by_status` | object | all three keys **always** present, `0` when empty. Never a partial object, never an empty state — a stat card renders `0`. |
| `recent_activity` | array | ≤ 20, newest first, **org-wide**, **never `null`** (empty is `[]`). |
| `entity_name` | string \| **null** | §2 |
| `entity_deleted` | bool | §2 |
| `user` | object \| **null** | `null` for a system/worker action, and for an action whose user row was since removed (`activity_logs.user_id` is `ON DELETE SET NULL`). |
| `user.id` | uuid | a stable React key. |
| `user.full_name` | string | **`user.email` is not exposed** — not in the response, not in the query. Asserted by test. |
| `created_at` | string | UTC, `YYYY-MM-DDTHH:MM:SSZ`. |

Ordering is a **total** order: `created_at DESC, id DESC`. The id tiebreaker
matters — a bulk action writes many rows in the same instant — and it means two
identical requests return the same 20 items in the same order.

---

## 2. `entity_name` and `entity_deleted` — the semantics

`activity_logs` stores only `entity_id`. The name is denormalised into the
response by a join, and the row it points at may be gone: products are
**hard**-deleted, and categories can be deleted.

Resolution order, per row, **for `entity_type` of `product` or `category` only**:

1. the live `products.name` / `categories.name` for that id, else
2. `diff -> 'name' ->> 'old'` — the products and categories features both record
   `{name, …}` with `new: null` on a `deleted` entry precisely so the log stays
   readable after the row is gone, else
3. `null`.

`entity_deleted` is `true` when the entity type is `product` or `category` and
**no live row matched** — independent of whether step 2 recovered a name. The
two fields are orthogonal and **the UI needs both**:

| `entity_name` | `entity_deleted` | Render as |
|---|---|---|
| `"Blue Cotton T-Shirt"` | `false` | a link to `/products/{entity_id}` (or `/categories`) |
| `"Blue Cotton T-Shirt"` | `true` | plain muted text + a visible `(deleted)` suffix. **Not a link.** |
| `null` | `true` | `Deleted product` / `Deleted category`, derived from `entity_type`. Muted. Not a link. |
| `null` | `false` | an entity type this feature does not resolve. Not a link. |

`(deleted)` must be **visible text**, muted — not `sr-only`, not an icon.

### 2.1 Entity types other than product/category

`entity_type` also carries `organization`, `member`, `media`, `import`,
`export`. Those entries are **returned, not filtered** — hiding half an audit
trail is worse than an unnamed row — but they always get:

- `entity_name: null`
- `entity_deleted: false`
- no link

**This is a disclosure control, not an omission.** A viewer can already list
every product and category (`GET /products`, `GET /categories`), so those names
are not new information. Resolving a `member` or `organization` name here would
hand a viewer data the RBAC matrix denies them at `GET /members`.

The `diff.name.old` fallback is gated by the same rule: an `organization`
`updated` entry may carry `diff.name.old`, and it is **not** surfaced. Asserted
by test.

`user.full_name` **is** new information for a viewer. Accepted: it is the same
disclosure `GET /products/{id}/activity` already makes, it is a display name
inside the user's own organization, and an audit trail without an actor is not
an audit trail.

---

## 3. Cache and invalidation — **read this if you write to products, categories or memberships**

| Key | Type | TTL | Contents |
|---|---|---|---|
| `cache:dash:{org_id}:counts` | string (JSON) | **60 s** | `{"v":1,"products":342,"categories":18,"draft":20,"active":300,"archived":22,"users":3}` |

- The reserved namespace from auth-tenancy-contract §10.
- `org_id` comes from `web.MustIdent(ctx).OrgID`, **never** from a path, query
  or header value. This is the only tenant-isolation control the cache layer
  has and it is not negotiable.
- `v` is a schema version, so a shape change is a miss rather than a flush. A
  blob with the wrong `v`, or one that does not parse, is a miss.
- The blob holds **counts only** — no plan code, no limits, no role, no user
  data. That is what makes it safely shared by every member of the org, and it
  is why a plan change is reflected instantly: limits resolve live from
  `plans.json` and are never cached.
- **Fail open.** Any Redis error — miss, timeout, down, no client configured —
  falls through to the live query and serves a correct response. A cache outage
  never surfaces as a 500 or a 503 on this endpoint.

### 3.1 The activity feed is NOT cached

Deliberate. A 60s-stale feed is visible in the worst way — the user edits a
product, returns to the dashboard, and their own action is missing — and it
would buy nothing: the feed is a 20-row backward index scan plus at most 60
primary-key lookups, cheaper than the round trip it would replace.

A cache hit still opens a transaction for the feed; a cache miss computes both
in that same transaction.

### 3.2 Freshness comes from invalidation, not from the TTL

The 60s TTL is a **ceiling**, not the freshness mechanism. DASH-T01 requires
stats to be correct after CRUD, bulk and import operations, and 60 seconds is
not correct.

**Every feature that changes a counted resource must call:**

```go
import "github.com/escape/e-commerce-api/dashboard"

// AFTER db.WithTenantTx has RETURNED, and only when it returned no error.
_ = dashboard.InvalidateCounts(ctx, orgID)
```

```go
func InvalidateCounts(ctx context.Context, orgID uuid.UUID) error
```

- **After commit, never inside the transaction.** Deleting the key on a
  transaction that then rolls back is a harmless extra miss; deleting it before
  commit lets a concurrent reader repopulate the pre-commit value and pin it for
  a full TTL. The residual race — a reader landing between commit and DEL — is
  bounded by the 60s TTL, which is what the TTL is for.
- `orgID` comes from the verified identity: `web.MustIdent(ctx).OrgID` in a
  handler, or the worker's `auth.TenantRef.OrganizationID`. **Never from request
  input.**
- **Best effort.** The error is logged inside `InvalidateCounts` and also
  returned, so `_ = dashboard.InvalidateCounts(...)` still leaves a trace.
  **Never fail a mutation that already committed because of it.**
- **No Redis handle required.** The client is registered process-wide by
  `dashboard.New(pool, rdb)` in `internal/server.New`. With no client
  registered — any test that wires no Redis — the call is a silent no-op
  returning `nil`, so it is always safe to call unconditionally.

Idiomatic call site (this is exactly what `product/store.go` and
`category/store.go` do):

```go
func invalidateCounts(ctx context.Context) {
    org, ok := db.OrgFrom(ctx)
    if !ok {
        return
    }
    _ = dashboard.InvalidateCounts(ctx, org)
}
```

#### Who must call it

| Feature | Triggers | Status |
|---|---|---|
| products | create, delete, duplicate, **status change** (`PATCH` with `status` set), `POST /products/bulk` when `succeeded > 0` | **Wired by this feature.** |
| categories | create, delete | **Wired by this feature.** |
| csv-import-export | **at job completion, once — not per row.** Import creates products and may create categories. Export changes no count and must not call it. | **You must wire this.** |
| team-settings | member added, member removed, invitation accepted. (`users` is not on the wire but it is in the cached blob and billing reads it.) | **You must wire this.** |
| billing | nothing. Billing changes no counted resource. | — |

A `PATCH` that does not touch `status` deliberately does **not** invalidate — a
rename moves no number, and churning the key for it would cost a query per edit.
`POST /categories/reorder` and `PATCH /categories/{id}` likewise do not.

### 3.3 Frontend half

Server-side invalidation makes the next fetch correct; client-side invalidation
makes it *happen*. Every dashboard-affecting mutation adds `["dashboard"]` to
its `useApiMutation({ invalidate })` array. Query key for the page itself is
`["dashboard","stats"]`; other features invalidate the `["dashboard"]` prefix.

---

## 4. Counts vs quota — **billing, read this**

There are **two different measures** and conflating them is the trap.

| Measure | Answers | Products | Categories | Users |
|---|---|---|---|---|
| **Catalog total** (this endpoint) | "how big is my catalog?" | all rows, **archived included** | all rows | not on the wire |
| **Quota usage** (`plan.Usage`) | "how close am I to my limit?" | archived **excluded** | all rows | memberships |

They disagree on products **by design**, and the by-status split exists so the
quota number stays derivable from this response:

```
quota_products == products_by_status.draft + products_by_status.active
```

**`plan.Usage(ctx, tx)` is the single authority for every quota number.** Call
it directly, in-transaction and uncached, for usage bars *and* for downgrade
blocking. There is no cached usage helper on this package and there will not be
one: a cached count must never gate an enforcement decision, and a helper that
is safe for a progress bar and unsafe for a downgrade check is a footgun with
one safe use.

Creation blocking stays `plan.CheckLimit` / `CheckLimitN`, untouched.

The derivation is asserted, not assumed:
`tests/dashboard_test.go → TestCatalogCountsMatchPlanUsage` seeds drafts,
actives, archived, categories and members and requires
`draft + active == plan.Usage()[ResourceProducts].Used`, plus exact equality on
categories and users. **If products ever changes its registered
`plan.RegisterCount` query, that test fails loudly** rather than letting billing
and the dashboard show two different product counts on one screen.

### 4.1 What `dashboard` exports

`package dashboard` exports no HTTP types on this seam, so any feature may
import it. Direction is **other-feature → dashboard**; `dashboard` imports no
feature package.

```go
// Catalog measure. Runs inside the CALLER's tenant transaction.
type Counts struct {
    Products   int            // all rows, archived included
    Categories int            // all rows
    ByStatus   map[string]int // draft / active / archived — always all three keys
    Users      int            // memberships. NOT in the HTTP response.
}
func CountCatalog(ctx context.Context, tx pgx.Tx) (Counts, error)

// Drop this org's cached counts. Call AFTER the mutating transaction commits.
func InvalidateCounts(ctx context.Context, orgID uuid.UUID) error

// Register the process-wide Redis client. Called for you by New().
func UseRedis(rdb *redis.Client)

const FeedLimit = 20
```

`Users` is in `Counts` and not on the wire: the endpoint's shape is fixed by
docs/03 §9 and a member count is not catalog statistics. It lives here because
billing needs it and it is counted from the same place, at the same moment,
under the same cache key.

---

## 5. Security properties you can rely on

1. **A count never crosses an org.** Three layers: RLS inside
   `db.WithTenantTx` (the policy applies to the scan, not the projection — an
   aggregate is not a special case); an explicit
   `where organization_id = (select app_current_org())` written anyway; and a
   cache key derived only from the verified identity. Proved by
   `TestCountCatalog` (both orgs populated, so a passing assertion proves
   scoping rather than an empty neighbour) and
   `TestDashboardAggregatesNeverCrossTenants`.
2. **The feed cannot leak a foreign name.** If an `entity_id` ever pointed at
   another org's row, RLS makes the join miss and the item renders as
   `entity_name: null, entity_deleted: true`. Fail-safe by construction, proved
   by `TestFeedNeverLeaksAnotherTenantsName`.
3. **`users` is not RLS-protected** (auth contract §8) and the join to it is the
   one unfiltered table this feature touches. It is safe because `user_id` is
   read from an already tenant-filtered `activity_logs` row — the only reachable
   users are those who acted in this org — and the projection is narrowed to
   `id, full_name`. **Do not widen it.**

---

## 6. Performance, asserted

Both queries run inside **one** `db.WithTenantTx` (nested calls are
unsupported).

- Counts are a **single `FILTER` aggregate** over `idx_products_org_status`
  (`organization_id, status`), giving all four numbers from one index-only scan.
  No `GROUP BY` plus a separate total, no aggregation in Go.
- The feed fences the top 20 with `as materialized` before joining anything.
  Without the optimisation fence Postgres may inline the CTE and hash-join the
  whole `products` table; with it, the joins can only be nested loops over 20
  rows, each a primary-key lookup.
- **No index is added.** `TestQueryPlansUseTheExistingIndexes` runs
  `EXPLAIN ANALYZE` at production-like shape (one tenant holding ~1% of a
  30k-row table) and fails on a sequential scan of `products` or
  `activity_logs`, on a missing `idx_products_org_status` /
  `idx_activity_org_created`, or on a hash join in the feed plan.

> Note for anyone re-running that test by hand: it `VACUUM ANALYZE`s first. An
> index-only scan needs the visibility map, and on a freshly bulk-loaded table
> the planner correctly prefers the narrower `idx_products_org` and pays a heap
> fetch. That is a fixture property, not a query property.

---

## 7. `needs_onboarding`

**Not a backend field, and not a routing gate.** The backend returns `totals`;
the empty-catalog nudge is a frontend panel rendered when
`totals.products === 0 && totals.categories === 0`, dismissed via
`localStorage["dash:onboarding-dismissed:<org_id>"]`, self-extinguishing the
moment either count is non-zero.

`app/(app)/layout.tsx` is **not** touched. The org-presence gate already live
there (`session.organization === null → /onboarding`) stays exactly as it is.

If a hard gate is ever genuinely wanted, the correct implementation is a
`needs_onboarding` boolean on `GET /auth/me` — still zero extra round trips.
That field belongs to the auth feature, not this one.

---

## 8. TypeScript — paste-ready

`e-commerce-web/types/dashboard.ts`:

```ts
import type { ProductStatus } from "@/types/products";

export type ActivityEntityType =
  | "product"
  | "category"
  | "organization"
  | "member"
  | "media"
  | "import"
  | "export";

export type ActivityAction =
  | "created"
  | "updated"
  | "deleted"
  | "archived"
  | "restored"
  | "imported"
  | "exported";

export interface ActivityUserRef {
  id: string;
  full_name: string;
  /** There is no `email`. The server never sends one. */
}

export interface DashboardActivityItem {
  id: string;
  entity_type: ActivityEntityType;
  entity_id: string;
  /**
   * null when the type is not one this feature resolves (anything other than
   * product/category), or the row is gone and the log kept no name.
   */
  entity_name: string | null;
  /**
   * true when a product/category entity no longer exists. Orthogonal to
   * entity_name — a deleted entity may still have a recovered name. Never
   * render a link when this is true.
   */
  entity_deleted: boolean;
  action: ActivityAction;
  /** null for a system/worker action. */
  user: ActivityUserRef | null;
  /** UTC ISO-8601, e.g. "2026-08-11T08:45:00Z". */
  created_at: string;
}

export interface DashboardStats {
  totals: { products: number; categories: number };
  /** All three keys always present; 0 rather than absent. */
  products_by_status: Record<ProductStatus, number>;
  /** At most 20, newest first, org-wide. Never null. */
  recent_activity: DashboardActivityItem[];
}
```

Fetch it with one query:

```ts
const q = useApiQuery<DashboardStats>(["dashboard", "stats"], "/dashboard/stats");
```

Deciding how to render one item:

```ts
function itemHref(it: DashboardActivityItem): string | null {
  if (it.entity_deleted || it.entity_name === null) return null;
  if (it.entity_type === "product") return `/products/${it.entity_id}`;
  if (it.entity_type === "category") return `/categories`;
  return null;
}
```

---

## 9. Divergences from docs/03 §9 and from the design document

Both additive; neither changes a documented field.

1. **`entity_deleted` added to each activity item.** docs/03 §9 shows
   `entity_name` but does not say what happens when the entity is gone — and
   products are hard-deleted, so it happens routinely. Without the flag the
   frontend cannot tell "named and live" from "named from the log, but gone" and
   would render links that 404. §2.
2. **`user` carries `id` as well as `full_name`.** docs/03 §9 shows only
   `full_name`; `GET /products/{id}/activity` already ships `{id, full_name}`
   and the UI needs a stable key. Matching the shipped contract beats matching
   the sketch. `email` is exposed by neither.

Divergences from `dashboard-design.md` itself, decided during implementation:

3. **`CachedUsage` is not exported.** The design offered it as billing's usage
   source. Removing it deletes the coupling rather than managing it: billing
   calls `plan.Usage` directly for both usage bars and downgrade blocking, which
   is the rule the design already made hard for the second case. The guard test
   the design attached to it is **kept**, renamed
   `TestCatalogCountsMatchPlanUsage`, and now asserts the derivation
   `draft + active` rather than an export. §4.
4. **The design's §2.2 `coalesce` is gated by a `CASE`.** As written, the
   `diff -> 'name' ->> 'old'` fallback would have applied to every entity type,
   contradicting the same document's §1.2 (`organization`/`member`/… get
   `entity_name: null`) and disclosing an org's previous name to a viewer. The
   fallback now applies only to `product` and `category`. §2.1.
5. **`users` is not a member count in this response**, per the design. Flagged
   again here because it *is* in the cached blob and in `Counts`.

---

## 10. Test coverage

| ID / name | Where | What it proves |
|---|---|---|
| **DASH-T01** `TestDASH_T01_StatsAreCorrectAfterEveryMutation` | `tests/` | Totals and the status breakdown are correct immediately after create, PATCH status, duplicate, bulk `set_status`, delete, and category create/delete. Each step **warms the cache first**, so a missing invalidation is a failure rather than a coincidental miss, and asserts the key is gone after the mutation. |
| **DASH-T02** `TestDASH_T02_RecentActivityIsOrgWideAndAttributed` | `tests/` | Org-wide last 20, newest first, every item attributed; no email anywhere in the body. |
| `TestDashboardEntityDeletedPath` | `tests/` | A hard-deleted product keeps its recovered name **and** is flagged; its `created` entry is flagged with a null name. |
| `TestDashboardFeedIsNeverServedStale` | `tests/` | A rename leaves the counts cache warm (no count moved) yet the feed shows the edit immediately. |
| `TestDashboardAggregatesNeverCrossTenants` | `tests/` | Two populated orgs; neither total, feed nor cache key crosses. Invalidating one org leaves the other's key intact. |
| `TestCatalogCountsMatchPlanUsage` | `tests/` | The §4 derivation, on all three resources. |
| `TestDashboardAuthz` | `tests/` | viewer 200, `past_due` 200 (no `ReadOnlyGuard`), unauthenticated 401. |
| `TestDashboardIgnoresUnknownQueryStrings` | `tests/` | Never a 400. |
| `TestCountCatalog`, `TestCountCatalogEmptyOrgReportsZeroes` | `dashboard/` | Aggregate correctness and scoping; zeroes rather than absent keys; `draft+active+archived == products`. |
| `TestRecentActivityFeed` | `dashboard/` | Name resolution, `entity_deleted`, system actions, non-catalog types unnamed, diff fallback gated. |
| `TestRecentActivityIsFencedAtTwenty`, `TestRecentActivityNeverNil` | `dashboard/` | 20-row fence, total order under identical timestamps, `[]` not `null`. |
| `TestFeedNeverLeaksAnotherTenantsName` | `dashboard/` | Cross-tenant join misses and renders as deleted. |
| `TestQueryPlansUseTheExistingIndexes` | `dashboard/` | `EXPLAIN ANALYZE`: existing indexes used, no seq scan, no hash join. |
| Cache suite (`TestCountsCache*`, `TestInvalidateCounts*`) | `dashboard/` | Key shape, TTL, org scoping, version rejection, fail-open on nil/nil-client/unreachable Redis, and that invalidation actually drops the key. |
