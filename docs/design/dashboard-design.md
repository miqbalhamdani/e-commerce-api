# Dashboard — Design

Wave 3. **No migration.** One endpoint, one screen.

Reads `products`, `categories`, `activity_logs`, `users` — all shipped, all with
RLS (except `users`, see §5.3). Adds no table, no column, no index.

Read alongside:

- `auth-tenancy-contract.md` — envelope, identity, RBAC, `plan`, `activity`,
  Redis namespacing (§10). Everything in it is law here.
- `products-contract.md` / `categories-contract.md` — the entities counted and
  linked to.
- `frontend-foundation-contract.md` — design system, API client, hooks, a11y.

Base path `/v1`.

---

## 1. The endpoint

| Method | Path | Role | Success |
|---|---|---|---|
| GET | `/v1/dashboard/stats` | viewer+ | 200 |

**No query parameters.** Not paginated, no `meta`, no `limit` — the feed is a
fixed 20. There is nothing to validate, so this endpoint can never return
`400`. Unknown query strings are ignored.

Mounted in the authenticated group, **without** `ReadOnlyGuard` — a `past_due`
org must still be able to look at its own dashboard.

```go
r.With(web.RequireRole(web.RoleAdmin, web.RoleManager, web.RoleViewer)).
    Get("/dashboard/stats", h.Stats)
```

### 1.1 Response — 200

```jsonc
{
  "totals":            { "products": 342, "categories": 18 },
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

| Field | Type | Notes |
|---|---|---|
| `totals.products` | int | **every** product row, archived included. `draft + active + archived` always equals it. |
| `totals.categories` | int | every category row, archived included. |
| `products_by_status` | object | all three keys always present, `0` when empty. Never a partial object. |
| `recent_activity` | array | ≤ 20, newest first, **org-wide**, never `null`. |
| `entity_name` | string \| **null** | see §1.2 |
| `entity_deleted` | bool | see §1.2 |
| `user` | object \| **null** | `null` for a system/worker action. `id` + `full_name` only — **never the email.** |

Errors: `401`, `403` (role not in the allowlist), `429`, `500`, `503`. That is
the whole list.

### 1.2 `entity_name`, and the deleted entity

`activity_logs` stores only `entity_id`. The name is denormalised into the
response by a join, and the row it points at may be gone (products are
**hard**-deleted; categories can be deleted).

Resolution order, per row:

1. the live `products.name` / `categories.name` for that id, else
2. `diff -> 'name' ->> 'old'` — products-contract §11 guarantees a `deleted`
   entry records `{name, sku}` with `new: null` precisely so the log stays
   readable after the row is gone, else
3. `null`.

`entity_deleted` is `true` when the entity type is `product` or `category` and
no live row matched — independent of whether step 2 recovered a name. The two
fields are therefore orthogonal and the frontend needs both:

| `entity_name` | `entity_deleted` | Rendered as |
|---|---|---|
| `"Blue Cotton T-Shirt"` | `false` | a link to `/products/{entity_id}` |
| `"Blue Cotton T-Shirt"` | `true` | plain muted text + a visible `(deleted)` suffix. **Not a link.** |
| `null` | `true` | `Deleted product` (from `entity_type`) + muted. Not a link. |
| `null` | `false` | entity types this feature does not resolve — see below. Not a link. |

**Entity types other than product/category.** `activity.EntityType` also carries
`organization`, `member`, `media`, `import`, `export` (auth-tenancy-contract §6).
Those entries are **returned, not filtered** — hiding half an audit trail is
worse than an unnamed row — but they get `entity_name: null`,
`entity_deleted: false`, and no link. This is also the disclosure control: the
feed only ever denormalises names for the two entity types a `viewer` can
already list via `GET /products` and `GET /categories` (see §5.2).

---

## 2. Queries

Both run inside **one** `db.WithTenantTx` (nested calls are unsupported; one
handler → one transaction). The explicit `organization_id` predicate is written
even though RLS already applies it — defence in depth, and it is what makes the
existing indexes usable.

### 2.1 Counts — one row, one scan

```sql
select count(*)                                    as products_total,
       count(*) filter (where status = 'draft')    as draft,
       count(*) filter (where status = 'active')   as active,
       count(*) filter (where status = 'archived') as archived
