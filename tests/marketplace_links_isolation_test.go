package tests

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/escape/e-commerce-api/db"
	"github.com/escape/e-commerce-api/internal/testutil"
)

// marketplace_links_isolation_test.go carries two things.
//
//  1. The marketplace-links half of ISO-T09 and the RLS coverage for
//     product_marketplace_links.
//  2. THE product_variants HALF OF ISO-T09, which wave B correctly declined as
//     outside its scope and which docs/05 §93 requires as a release gate. The
//     behaviour is enforced and covered in product/; what was missing was the
//     structural assertion that both composite FKs still exist IN THE RIGHT COLUMN
//     ORDER. It is here because this is the last run to touch tests/.
//
// EVERYTHING IN THIS FILE RUNS AS THE SUPERUSER, by design. Foreign-key
// validation BYPASSES RLS on the referenced table, which is the entire reason
// these constraints exist: a test that went through a store would pass even if the
// migration had declared the org-blind single-column FK. RLS must not be able to
// take credit for the rejection.

// ---------------------------------------------------------------------------
// product_marketplace_links
// ---------------------------------------------------------------------------

// ISO-T09 (marketplace links) — an Org A link can never point at an Org B
// product.
//
// `product_id REFERENCES products(id)` is org-blind, and the WITH CHECK clause
// only validates the NEW row's own organization_id — which the application always
// writes from app_current_org(), so it always passes. The composite FK
// (organization_id, product_id) -> products (organization_id, id) is what makes
// the row unrepresentable.
func TestISO_T09_MarketplaceLinkCannotBeAttachedToAnotherTenantsProduct(t *testing.T) {
	d := testutil.NewDB(t)
	seed := testutil.SeedTwoOrgs(t, d)
	ctx := context.Background()

	prodA := anyProductOf(t, d, seed.A.ID)
	prodB := anyProductOf(t, d, seed.B.ID)
	clearSeededLinks(t, d)

	for _, tt := range []struct {
		name    string
		org     uuid.UUID
		product uuid.UUID
	}{
		{"claiming org A, pointing at org B's product", seed.A.ID, prodB},
		{"claiming org B, pointing at org A's product", seed.B.ID, prodA},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := d.AdminPool.Exec(ctx, `
				insert into product_marketplace_links
				       (organization_id, product_id, marketplace, url, position)
				values ($1, $2, 'shopee', 'https://shopee.co.id/smuggled', 7)`,
				tt.org, tt.product)
			if err == nil {
				_, _ = d.AdminPool.Exec(ctx,
					`delete from product_marketplace_links where url = 'https://shopee.co.id/smuggled'`)
				t.Fatal("a superuser attached a marketplace link across tenants; " +
					"mkt_product_same_org_fkey is missing or wrong")
			}
			if pgErr, ok := db.PgError(err); !ok || pgErr.Code != "23503" {
				t.Fatalf("want a foreign-key violation (23503), got %v", err)
			}
		})
	}

	t.Run("the composite FK column order matches the unique key it targets", func(t *testing.T) {
		cols := fkColumns(t, d, "product_marketplace_links", "mkt_product_same_org_fkey")
		if len(cols) != 2 || cols[0] != "organization_id" || cols[1] != "product_id" {
			t.Fatalf("columns = %v, want [organization_id product_id]", cols)
		}
		target := fkColumns(t, d, "products", "products_org_id_key")
		if len(target) != 2 || target[0] != "organization_id" || target[1] != "id" {
			t.Fatalf("products_org_id_key = %v, want [organization_id id]", target)
		}
	})

	t.Run("as app_rw the foreign product is simply invisible", func(t *testing.T) {
		// Org A really has a link; the UPDATE tries to reattach it to org B's product.
		if _, err := d.AdminPool.Exec(ctx, `
			insert into product_marketplace_links
			       (organization_id, product_id, marketplace, url, position)
			values ($1, $2, 'shopee', 'https://shopee.co.id/acme/own', 0)`,
			seed.A.ID, prodA); err != nil {
			t.Fatalf("seed org A link: %v", err)
		}
		affected, err := db.WithTenantTxAs(ctx, d.Pool, seed.A.ID, seed.A.Admin.ID,
			func(tx pgx.Tx) (int64, error) {
				tag, err := tx.Exec(ctx, `
					update product_marketplace_links set product_id = $1
					 where organization_id = (select app_current_org())`, prodB)
				return tag.RowsAffected(), err
			})
		if err == nil && affected != 0 {
			t.Fatalf("reattached %d links across tenants", affected)
		}
	})
}

