// Package tests holds the release-blocking integration suites. The
// tenant-isolation suite (ISO-T01..ISO-T07) runs against EVERY migration in
// migrations/, so each new wave's tables are covered the moment they land.
package tests

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/escape/e-commerce-api/db"
	"github.com/escape/e-commerce-api/internal/testutil"
)

// ISO-T01 — a tenant reads only its own rows.
func TestISO_T01_ReadsAreScopedToTheTenant(t *testing.T) {
	d := testutil.NewDB(t)
	seed := testutil.SeedTwoOrgs(t, d)
	ctx := context.Background()

	tests := []struct {
		name    string
		org     testutil.Org
		wantOrg uuid.UUID
	}{
		{"org A sees only org A", seed.A, seed.A.ID},
		{"org B sees only org B", seed.B, seed.B.ID},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rows, err := db.WithTenantTxAs(ctx, d.Pool, tt.org.ID, tt.org.Admin.ID,
				func(tx pgx.Tx) ([]uuid.UUID, error) {
					r, err := tx.Query(ctx, `select id from organizations`)
					if err != nil {
						return nil, err
					}
					defer r.Close()
					var out []uuid.UUID
					for r.Next() {
						var id uuid.UUID
						if err := r.Scan(&id); err != nil {
							return nil, err
						}
						out = append(out, id)
					}
					return out, r.Err()
				})
			if err != nil {
				t.Fatalf("query: %v", err)
			}
			if len(rows) != 1 || rows[0] != tt.wantOrg {
				t.Fatalf("got %v, want exactly [%s]", rows, tt.wantOrg)
			}
		})
	}
}

// ISO-T02 — a row that belongs to another tenant is invisible, not forbidden:
// the primary-key lookup returns zero rows, which handlers map to 404.
func TestISO_T02_CrossTenantLookupReturnsNoRows(t *testing.T) {
	d := testutil.NewDB(t)
	seed := testutil.SeedTwoOrgs(t, d)
	ctx := context.Background()

	tables := []struct {
		table string
		id    uuid.UUID
	}{
		{"organizations", seed.B.ID},
		{"memberships", membershipID(t, d, seed.B.ID, seed.B.Admin.ID)},
		{"subscriptions", subscriptionID(t, d, seed.B.ID)},
	}

	for _, tt := range tables {
		t.Run(tt.table, func(t *testing.T) {
			n, err := db.WithTenantTxAs(ctx, d.Pool, seed.A.ID, seed.A.Admin.ID,
				func(tx pgx.Tx) (int, error) {
					var n int
					err := tx.QueryRow(ctx,
						fmt.Sprintf(`select count(*) from %s where id = $1`, tt.table), tt.id).Scan(&n)
					return n, err
				})
			if err != nil {
				t.Fatalf("query: %v", err)
			}
			if n != 0 {
				t.Errorf("org A saw %d rows of org B in %s, want 0", n, tt.table)
			}
		})
	}
}

// ISO-T03 — the tenant variable is transaction-local, so a pooled connection
// never carries tenant state into the next request.
func TestISO_T03_TenantVariableIsTransactionLocal(t *testing.T) {
	d := testutil.NewDB(t)
	seed := testutil.SeedTwoOrgs(t, d)
	ctx := context.Background()

	// Run many tenant transactions to force connection reuse.
	for i := 0; i < 20; i++ {
		org := seed.A
		if i%2 == 1 {
			org = seed.B
		}
		got, err := db.WithTenantTxAs(ctx, d.Pool, org.ID, org.Admin.ID,
			func(tx pgx.Tx) (uuid.UUID, error) {
				var id uuid.UUID
				err := tx.QueryRow(ctx, `select app_current_org()`).Scan(&id)
				return id, err
			})
		if err != nil {
			t.Fatalf("iteration %d: %v", i, err)
		}
		if got != org.ID {
			t.Fatalf("iteration %d: app_current_org() = %s, want %s", i, got, org.ID)
		}
	}

	// Outside any tenant transaction the setting must be unset.
	var leaked *string
	if err := d.Pool.QueryRow(ctx,
		`select nullif(current_setting('app.current_org', true), '')`).Scan(&leaked); err != nil {
		t.Fatalf("read setting: %v", err)
	}
	if leaked != nil {
		t.Errorf("app.current_org leaked out of its transaction: %q", *leaked)
	}
}

