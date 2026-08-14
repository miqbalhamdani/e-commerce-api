package brand

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/escape/e-commerce-api/internal/testutil"
)

// schema_test.go asserts what migration 0010 guarantees, by DIRECT SQL as the
// superuser. Going through the store would prove only that the store behaves —
// these properties have to hold for every other route into the table too, and the
// application's own detach flow is deliberately NOT the only way a brand can be
// removed.

// BRA-T07 — the ON DELETE SET NULL column list.
//
// A bare `ON DELETE SET NULL` on a multi-column FK nulls EVERY referencing
// column, including organization_id, which is NOT NULL — so a direct-SQL brand
// delete would fail with a not-null violation instead of detaching, making the
// application's detach flow the only way a brand could ever be removed. This test
// is the reason the column list is mandatory rather than stylistic.
func TestBRA_T07_DeletingABrandNullsOnlyBrandID(t *testing.T) {
	d := testutil.NewDB(t)
	seed := testutil.SeedTwoOrgs(t, d)
	ctx := context.Background()

	var brandID uuid.UUID
	if err := d.AdminPool.QueryRow(ctx, `
		insert into brands (organization_id, name, slug) values ($1, 'Direct SQL', 'direct-sql')
		returning id`, seed.A.ID).Scan(&brandID); err != nil {
		t.Fatalf("insert brand: %v", err)
	}
	var productID uuid.UUID
	if err := d.AdminPool.QueryRow(ctx, `
		insert into products (organization_id, name, sku, price, status, brand_id)
		values ($1, 'Direct SQL Product', 'DSQL-1', 5.00, 'active', $2)
		returning id`, seed.A.ID, brandID).Scan(&productID); err != nil {
		t.Fatalf("insert product: %v", err)
	}

	// No application code in sight: the DATABASE must detach.
	if _, err := d.AdminPool.Exec(ctx, `delete from brands where id = $1`, brandID); err != nil {
		t.Fatalf("direct delete must succeed, not raise a not-null violation: %v", err)
	}

	var (
		gotBrand *uuid.UUID
		gotOrg   uuid.UUID
		gotName  string
	)
	if err := d.AdminPool.QueryRow(ctx, `
		select brand_id, organization_id, name from products where id = $1`, productID).
		Scan(&gotBrand, &gotOrg, &gotName); err != nil {
		t.Fatalf("read product: %v", err)
	}
	if gotBrand != nil {
		t.Fatalf("brand_id = %s, want NULL", *gotBrand)
	}
	if gotOrg != seed.A.ID {
		t.Fatalf("organization_id = %s, want %s — the FK nulled the wrong column", gotOrg, seed.A.ID)
	}
	if gotName != "Direct SQL Product" {
		t.Fatalf("name = %q, want it untouched", gotName)
	}
}

// The composite FK must be the one 0010 declares. A single-column
// `brand_id REFERENCES brands(id)` is org-blind and would satisfy every test
// above while leaving ISO-T09 open, so the shape itself is asserted.
func TestMigration0010DeclaresTheCompositeFK(t *testing.T) {
	d := testutil.NewDB(t)
	ctx := context.Background()

	var def string
	if err := d.AdminPool.QueryRow(ctx, `
		select pg_get_constraintdef(oid)
		  from pg_constraint
		 where conname = 'products_brand_same_org_fkey'`).Scan(&def); err != nil {
		t.Fatalf("read constraint: %v", err)
	}
	for _, want := range []string{
		"FOREIGN KEY (organization_id, brand_id)",
		"REFERENCES brands(organization_id, id)",
		"ON DELETE SET NULL (brand_id)",
	} {
		if !strings.Contains(def, want) {
			t.Fatalf("constraint is %q, missing %q", def, want)
		}
	}
}

// brands must carry the RLS template verbatim: both ENABLE and FORCE, the
// tenant_isolation policy, and the app_rw grant.
func TestMigration0010AppliesTheRLSTemplate(t *testing.T) {
	d := testutil.NewDB(t)
	ctx := context.Background()

	var enabled, forced bool
	if err := d.AdminPool.QueryRow(ctx, `
		select relrowsecurity, relforcerowsecurity from pg_class where relname = 'brands'`).
		Scan(&enabled, &forced); err != nil {
		t.Fatalf("read pg_class: %v", err)
	}
	if !enabled || !forced {
		t.Fatalf("brands: rowsecurity=%v force=%v, want both true", enabled, forced)
	}

	var policies int
	if err := d.AdminPool.QueryRow(ctx, `
		select count(*) from pg_policies
		 where tablename = 'brands' and policyname = 'tenant_isolation'`).Scan(&policies); err != nil {
		t.Fatalf("read pg_policies: %v", err)
	}
	if policies != 1 {
		t.Fatalf("tenant_isolation policies = %d, want 1", policies)
	}

	for _, priv := range []string{"SELECT", "INSERT", "UPDATE", "DELETE"} {
		var granted bool
		if err := d.AdminPool.QueryRow(ctx,
			`select has_table_privilege('app_rw', 'brands', $1)`, priv).Scan(&granted); err != nil {
			t.Fatalf("privilege probe: %v", err)
		}
		if !granted {
			t.Fatalf("app_rw is missing %s on brands", priv)
		}
	}
}
