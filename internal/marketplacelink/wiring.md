# Wiring — `marketplace-links`

Everything this feature needs applied to a **shared file** it does not own. Each
item is complete as written; nothing here needs re-derivation.

Owner of this file: the `marketplace-links` agent. Applier: the wiring agent.

Files touched: `internal/testutil/testutil.go` **only**.

**`internal/server/router.go` needs nothing. `cmd/api/main.go` and
`cmd/worker/main.go` need nothing.** That is not an omission — see §2.

---

## 1. `internal/testutil/testutil.go` — the wave obligations

### 1a. Append the table to `TenantTables`

At the end of the slice (after the `organization_features` entry, ~line 169), in
its own block:

```go
	// wave 3 — marketplace links (migration 0013). product_marketplace_links is a
	// join-shaped CHILD of a tenant-owned entity: it carries its own denormalized
	// organization_id, its own tenant_isolation policy, and a composite same-org FK
	// (organization_id, product_id) -> products (organization_id, id), so an Org A
	// link can never point at an Org B product (ISO-T04, ISO-T09). It has NO
	// updated_at column and no set_updated_at trigger, deliberately — a link is
	// never updated in place, the replace-set deletes and re-inserts — so any future
	// assertion that every tenant table has updated_at must exempt it.
	// LiveTenantTables already skips it until 0013 is applied.
	"product_marketplace_links",
```

ISO-T01..T08 then cover it with no further work.

### 1b. Seed it in `seedOrg`

**A zero result must prove RLS, not an empty table.** Insert this immediately
**after** the `product_images` block and still inside `if hasProducts { … }`, so
`productID` is in scope:

```go
		// product_marketplace_links (migration 0013). Same reason as everything
		// above — ISO-T06 proves RLS by asserting a zero result, and a zero result
		// from an empty table proves nothing.
		//
		// TWO rows at NON-SEQUENTIAL positions and on the SAME marketplace. Both
		// choices are deliberate: positions 1 and 0 (not 0 and 1) mean a read that
		// accidentally orders by id or created_at does not pass, and two `shopee`
		// rows on one product encode MKT-T05 — uniqueness is on
		// (product_id, position), never on (product_id, marketplace).
		var hasMarketplaceLinks bool
		if err := d.AdminPool.QueryRow(ctx,
			`select to_regclass('product_marketplace_links') is not null`).Scan(&hasMarketplaceLinks); err != nil {
			t.Fatalf("testutil: probe product_marketplace_links: %v", err)
		}
		if hasMarketplaceLinks {
			for _, seedLink := range []struct {
				marketplace string
				label       any
				url         string
				position    int
			}{
				{"shopee", "Seed Outlet " + slug, "https://shopee.co.id/seed-" + slug + "/outlet", 1},
				{"shopee", nil, "https://shopee.co.id/seed-" + slug + "/main", 0},
			} {
				if _, err := d.AdminPool.Exec(ctx, `
					insert into product_marketplace_links
					    (organization_id, product_id, marketplace, label, url, position)
					values ($1, $2, $3::marketplace, $4, $5, $6)`,
					org.ID, productID, seedLink.marketplace, seedLink.label,
					seedLink.url, seedLink.position); err != nil {
					t.Fatalf("testutil: seed product_marketplace_links %s: %v", name, err)
				}
			}
		}
```

**Heads-up for whoever applies this:**

- The `product` package's own fixture opens with `delete from products`, and
  `product_marketplace_links` cascades from `products`, so that existing line
  keeps working with no change.
- The URLs must start with `https://` and be at least 12 characters — `mkt_url_https`
  and `mkt_url_len` are CHECK constraints and the fixture is not exempt from them.
- No package asserts an exact `product_marketplace_links` count out of
  `SeedTwoOrgs` today, so this seed breaks nothing. `curation`'s wiring note
  already warned that `SeedTwoOrgs` will grow to **five** products per org once
  its own seed lands; this block attaches its links to the FIRST product only
  (`productID`), so the two seeds compose.

### 1c. The RLS template