from products
where organization_id = app_current_org();
```

`idx_products_org_status (organization_id, status)` covers every column
referenced, so this is an index-only scan over one tenant's slice. `FILTER`
gives all four numbers from that single scan — do not issue a `GROUP BY` plus a
separate total, and do not aggregate in Go.

```sql
select count(*) from categories where organization_id = app_current_org();
```

Served by the leading column of `idx_categories_org_parent (organization_id,
parent_id, sort_order)` (and by `idx_categories_org`). No new index.

### 2.2 Recent activity — fence the 20 rows first

```sql
with recent as materialized (
    select id, user_id, entity_type, entity_id, action, diff, created_at
    from activity_logs
    where organization_id = app_current_org()
    order by created_at desc, id desc
    limit 20
)
select l.id, l.entity_type, l.entity_id, l.action, l.created_at,
       u.id, u.full_name,
       coalesce(p.name, c.name, l.diff -> 'name' ->> 'old') as entity_name,
       (l.entity_type = 'product'  and p.id is null)
        or (l.entity_type = 'category' and c.id is null)    as entity_deleted
from recent l
left join users      u on u.id = l.user_id
left join products   p on l.entity_type = 'product'  and p.id = l.entity_id
left join categories c on l.entity_type = 'category' and c.id = l.entity_id
order by l.created_at desc, l.id desc;
```

- `idx_activity_org (organization_id, created_at DESC)` supplies the top 20 by a
  backward index scan — **no sort node**, no table scan. This is exactly the
  index the schema already ships for this query.
- `as materialized` is load-bearing. Without the optimisation fence Postgres may
  inline the CTE and choose a hash join against the whole `products` table; with
  it, the joins can only be nested loops over 20 rows, each a PK lookup. Three
  bounded lookups × 20 rows is the entire join cost.
- `id DESC` is the tiebreaker on identical `created_at` (a `RecordBatch` from a
  bulk action writes many rows in the same instant) so the order is total and
  the outer `ORDER BY` is stable.
- `diff` is read **only** for the name fallback and is never returned.
  Per-entity diffs stay on `GET /products/{id}/activity`.

---

## 3. The shared counts contract (billing consumes this)

Billing needs live usage for two things — usage bars, and blocking a downgrade
whose target plan is below current usage (BIL-T02). It must not grow a second
counting path.

There are **two different measures** here and conflating them is the trap:

| Measure | Question it answers | Products | Categories | Users |
|---|---|---|---|---|
| **Catalog total** (this endpoint) | "how big is my catalog?" | all rows | all rows | not exposed |
| **Quota usage** (`plan`) | "how close am I to my limit?" | archived **excluded** (products-contract §8.2) | all rows | memberships |

They disagree on products **by design**. The response exposes the by-status
split precisely so the quota number is derivable from the same data:
`quota_products = draft + active`.

### 3.1 What `dashboard` exports

`package dashboard`, alongside `handler.go`/`store.go`. No HTTP types, no
`http.ResponseWriter` — this file is importable by any feature.
Direction is `billing → dashboard`; `dashboard` must never import `billing`.

```go
// Catalog measure. Runs inside the caller's tenant transaction.
type Counts struct {
    Products   int            // all rows
    Categories int            // all rows
    ByStatus   map[string]int // draft / active / archived, always all three keys
    Users      int            // memberships — NOT in the HTTP response
}
func CountCatalog(ctx context.Context, tx pgx.Tx) (Counts, error)

// Quota measure, cached. used = from the cached Counts; limit = resolved live
// from plans.json + the org's subscription (limits are never cached).
// This is what billing's usage bars call.
func CachedUsage(ctx context.Context) (map[plan.Resource]plan.UsageEntry, error)

