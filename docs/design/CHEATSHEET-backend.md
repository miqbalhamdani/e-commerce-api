# CHEATSHEET — backend (Go)

**Read this before touching `e-commerce-api/`, together with `CHEATSHEET-api-conventions.md`.**
Open `auth-tenancy-contract.md` in full only when you need a signature this page
does not list, a payload shape, or the reasoning behind a rule.

Module `github.com/escape/e-commerce-api`, Go 1.23+.

## The two-layer rule

One folder per feature: `handler.go` + `store.go`.

- **`handler.go` never touches SQL.** **`store.go` never touches `http.ResponseWriter`.**
- Shared code lives only in `web/` and `db/`. Do not add a package for one feature.
- Dependency direction, enforced: `db` → nothing · `web` → `db` ·
  `plan`,`activity` → `web`,`db` · features → all four. Never the reverse.
  (`auth-tenancy-contract.md` §0)

## Transactions and tenancy — `db`

```go
func WithTenantTx[T any](ctx, pool, fn func(pgx.Tx) (T, error)) (T, error)
func WithTenantTxAs[T any](ctx, pool, orgID, userID uuid.UUID, fn func(pgx.Tx) (T, error)) (T, error)
func WithTx[T any](ctx, pool, fn func(pgx.Tx) (T, error)) (T, error)   // NO tenant var
```

Tenant scoping is `select set_config('app.current_org', $1, true)` —
**parameterised and transaction-local, never an interpolated `SET LOCAL`.**
There is no injection path into the tenant variable.

- `db.WithTenantTx` is the **only** way a store gets a `pgx.Tx`.
- **Nested calls are not supported.** One handler → one store call → one transaction.
- `WithTx` is for the three non-RLS tables only: `users`, `refresh_tokens`,
  `one_time_tokens`.
- Returning an error from `fn` **rolls back**. To persist writes *and* report a
  failure, return the outcome as data, commit, then construct the error
  (`auth-tenancy-contract.md` §1).
- Classifiers: `IsUniqueViolation(err, constraint)`, `IsForeignKeyViolation`,
  `IsNoRows`, `ConstraintName`.

## HTTP — `web`

```go
web.Decode(r, &dst) error     // 1 MiB cap + DisallowUnknownFields + validator; returns a ready 400
web.JSON(w, status, v)        //  web.NoContent(w) · web.Collection(w, items) · web.Page(w, data, meta)
web.ErrorFrom(w, r, err)      // the normal handler exit: *APIError as-is, ErrNoTenant→401,
                              // pgx.ErrNoRows→404, 23505→409, 23503→409, deadline→503, else 500
web.Error(w, r, status, err)  // when you are choosing the status yourself
```

Constructors: `Validation` 400 · `Unauthenticated` 401 · `PlanLimit` 402 ·
`Forbidden`/`ForbiddenWith` 403 · `NotFound` 404 · `Conflict` 409 ·
`RateLimited` 429 · `Unavailable` 503 · `Internal` 500. A 500 body **never**
contains the underlying error string.

**Fixed middleware chain on the authenticated group:**

```
Authenticate -> RateLimitUser -> CSRF -> Tenant -> (ReadOnlyGuard) -> RequireRole
```

`RequireRole(roles...)` is a **variadic allowlist with no hierarchy** — no implicit
"admin can do anything". Every route names its roles so the RBAC matrix is greppable
(`auth-tenancy-contract.md` §4). Mount `ReadOnlyGuard` on every mutating group
except `/billing*` and `/auth*`. Inside the group, `web.MustIdent(ctx)` and
`db.OrgFrom(ctx)` are guaranteed populated.

## Plan limits — `plan`

```go
plan.CheckLimit(ctx, tx, resource) error          // INSIDE the caller's tx, BEFORE the INSERT
plan.CheckLimitN(ctx, tx, resource, n) error      // bulk / CSV import
plan.Usage(ctx, tx) (map[Resource]UsageEntry, error)
plan.Current(ctx, tx) (Plan, error)
plan.RegisterCount(resource, table, query)        // in an init(), to own your count semantics
```

`CheckLimit` returns a ready-made 402 `*web.APIError` — just `return err`.

**`plan.Usage` is the single authority for every quota number** (ADR 0024): usage
bars, downgrade guards and 402 enforcement alike, read **in-transaction and
uncached**. No feature writes its own `count(*)` for a quota. The dashboard's
`totals.products` is a deliberately *different* measure (it includes archived
products) and is reconciled by `TestCatalogCountsMatchPlanUsage`, not by convention.

## Audit trail — `activity`

```go
activity.Record(ctx, tx, entityType, entityID, action, diff) error
activity.RecordBatch(ctx, tx, entries) error
```

