package marketplacelink

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/escape/e-commerce-api/db"
	"github.com/escape/e-commerce-api/feature"
	"github.com/escape/e-commerce-api/internal/testutil"
)

// store_test.go is the integration tier: a real Postgres, reached through the
// app_rw role, so every statement runs under real RLS. Most of what is asserted
// here is what Postgres does, which is why none of it is mocked.

type env struct {
	d    *testutil.DB
	seed testutil.Seed
	ctx  context.Context
	// prodA/prodA2 are org A's products; prodB is org B's — the ISO-T04 weapon.
	prodA, prodA2, prodB uuid.UUID
}

func newEnv(t *testing.T) *env {
	t.Helper()
	d := testutil.NewDB(t)
	seed := testutil.SeedTwoOrgs(t, d)
	e := &env{d: d, seed: seed, ctx: context.Background()}

	// The shared fixture seeds TWO links, at positions 1 and 0, on each org's
	// first product (internal/testutil/testutil.go). That seed exists so the
	// ISO-T06 zero-result probe is not vacuous, and it must stay.
	//
	// This package asserts EXACT link sets, exact positions and exact counts, and
	// several tests write their own rows at position 0 on that same product. So it
	// starts from an empty table — the same thing brand/store_test.go does with
	// `delete from brands` and curation's fixture with
	// `delete from product_curations`, and for the same reason.
	if _, err := d.AdminPool.Exec(e.ctx, `delete from product_marketplace_links`); err != nil {
		t.Fatalf("clear seeded links: %v", err)
	}

	e.prodA = productOf(t, d, seed.A.ID)
	e.prodB = productOf(t, d, seed.B.ID)
	e.prodA2 = e.seedProduct(t, seed.A.ID, "Second A", "SECOND-A")
	return e
}

func productOf(t *testing.T, d *testutil.DB, org uuid.UUID) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	if err := d.AdminPool.QueryRow(context.Background(),
		`select id from products where organization_id = $1 order by created_at limit 1`,
		org).Scan(&id); err != nil {
		t.Fatalf("productOf(%s): %v", org, err)
	}
	return id
}

func (e *env) seedProduct(t *testing.T, org uuid.UUID, name, sku string) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	if err := e.d.AdminPool.QueryRow(e.ctx, `
		insert into products (organization_id, name, sku, price, status, created_by)
		values ($1, $2, $3, 9.99, 'active', $4) returning id`,
		org, name, sku, e.seed.A.Admin.ID).Scan(&id); err != nil {
		t.Fatalf("seed product %s: %v", sku, err)
	}
	return id
}

// asA runs fn inside a tenant transaction for org A, which is how the product
// store calls this package: the caller owns the transaction, never the store.
func (e *env) asA(t *testing.T, fn func(tx pgx.Tx) error) error {
	t.Helper()
	_, err := db.WithTenantTxAs(e.ctx, e.d.Pool, e.seed.A.ID, e.seed.A.Admin.ID,
		func(tx pgx.Tx) (struct{}, error) { return struct{}{}, fn(tx) })
	return err
}

func (e *env) mustAsA(t *testing.T, fn func(tx pgx.Tx) error) {
	t.Helper()
	if err := e.asA(t, fn); err != nil {
		t.Fatalf("tenant tx: %v", err)
	}
}

// rawLinks reads the table with the ADMIN pool, so a value here is the value in
// the table and not something RLS or a read path could have shaped.
func (e *env) rawLinks(t *testing.T, productID uuid.UUID) []Link {
	t.Helper()
	rows, err := e.d.AdminPool.Query(e.ctx, `
		select id, marketplace::text, label, url, position
		  from product_marketplace_links where product_id = $1 order by position`, productID)
	if err != nil {
		t.Fatalf("raw links: %v", err)
	}
	defer rows.Close()
	var out []Link
	for rows.Next() {
		var l Link
		var m string
		if err := rows.Scan(&l.ID, &m, &l.Label, &l.URL, &l.Position); err != nil {
			t.Fatalf("scan raw link: %v", err)
		}
		l.Marketplace = Marketplace(m)
		out = append(out, l)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("raw links: %v", err)
	}
	return out
}

func link(m Marketplace, url string, label *string) Input {
	return Input{Marketplace: m, URL: url, Label: label}
}