// ISO-T04 — writes cannot be attributed to another tenant. The WITH CHECK half
// of the policy rejects the insert.
func TestISO_T04_CrossTenantWriteIsRejected(t *testing.T) {
	d := testutil.NewDB(t)
	seed := testutil.SeedTwoOrgs(t, d)
	ctx := context.Background()

	outsider := uuid.New()
	if _, err := d.AdminPool.Exec(ctx,
		`insert into users (id, email, full_name) values ($1, $2, 'Outsider')`,
		outsider, "outsider@example.test"); err != nil {
		t.Fatalf("seed outsider: %v", err)
	}

	tests := []struct {
		name string
		run  func(tx pgx.Tx) error
	}{
		{"membership in another org", func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `
				insert into memberships (organization_id, user_id, role)
				values ($1, $2, 'admin')`, seed.B.ID, outsider)
			return err
		}},
		{"activity log in another org", func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `
				insert into activity_logs (organization_id, entity_type, entity_id, action)
				values ($1, 'product', $2, 'created')`, seed.B.ID, uuid.New())
			return err
		}},
		{"invitation in another org", func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `
				insert into invitations (organization_id, email, role, token_hash, expires_at)
				values ($1, 'x@example.test', 'viewer', $2, now() + interval '7 days')`,
				seed.B.ID, uuid.NewString())
			return err
		}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := db.WithTenantTxAs(ctx, d.Pool, seed.A.ID, seed.A.Admin.ID,
				func(tx pgx.Tx) (struct{}, error) { return struct{}{}, tt.run(tx) })
			if err == nil {
				t.Fatal("cross-tenant insert succeeded; the WITH CHECK policy is not enforced")
			}
			if pgErr, ok := db.PgError(err); !ok || pgErr.Code != "42501" {
				t.Fatalf("want an RLS violation (42501), got %v", err)
			}
		})
	}
}

// ISO-T05 — updates and deletes cannot reach another tenant's rows: the USING
// clause filters them out, so the statement affects zero rows.
func TestISO_T05_CrossTenantUpdateAndDeleteAffectNothing(t *testing.T) {
	d := testutil.NewDB(t)
	seed := testutil.SeedTwoOrgs(t, d)
	ctx := context.Background()

	tests := []struct {
		name string
		sql  string
		args []any
	}{
		{"update another org's name",
			`update organizations set name = 'hijacked' where id = $1`, []any{seed.B.ID}},
		{"delete another org's membership",
			`delete from memberships where organization_id = $1`, []any{seed.B.ID}},
		{"update another org's subscription",
			`update subscriptions set plan = 'pro' where organization_id = $1`, []any{seed.B.ID}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			affected, err := db.WithTenantTxAs(ctx, d.Pool, seed.A.ID, seed.A.Admin.ID,
				func(tx pgx.Tx) (int64, error) {
					tag, err := tx.Exec(ctx, tt.sql, tt.args...)
					return tag.RowsAffected(), err
				})
			if err != nil {
				t.Fatalf("statement errored unexpectedly: %v", err)
			}
			if affected != 0 {
				t.Errorf("affected %d rows of another tenant, want 0", affected)
			}
		})
	}

	// Org B is untouched.
	var name string
	if err := d.AdminPool.QueryRow(ctx, `select name from organizations where id = $1`,
		seed.B.ID).Scan(&name); err != nil {
		t.Fatalf("verify: %v", err)
	}
	if name != seed.B.Name {
		t.Errorf("org B name = %q, want %q", name, seed.B.Name)
	}
}