// Drop this org's cached counts. Call AFTER the mutating transaction commits.
func InvalidateCounts(ctx context.Context, orgID uuid.UUID) error
```

`Users` is here and **not** in the HTTP response — the endpoint's shape is fixed
by docs/03 §9 and a member count is not catalog statistics. It lives in the
shared helper because billing needs it and it is counted from the same place, at
the same moment, under the same cache key.

### 3.2 Rules for billing

1. **Usage bars → `dashboard.CachedUsage`.** Display, ≤ 60s stale, one Redis
   round trip.
2. **Downgrade blocking (BIL-T02) → `plan.Usage(ctx, tx)`, inside the
   transaction, uncached.** A cached count must never gate an enforcement
   decision: 60s of staleness is invisible on a progress bar and is a real
   defect on a downgrade check. This is the one hard rule.
3. **Creation blocking stays `plan.CheckLimit`/`CheckLimitN`**, unchanged and
   untouched by this feature.
4. **Billing writes no `count(*)`.** If it needs a number this file does not
   expose, extend this file.

### 3.3 Reconciliation with `plan.RegisterCount`

`plan` is the authority on quota semantics; `dashboard` mirrors, never
redefines. Products registered archived-excluded semantics (ADR 0017); this
feature's derivation `draft + active` must equal it.

That equality is asserted, not assumed:

> `TestCachedUsageMatchesPlanUsage` — seed an org with draft, active and
> archived products, plus categories and members; assert
> `CachedUsage()[ResourceProducts].Used == plan.Usage(tx)[ResourceProducts].Used`
> for all three resources. If products ever changes its registered query, this
> test fails rather than billing silently showing a different number from the
> one that blocks the create.

Categories and users need no derivation — dashboard's total and the quota count
are the same `count(*)`.

---

## 4. Caching

Reserved namespace, from auth-tenancy-contract §10: `cache:dash:{org_id}`.

| Key | Type | TTL | Contents |
|---|---|---|---|
| `cache:dash:{org_id}:counts` | string (JSON) | **60 s** | `{"v":1,"products":342,"categories":18,"draft":20,"active":300,"archived":22,"users":3}` |

- `org_id` comes from `web.MustIdent(ctx).OrgID` — **never** from a path, query
  or header value. This is the only tenant-isolation control the cache layer
  has and it is not negotiable.
- `v` is a schema version so a shape change is a miss, not a flush.
- The blob holds **counts only**. No plan code, no limits, no role, no user
  data — so it is safely shared by every member of the org, and a plan change is
  reflected instantly (limits resolve live).
- **Fail open.** Any Redis error — miss, timeout, down — falls through to the
  live query and serves a correct response. A cache outage must never surface as
  a 500 or a 503 on this endpoint.

### 4.1 The activity feed is NOT cached

Deliberate, and this is the tension the brief asks to resolve.

A 60s-stale feed is visible in the worst way: the user edits a product, returns
to the dashboard, and their own action is missing. It also buys nothing — §2.2
is a 20-row index scan plus ≤ 60 PK lookups, cheaper than the round trip it
would replace. So: **counts cached, feed live.** A cache hit still opens a
transaction for the feed; a cache miss computes both in that same transaction.

### 4.2 Stale counts are solved by invalidation, not by the TTL

The 60s TTL is a **ceiling**, not the freshness mechanism. DASH-T01 requires
stats to be correct after CRUD, bulk and import operations, and 60 seconds is
not correct.

Every feature that changes a counted resource calls
`dashboard.InvalidateCounts(ctx, orgID)` **after its transaction commits**:

| Feature | Trigger |
|---|---|
| products | create, delete, duplicate, status change, `POST /products/bulk` |
| categories | create, delete |
| import (concurrent) | at job completion, once — not per row |
| members / invitations | member added, member removed, invitation accepted |

After commit, not inside it: deleting a key on a rolled-back transaction is a
harmless extra miss, whereas deleting before commit lets a concurrent reader
repopulate the pre-commit value and pin it for a full TTL. The residual race
(a reader landing between commit and DEL) is bounded by the 60s TTL, which is
what the TTL is for.

A `DEL` failure is logged and swallowed — never fails the mutation that
succeeded.

**Frontend half:** every dashboard-affecting mutation adds `["dashboard"]` to
its `useApiMutation({ invalidate })` array. Server-side invalidation makes the
next fetch correct; client-side invalidation makes it *happen*.

---

## 5. Security

Proportionate pass. Three things actually matter here.

### 5.1 A count must never cross an org

Three layers, all already present:

1. **RLS.** Every aggregate runs inside `db.WithTenantTx`, so
   `tenant_isolation` filters `products`, `categories` and `activity_logs`
   before `count(*)` sees a row. An aggregate is not a special case — the policy
   applies to the scan, not the projection.
2. **Explicit predicate.** `where organization_id = app_current_org()` is
   written anyway.
3. **Cache key.** The org id is taken from the verified identity, never from
   request input, so there is no way to address another tenant's blob.

The `LEFT JOIN`s in §2.2 inherit this: if an `entity_id` ever pointed at
another org's product, RLS makes the join miss and the row renders as deleted
rather than leaking a foreign name. Fail-safe by construction.

Test obligation: seed Org A and Org B with different catalog sizes and assert A's
`totals` are unaffected by B's rows, and that A's cache key is never read by B.

### 5.2 Name disclosure through the feed

A `viewer` can already list every product and category in the org
(`GET /products`, `GET /categories`, RBAC matrix), so the feed's `entity_name`
discloses nothing new. That property holds only because names are resolved for
exactly those two entity types — §1.2. Resolving a `member` or `organization`
name here would hand a viewer data the RBAC matrix denies them at
`GET /members`, so it is not done.

`user.full_name` **is** new information for a viewer, who has no `/members`
access. Accepted: it is the same disclosure `GET /products/{id}/activity`
already makes to viewers, it is a display name inside the user's own
organization, and an audit trail without an actor is not an audit trail.
`user.email` is not selected — not in the response, not in the query.

### 5.3 `users` is not RLS-protected

Auth-tenancy-contract §8: `users` is keyed by user and deliberately outside RLS.
The join in §2.2 is therefore the one place in this feature where an unfiltered
table is touched. It is safe because `l.user_id` is read from an
already-tenant-filtered `activity_logs` row, so the only reachable users are
those who acted in this org, and the projection is narrowed to `id, full_name`.
Do not widen that projection.

### 5.4 Authz

- Read is `viewer+` — `RequireRole(admin, manager, viewer)`, a flat allowlist,
  no hierarchy.
- Quick actions are **hidden** for viewers (`useCan`), per docs/04 §10. Hiding
  is UX only; the write endpoints behind them already return 403 on their own.
- Rate limiting is the standard 100/min/user from the group. No feature-specific
  limiter.

---

## 6. Go package layout

```
dashboard/
  handler.go   Stats(w, r) — identity, cache read, store call, web.JSON. No SQL.
  store.go     countCatalog(tx), recentActivity(tx) — SQL only. No ResponseWriter.
  counts.go    the §3 cross-feature seam: Counts, CountCatalog, CachedUsage,
               InvalidateCounts.
  cache.go     key builder, get/set/del, fail-open wrapper.
  model.go     wire types (StatsResponse, ActivityItem).
