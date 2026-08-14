# Wiring — `featured-curation`

Everything this feature needs applied to a **shared file** it does not own. Each
item is complete as written; nothing here needs re-derivation.

Owner of this file: the `featured-curation` agent. Applier: the wiring agent.

Files touched: `internal/server/router.go`, `internal/server/router_test.go`,
`internal/testutil/testutil.go`. **`cmd/api/main.go` and `cmd/worker/main.go`
need nothing** — this feature registers no worker task, no boot probe and no
process-wide client.

---

## 0. THE ONE THING THAT IS NOT OPTIONAL — the global lock order

Not a wiring change, but it must survive this run, so it is stated first and it
also lives permanently in `curation/seam.go` (top-of-file block) and
`docs/design/featured-curation-contract.md` §1.

> **The curation advisory lock is acquired BEFORE any `products` row lock, in
> every write path, without exception.**

Two other agents take `products` row locks — variants' `ReplaceVariants`
(`SELECT … FOR UPDATE`) and the product-side update path. If either takes
product-then-curation while `curation` takes curation-then-product, that is a
textbook deadlock that appears only under concurrency and passes every
single-threaded test in the suite.

`curation/concurrency_test.go` proves both halves: `TestInvertedLockOrderDeadlocks`
demonstrates the hazard is real (SQLSTATE 40P01), and
`TestCorrectLockOrderNeverDeadlocks` plus
`TestArchiveRacingPUTKeepsTheInvariantAndNeverDeadlocks` prove the fix.

---

## 1. `internal/server/router.go` — one import, one line

Add the import:

```go
"github.com/escape/e-commerce-api/curation"
```

and, inside the **authenticated group** (the `r.Group` at ~line 212 that carries
`AuthenticateWith → RateLimitUser → CSRF → Tenant`), next to `category` and
`product` at ~line 221-231:

```go
curation.NewHandler(curation.NewStore(d.Pool)).Mount(r)
```

- No Redis dependency, no `Deps` field, no nil guard: the handler is constructed
  in place like `category` and `product`, not injected like `media` or `billing`.
- **Nothing goes on the public group, and there is no `MountPublic`.** The
  `*curation.Handler` type deliberately exposes exactly one mounting method, and
  `TestCURT09HandlerHasNoPublicMountingMethod` fails if a second one is added.

## 2. `internal/server/router_test.go` — the CUR-T09 structural assertion

Two additions to the existing `chi.Walk` machinery.

**(a)** Add to the mounted-route expectation (a `want` list, as
`TestPlatformRoutesAreMounted` has):

```go
"GET /v1/featured/",
"PUT /v1/featured/",
```

Note the **trailing slash**: `r.Route("/featured", …)` with `Get("/", …)`
registers `/v1/featured/` in chi's route table. Both `/v1/featured` and
`/v1/featured/` are served (chi redirects), but the walk reports the slashed
form — asserting the unslashed string will fail.

**(b)** Add the negative, structural assertion. This is the one that catches a
future `MountPublic`, which the 401 test cannot:

```go
// CUR-T09 — "no unauthenticated route serves featured products" is a PROPERTY,
// and properties are lost silently. The route tree built with a nil
// Deps.Platform still contains the full public group, so any `featured` path
// that is reachable without Authenticate shows up here.
func TestNoUnauthenticatedFeaturedRoute(t *testing.T) {
	h := New(testDeps(t, false))
	for route := range routeSet(t, h) {
		if !strings.Contains(strings.ToLower(route), "featured") {
			continue
		}
		// Every featured route must sit behind the authenticated chain. With no
		// session the answer is 401 — never a 200 and never a 404.
		method, path, _ := strings.Cut(route, " ")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(method, strings.TrimSuffix(path, "/"), nil))
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("%s answered %d with no session, want 401", route, rec.Code)
		}
	}
}
```

## 3. `internal/testutil/testutil.go` — the wave obligations

### 3a. Append the table to `TenantTables`

At the end of the slice (~line 169), in its own block:

```go
	// wave 3 — featured curation (migration 0012). product_curations is
	// tenant-owned and carries its own denormalized organization_id plus a
	// composite same-org FK to products, so the standard policy applies
	// unchanged. LiveTenantTables already skips it until 0012 is applied.
	"product_curations",
```

ISO-T01..T08 then cover it with no further work.

### 3b. Seed it in `seedOrg`