// ISO-T06 — the release-blocking probe. Raw SQL as the app role with NO
// app.current_org set must return zero rows (or error) for every RLS table.
// current_setting(..., true) yields NULL, so `col = NULL` filters everything.
func TestISO_T06_NoTenantVariableReturnsZeroRows(t *testing.T) {
	d := testutil.NewDB(t)
	testutil.SeedTwoOrgs(t, d)
	ctx := context.Background()

	tables, err := testutil.LiveTenantTables(ctx, d.AdminPool)
	if err != nil {
		t.Fatalf("list tenant tables: %v", err)
	}
	if len(tables) == 0 {
		t.Fatal("no tenant tables found; the isolation suite would be vacuous")
	}
	t.Logf("probing %d RLS tables: %v", len(tables), tables)

	for _, table := range tables {
		t.Run(table, func(t *testing.T) {
			// Confirm the fixture actually has rows, so a zero result proves RLS
			// rather than an empty table.
			var seeded int
			if err := d.AdminPool.QueryRow(ctx,
				fmt.Sprintf(`select count(*) from %s`, table)).Scan(&seeded); err != nil {
				t.Fatalf("count as superuser: %v", err)
			}
			if seeded == 0 {
				t.Skipf("%s has no seeded rows", table)
			}

			n, err := testutil.RawQueryAsApp(ctx, d, fmt.Sprintf(`select count(*) from %s`, table))
			if err != nil {
				// An error is also an acceptable outcome per the contract.
				t.Logf("%s errored with no tenant set (acceptable): %v", table, err)
				return
			}
			if n != 0 {
				t.Errorf("%s returned %d rows with app.current_org unset, want 0", table, n)
			}
		})
	}
}

// ISO-T06b — the same guarantee at the Go layer: WithTenantTx refuses to run
// without an organization in the context, so a store cannot forget.
func TestISO_T06b_WithTenantTxRefusesWithoutContext(t *testing.T) {
	d := testutil.NewDB(t)
	ctx := context.Background()

	_, err := db.WithTenantTx(ctx, d.Pool, func(pgx.Tx) (int, error) {
		t.Fatal("callback must not run without a tenant")
		return 0, nil
	})
	if !errors.Is(err, db.ErrNoTenant) {
		t.Fatalf("err = %v, want db.ErrNoTenant", err)
	}
}

// ISO-T07 — the app role cannot escape RLS: it is not a table owner, has no
// BYPASSRLS, and every tenant table is FORCE ROW LEVEL SECURITY.
func TestISO_T07_AppRoleCannotBypassRLS(t *testing.T) {
	d := testutil.NewDB(t)
	ctx := context.Background()

	t.Run("app_rw has no BYPASSRLS and is not a superuser", func(t *testing.T) {
		var bypass, super bool
		if err := d.AdminPool.QueryRow(ctx,
			`select rolbypassrls, rolsuper from pg_roles where rolname = 'app_rw'`).
			Scan(&bypass, &super); err != nil {
			t.Fatalf("read role: %v", err)
		}
		if bypass {
			t.Error("app_rw has BYPASSRLS")
		}
		if super {
			t.Error("app_rw is a superuser")
		}
	})

	t.Run("app_rw owns no tables", func(t *testing.T) {
		var owned int
		if err := d.AdminPool.QueryRow(ctx, `
			select count(*) from pg_tables
			 where schemaname = 'public' and tableowner = 'app_rw'`).Scan(&owned); err != nil {
			t.Fatalf("query: %v", err)
		}
		if owned != 0 {
			t.Errorf("app_rw owns %d tables, want 0", owned)
		}
	})

	t.Run("every tenant table enables and forces RLS", func(t *testing.T) {
		tables, err := testutil.LiveTenantTables(ctx, d.AdminPool)
		if err != nil {
			t.Fatalf("list tables: %v", err)
		}
		for _, table := range tables {
			var enabled, forced bool
			if err := d.AdminPool.QueryRow(ctx, `
				select relrowsecurity, relforcerowsecurity
				  from pg_class where oid = $1::regclass`, table).Scan(&enabled, &forced); err != nil {
				t.Fatalf("%s: %v", table, err)
			}
			if !enabled {
				t.Errorf("%s: ENABLE ROW LEVEL SECURITY missing", table)
			}
			if !forced {
				t.Errorf("%s: FORCE ROW LEVEL SECURITY missing", table)
			}
		}
	})

	t.Run("app_rw cannot alter policies", func(t *testing.T) {
		conn, err := pgx.Connect(ctx, d.AppDSN)
		if err != nil {
			t.Fatalf("connect: %v", err)
		}
		defer conn.Close(ctx)

		if _, err := conn.Exec(ctx, `alter table memberships disable row level security`); err == nil {
			t.Error("app_rw was able to disable RLS")
		}
		if _, err := conn.Exec(ctx, `drop policy tenant_isolation on memberships`); err == nil {
			t.Error("app_rw was able to drop the isolation policy")
		}
	})
}