func label(s string) *string { return &s }

// ---------------------------------------------------------------------------
// Replace — order, positions, and the three replace-set states
// ---------------------------------------------------------------------------

func TestReplaceAssignsContiguousPositionsInArrayOrder(t *testing.T) {
	e := newEnv(t)
	want := []Input{
		link(Tokopedia, "https://www.tokopedia.com/acme/blue-tee", label("Official Store")),
		link(Shopee, "https://shopee.co.id/acme/blue-tee", nil),
		link(Other, "https://shop.example/acme/blue-tee", label("Our own shop")),
	}
	e.mustAsA(t, func(tx pgx.Tx) error { return Replace(e.ctx, tx, e.prodA, want) })

	got := e.rawLinks(t, e.prodA)
	if len(got) != 3 {
		t.Fatalf("stored %d links, want 3", len(got))
	}
	for i, l := range got {
		if l.Position != i {
			t.Errorf("link %d has position %d — positions must be contiguous from 0", i, l.Position)
		}
		if l.URL != want[i].URL || l.Marketplace != want[i].Marketplace {
			t.Errorf("link %d = %s/%s, want %s/%s", i, l.Marketplace, l.URL,
				want[i].Marketplace, want[i].URL)
		}
	}
	if got[1].Label != nil {
		t.Errorf("an omitted label stored %q, want NULL", *got[1].Label)
	}
	if got[0].Label == nil || *got[0].Label != "Official Store" {
		t.Errorf("label = %v, want Official Store", got[0].Label)
	}
}

func TestReplaceIsAWholeSetSwap(t *testing.T) {
	e := newEnv(t)
	e.mustAsA(t, func(tx pgx.Tx) error {
		return Replace(e.ctx, tx, e.prodA, []Input{
			link(Tokopedia, "https://www.tokopedia.com/acme/a", nil),
			link(Shopee, "https://shopee.co.id/acme/b", nil),
			link(Lazada, "https://www.lazada.co.id/products/c", nil),
		})
	})
	before := e.rawLinks(t, e.prodA)

	// One link, in a different marketplace: every old row goes.
	e.mustAsA(t, func(tx pgx.Tx) error {
		return Replace(e.ctx, tx, e.prodA, []Input{
			link(Amazon, "https://www.amazon.com/dp/XYZ", nil),
		})
	})
	after := e.rawLinks(t, e.prodA)
	if len(after) != 1 || after[0].Marketplace != Amazon || after[0].Position != 0 {
		t.Fatalf("after = %+v, want exactly one Amazon link at position 0", after)
	}

	// Ids are NOT stable across a replace. Asserted, not merely documented: a
	// future click-through counter or per-link activity entry would need the
	// replace to become a diff, and this test is where that constraint is visible.
	for _, old := range before {
		if old.ID == after[0].ID {
			t.Fatal("a link id survived a replace; nothing may depend on id stability, " +
				"and this test is the record that it does not hold")
		}
	}
}

func TestReplaceWithEmptyAndNilBothClearTheSet(t *testing.T) {
	// THE CURATION BUG, in this shape. pgx sends a nil slice as SQL NULL. A
	// clear-the-set path written as `x <> ALL($1)` silently no-ops, because
	// `x <> ALL(NULL)` is NULL for every row — 200 OK, nothing changed. Both forms
	// must really clear.
	for name, in := range map[string][]Input{"empty slice": {}, "nil slice": nil} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.mustAsA(t, func(tx pgx.Tx) error {
				return Replace(e.ctx, tx, e.prodA, []Input{
					link(Shopee, "https://shopee.co.id/acme/x", nil),
					link(Blibli, "https://www.blibli.com/p/y", nil),
				})
			})
			if n := len(e.rawLinks(t, e.prodA)); n != 2 {
				t.Fatalf("setup stored %d links, want 2", n)
			}

			e.mustAsA(t, func(tx pgx.Tx) error { return Replace(e.ctx, tx, e.prodA, in) })
			if got := e.rawLinks(t, e.prodA); len(got) != 0 {
				t.Fatalf("%d links survived the clear: %+v", len(got), got)
			}
		})
	}
}

