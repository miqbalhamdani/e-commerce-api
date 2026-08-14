# Wiring — variants (migration 0011, code in `product/`)

Everything the variants backend needs applied to a **shared file it does not own**.
Apply exactly as written; nothing here needs re-derivation.

Owner of this file: the variants agent. Applier: the wiring agent.

Variants adds **no package**. It is `product/variants.go` plus two columns families
on `products`, so the surface here is much smaller than brands' or curation's.

| File | Item | State |
|---|---|---|
| `internal/server/router.go` | — | **nothing to do.** Both variant routes are inside `product.Handler.Mount`, which `router.go:222` already calls. |
| `internal/testutil/testutil.go` | `TenantTables` entry | **to apply — §1** |
| `internal/testutil/testutil.go` | fixture seed | **to apply — §2** |
| `activity/record.go` | — | **nothing.** Variant saves record against `activity.EntityProduct`, never a new entity type (contract §9 — one entry per product, never per variant). |
| `cmd/api/main.go`, `cmd/worker/main.go` | — | **nothing — §4** |

---

## 0. Two things that are not wiring but must survive this run

**(a) The global lock order is curation's, and variants obeys it.**
`featured-curation-contract.md` §1 and `curation/seam.go` own the rule. Variants'
`ReplaceVariants` takes **no** curation lock — it never touches
`product_curations`, so it cannot be half of a cycle — while `Store.Update` and
`Store.Bulk` take it as the **first statement of the transaction**, before
`loadForUpdate`'s `SELECT … FOR UPDATE`. Do not "simplify" either by moving the
`curation.RemoveUnlessActive` call later; the comments at `product/store.go:287`
and `:679` say so at the call sites.

**(b) `product_variants` has exactly ONE write path, and that is an invariant, not
a roadmap gap.** `variants-contract.md` §9. `product.TestSingleVariantWritePath`
fails the build if a second writer appears. Adding one requires promoting the
arity rule to a `CONSTRAINT TRIGGER` first.

## 1. `internal/testutil/testutil.go` — `TenantTables`

Append after the `organization_features` entry (and after `"brands"` /
`"product_curations"` if those wiring items land first — order in the slice does
not matter, only that all three are present):

```go
	// wave 3 — variants (migration 0011). products is already listed;
	// option_names / variant_index / has_variants are columns on an
	// already-covered table and add no entry of their own. product_variants IS
	// tenant-owned: it carries its own denormalized organization_id plus a
	// composite same-org FK to products, so the standard policy applies
	// unchanged.
	"product_variants",
```

ISO-T01..T07 then cover it with no further work. `LiveTenantTables` skips it until
`0011` is applied, so this is safe on a partial migration set.

## 2. `internal/testutil/testutil.go` — seed exactly one variant per org

**A zero result must prove RLS, not an empty table** — the ISO-T06 probe is vacuous
otherwise.

Insert this **inside the existing `if hasProducts { … }` block** (opens at ~line
389), immediately **after** the `product_images` block and before the block's
closing brace, so `productID` is in scope and the seeded image exists.

```go
		// product_variants (migration 0011). Same reason as everything above:
		// ISO-T06 proves RLS by asserting a zero result, and a zero result from an
		// empty table proves nothing.
		//
		// EXACTLY ONE variant, deliberately. A product with one variant exports as
		// ONE CSV row, exactly as a product with none does (variants-contract.md
		// §7.2), so no export row count anywhere in the suite moves. Two would.
		//
		// option_names is written in the SAME statement set as the variant, with
		// matching cardinality, because the arity invariant
		// (cardinality(option_values) == cardinality(option_names)) is enforced in
		// Go and this fixture bypasses that chokepoint — an inconsistent fixture
		// would make a legitimate future assertion fail for a reason that is not a
		// bug. price is left at the product's 19.99 and the variant's price is the
		// same value, so the derived from-price already agrees and a later
		// RecomputeFromPrice is a genuine no-op.
		var hasVariants bool
		if err := d.AdminPool.QueryRow(ctx,
			`select to_regclass('product_variants') is not null`).Scan(&hasVariants); err != nil {
			t.Fatalf("testutil: probe product_variants: %v", err)
		}
		if hasVariants {
			if _, err := d.AdminPool.Exec(ctx,
				`update products set option_names = array['Size'] where id = $1`,
				productID); err != nil {
				t.Fatalf("testutil: seed option_names %s: %v", name, err)
			}
			if _, err := d.AdminPool.Exec(ctx, `
				insert into product_variants
				    (organization_id, product_id, option_values, sku, price, position)
				values ($1, $2, array['M'], $3, 19.99, 0)`,
				org.ID, productID, "SEEDVAR-"+strings.ToUpper(slug)); err != nil {
				t.Fatalf("testutil: seed product_variants %s: %v", name, err)
			}
		}
```