// resolve_membership is one of the four SECURITY DEFINER escape hatches. It
// must answer for an exact pair and must not become an enumeration oracle.
func TestResolveMembershipIsNarrow(t *testing.T) {
	d := testutil.NewDB(t)
	seed := testutil.SeedTwoOrgs(t, d)
	ctx := context.Background()

	tests := []struct {
		name     string
		user     uuid.UUID
		org      uuid.UUID
		wantRole string
	}{
		{"admin of A", seed.A.Admin.ID, seed.A.ID, "admin"},
		{"manager of A", seed.A.Manager.ID, seed.A.ID, "manager"},
		{"viewer of B", seed.B.Viewer.ID, seed.B.ID, "viewer"},
		{"A's admin in B", seed.A.Admin.ID, seed.B.ID, ""},
		{"unknown user", uuid.New(), seed.A.ID, ""},
		{"unknown org", seed.A.Admin.ID, uuid.New(), ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var role *string
			if err := d.Pool.QueryRow(ctx,
				`select resolve_membership($1, $2)::text`, tt.user, tt.org).Scan(&role); err != nil {
				t.Fatalf("query: %v", err)
			}
			got := ""
			if role != nil {
				got = *role
			}
			if got != tt.wantRole {
				t.Errorf("role = %q, want %q", got, tt.wantRole)
			}
		})
	}
}

// ---------------------------------------------------------------------------

func membershipID(t *testing.T, d *testutil.DB, orgID, userID uuid.UUID) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	if err := d.AdminPool.QueryRow(context.Background(),
		`select id from memberships where organization_id = $1 and user_id = $2`,
		orgID, userID).Scan(&id); err != nil {
		t.Fatalf("membershipID: %v", err)
	}
	return id
}

func subscriptionID(t *testing.T, d *testutil.DB, orgID uuid.UUID) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	if err := d.AdminPool.QueryRow(context.Background(),
		`select id from subscriptions where organization_id = $1`, orgID).Scan(&id); err != nil {
		t.Fatalf("subscriptionID: %v", err)
	}
	return id
}