func TestReplaceOnlyTouchesTheNamedProduct(t *testing.T) {
	e := newEnv(t)
	e.mustAsA(t, func(tx pgx.Tx) error {
		if err := Replace(e.ctx, tx, e.prodA, []Input{
			link(Shopee, "https://shopee.co.id/acme/one", nil),
		}); err != nil {
			return err
		}
		return Replace(e.ctx, tx, e.prodA2, []Input{
			link(Lazada, "https://www.lazada.co.id/products/two", nil),
		})
	})
	// Clearing one product's links must leave its sibling's alone.
	e.mustAsA(t, func(tx pgx.Tx) error { return Replace(e.ctx, tx, e.prodA, nil) })

	if n := len(e.rawLinks(t, e.prodA)); n != 0 {
		t.Errorf("prodA has %d links, want 0", n)
	}
	if n := len(e.rawLinks(t, e.prodA2)); n != 1 {
		t.Errorf("prodA2 has %d links, want 1", n)
	}
}

func TestReplaceRollsBackWithItsTransaction(t *testing.T) {
	e := newEnv(t)
	e.mustAsA(t, func(tx pgx.Tx) error {
		return Replace(e.ctx, tx, e.prodA, []Input{
			link(Shopee, "https://shopee.co.id/acme/kept", nil),
		})
	})

	// The caller fails AFTER the replace. Returning an error rolls the whole
	// transaction back, which is exactly why nothing in this package opens its own.
	wantErr := fmt.Errorf("the product write failed")
	if err := e.asA(t, func(tx pgx.Tx) error {
		if err := Replace(e.ctx, tx, e.prodA, []Input{
			link(Amazon, "https://www.amazon.com/dp/ROLLED-BACK", nil),
		}); err != nil {
			return err
		}
		return wantErr
	}); err == nil {
		t.Fatal("the transaction committed")
	}

	got := e.rawLinks(t, e.prodA)
	if len(got) != 1 || !strings.Contains(got[0].URL, "kept") {
		t.Fatalf("links = %+v, want the pre-transaction set", got)
	}
}

func TestReplaceWritesOrganizationIDFromTheSessionNotTheInput(t *testing.T) {
	// There is no wire field that could set organization_id, and this is the
	// assertion that it comes from app_current_org().
	e := newEnv(t)
	e.mustAsA(t, func(tx pgx.Tx) error {
		return Replace(e.ctx, tx, e.prodA, []Input{
			link(Shopee, "https://shopee.co.id/acme/x", nil),
		})
	})
	var org uuid.UUID
	if err := e.d.AdminPool.QueryRow(e.ctx,
		`select organization_id from product_marketplace_links where product_id = $1`,
		e.prodA).Scan(&org); err != nil {
		t.Fatalf("read organization_id: %v", err)
	}
	if org != e.seed.A.ID {
		t.Fatalf("organization_id = %s, want org A (%s)", org, e.seed.A.ID)
	}
}

func TestReplaceCannotReachAnotherTenantsProduct(t *testing.T) {
	// Org A, replacing links on Org B's product. RLS makes the composite FK's
	// referenced row invisible AND the insert's WITH CHECK writes org A's id, so
	// the pair (org A, org B's product) is refused by
	// mkt_product_same_org_fkey — a 23503, not a silently written row.
	e := newEnv(t)
	err := e.asA(t, func(tx pgx.Tx) error {
		return Replace(e.ctx, tx, e.prodB, []Input{
			link(Shopee, "https://shopee.co.id/smuggled", nil),
		})
	})
	if err == nil {
		t.Fatal("org A wrote a link on org B's product")
	}
	if pgErr, ok := db.PgError(err); !ok || pgErr.Code != "23503" {
		t.Fatalf("want a foreign-key violation (23503), got %v", err)
	}
	if n := len(e.rawLinks(t, e.prodB)); n != 0 {
		t.Fatalf("org B's product has %d links", n)
	}
}

// ---------------------------------------------------------------------------
// LoadFor
// ---------------------------------------------------------------------------