// clearSeededLinks removes the two links SeedTwoOrgs now writes on each org's
// first product (internal/testutil/testutil.go, migration 0013 block).
//
// That seed is what makes ISO-T06's zero-result probe non-vacuous across the
// whole isolation suite, and it must stay. The tests in THIS file assert exact
// url sets and write their own rows at fixed positions, so they own the table's
// contents instead — the fixture's rows would collide on
// uq_mkt_position (product_id, position) and would appear in every url list.
func clearSeededLinks(t *testing.T, d *testutil.DB) {
	t.Helper()
	if _, err := d.AdminPool.Exec(context.Background(),
		`delete from product_marketplace_links`); err != nil {
		t.Fatalf("clear seeded links: %v", err)
	}
}

// ISO-T01..T07's shape, applied to this table directly.
//
// The shared fixture DOES now seed product_marketplace_links — the wiring in
// internal/marketplacelink/wiring.md has been applied, so `TenantTables` covers
// the table and `seedOrg` writes two rows per org. This test nonetheless seeds
// its own rows, from an emptied table, because it asserts on the exact url set
// each tenant can see: it is the direct, per-table restatement of ISO-T01..T07,
// not a consumer of the shared fixture's contents.
func TestMarketplaceLinksAreTenantIsolated(t *testing.T) {
	d := testutil.NewDB(t)
	seed := testutil.SeedTwoOrgs(t, d)
	ctx := context.Background()

	prodA := anyProductOf(t, d, seed.A.ID)
	prodB := anyProductOf(t, d, seed.B.ID)
	clearSeededLinks(t, d)
	for _, s := range []struct {
		org     uuid.UUID
		product uuid.UUID
		url     string
	}{
		{seed.A.ID, prodA, "https://shopee.co.id/org-a/tee"},
		{seed.B.ID, prodB, "https://shopee.co.id/org-b/tee"},
	} {
		if _, err := d.AdminPool.Exec(ctx, `
			insert into product_marketplace_links
			       (organization_id, product_id, marketplace, url, position)
			values ($1, $2, 'shopee', $3, 0)`, s.org, s.product, s.url); err != nil {
			t.Fatalf("seed link %s: %v", s.url, err)
		}
	}

	t.Run("a tenant reads only its own rows", func(t *testing.T) {
		for name, tenant := range map[string]testutil.Org{"org A": seed.A, "org B": seed.B} {
			t.Run(name, func(t *testing.T) {
				urls, err := db.WithTenantTxAs(ctx, d.Pool, tenant.ID, tenant.Admin.ID,
					func(tx pgx.Tx) ([]string, error) {
						rows, err := tx.Query(ctx, `select url from product_marketplace_links`)
						if err != nil {
							return nil, err
						}
						defer rows.Close()
						var out []string
						for rows.Next() {
							var u string
							if err := rows.Scan(&u); err != nil {
								return nil, err
							}
							out = append(out, u)
						}
						return out, rows.Err()
					})
				if err != nil {
					t.Fatalf("read: %v", err)
				}
				if len(urls) != 1 || !strings.Contains(urls[0], strings.ToLower(tenant.Slug)) {
					t.Fatalf("%s saw %v, want only its own link", name, urls)
				}
			})
		}
	})

	t.Run("an untenanted app_rw connection sees nothing", func(t *testing.T) {
		// ISO-T06. FORCE ROW LEVEL SECURITY plus a NOBYPASSRLS app_rw means an
		// untenanted read returns zero rows with NO error — which is exactly why the
		// rows above had to be seeded first.
		n, err := testutil.RawQueryAsApp(ctx, d,
			`select count(*) from product_marketplace_links`)
		if err != nil {
			t.Fatalf("untenanted read: %v", err)
		}
		if n != 0 {
			t.Fatalf("an untenanted connection counted %d links", n)
		}
	})

	t.Run("a tenant cannot write a row claiming another organization", func(t *testing.T) {
		// The policy's WITH CHECK refuses it. Asserted through app_rw, because this
		// half IS RLS's job — unlike the composite FK above.
		_, err := db.WithTenantTxAs(ctx, d.Pool, seed.A.ID, seed.A.Admin.ID,
			func(tx pgx.Tx) (struct{}, error) {
				_, err := tx.Exec(ctx, `
					insert into product_marketplace_links
					       (organization_id, product_id, marketplace, url, position)
					values ($1, $2, 'shopee', 'https://shopee.co.id/forged', 1)`,
					seed.B.ID, prodB)
				return struct{}{}, err
			})
		if err == nil {
			t.Fatal("org A inserted a row owned by org B")
		}
	})
}