**A zero result must prove RLS, not an empty table.** docs/05 §56 asks for **five
featured products per org in a deliberately non-sequential order**, so the
fixture must write positions that are *not* `0,1,2,3,4` in id order — otherwise a
read that accidentally orders by `id` or `created_at` passes.

The shared fixture creates **one** product per org today (the `hasProducts` block
at ~line 389). Insert this immediately **after** the `product_images` block and
still inside `if hasProducts { … }`, so `productID` is in scope:

```go
		// product_curations (migration 0012). Five rows per org, at
		// deliberately NON-SEQUENTIAL positions: docs/05 §56, and a read that
		// accidentally orders by id or created_at must not pass. Same reason as
		// everything above — ISO-T06 proves RLS by asserting a zero result, and a
		// zero result from an empty table proves nothing.
		var hasCurations bool
		if err := d.AdminPool.QueryRow(ctx,
			`select to_regclass('product_curations') is not null`).Scan(&hasCurations); err != nil {
			t.Fatalf("testutil: probe product_curations: %v", err)
		}
		if hasCurations {
			// Four more active products, so there are five to curate.
			ids := []uuid.UUID{productID}
			for i := 1; i < 5; i++ {
				var extra uuid.UUID
				if err := d.AdminPool.QueryRow(ctx, `
					insert into products (organization_id, name, sku, price, status, created_by)
					values ($1, $2, $3, 19.99, 'active', $4) returning id`,
					org.ID, fmt.Sprintf("Seed Featured %s %d", slug, i),
					fmt.Sprintf("SEEDFEAT-%s-%d", strings.ToUpper(slug), i),
					org.Admin.ID).Scan(&extra); err != nil {
					t.Fatalf("testutil: seed featured product %s: %v", name, err)
				}
				ids = append(ids, extra)
			}
			// Positions 3, 0, 4, 1, 2 — not id order, and not dense-ascending.
			for i, pos := range []int{3, 0, 4, 1, 2} {
				if _, err := d.AdminPool.Exec(ctx, `
					insert into product_curations
					    (organization_id, product_id, position, created_by)
					values ($1, $2, $3, $4)`,
					org.ID, ids[i], pos, org.Admin.ID); err != nil {
					t.Fatalf("testutil: seed product_curations %s: %v", name, err)
				}
			}
		}
```

**Heads-up for whoever applies this:** the `product` package's own fixture opens
with `delete from products`, and `product_curations` cascades from `products`, so
that existing line keeps working with no change. `curation`'s fixture likewise
starts with `delete from product_curations`. Any *other* package that asserts an
exact product count out of `SeedTwoOrgs` will now see **five** products per org
instead of one — `tests/dashboard_test.go` and `tests/products_test.go` are the
places to check.

### 3c. The RLS template

Already applied, verbatim, in `migrations/0012_product_curations.sql` §3-§4,
including `FORCE`, both indexes and the `GRANT`. Asserted by
`curation.TestRLSIsEnabledAndForcedWithTheStandardPolicy` and
`TestAppRoleHasExactlyTheFourGrants`, so no wiring action is needed here.

---

## 4. Nothing for `cmd/api` or `cmd/worker`

Recorded explicitly so nobody goes looking:

- **No boot probe.** `feature.EnsureSchema` covers `organization_features`; the
  featured usage counter probes `product_curations` with `to_regclass` and
  reports `0` on a database where `0012` is absent, so a stale volume degrades to
  "no featured data" rather than to a refused deploy.
- **No worker task, no asynq registration, no scheduled sweep.**
- **No `dashboard.InvalidateCounts` call.** Curating a product changes no
  product, category or membership count. The dashboard *strip* is read uncached
  inside the request transaction — see the contract §5.
- **No new `Deps` field**, no Redis, no object storage.
- **No new SECURITY DEFINER function.** The ADR 0025 register stays as it is.
  `curation.TestNoSecurityDefinerFunctionTouchesProductCurations` enforces it.

---

## 5. Also for docs, in the same commit (design open question 7)

Two spec deltas, both additive, both required by docs/04:

1. `PUT /featured` returns the **whole list** (`{data, meta}`) rather than
   `{"count": n}` — docs/03 §4.3. The optimistic client needs the authoritative
   order back to reconcile without a second round trip, and `meta.count` still
   carries the number the spec named.
2. `POST /products/bulk` gains `"unfeatured": <int>` — docs/03 §509 does not list
   it, docs/04 §212-213 requires it for the toast
   `"42 updated · 3 removed from Featured"`. Owned by the **product** agent; the
   number comes from `curation.RemoveUnlessActive`'s return value.