// ISO-T08 (categories, wave 2) — a category can never be reparented to another
// organization's node.
//
// `parent_id REFERENCES categories(id)` on its own is org-blind, and the RLS
// WITH CHECK clause validates only the NEW row's organization_id, never the
// parent's. The composite self-FK
// (organization_id, parent_id) -> (organization_id, id) is what makes the
// database refuse it, independently of the store's own check.
func TestISO_T08_CategoryCannotBeReparentedAcrossTenants(t *testing.T) {
	d := testutil.NewDB(t)
	seed := testutil.SeedTwoOrgs(t, d)
	ctx := context.Background()

	catA := categoryOf(t, d, seed.A.ID)
	catB := categoryOf(t, d, seed.B.ID)

	t.Run("the composite FK rejects it even with RLS bypassed", func(t *testing.T) {
		// As the superuser, so RLS cannot be credited with the rejection.
		_, err := d.AdminPool.Exec(ctx,
			`update categories set parent_id = $2 where id = $1`, catA, catB)
		if err == nil {
			t.Fatal("a cross-tenant parent was accepted; categories_parent_same_org_fkey is missing")
		}
		if pgErr, ok := db.PgError(err); !ok || pgErr.Code != "23503" {
			t.Fatalf("want a foreign-key violation (23503), got %v", err)
		}
	})

	t.Run("the same is true for an insert", func(t *testing.T) {
		_, err := d.AdminPool.Exec(ctx, `
			insert into categories (organization_id, parent_id, name, slug, depth)
			values ($1, $2, 'Smuggled', 'smuggled', 1)`, seed.A.ID, catB)
		if err == nil {
			t.Fatal("inserted a category under another tenant's parent")
		}
		if pgErr, ok := db.PgError(err); !ok || pgErr.Code != "23503" {
			t.Fatalf("want 23503, got %v", err)
		}
	})

	t.Run("as app_rw the foreign parent is simply invisible", func(t *testing.T) {
		affected, err := db.WithTenantTxAs(ctx, d.Pool, seed.A.ID, seed.A.Admin.ID,
			func(tx pgx.Tx) (int64, error) {
				tag, err := tx.Exec(ctx,
					`update categories set parent_id = $2 where id = $1`, catA, catB)
				return tag.RowsAffected(), err
			})
		// Either the FK rejects it or the row is filtered; both are correct, and
		// neither may succeed.
		if err == nil && affected != 0 {
			t.Fatalf("reparented %d rows across tenants", affected)
		}
	})

	t.Run("the unique key the FK and migration 0003 both depend on exists", func(t *testing.T) {
		var cols []string
		if err := d.AdminPool.QueryRow(ctx, `
			select array_agg(a.attname order by k.ord)
			  from pg_constraint c
			  join lateral unnest(c.conkey) with ordinality as k(attnum, ord) on true
			  join pg_attribute a on a.attrelid = c.conrelid and a.attnum = k.attnum
			 where c.conrelid = 'categories'::regclass
			   and c.conname = 'categories_org_id_key'`).Scan(&cols); err != nil {
			t.Fatalf("categories_org_id_key is missing: %v", err)
		}
		if len(cols) != 2 || cols[0] != "organization_id" || cols[1] != "id" {
			t.Fatalf("columns = %v, want [organization_id id]; migration 0003 depends on this order", cols)
		}
	})
}