// ---------------------------------------------------------------------------
// product_variants — the ISO-T09 gap wave B declined
// ---------------------------------------------------------------------------

// ISO-T09 (variants) — product_variants' TWO composite same-org FKs hold under a
// DIRECT SQL attempt, and both are declared in the right column order.
//
// docs/05 §93 names four cases; product_images, brands and curations each had one.
// The variants pair did not, because wave B judged it outside its scope — the
// behaviour was already enforced and covered in-package. What in-package coverage
// cannot see is the SHAPE of the constraint: a single-column
// `image_id REFERENCES product_images(id)` would happily accept another tenant's
// uuid, and every application query over the resulting row would still look
// correct. So this test does two things a store test cannot:
//
//   - it inserts AS THE SUPERUSER, so RLS cannot be credited with the rejection;
//   - it reads pg_constraint, so a future migration that reorders the columns to
//     (product_id, organization_id) — which targets no unique key and would fail
//     to be created, or worse, target the wrong one — is caught.
func TestISO_T09_VariantCompositeFKsAreDeclaredAndEnforced(t *testing.T) {
	d := testutil.NewDB(t)
	seed := testutil.SeedTwoOrgs(t, d)
	ctx := context.Background()

	prodA := anyProductOf(t, d, seed.A.ID)
	prodB := anyProductOf(t, d, seed.B.ID)
	imageB := anyImageOf(t, d, seed.B.ID)

	t.Run("a variant cannot point at another tenant's product", func(t *testing.T) {
		for _, tt := range []struct {
			name    string
			org     uuid.UUID
			product uuid.UUID
		}{
			{"claiming org A, pointing at org B's product", seed.A.ID, prodB},
			{"claiming org B, pointing at org A's product", seed.B.ID, prodA},
		} {
			t.Run(tt.name, func(t *testing.T) {
				_, err := d.AdminPool.Exec(ctx, `
					insert into product_variants
					       (organization_id, product_id, option_values, price, position)
					values ($1, $2, array['Smuggled'], 1.00, 99)`, tt.org, tt.product)
				if err == nil {
					_, _ = d.AdminPool.Exec(ctx,
						`delete from product_variants where option_values = array['Smuggled']`)
					t.Fatal("a superuser attached a variant across tenants; " +
						"variants_product_same_org_fkey is missing or single-column")
				}
				if pgErr, ok := db.PgError(err); !ok || pgErr.Code != "23503" {
					t.Fatalf("want a foreign-key violation (23503), got %v", err)
				}
			})
		}
	})

	t.Run("a variant cannot point at another tenant's image", func(t *testing.T) {
		// The org and the product agree — only image_id is foreign. A single-column
		// image_id FK would accept this, and the variant would render another tenant's
		// image on org A's product.
		_, err := d.AdminPool.Exec(ctx, `
			insert into product_variants
			       (organization_id, product_id, option_values, price, position, image_id)
			values ($1, $2, array['ForeignImage'], 1.00, 98, $3)`, seed.A.ID, prodA, imageB)
		if err == nil {
			_, _ = d.AdminPool.Exec(ctx,
				`delete from product_variants where option_values = array['ForeignImage']`)
			t.Fatal("a superuser attached another tenant's image to a variant; " +
				"variants_image_same_org_fkey is missing or single-column")
		}
		if pgErr, ok := db.PgError(err); !ok || pgErr.Code != "23503" {
			t.Fatalf("want a foreign-key violation (23503), got %v", err)
		}
	})

	t.Run("both composite FKs are declared in the targeted column order", func(t *testing.T) {
		// THE COLUMN ORDER IS THE ASSERTION. A composite FK must list its columns in
		// the same order as the unique key it references; reversing them either fails
		// to create or silently targets a different key.
		for _, tt := range []struct {
			constraint   string
			cols         []string
			targetTable  string
			targetKey    string
			targetColumn []string
		}{
			{
				constraint:  "variants_product_same_org_fkey",
				cols:        []string{"organization_id", "product_id"},
				targetTable: "products", targetKey: "products_org_id_key",
				targetColumn: []string{"organization_id", "id"},
			},
			{
				constraint:  "variants_image_same_org_fkey",
				cols:        []string{"organization_id", "image_id"},
				targetTable: "product_images", targetKey: "product_images_org_id_key",
				targetColumn: []string{"organization_id", "id"},
			},
		} {
			t.Run(tt.constraint, func(t *testing.T) {
				got := fkColumns(t, d, "product_variants", tt.constraint)
				if strings.Join(got, ",") != strings.Join(tt.cols, ",") {
					t.Fatalf("columns = %v, want %v", got, tt.cols)
				}
				target := fkColumns(t, d, tt.targetTable, tt.targetKey)
				if strings.Join(target, ",") != strings.Join(tt.targetColumn, ",") {
					t.Fatalf("%s = %v, want %v", tt.targetKey, target, tt.targetColumn)
				}
				// And the FK really references that key's columns, in that order, rather
				// than merely happening to name the same ones on its own side.
				referenced := fkReferencedColumns(t, d, "product_variants", tt.constraint)
				if strings.Join(referenced, ",") != strings.Join(tt.targetColumn, ",") {
					t.Fatalf("references %v, want %v", referenced, tt.targetColumn)
				}
			})
		}
	})

	t.Run("the image FK sets only image_id to NULL on delete", func(t *testing.T) {
		// The column list on ON DELETE SET NULL is MANDATORY, not stylistic: a bare
		// SET NULL sets EVERY referencing column, including the NOT NULL
		// organization_id, so deleting an image would FAIL instead of detaching it.
		// Asserted behaviourally, because pg_constraint's confdelsetcols is the kind of
		// catalogue detail a reader cannot check by eye.
		imageA := anyImageOf(t, d, seed.A.ID)
		if _, err := d.AdminPool.Exec(ctx, `
			insert into product_variants
			       (organization_id, product_id, option_values, price, position, image_id)
			values ($1, $2, array['Detachable'], 1.00, 97, $3)`,
			seed.A.ID, prodA, imageA); err != nil {
			t.Fatalf("insert variant: %v", err)
		}
		if _, err := d.AdminPool.Exec(ctx,
			`delete from product_images where id = $1`, imageA); err != nil {
			t.Fatalf("deleting a referenced image failed — ON DELETE SET NULL is missing "+
				"its column list and tried to NULL organization_id: %v", err)
		}
		var org uuid.UUID
		var image *uuid.UUID
		if err := d.AdminPool.QueryRow(ctx, `
			select organization_id, image_id from product_variants
			 where option_values = array['Detachable']`).Scan(&org, &image); err != nil {
			t.Fatalf("re-read variant: %v", err)
		}
		if image != nil {
			t.Errorf("image_id = %v, want NULL", image)
		}
		if org != seed.A.ID {
			t.Errorf("organization_id = %v, want it untouched", org)
		}
	})
}