```

```go
type Handler struct {
    pool *pgxpool.Pool
    rdb  *redis.Client
}
func New(pool *pgxpool.Pool, rdb *redis.Client) *Handler
```

Handler flow:

1. `ident := web.MustIdent(ctx)`
2. `counts, hit := cache.Get(ctx, ident.OrgID)`
3. `db.WithTenantTx(ctx, pool, func(tx) { if !hit { counts = countCatalog(tx) }; feed = recentActivity(tx) })`
4. on a miss, `cache.Set` after the transaction returns (never inside it)
5. `web.JSON(w, 200, response)`

No migration. Nothing appended to `testutil.TenantTables` — this feature owns no
table.

---

## 7. `needs_onboarding` — decision

**Decision: close frontend-foundation-contract §12.1 / ADR-0023 §2 by shipping
the empty-catalog nudge as a panel on the dashboard, and explicitly declining to
build it as a routing gate in `app/(app)/layout.tsx`.**

### Why not a gate

The three objections that got it skipped twice are all objections to it being a
*gate*, not to the feature:

- **Two blocking round trips per navigation.** A gate in the shared layout runs
  on every authenticated page. A panel on `/dashboard` runs where the data is
  already being fetched — the dashboard's own `/dashboard/stats` call already
  carries `totals.products` and `totals.categories`. **Marginal cost: zero
  requests.**
- **Redirect-loop guard unspecified.** There is no redirect, so there is no
  loop. That is the strongest available guard, not a weaker one.
- **Dismissal escape hatch unspecified.** docs/04 §2 says onboarding is
  skippable. A non-blocking panel is skippable by construction — the user can
  simply do something else.

The org-presence gate that *is* live in `app/(app)/layout.tsx`
(`session.organization === null → /onboarding`) stays exactly as it is: it costs
nothing extra because `getSession()` is already fetched there, and an OAuth user
with no org genuinely cannot use the app.

### What ships

`components/dashboard/empty-catalog-panel.tsx`, rendered above the stat cards
when `totals.products === 0 && totals.categories === 0` and the org is not
dismissed. Two CTAs mirroring docs/04 §2's two steps — "Create your first
category" (`/categories`) and "Add a product" (`/products/new`) — plus
"Import a CSV" (`/imports`), and a **Dismiss** button. Hidden for viewers, who
cannot act on any of it.

- **Dismissal:** `localStorage["dash:onboarding-dismissed:<org_id>"]`.
  Org-scoped, so switching to a fresh org shows it again. Per-device is
  proportionate for advisory UI; it does not warrant a column, a migration or an
  endpoint.
- **Self-extinguishing:** the moment either count is non-zero, the panel never
  renders again regardless of the dismissal flag. No cleanup needed.
- **Not a redirect, not a modal, not a focus trap.** It is a `<section>` with an
  `<h2>` in normal document order.

### If a hard gate is ever genuinely wanted

The correct implementation is a `needs_onboarding` boolean on `GET /auth/me`,
computed server-side, consumed by the layout's already-fetched session — still
zero extra round trips. That field belongs to the auth feature, not this one,
and it is not needed today. Recorded here so nobody re-invents the two-round-trip
version a third time.

---

## 8. Frontend

The route **already exists** (`app/(app)/dashboard/page.tsx`, a placeholder with
`PageHeader` + `DashboardWelcome`). Keep the file and the `PageHeader`; replace
`<DashboardWelcome />` with `<DashboardView />`. Do not touch
`app/(app)/layout.tsx`, `app-shell.tsx` or `globals.css`. `/dashboard` is
already in `NAV_ITEMS`.

### 8.1 Component tree

```
app/(app)/dashboard/page.tsx          (server, existing — PageHeader + <DashboardView/>)
app/(app)/dashboard/loading.tsx       (new — <DashboardSkeleton/>)