// ISO-T04 (products, wave 2) — an Org A product can never be linked to an Org B
// category.
//
// This is the case that passes a naive implementation, which is why it is
// proven at the DATABASE level, as the SUPERUSER, with RLS deliberately out of
// the picture:
//
//   - `category_id REFERENCES categories(id)` is org-blind, and foreign-key
//     validation BYPASSES RLS on the referenced table, so that constraint alone
//     accepts another tenant's uuid.
//   - The RLS WITH CHECK clause on product_categories only validates the NEW
//     row's own organization_id, which the application writes from
//     app_current_org(). It is always the caller's org, so WITH CHECK always
//     passes — RLS cannot be credited with catching this.
//
// The composite FK (organization_id, category_id) -> categories(organization_id,
// id) is what makes the row unrepresentable. The application's
// INSERT ... SELECT FROM categories chokepoint is the first line of defence and
// is covered in product/store_test.go; this is the second.
func TestISO_T04_ProductCannotBeLinkedToAnotherTenantsCategory(t *testing.T) {
	d := testutil.NewDB(t)
	seed := testutil.SeedTwoOrgs(t, d)
	ctx := context.Background()

	catA := categoryOf(t, d, seed.A.ID)
	catB := categoryOf(t, d, seed.B.ID)
	prodA := productOf(t, d, seed.A.ID)
	prodB := productOf(t, d, seed.B.ID)

	// Every one of these runs as the SUPERUSER. If any succeeds, the schema is
	// relying on the application to be correct.
	tests := []struct {
		name       string
		product    uuid.UUID
		category   uuid.UUID
		org        uuid.UUID
		constraint string
	}{
		{"A's product, B's category, claiming org A",
			prodA, catB, seed.A.ID, "product_categories_category_same_org_fkey"},
		{"A's product, B's category, claiming org B",
			prodA, catB, seed.B.ID, "product_categories_product_same_org_fkey"},
		{"B's product, A's category, claiming org B",
			prodB, catA, seed.B.ID, "product_categories_category_same_org_fkey"},
		{"B's product, A's category, claiming org A",
			prodB, catA, seed.A.ID, "product_categories_product_same_org_fkey"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := d.AdminPool.Exec(ctx, `
				insert into product_categories (product_id, category_id, organization_id)
				values ($1, $2, $3)`, tt.product, tt.category, tt.org)
			if err == nil {
				// Clean up so a failure here does not cascade into the next case.
				_, _ = d.AdminPool.Exec(ctx,
					`delete from product_categories where product_id = $1 and category_id = $2`,
					tt.product, tt.category)
				t.Fatalf("a superuser created a cross-tenant link; %s is missing or wrong", tt.constraint)
			}
			if pgErr, ok := db.PgError(err); !ok || pgErr.Code != "23503" {
				t.Fatalf("want a foreign-key violation (23503), got %v", err)
			}
		})
	}

	// As app_rw the foreign category is simply invisible, so the same statement
	// inserts nothing rather than erroring. Both outcomes are correct; neither
	// may create the row.
	t.Run("as app_rw the INSERT ... SELECT chokepoint yields no row", func(t *testing.T) {
		affected, err := db.WithTenantTxAs(ctx, d.Pool, seed.A.ID, seed.A.Admin.ID,
			func(tx pgx.Tx) (int64, error) {
				tag, err := tx.Exec(ctx, `
					insert into product_categories (product_id, category_id, organization_id)
					select $1, c.id, (select app_current_org())
					  from categories c where c.id = $2`, prodA, catB)
				return tag.RowsAffected(), err
			})
		if err == nil && affected != 0 {
			t.Fatalf("linked %d rows across tenants", affected)
		}

		var n int
		if err := d.AdminPool.QueryRow(ctx,
			`select count(*) from product_categories where product_id = $1 and category_id = $2`,
			prodA, catB).Scan(&n); err != nil {
			t.Fatalf("verify: %v", err)
		}
		if n != 0 {
			t.Fatalf("%d cross-tenant rows exist", n)
		}
	})

	// The migration's own dependency: the composite FK targets
	// categories (organization_id, id) in exactly that column order.
	t.Run("the composite FK column order matches the unique key it targets", func(t *testing.T) {
		cols := constraintColumns(t, d, "product_categories", "product_categories_category_same_org_fkey")
		if len(cols) != 2 || cols[0] != "organization_id" || cols[1] != "category_id" {
			t.Fatalf("columns = %v, want [organization_id category_id]", cols)
		}
		target := constraintColumns(t, d, "categories", "categories_org_id_key")
		if len(target) != 2 || target[0] != "organization_id" || target[1] != "id" {
			t.Fatalf("categories_org_id_key = %v, want [organization_id id]", target)
		}
	})

	// product_categories carries a denormalized organization_id as a NON-key
	// column with its own policy, per the foundation contract §8.
	t.Run("organization_id is outside the primary key but inside the policy", func(t *testing.T) {
		pk := constraintColumnsByType(t, d, "product_categories", "p")
		if len(pk) != 2 || pk[0] != "product_id" || pk[1] != "category_id" {
			t.Fatalf("primary key = %v, want [product_id category_id]", pk)
		}
		var qual, withCheck *string
		if err := d.AdminPool.QueryRow(ctx, `
			select qual, with_check from pg_policies
			 where tablename = 'product_categories' and policyname = 'tenant_isolation'`).
			Scan(&qual, &withCheck); err != nil {
			t.Fatalf("product_categories has no tenant_isolation policy: %v", err)
		}
		for name, clause := range map[string]*string{"USING": qual, "WITH CHECK": withCheck} {
			if clause == nil || !strings.Contains(*clause, "organization_id") {
				t.Errorf("%s does not key on organization_id: %v", name, clause)
			}
		}
	})
}