func TestLoadForReturnsManyProductsInOneQueryOrderedByPosition(t *testing.T) {
	e := newEnv(t)
	e.mustAsA(t, func(tx pgx.Tx) error {
		if err := Replace(e.ctx, tx, e.prodA, []Input{
			link(Tokopedia, "https://www.tokopedia.com/acme/1", label("One")),
			link(Shopee, "https://shopee.co.id/acme/2", nil),
			link(Amazon, "https://www.amazon.com/dp/3", label("Three")),
		}); err != nil {
			return err
		}
		return Replace(e.ctx, tx, e.prodA2, []Input{
			link(Lazada, "https://www.lazada.co.id/products/4", nil),
		})
	})

	var got map[uuid.UUID][]Link
	e.mustAsA(t, func(tx pgx.Tx) error {
		var err error
		got, err = LoadFor(e.ctx, tx, []uuid.UUID{e.prodA, e.prodA2})
		return err
	})

	if len(got) != 2 {
		t.Fatalf("map has %d entries, want 2", len(got))
	}
	first := got[e.prodA]
	if len(first) != 3 {
		t.Fatalf("prodA has %d links, want 3", len(first))
	}
	for i, l := range first {
		if l.Position != i {
			t.Errorf("link %d has position %d", i, l.Position)
		}
	}
	if first[0].Marketplace != Tokopedia || first[2].Marketplace != Amazon {
		t.Errorf("order = %s..%s, want tokopedia..amazon", first[0].Marketplace, first[2].Marketplace)
	}
	if len(got[e.prodA2]) != 1 {
		t.Errorf("prodA2 has %d links, want 1", len(got[e.prodA2]))
	}
}

func TestLoadForOmitsProductsWithNoLinksAndHandlesAnEmptyIDList(t *testing.T) {
	e := newEnv(t)
	e.mustAsA(t, func(tx pgx.Tx) error {
		// A NIL id list must not reach `= ANY(NULL)`: that matches nothing, which
		// happens to be the right answer, but the shape is the one that bit curation
		// and it is short-circuited instead.
		got, err := LoadFor(e.ctx, tx, nil)
		if err != nil {
			return err
		}
		if got == nil {
			t.Error("LoadFor(nil) returned a nil map; it must be usable without a check")
		}
		if len(got) != 0 {
			t.Errorf("LoadFor(nil) = %v, want empty", got)
		}

		got, err = LoadFor(e.ctx, tx, []uuid.UUID{e.prodA})
		if err != nil {
			return err
		}
		if _, present := got[e.prodA]; present {
			t.Error("a product with no links has a map entry; the caller decides " +
				"whether that renders as [] or as an absent key")
		}
		return nil
	})
}

func TestLoadForIsTenantScoped(t *testing.T) {
	e := newEnv(t)
	// Org B's product really has links, written by the superuser.
	if _, err := e.d.AdminPool.Exec(e.ctx, `
		insert into product_marketplace_links
		       (organization_id, product_id, marketplace, label, url, position)
		values ($1, $2, 'shopee', 'B only', 'https://shopee.co.id/org-b/secret', 0)`,
		e.seed.B.ID, e.prodB); err != nil {
		t.Fatalf("seed org B link: %v", err)
	}

	var got map[uuid.UUID][]Link
	e.mustAsA(t, func(tx pgx.Tx) error {
		var err error
		got, err = LoadFor(e.ctx, tx, []uuid.UUID{e.prodA, e.prodB})
		return err
	})
	if _, leaked := got[e.prodB]; leaked {
		t.Fatalf("org A read org B's links: %+v", got[e.prodB])
	}
}

// ---------------------------------------------------------------------------
// CopyTo
// ---------------------------------------------------------------------------

func TestCopyToDuplicatesEveryLinkWithItsPosition(t *testing.T) {
	e := newEnv(t)
	e.mustAsA(t, func(tx pgx.Tx) error {
		return Replace(e.ctx, tx, e.prodA, []Input{
			link(Tokopedia, "https://www.tokopedia.com/acme/1", label("One")),
			link(Shopee, "https://shopee.co.id/acme/2", nil),
		})
	})
	e.mustAsA(t, func(tx pgx.Tx) error { return CopyTo(e.ctx, tx, e.prodA, e.prodA2) })

	src, dst := e.rawLinks(t, e.prodA), e.rawLinks(t, e.prodA2)
	if len(dst) != len(src) {
		t.Fatalf("copy has %d links, source has %d", len(dst), len(src))
	}
	for i := range src {
		if dst[i].Position != src[i].Position || dst[i].URL != src[i].URL ||
			dst[i].Marketplace != src[i].Marketplace {
			t.Errorf("link %d: copy %+v, source %+v", i, dst[i], src[i])
		}
		if dst[i].ID == src[i].ID {
			t.Errorf("link %d shares its id with the source", i)
		}
	}
	if dst[0].Label == nil || *dst[0].Label != "One" {
		t.Errorf("label = %v, want One", dst[0].Label)
	}
	// The SOURCE is untouched.
	if len(src) != 2 {
		t.Errorf("source has %d links after the copy", len(src))
	}
}