// ---------------------------------------------------------------------------
// Helpers
//
// Named distinctly from isolation_test.go's productOf/constraintColumns so both
// files can live in one package without either owning the other's names.
// ---------------------------------------------------------------------------

func anyProductOf(t *testing.T, d *testutil.DB, org uuid.UUID) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	if err := d.AdminPool.QueryRow(context.Background(),
		`select id from products where organization_id = $1 order by created_at, id limit 1`,
		org).Scan(&id); err != nil {
		t.Fatalf("anyProductOf(%s): %v", org, err)
	}
	return id
}

func anyImageOf(t *testing.T, d *testutil.DB, org uuid.UUID) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	if err := d.AdminPool.QueryRow(context.Background(),
		`select id from product_images where organization_id = $1 order by id limit 1`,
		org).Scan(&id); err != nil {
		t.Fatalf("anyImageOf(%s): %v", org, err)
	}
	return id
}

// fkColumns returns a constraint's own columns, in declaration order.
func fkColumns(t *testing.T, d *testutil.DB, table, name string) []string {
	t.Helper()
	var cols []string
	if err := d.AdminPool.QueryRow(context.Background(), `
		select array_agg(a.attname order by k.ord)
		  from pg_constraint c
		  join lateral unnest(c.conkey) with ordinality as k(attnum, ord) on true
		  join pg_attribute a on a.attrelid = c.conrelid and a.attnum = k.attnum
		 where c.conrelid = $1::regclass and c.conname = $2`, table, name).Scan(&cols); err != nil {
		t.Fatalf("constraint %s on %s is missing: %v", name, table, err)
	}
	return cols
}

// fkReferencedColumns returns the columns a foreign key POINTS AT, in order.
func fkReferencedColumns(t *testing.T, d *testutil.DB, table, name string) []string {
	t.Helper()
	var cols []string
	if err := d.AdminPool.QueryRow(context.Background(), `
		select array_agg(a.attname order by k.ord)
		  from pg_constraint c
		  join lateral unnest(c.confkey) with ordinality as k(attnum, ord) on true
		  join pg_attribute a on a.attrelid = c.confrelid and a.attnum = k.attnum
		 where c.conrelid = $1::regclass and c.conname = $2`, table, name).Scan(&cols); err != nil {
		t.Fatalf("foreign key %s on %s is missing: %v", name, table, err)
	}
	return cols
}