components/dashboard/
  dashboard-view.tsx        "use client". One useApiQuery(["dashboard","stats"],
                            "/dashboard/stats"). Owns pending/error/loaded.
    ├─ empty-catalog-panel.tsx    §7. Manager+ only, both totals 0, not dismissed.
    ├─ quick-actions.tsx          useCan("admin","manager") — hidden for viewer.
    ├─ stat-cards.tsx
    │    └─ stat-card.tsx         one <dl> pair
    ├─ status-breakdown.tsx
    │    └─ status-row.tsx        StatusBadge + count + proportion bar
    └─ activity-feed.tsx
         └─ activity-item.tsx     one <li>, link or plain text per §1.2
  dashboard-skeleton.tsx    mirrors the real layout (3 cards + 3 rows + 20 lines)
types/dashboard.ts
```

State shape, per foundation §6.2:

```tsx
if (q.isPending) return <DashboardSkeleton />;
if (q.error)     return <ErrorState error={q.error} onRetry={q.refetch} />;
// no empty state for the page as a whole — a zero-count dashboard is the
// empty-catalog panel plus zeroes, not an <EmptyState>.
```

The activity feed gets its **own** `<EmptyState icon={History} title="No activity
yet" />` when `recent_activity` is empty. Zero counts still render as `0` — a
stat card must never render an empty state, or the user cannot tell "no data"
from "failed to load".

Query key `["dashboard","stats"]`; other features invalidate the `["dashboard"]`
prefix.