func TestCopyToFromAProductWithNoLinksIsANoOp(t *testing.T) {
	e := newEnv(t)
	e.mustAsA(t, func(tx pgx.Tx) error { return CopyTo(e.ctx, tx, e.prodA, e.prodA2) })
	if n := len(e.rawLinks(t, e.prodA2)); n != 0 {
		t.Fatalf("copy created %d links from an empty source", n)
	}
}

// ---------------------------------------------------------------------------
// The declarative bounds — these are DATABASE invariants, not store rules
// ---------------------------------------------------------------------------

func TestTheEightSlotCapIsADatabaseInvariant(t *testing.T) {
	// The friendly 422 comes from Validate. This asserts the backstop: a ninth row
	// is unrepresentable whatever the application does, so a backfill, a psql
	// session or a future importer column cannot exceed the cap either.
	e := newEnv(t)
	for i := 0; i < MaxLinks; i++ {
		insertRaw(t, e, e.seed.A.ID, e.prodA, "shopee",
			fmt.Sprintf("https://shopee.co.id/acme/%d", i), i, "")
	}

	for _, tt := range []struct {
		name string
		slot int
		want string
	}{
		{"a duplicate slot", 3, "23505"},
		{"a slot above the range", MaxLinks, "23514"},
		{"a negative slot", -1, "23514"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := e.d.AdminPool.Exec(e.ctx, `
				insert into product_marketplace_links
				       (organization_id, product_id, marketplace, url, position)
				values ($1, $2, 'other', 'https://shop.example/ninth', $3)`,
				e.seed.A.ID, e.prodA, tt.slot)
			if err == nil {
				_, _ = e.d.AdminPool.Exec(e.ctx,
					`delete from product_marketplace_links where url = 'https://shop.example/ninth'`)
				t.Fatalf("slot %d was accepted", tt.slot)
			}
			if pgErr, ok := db.PgError(err); !ok || pgErr.Code != tt.want {
				t.Fatalf("want SQLSTATE %s, got %v", tt.want, err)
			}
		})
	}
}

func TestTheHTTPSCheckIsAnchoredAndCaseSensitive(t *testing.T) {
	// The app layer produces the good message; this layer holds when a code path
	// skips Validate. `^` is load-bearing because Postgres `~` is unanchored.
	//
	// The three ALLOWED rows at the end are the point of the whole SSRF section:
	// loopback, link-local and an internal hostname all satisfy this CHECK. It
	// defends the rendered href, NOT the network.
	e := newEnv(t)
	refused := map[string]string{
		"http":              "http://www.tokopedia.com/acme",
		"javascript":        "javascript:alert(1)aaaa",
		"data":              "data:text/html,<script>alert(1)</script>",
		"protocol relative": "//evil.example/acme/tee",
		"uppercase scheme":  "HTTPS://www.tokopedia.com/acme",
		"unanchored":        "x-https://www.tokopedia.com/acme",
	}
	for name, raw := range refused {
		t.Run("refused/"+name, func(t *testing.T) {
			_, err := e.d.AdminPool.Exec(e.ctx, `
				insert into product_marketplace_links
				       (organization_id, product_id, marketplace, url, position)
				values ($1, $2, 'other', $3, 0)`, e.seed.A.ID, e.prodA, raw)
			if err == nil {
				_, _ = e.d.AdminPool.Exec(e.ctx,
					`delete from product_marketplace_links where product_id = $1`, e.prodA)
				t.Fatalf("%q satisfied mkt_url_https", raw)
			}
			if pgErr, ok := db.PgError(err); !ok || pgErr.Code != "23514" {
				t.Fatalf("want a check violation (23514), got %v", err)
			}
		})
	}

	allowed := map[string]string{
		"loopback":          "https://127.0.0.1:8081/v1/admin/anything",
		"cloud metadata":    "https://169.254.169.254/latest/meta-data/iam/",
		"internal hostname": "https://billing.internal.svc/health",
	}
	for name, raw := range allowed {
		t.Run("allowed/"+name, func(t *testing.T) {
			if _, err := e.d.AdminPool.Exec(e.ctx, `
				insert into product_marketplace_links
				       (organization_id, product_id, marketplace, url, position)
				values ($1, $2, 'other', $3, 0)`, e.seed.A.ID, e.prodA, raw); err != nil {
				t.Fatalf("%q was refused by mkt_url_https: %v — the CHECK is not an "+
					"SSRF control and must not be mistaken for one", raw, err)
			}
			if _, err := e.d.AdminPool.Exec(e.ctx,
				`delete from product_marketplace_links where product_id = $1`, e.prodA); err != nil {
				t.Fatalf("cleanup: %v", err)
			}
		})
	}
}