Already applied, verbatim, in `migrations/0013_marketplace_links.sql` §4-§5,
including `FORCE`, both indexes and the `GRANT`. The **two deliberate
deviations** are the missing `set_updated_at` trigger (there is no `updated_at`
column) and `idx_mkt_org` keeping its `docs/02` name rather than the template's
`idx_product_marketplace_links_org`. Both are asserted by
`marketplacelink.TestRLSIsEnabledAndForcedWithTheStandardPolicy`,
`TestAppRoleHasExactlyTheFourGrants` and
`TestTheTableHasNoUpdatedAtColumnAndNoTrigger`, so no wiring action is needed
here.

---

## 2. Nothing for `internal/server/router.go`, `cmd/api` or `cmd/worker`

Recorded explicitly so nobody goes looking.

- **No routes, no handler, no `Mount`, no `Deps` field.** There is no
  `marketplacelink.Handler` type. Links are a replace-set field on the product
  payload; `product.Handler.Mount` already carries every route they need, so the
  router needs no import and no line. `tests/no_outbound_fetch_test.go`'s
  `TestNoRouteIsMountedForMarketplaceLinks` fails if a route ever appears.
- **No `web.RequireFeature(feature.MarketplaceLinks)` anywhere.** The product
  routes must stay reachable when the module is off — a disabled module hides a
  field, it does not take the catalogue away. Gating is per-field
  (`web.RejectDisabledFields` over `gatedProductFields`, which already reserved
  the key) on writes and per-key omission on reads.
- **No boot probe.** `feature.EnsureSchema` covers `organization_features`; the
  links usage counter probes `product_marketplace_links` with `to_regclass` and
  reports `0` on a database where `0013` is absent, so a stale volume degrades to
  "no links" rather than to a refused deploy.
- **No worker task, no asynq registration, no scheduled sweep.** In particular
  there is **no link-health crawl and there must never be one** — see §3.
- **No `dashboard.InvalidateCounts` call.** A link change moves no product,
  category or membership count, for the same reason variants needs none.
- **No new `Deps` field**, no Redis, no object storage, no HTTP client.
- **No new SECURITY DEFINER function.** The ADR 0025 register stays at **seven**.
  `marketplacelink.TestNoSecurityDefinerFunctionTouchesTheLinksTable` enforces it.
- **No `exporter.Columns` change and no `importer.TargetFields` change.** Links
  are absent from the CSV round trip in this run, deliberately: the round-trip
  contract (EXP-T02) makes every export column a candidate *import* column, and a
  URL-carrying import column is the exact shape the SSRF abstention exists to
  avoid.

---

## 3. THE ONE THING THAT IS NOT OPTIONAL — do not add an outbound fetch

Not a wiring change, but it must survive this run and every later one, so it is
stated here as well as in `marketplacelink/model.go`,
`migrations/0013_marketplace_links.sql` and
`docs/design/marketplace-links-contract.md` §7.

> **The server never dereferences a stored marketplace URL.** No preview fetch,
> no reachability probe, no OG scrape, no favicon, no thumbnail, no link-health
> crawl, in any process — API, worker, exporter, importer, admin console.

A tenant can store `https://169.254.169.254/latest/meta-data/…`,
`https://127.0.0.1:8081/v1/admin/…` or `https://billing.internal.svc/`. **All
three satisfy the `https`-only CHECK** — that constraint defends the rendered
`href`, not the network. Any server-side fetch turns them into a read primitive
against internal services and cloud metadata, executed with our egress identity.

Three tests hold the line, and a wiring agent should know that **the third one
constrains shared files**:

1. `tests/no_outbound_fetch_test.go` — static, over `marketplacelink`, `product`,
   `exporter` and `importer`. Also asserts `marketplacelink`'s **complete** import
   set.
2. `tests/marketplace_links_test.go` `TestMKTT06…` — a loopback listener that
   fails at **TCP accept**, driven across create, update, list, detail, duplicate,
   export, import, the reaper and the admin usage read.
3. `tests/main_test.go` — a **deny-by-default `http.RoundTripper`** installed in
   `TestMain`. Its allowlist is loopback only. **If a future feature legitimately
   needs an outbound host in the `tests` binary, it must be added to
   `allowedOutboundHosts` there** — that is the intended, visible way to widen it,
   and widening it to make a link fetch pass is exactly what the list exists to
   prevent.