Call it in the **same transaction** as the mutation, so a rollback leaves no log
entry. `organization_id` comes from the RLS session variable, `user_id` from
context. `nil` diff for created/deleted. Never log secrets or full request bodies.

## Workers — the tenant-context path

A background task carries its tenant in its **payload**, not in a request.

```go
auth.ContextWithOrg(ctx, orgID, userID, role) context.Context
auth.RunAsTenant[T](ctx, pool, ref auth.TenantRef, fn func(ctx, pgx.Tx) (T, error)) (T, error)
```

Embed `auth.TenantRef` in the task payload; the producer fills it from
`web.MustIdent(r.Context())`. `ContextWithOrg` populates **both** `db.OrgFrom`/`UserFrom`
and `web.Ident`, so `WithTenantTx` and `activity.Record` work unchanged.
**Never hand-roll `set_config` in a worker, and never run untenanted SQL there**
(ADR 0016, `auth-tenancy-contract.md` §7).

## Cache invalidation — `dashboard.InvalidateCounts`

```go
_ = dashboard.InvalidateCounts(ctx, orgID)   // best effort; a Redis failure never fails the mutation
```

**Every feature that changes a product, category or membership count must call it,
AFTER the mutating transaction commits — never inside it.** Deleting the key
pre-commit lets a concurrent reader repopulate the stale value and pin it for the
full 60 s TTL. `orgID` must come from the verified identity (`web.MustIdent(ctx).OrgID`
or the worker's `TenantRef`), never from a path, query or header. Current callers:
`product/store.go`, `category/store.go`, `org/handler.go`, `importer/task.go`.

## RLS — copy this template verbatim into your migration

```sql
ALTER TABLE <t> ENABLE ROW LEVEL SECURITY;
ALTER TABLE <t> FORCE  ROW LEVEL SECURITY;

CREATE POLICY tenant_isolation ON <t>
  FOR ALL TO app_rw
  USING      (organization_id = (SELECT app_current_org()))
  WITH CHECK (organization_id = (SELECT app_current_org()));

GRANT SELECT, INSERT, UPDATE, DELETE ON <t> TO app_rw;
CREATE TRIGGER <t>_set_updated_at BEFORE UPDATE ON <t>
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();
CREATE INDEX idx_<t>_org ON <t> (organization_id);
```

Any join table between two tenant-owned entities carries its **own** denormalized
`organization_id` and its own policy — otherwise an Org A row can be linked to an
Org B row (ISO-T04, `auth-tenancy-contract.md` §8).

## SECURITY DEFINER — the rule that catches every background job

`FORCE ROW LEVEL SECURITY` + a `NOBYPASSRLS` app role (`app_rw`) means **every
untenanted operation silently returns zero rows.** No error. CSV's stale-job
reaper would have left every crashed import at `processing` forever with nothing
anywhere to notice.

**Seven definer functions exist** (ADR 0025): `resolve_membership`,
`resolve_pending_invitation`, `accept_invitation`, `list_user_organizations` (0001);
`csv_reap_stale`, `csv_due_queued` (0005); `billing_org_for_customer` (0006).

Before proposing an eighth, in this order:
1. **Re-enter under a tenant the caller already proved** — `WithTenantTxAs` /
   `RunAsTenant`. Team-settings needed **zero** definer functions this way.
2. **Drive the work list from an external source of truth** — billing's reconciler
   takes its list from Stripe, not from a DB sweep.
3. Only then a definer function, and it must satisfy all seven containment rules:
   no tenant argument · no customer data beyond ids · the key already proven ·
   `REVOKE ALL FROM PUBLIC` + `GRANT EXECUTE TO app_rw` and nothing else · pinned
   `search_path`, `STABLE` when read-only · everything after resolution runs inside
   `WithTenantTxAs`/`RunAsTenant` · **a written review in the migration itself**.

The register in ADR 0025 must be updated in the same commit as any new function.

## Migrations — the ordering constraint

`golang-migrate` tracks **one version integer**. If `0006` is created and applied
while `0005` does not yet exist, the database advances to version 6 and **`0005` is
never applied when it appears** — permanently stranded. Migration-owning features
therefore run in a fixed order; claim your number before you write it.
Current: `0001_foundation` · `0002_categories` · `0003_products` ·
`0004_product_images` · `0005_import_export_jobs` · `0006_billing_events`.

(Related open item: there is no runtime migrator — migrations apply only via the
docker-compose `initdb` mount, i.e. on a fresh volume. `docs/adr/0023` q11.)

## Wave obligations — do all three or the isolation suite is vacuous

1. **Append your RLS tables to `testutil.TenantTables`** (`internal/testutil/testutil.go`).
   ISO-T01..T07 then cover them with no further work.
2. **Seed at least one row per new table** in your own fixture — a zero result must
   prove RLS, not an empty table.
3. **Copy the RLS template above** into your migration, including the index and the
   `GRANT`.