func TestURLAndLabelLengthChecks(t *testing.T) {
	e := newEnv(t)
	for _, tt := range []struct {
		name  string
		url   string
		label string
	}{
		{"url below the minimum", "https://a.b", ""},
		{"url above the maximum", "https://x.test/" + strings.Repeat("a", MaxURLChars), ""},
		{"label above the maximum", "https://x.test/ok", strings.Repeat("x", MaxLabelChars+1)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var lbl any
			if tt.label != "" {
				lbl = tt.label
			}
			_, err := e.d.AdminPool.Exec(e.ctx, `
				insert into product_marketplace_links
				       (organization_id, product_id, marketplace, label, url, position)
				values ($1, $2, 'other', $3, $4, 0)`, e.seed.A.ID, e.prodA, lbl, tt.url)
			if err == nil {
				_, _ = e.d.AdminPool.Exec(e.ctx,
					`delete from product_marketplace_links where product_id = $1`, e.prodA)
				t.Fatal("accepted")
			}
			if pgErr, ok := db.PgError(err); !ok || pgErr.Code != "23514" {
				t.Fatalf("want a check violation (23514), got %v", err)
			}
		})
	}
}

func TestTheGoEnumAndThePostgresEnumAgree(t *testing.T) {
	// Two lists that must not drift. Adding a member is a migration —
	// ALTER TYPE ... ADD VALUE cannot be undone — so the drift is worth catching
	// at the cheapest possible moment.
	e := newEnv(t)
	var members []string
	if err := e.d.AdminPool.QueryRow(e.ctx, `
		select array_agg(e.enumlabel::text order by e.enumsortorder)
		  from pg_enum e join pg_type t on t.oid = e.enumtypid
		 where t.typname = 'marketplace'`).Scan(&members); err != nil {
		t.Fatalf("read the marketplace enum: %v", err)
	}
	if len(members) != len(Marketplaces) {
		t.Fatalf("Postgres has %d members %v, Go has %d %v",
			len(members), members, len(Marketplaces), Marketplaces)
	}
	for i, m := range members {
		if Marketplace(m) != Marketplaces[i] {
			t.Errorf("member %d: Postgres %q, Go %q — order is picker order in both",
				i, m, Marketplaces[i])
		}
	}
}

// ---------------------------------------------------------------------------
// Cascades
// ---------------------------------------------------------------------------

func TestDeletingAProductRemovesItsLinksAndArchivingDoesNot(t *testing.T) {
	e := newEnv(t)
	e.mustAsA(t, func(tx pgx.Tx) error {
		return Replace(e.ctx, tx, e.prodA, []Input{
			link(Shopee, "https://shopee.co.id/acme/x", nil),
		})
	})

	// Archiving keeps them: they reappear on restore. Only `featured` has an
	// archive-time rule (CUR-05).
	if _, err := e.d.AdminPool.Exec(e.ctx,
		`update products set status = 'archived' where id = $1`, e.prodA); err != nil {
		t.Fatalf("archive: %v", err)
	}
	if n := len(e.rawLinks(t, e.prodA)); n != 1 {
		t.Fatalf("archiving removed links (%d left); links must survive an archive", n)
	}

	if _, err := e.d.AdminPool.Exec(e.ctx, `delete from products where id = $1`, e.prodA); err != nil {
		t.Fatalf("delete product: %v", err)
	}
	if n := len(e.rawLinks(t, e.prodA)); n != 0 {
		t.Fatalf("%d links survived the product delete", n)
	}
}

