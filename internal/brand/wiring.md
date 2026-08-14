# Wiring — `brand/` (migration 0010)

Everything the brands backend needs applied to a **shared file it does not own**.
Apply exactly as written. Nothing here is optional: the package compiles without
these, but it is unreachable, its tables are uncovered by the isolation suite, and
its fixture obligations are unmet.

Status of the four items in `brands-design.md` §3.5:

| File | Item | State |
|---|---|---|
| `activity/record.go` | `EntityBrand EntityType = "brand"` | **already applied** by the brands run (the package does not compile without it) |
| `internal/server/router.go` | mount the route | **to apply — item 1 below** |
| `internal/testutil/testutil.go` | `TenantTables` entry + fixture seed | **to apply — items 2 and 3 below** |
| `e-commerce-web/lib/errors.ts` | `"LIMIT_EXCEEDED"` in `ApiErrorCode` | frontend; belongs to the brands-frontend run, not here |

---

## 1. `internal/server/router.go` — mount the route

One line, in the authenticated tenant group next to the other feature mounts
(around line 221, beside `category.NewHandler(...)`):

```go
brand.NewHandler(brand.NewStore(d.Pool)).Mount(r)
```

plus the import:

```go
"github.com/escape/e-commerce-api/brand"
```

`NewStore` takes only the pool. `dashboard.InvalidateCounts` reaches its Redis
client through the process-wide seam `dashboard.New` installs (`router.go:231`),
exactly as `category.NewStore` does — there is nothing else to inject and no
config to gate the mount on.

**Mount unconditionally.** Brands has no unconfigured dependency (no S3 bucket, no
Stripe key), so the "not mounted rather than failing at request time" rule does
not apply. The module is gated per tenant by `web.RequireFeature(feature.Brands)`
inside `Mount`, never by the router.

`Mount` installs its own `ReadOnlyGuard` → `RequireFeature` → `RequireRole` chain
at route level. Do **not** wrap the call in a group that adds `ReadOnlyGuard` or
`RequireRole` — reads must reach `RequireFeature` (BRA-T10), and a second
`ReadOnlyGuard` would be harmless but misleading about where the order is decided.

## 2. `internal/testutil/testutil.go` — `TenantTables`

Append to `TenantTables`, after the `organization_features` entry:

```go
	// wave 3 — brands (migration 0010). products is already listed; brand_id is a
	// column on an already-covered table and adds no entry of its own.
	"brands",
```

ISO-T01..T07 then cover `brands` with no further work. Without this the isolation
suite never touches the table.

## 3. `internal/testutil/testutil.go` — seed one brand per org

In `seedOrg`, after the `organization_features` block. A zero result must prove
RLS, not an empty table (the ISO-T06 probe is vacuous otherwise).

```go
	// brands (migration 0010). Same reason as everything above: ISO-T06 proves RLS
	// by asserting a zero result, and a zero result from an empty table proves
	// nothing. The seeded PRODUCT is deliberately left UNBRANDED — that is the
	// state 0010 leaves every pre-existing row in, and the brands package's own
	// tests attach products themselves.
	var hasBrands bool
	if err := d.AdminPool.QueryRow(ctx,
		`select to_regclass('brands') is not null`).Scan(&hasBrands); err != nil {
		t.Fatalf("testutil: probe brands: %v", err)
	}
	if hasBrands {
		if _, err := d.AdminPool.Exec(ctx, `
			insert into brands (organization_id, name, slug, website_url)
			values ($1, $2, $3, $4)`,
			org.ID, "Seed Brand "+slug, "seed-brand-"+slug,
			"https://seed-"+slug+".example.test"); err != nil {
			t.Fatalf("testutil: seed brands %s: %v", name, err)
		}
	}
```

The `to_regclass` guard matches every other block in `seedOrg`, so the fixture
keeps working if the suite is ever pointed at a partial migration set.

**`brand/store_test.go` deletes these rows in its own fixture** (`delete from
brands`) because it asserts on exact counts. That is expected and is not a reason
to skip the seed — the seed exists for the isolation suite, not for the brands
package.

## 4. Nothing else

Explicitly **not** needed, and must not be added:

- an entry in `plan/plans.json`, a `plan.RegisterCount` call, or a `plan.Resource`
  constant — the 1,000 ceiling is not a plan quota (it is a 422, not a 402);
- a `feature.Key` — `feature.Brands` already exists in `feature/features.go:40`
  with `features.json` agreeing. The brands package only calls
  `feature.RegisterUsage` from its own `init()`;
- a new `SECURITY DEFINER` function — ADR 0025's register stays at seven;
- a `feature.EnsureSchema` probe for `brands` (design §5 Q6, still open — it is a
  foundation decision, not a brands one);
- any change to `cmd/api/main.go` or `cmd/worker/main.go`. Brands has no worker
  task and no boot-time dependency.

## 5. After applying

```bash
go build ./...
go test ./brand/
go test ./tests/ -run TestISO        # now includes brands in ISO-T01..T07
scripts/check-migrations.sh
```