### 8.2 Accessibility (hard gate)

- **Stat cards are a description list**, not a styled `<div>` with a big number:
  `<dl><dt>Total products</dt><dd>342</dd></dl>`. The label is programmatically
  bound to the value with no ARIA at all, and `formatNumber()` from `lib/utils`
  renders the value.
- **Status breakdown is never colour alone** (1.4.1). Each row is
  `<StatusBadge tone="muted|success|warning">Draft|Active|Archived</StatusBadge>`
  — icon **and** word **and** colour — followed by the count. The proportion bar
  is decorative (`aria-hidden="true"`); the number beside it is the real data.
  Tone mapping: draft → `muted`, active → `success`, archived → `warning`.
- **Feed is a `<ul>` of `<li>`.** One sentence per item: actor, action, entity,
  time — "Jane Doe updated Blue Cotton T-Shirt, 2 hours ago". A system action
  reads "System imported …".
- **Relative time carries its absolute form in text**, not only in `title`:
  `<time dateTime={created_at}>2 hours ago<span className="sr-only">, {formatDate(created_at)}</span></time>`.
  A `title` attribute alone is not accessible.
- **One link per item, wrapping the whole sentence**, when and only when the
  entity resolves. Deleted and unresolvable items are plain text — never a link
  that 404s, never a disabled link.
- **`(deleted)` is visible text**, muted, not an `sr-only` or an icon.
- **Quick actions are hidden, not disabled**, for viewers (`useCan`). Icons in
  them are `aria-hidden`; each button has a real text label.
- Headings: the page `<h1>` comes from the existing `PageHeader`; each section
  adds an `<h2>` ("Catalog", "By status", "Recent activity"), no skipping.
- Every test file carries the axe assertion. Add cases for: viewer (no quick
  actions in the tree at all), a deleted-entity item (assert it is not a link),
  and the empty feed.

### 8.3 Quick action targets

| Action | Route | Note |
|---|---|---|
| + Product | `/products/new` | fall back to `/products` if that route does not exist yet |
| + Category | `/categories` | create is a dialog on the tree screen; deep-linking is the categories feature's call |
| Import CSV | `/imports` | **concurrently designed — link only, build nothing.** |

### 8.4 `types/dashboard.ts`

```ts
import type { ProductStatus } from "@/types/products";

export type ActivityEntityType =
  | "product" | "category" | "organization" | "member"
  | "media" | "import" | "export";

export type ActivityAction =
  | "created" | "updated" | "deleted"
  | "archived" | "restored" | "imported" | "exported";

export interface ActivityUserRef {
  id: string;
  full_name: string;
}

export interface DashboardActivityItem {
  id: string;
  entity_type: ActivityEntityType;
  entity_id: string;
  /** null when the type is not resolvable, or the row is gone and the log kept no name. */
  entity_name: string | null;
  /** true when a product/category entity no longer exists. Do not link it. */
  entity_deleted: boolean;
  action: ActivityAction;
  /** null for a system/worker action. */
  user: ActivityUserRef | null;
  created_at: string;
}

export interface DashboardStats {
  totals: { products: number; categories: number };
  products_by_status: Record<ProductStatus, number>;
  recent_activity: DashboardActivityItem[];
}
```

---

## 9. Divergences from docs/03 §9

Two, both additive, neither changes a documented field.

1. **`entity_deleted` added to each activity item.** docs/03 §9 shows
   `entity_name` but does not say what happens when the entity is gone — and
   products are hard-deleted, so it happens routinely. Without the flag the
   frontend cannot tell "named and live" from "named from the log, but gone" and
   would render links that 404. §1.2.
2. **`user` carries `id` as well as `full_name`.** docs/03 §9 shows only
   `full_name`; `GET /products/{id}/activity` already ships `{id, full_name}`,
   and the UI needs a stable key. Matching the shipped contract beats matching
   the sketch. `email` is exposed by neither.

Also worth flagging to the orchestrator, though not a divergence: **`users` is
not a member count in this response.** docs/03 §9 does not ask for one, billing
does; it lives in the shared Go helper (§3.1) and not on the wire.