func TestDeletingAnOrganizationRemovesItsLinks(t *testing.T) {
	e := newEnv(t)
	e.mustAsA(t, func(tx pgx.Tx) error {
		return Replace(e.ctx, tx, e.prodA, []Input{
			link(Shopee, "https://shopee.co.id/acme/x", nil),
		})
	})
	if _, err := e.d.AdminPool.Exec(e.ctx,
		`delete from organizations where id = $1`, e.seed.A.ID); err != nil {
		t.Fatalf("delete org: %v", err)
	}
	var n int
	if err := e.d.AdminPool.QueryRow(e.ctx,
		`select count(*) from product_marketplace_links`).Scan(&n); err != nil {
		t.Fatalf("count: %v", err)
	}
	if n != 0 {
		t.Fatalf("%d links survived the organization delete", n)
	}
}

// ---------------------------------------------------------------------------
// Schema shape — RLS, grants, and the two deliberate template deviations
// ---------------------------------------------------------------------------

func TestRLSIsEnabledAndForcedWithTheStandardPolicy(t *testing.T) {
	e := newEnv(t)
	var enabled, forced bool
	if err := e.d.AdminPool.QueryRow(e.ctx, `
		select relrowsecurity, relforcerowsecurity from pg_class
		 where oid = 'product_marketplace_links'::regclass`).Scan(&enabled, &forced); err != nil {
		t.Fatalf("read pg_class: %v", err)
	}
	if !enabled || !forced {
		t.Fatalf("ENABLE = %v, FORCE = %v, want both true", enabled, forced)
	}

	var roles []string
	var qual, withCheck *string
	if err := e.d.AdminPool.QueryRow(e.ctx, `
		select roles::text[], qual, with_check from pg_policies
		 where tablename = 'product_marketplace_links' and policyname = 'tenant_isolation'`).
		Scan(&roles, &qual, &withCheck); err != nil {
		t.Fatalf("tenant_isolation is missing: %v", err)
	}
	if len(roles) != 1 || roles[0] != "app_rw" {
		t.Errorf("policy roles = %v, want [app_rw]", roles)
	}
	for name, clause := range map[string]*string{"USING": qual, "WITH CHECK": withCheck} {
		if clause == nil || !strings.Contains(*clause, "organization_id") ||
			!strings.Contains(*clause, "app_current_org") {
			t.Errorf("%s does not key organization_id on app_current_org(): %v", name, clause)
		}
	}
}

func TestAppRoleHasExactlyTheFourGrants(t *testing.T) {
	e := newEnv(t)
	var privs []string
	if err := e.d.AdminPool.QueryRow(e.ctx, `
		select array_agg(privilege_type order by privilege_type)
		  from information_schema.table_privileges
		 where table_name = 'product_marketplace_links' and grantee = 'app_rw'`).Scan(&privs); err != nil {
		t.Fatalf("read grants: %v", err)
	}
	want := []string{"DELETE", "INSERT", "SELECT", "UPDATE"}
	if strings.Join(privs, ",") != strings.Join(want, ",") {
		t.Fatalf("app_rw has %v, want exactly %v", privs, want)
	}
}

func TestTheTableHasNoUpdatedAtColumnAndNoTrigger(t *testing.T) {
	// A deliberate deviation from the RLS template, and worth pinning: a link is
	// never updated in place — the replace-set deletes and re-inserts — so a
	// mutation timestamp would only ever equal created_at. If someone adds the
	// column they must also decide what updates it.
	e := newEnv(t)
	var hasColumn bool
	if err := e.d.AdminPool.QueryRow(e.ctx, `
		select exists(select 1 from information_schema.columns
		               where table_name = 'product_marketplace_links'
		                 and column_name = 'updated_at')`).Scan(&hasColumn); err != nil {
		t.Fatalf("probe updated_at: %v", err)
	}
	if hasColumn {
		t.Error("product_marketplace_links has an updated_at column but no trigger sets it")
	}
	var triggers int
	if err := e.d.AdminPool.QueryRow(e.ctx, `
		select count(*) from pg_trigger
		 where tgrelid = 'product_marketplace_links'::regclass and not tgisinternal`).Scan(&triggers); err != nil {
		t.Fatalf("count triggers: %v", err)
	}
	if triggers != 0 {
		t.Errorf("%d user triggers on product_marketplace_links, want 0", triggers)
	}
}

