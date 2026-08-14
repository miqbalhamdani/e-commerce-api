package tests

import (
	"context"
	"testing"

	"github.com/google/uuid"

	"github.com/escape/e-commerce-api/db"
	"github.com/escape/e-commerce-api/internal/testutil"
)

// brands_isolation_test.go carries the brands half of ISO-T09 and ISO-T10
// (docs/05 §3). Both run AS SUPERUSER by design: the point is that the DATABASE
// enforces these properties, so RLS and the brand store are both bypassed. A test
// that went through the store would pass even if migration 0010 declared the
// org-blind single-column FK.
//
// The variants, media and curation halves of ISO-T09 belong to those modules'
// migrations and are added by their own runs.

// seedBrand inserts one brand for org, bypassing RLS.
func seedBrand(t *testing.T, d *testutil.DB, org uuid.UUID, name, slug string) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	if err := d.AdminPool.QueryRow(context.Background(), `
		insert into brands (organization_id, name, slug) values ($1, $2, $3) returning id`,
		org, name, slug).Scan(&id); err != nil {
		t.Fatalf("seed brand %q: %v", name, err)
	}
	return id
}

// ISO-T09 (brands) — products_brand_same_org_fkey holds under a DIRECT SQL
// attempt: a product cannot point at another organization's brand.
//
// This is the confused-deputy case a single-column `brand_id REFERENCES
// brands(id)` leaves open: RLS WITH CHECK on products validates only the NEW
// row's organization_id, never the referenced brand's, so a caller who learned
// another tenant's brand UUID could attach it and produce a cross-tenant row that
// reads correctly to every application query.
func TestISO_T09_ProductCannotReferenceAnotherOrgsBrand(t *testing.T) {
	d := testutil.NewDB(t)
	seed := testutil.SeedTwoOrgs(t, d)
	ctx := context.Background()

	brandB := seedBrand(t, d, seed.B.ID, "Org B Brand", "org-b-brand")

	// Superuser, no RLS in the way: the constraint is the only thing that can
	// refuse this.
	_, err := d.AdminPool.Exec(ctx, `
		insert into products (organization_id, name, sku, price, status, brand_id)
		values ($1, 'Cross Tenant', 'XT-1', 1.00, 'active', $2)`, seed.A.ID, brandB)
	if err == nil {
		t.Fatal("org A product accepted org B's brand_id: the composite FK is missing or single-column")
	}
	if !db.IsForeignKeyViolation(err) {
		t.Fatalf("want a foreign-key violation, got %v", err)
	}
	if name := db.ConstraintName(err); name != "products_brand_same_org_fkey" {
		t.Fatalf("violated constraint = %q, want products_brand_same_org_fkey", name)
	}

	// The same UPDATE path is closed too: an existing product cannot be moved onto
	// another tenant's brand after the fact.
	var productID uuid.UUID
	if err := d.AdminPool.QueryRow(ctx, `
		insert into products (organization_id, name, sku, price, status)
		values ($1, 'Same Tenant', 'ST-1', 1.00, 'active') returning id`, seed.A.ID).
		Scan(&productID); err != nil {
		t.Fatalf("insert product: %v", err)
	}
	if _, err := d.AdminPool.Exec(ctx,
		`update products set brand_id = $2 where id = $1`, productID, brandB); err == nil {
		t.Fatal("update accepted org B's brand_id")
	}

	// And the legitimate case still works, so the constraint is not simply
	// refusing everything.
	brandA := seedBrand(t, d, seed.A.ID, "Org A Brand", "org-a-brand")
	if _, err := d.AdminPool.Exec(ctx,
		`update products set brand_id = $2 where id = $1`, productID, brandA); err != nil {
		t.Fatalf("same-org brand refused: %v", err)
	}
}

// ISO-T10 (brands) — brand name uniqueness is PER ORG. Both organizations may
// hold "Acme", case-insensitively, and neither can hold it twice.
//
// brands.name is citext with UNIQUE (organization_id, name), so the 409 a tenant
// sees on a duplicate proves only that THIS organization already holds the name —
// it is not an enumeration oracle for other tenants.
func TestISO_T10_BrandNameUniquenessIsPerOrg(t *testing.T) {
	d := testutil.NewDB(t)
	seed := testutil.SeedTwoOrgs(t, d)
	ctx := context.Background()

	seedBrand(t, d, seed.A.ID, "Acme", "acme")

	// Same name, other org: allowed. Asserted as superuser so the result cannot be
	// explained by RLS hiding org A's row from the constraint — a unique index is
	// checked across every row regardless of policy.
	if _, err := d.AdminPool.Exec(ctx, `
		insert into brands (organization_id, name, slug) values ($1, 'Acme', 'acme')`,
		seed.B.ID); err != nil {
		t.Fatalf("org B could not use org A's brand name: %v", err)
	}

	// Different case, SAME org: refused, because name is citext.
	_, err := d.AdminPool.Exec(ctx, `
		insert into brands (organization_id, name, slug) values ($1, 'ACME', 'acme-2')`,
		seed.A.ID)
	if err == nil {
		t.Fatal(`"ACME" was accepted alongside "Acme" in one org: name is not citext`)
	}
	if !db.IsUniqueViolation(err, "brands_org_name_key") {
		t.Fatalf("want brands_org_name_key violation, got %v", err)
	}

	// The slug namespace is per-org in exactly the same way.
	_, err = d.AdminPool.Exec(ctx, `
		insert into brands (organization_id, name, slug) values ($1, 'Acme Two', 'acme')`,
		seed.A.ID)
	if !db.IsUniqueViolation(err, "brands_org_slug_key") {
		t.Fatalf("want brands_org_slug_key violation, got %v", err)
	}
}