### What this changes for other packages, stated so nobody is surprised

- **The seeded product now has `has_variants = true`** (it is `GENERATED` from
  `option_names`). Nothing in `tests/` filters on `has_variants` today — checked —
  but a future test asserting "the seed product has no variants" will now be wrong
  by construction, and should assert against a product it created itself.
- **`product/store_test.go` and `product/variants_test.go` are unaffected**: their
  fixture opens with `delete from products`, and `product_variants` cascades from
  `products`.
- **Export row counts do not move** — see the comment above. Export *cell* contents
  for the seeded product do change for a variants-enabled tenant: the nine variant
  columns are now populated rather than blank.
- `strings` and `uuid` are already imported in `testutil.go`; this block adds no
  import.

## 3. Recommended, not done — one gap I am naming rather than leaving silent

`tests/isolation_test.go` has direct composite-FK "smuggling" cases for
`product_images` (insert org B's `product_id` under org A's `organization_id`, and
the `UPDATE` variant), and brands got its own `tests/brands_isolation_test.go`.
**`product_variants` has two composite FKs and neither has an equivalent
smuggling case in `tests/`.**

The constraints themselves are in `migrations/0011` §4
(`variants_product_same_org_fkey`, `variants_image_same_org_fkey`), and the
application-level guards are covered in-package by `TestVART05…` (cross-org SKU),
`TestVART10VariantImageMustBelongToTheSameProduct` and
`TestGetVariantsIsNotACrossTenantProbe`. So the behaviour is enforced and tested;
what is missing is the *structural* assertion that the constraint exists and is
`(organization_id, product_id)` in that column order — the thing that would catch
someone dropping it.

This is a ~40-line addition modelled line-for-line on the `product_images` cases at
`tests/isolation_test.go:650-690`. It is not one of the three wave obligations and
I did not add it; it belongs to whoever next touches `tests/`.

## 4. Nothing for `cmd/api` or `cmd/worker`

Recorded explicitly so nobody goes looking:

- **No worker task, no asynq registration, no scheduled sweep.** The from-price
  recompute is synchronous and inside the writing transaction.
- **No boot probe.** `feature.RegisterUsage`'s `Table` field makes the usage
  counter probe `product_variants` itself and report `0` where `0011` is absent, so
  a stale volume degrades to "no variant data" rather than a refused deploy.
- **No new `Deps` field, no Redis, no object storage.** `product.NewStore(d.Pool,
  d.Redis)` is unchanged — variants added no constructor argument.
- **No new `SECURITY DEFINER` function.** Every write path is a request that has
  already proven a tenant. The ADR 0025 register stays at **seven**.
- **No `plan/plans.json` entry, no `plan.RegisterCount`, no `plan.Resource`.** The
  100-variant ceiling is a fixed 422 `LIMIT_EXCEEDED`, not a plan quota
  (VAR-09/VAR-T15).
- **No `feature.Key` to add.** `feature.Variants` already exists in
  `feature/features.go:41` with `features.json` agreeing. `product/variants.go`'s
  `init()` only calls `feature.RegisterUsage` — and it is the **only** module in the
  system that sets `BlocksDisable: true`, which is deliberate (contract §6).
- **No `dashboard.InvalidateCounts` call on the variant path.** A variant save
  changes no product, category or membership count. This is the one exception in
  the `product` package and it is documented at `product/variants.go:265` so nobody
  "fixes" it.

## 5. After applying

```bash
go build ./... && go vet ./...
go test ./product/ ./exporter/ ./importer/
go test ./tests/ -run TestISO        # now includes product_variants in ISO-T01..T07
scripts/check-migrations.sh
```