func TestThePositionConstraintIsDeferrable(t *testing.T) {
	// Currently unexercised — Replace deletes before inserting, so positions never
	// transiently collide — and kept because an in-place reorder would need it.
	e := newEnv(t)
	var deferrable bool
	if err := e.d.AdminPool.QueryRow(e.ctx, `
		select condeferrable from pg_constraint
		 where conrelid = 'product_marketplace_links'::regclass and conname = 'uq_mkt_position'`).
		Scan(&deferrable); err != nil {
		t.Fatalf("uq_mkt_position is missing: %v", err)
	}
	if !deferrable {
		t.Fatal("uq_mkt_position is not DEFERRABLE")
	}
}

func TestNoSecurityDefinerFunctionTouchesTheLinksTable(t *testing.T) {
	// The ADR 0025 register stays at seven. Nothing here sweeps across tenants.
	e := newEnv(t)
	var names []string
	if err := e.d.AdminPool.QueryRow(e.ctx, `
		select coalesce(array_agg(p.proname order by p.proname), '{}')
		  from pg_proc p join pg_namespace n on n.oid = p.pronamespace
		 where n.nspname = 'public' and p.prosecdef
		   and p.prosrc ilike '%product_marketplace_links%'`).Scan(&names); err != nil {
		t.Fatalf("scan definer functions: %v", err)
	}
	if len(names) != 0 {
		t.Fatalf("SECURITY DEFINER functions reference the links table: %v", names)
	}
}

// ---------------------------------------------------------------------------
// The usage counter
// ---------------------------------------------------------------------------

func TestUsageCounterCountsEveryLinkAndDoesNotBlockADisable(t *testing.T) {
	// The admin console quotes this number back: "N marketplace links will be
	// hidden but kept". BlocksDisable is unset, so a non-zero count must still
	// allow the disable — only variants blocks (FEAT-T06).
	e := newEnv(t)
	e.mustAsA(t, func(tx pgx.Tx) error {
		if err := Replace(e.ctx, tx, e.prodA, []Input{
			link(Shopee, "https://shopee.co.id/acme/1", nil),
			link(Lazada, "https://www.lazada.co.id/products/2", nil),
		}); err != nil {
			return err
		}
		return Replace(e.ctx, tx, e.prodA2, []Input{
			link(Amazon, "https://www.amazon.com/dp/3", nil),
		})
	})
	// Org B's links must not be counted into org A's usage.
	if _, err := e.d.AdminPool.Exec(e.ctx, `
		insert into product_marketplace_links
		       (organization_id, product_id, marketplace, url, position)
		values ($1, $2, 'shopee', 'https://shopee.co.id/org-b/x', 0)`,
		e.seed.B.ID, e.prodB); err != nil {
		t.Fatalf("seed org B link: %v", err)
	}

	var usage feature.Usage
	e.mustAsA(t, func(tx pgx.Tx) error {
		var err error
		usage, err = feature.UsageFor(e.ctx, tx, feature.MarketplaceLinks)
		return err
	})
	if usage.Counts["links"] != 3 {
		t.Errorf(`Counts["links"] = %d, want 3 (RLS-scoped to org A)`, usage.Counts["links"])
	}
	if usage.BlockingCount != 0 || usage.BlockedReason != nil {
		t.Errorf("the counter blocks a disable (%d, %v); links must hide freely",
			usage.BlockingCount, usage.BlockedReason)
	}
}

// insertRaw writes a row with the superuser, bypassing both Validate and RLS.
func insertRaw(t *testing.T, e *env, org, product uuid.UUID, market, url string, pos int, lbl string) {
	t.Helper()
	var label any
	if lbl != "" {
		label = lbl
	}
	if _, err := e.d.AdminPool.Exec(e.ctx, `
		insert into product_marketplace_links
		       (organization_id, product_id, marketplace, label, url, position)
		values ($1, $2, $3::marketplace, $4, $5, $6)`,
		org, product, market, label, url, pos); err != nil {
		t.Fatalf("insertRaw(%s, %d): %v", url, pos, err)
	}
}