// ISO-T09 (media, wave 2) — an Org A image can never point at an Org B product.
//
// Same shape as the product_categories case and for the same reason:
// `product_id REFERENCES products(id)` is org-blind and foreign-key validation
// BYPASSES RLS on the referenced table, and the WITH CHECK clause only
// validates the NEW row's own organization_id — which the application always
// writes from app_current_org(), so it always passes. The composite FK
// (organization_id, product_id) -> products (organization_id, id) is what makes
// the row unrepresentable.
func TestISO_T09_ImageCannotBeAttachedToAnotherTenantsProduct(t *testing.T) {
	d := testutil.NewDB(t)
	seed := testutil.SeedTwoOrgs(t, d)
	ctx := context.Background()

	prodA := productOf(t, d, seed.A.ID)
	prodB := productOf(t, d, seed.B.ID)

	// As the SUPERUSER, so RLS cannot be credited with the rejection.
	tests := []struct {
		name    string
		org     uuid.UUID
		product uuid.UUID
	}{
		{"claiming org A, pointing at org B's product", seed.A.ID, prodB},
		{"claiming org B, pointing at org A's product", seed.B.ID, prodA},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := d.AdminPool.Exec(ctx, `
				insert into product_images (organization_id, product_id, storage_key, url, sort_order)
				values ($1, $2, 'smuggled', 'https://x.test/smuggled', 9)`, tt.org, tt.product)
			if err == nil {
				_, _ = d.AdminPool.Exec(ctx, `delete from product_images where storage_key = 'smuggled'`)
				t.Fatal("a superuser attached an image across tenants; " +
					"product_images_product_same_org_fkey is missing or wrong")
			}
			if pgErr, ok := db.PgError(err); !ok || pgErr.Code != "23503" {
				t.Fatalf("want a foreign-key violation (23503), got %v", err)
			}
		})
	}

	t.Run("the composite FK column order matches the unique key it targets", func(t *testing.T) {
		cols := constraintColumns(t, d, "product_images", "product_images_product_same_org_fkey")
		if len(cols) != 2 || cols[0] != "organization_id" || cols[1] != "product_id" {
			t.Fatalf("columns = %v, want [organization_id product_id]", cols)
		}
		target := constraintColumns(t, d, "products", "products_org_id_key")
		if len(target) != 2 || target[0] != "organization_id" || target[1] != "id" {
			t.Fatalf("products_org_id_key = %v, want [organization_id id]", target)
		}
	})

	t.Run("as app_rw the foreign product is simply invisible", func(t *testing.T) {
		affected, err := db.WithTenantTxAs(ctx, d.Pool, seed.A.ID, seed.A.Admin.ID,
			func(tx pgx.Tx) (int64, error) {
				tag, err := tx.Exec(ctx, `
					update product_images set product_id = $1
					 where organization_id = (select app_current_org())`, prodB)
				return tag.RowsAffected(), err
			})
		if err == nil && affected != 0 {
			t.Fatalf("reattached %d images across tenants", affected)
		}
	})
}

// The ten-image cap is a DATABASE invariant, not merely a store rule: there are
// exactly ten slots per product, so an eleventh row is unrepresentable
// regardless of concurrency or of which feature writes it.
func TestImageSlotsAreADatabaseInvariant(t *testing.T) {
	d := testutil.NewDB(t)
	seed := testutil.SeedTwoOrgs(t, d)
	ctx := context.Background()
	prod := productOf(t, d, seed.A.ID)

	// The fixture already seeded one image in slot 0.
	for i := 1; i < 10; i++ {
		if _, err := d.AdminPool.Exec(ctx, `
			insert into product_images (organization_id, product_id, storage_key, url, sort_order)
			values ($1, $2, $3, 'https://x.test/k', $4)`,
			seed.A.ID, prod, fmt.Sprintf("key-%d", i), i); err != nil {
			t.Fatalf("insert %d: %v", i, err)
		}
	}

	tests := []struct {
		name string
		slot int
		want string // expected SQLSTATE
	}{
		{"a duplicate slot", 3, "23505"},
		{"a slot above the range", 10, "23514"},
		{"a negative slot", -1, "23514"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := d.AdminPool.Exec(ctx, `
				insert into product_images (organization_id, product_id, storage_key, url, sort_order)
				values ($1, $2, 'eleventh', 'https://x.test/eleventh', $3)`,
				seed.A.ID, prod, tt.slot)
			if err == nil {
				_, _ = d.AdminPool.Exec(ctx, `delete from product_images where storage_key = 'eleventh'`)
				t.Fatalf("slot %d was accepted", tt.slot)
			}
			pgErr, ok := db.PgError(err)
			if !ok || pgErr.Code != tt.want {
				t.Fatalf("want SQLSTATE %s, got %v", tt.want, err)
			}
		})
	}

	// The unique constraint is DEFERRABLE, which is what lets a reorder permute
	// every row in a single UPDATE.
	t.Run("the slot constraint is deferrable", func(t *testing.T) {
		var deferrable bool
		if err := d.AdminPool.QueryRow(ctx, `
			select condeferrable from pg_constraint
			 where conrelid = 'product_images'::regclass and conname = 'uq_images_product_sort'`).
			Scan(&deferrable); err != nil {
			t.Fatalf("uq_images_product_sort is missing: %v", err)
		}
		if !deferrable {
			t.Fatal("uq_images_product_sort is not DEFERRABLE; a single-statement reorder is impossible")
		}
	})
}

func productOf(t *testing.T, d *testutil.DB, orgID uuid.UUID) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	if err := d.AdminPool.QueryRow(context.Background(),
		`select id from products where organization_id = $1 limit 1`, orgID).Scan(&id); err != nil {
		t.Fatalf("productOf(%s): %v", orgID, err)
	}
	return id
}

func constraintColumns(t *testing.T, d *testutil.DB, table, name string) []string {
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

func constraintColumnsByType(t *testing.T, d *testutil.DB, table, contype string) []string {
	t.Helper()
	var cols []string
	if err := d.AdminPool.QueryRow(context.Background(), `
		select array_agg(a.attname order by k.ord)
		  from pg_constraint c
		  join lateral unnest(c.conkey) with ordinality as k(attnum, ord) on true
		  join pg_attribute a on a.attrelid = c.conrelid and a.attnum = k.attnum
		 where c.conrelid = $1::regclass and c.contype = $2`, table, contype).Scan(&cols); err != nil {
		t.Fatalf("constraint type %q on %s: %v", contype, table, err)
	}
	return cols
}

func categoryOf(t *testing.T, d *testutil.DB, orgID uuid.UUID) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	if err := d.AdminPool.QueryRow(context.Background(),
		`select id from categories where organization_id = $1 limit 1`, orgID).Scan(&id); err != nil {
		t.Fatalf("categoryOf(%s): %v", orgID, err)
	}
	return id
}
