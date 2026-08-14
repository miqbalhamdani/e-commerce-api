package curation

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/escape/e-commerce-api/db"
	"github.com/escape/e-commerce-api/internal/testutil"
)

// isolation_test.go is the tenant-isolation tier for product_curations. It is
// release-blocking and uncapped, and every cross-tenant case is set up AS
// SUPERUSER: a zero result under app_rw only proves RLS if the row it should have
// seen genuinely exists.
//
// The generic ISO-T01..T08 coverage arrives when the wiring agent appends
// "product_curations" to testutil.TenantTables and seeds the shared fixture (see
// internal/curation/wiring.md). The cases here are the ones specific to this
// table, plus a local restatement of the generic probes so this package does not
// depend on that edit landing to be covered.

// seedCuration writes a curation row AS SUPERUSER, bypassing RLS.
func (e *env) seedCuration(t *testing.T, org, product uuid.UUID, position int) {
	t.Helper()
	if _, err := e.d.AdminPool.Exec(context.Background(), `
		insert into product_curations (organization_id, product_id, position)
		values ($1, $2, $3)`, org, product, position); err != nil {
		t.Fatalf("seed curation: %v", err)
	}
}

// ---------------------------------------------------------------------------
// ISO-T09 — the cross-tenant row is unrepresentable, even for a superuser
// ---------------------------------------------------------------------------

// Foreign-key validation BYPASSES RLS on the referenced table, so
// `product_id REFERENCES products(id)` alone would happily accept another
// tenant's uuid. curations_product_same_org_fkey is what makes the row
// impossible. The application path cannot reach this state, which is exactly why
// the test must bypass the application.
func TestISOT09CompositeFKRejectsACrossTenantRowEvenAsSuperuser(t *testing.T) {
	e := newEnv(t)
	productB := e.seedProduct(t, e.seed.B.ID, "Org B product", "ISO9-B", "active")

	_, err := e.d.AdminPool.Exec(context.Background(), `
		insert into product_curations (organization_id, product_id, position)
		values ($1, $2, 0)`, e.seed.A.ID, productB)
	if err == nil {
		t.Fatal("a superuser wrote (orgA, productB): curations_product_same_org_fkey is missing")
	}
	if !strings.Contains(err.Error(), "curations_product_same_org_fkey") {
		t.Fatalf("err = %v, want curations_product_same_org_fkey", err)
	}

	// Sanity: the SAME insert with the CORRECT organization succeeds, so the
	// rejection above is about the tenant and not about the row being malformed.
	if _, err := e.d.AdminPool.Exec(context.Background(), `
		insert into product_curations (organization_id, product_id, position)
		values ($1, $2, 0)`, e.seed.B.ID, productB); err != nil {
		t.Fatalf("the same row with the right org failed: %v", err)
	}
}

// The same attempt through app_rw with a tenant set is refused earlier still, by
// the policy's WITH CHECK. Three independent layers, asserted separately.
func TestCrossTenantInsertIsRefusedByThePolicyToo(t *testing.T) {
	e := newEnv(t)
	productB := e.seedProduct(t, e.seed.B.ID, "Org B product", "POL-B", "active")

	_, err := db.WithTenantTx(e.ctxA, e.d.Pool, func(tx pgx.Tx) (struct{}, error) {
		_, err := tx.Exec(e.ctxA, `
			insert into product_curations (organization_id, product_id, position)
			values ($1, $2, 0)`, e.seed.B.ID, productB)
		return struct{}{}, err
	})
	if err == nil {
		t.Fatal("org A inserted a row for org B through app_rw")
	}
	if !strings.Contains(err.Error(), "row-level security") &&
		!strings.Contains(err.Error(), "curations_product_same_org_fkey") {
		t.Fatalf("err = %v, want an RLS or composite-FK rejection", err)
	}
}

// ---------------------------------------------------------------------------
// Reads and writes are confined to the caller's organization
// ---------------------------------------------------------------------------

func TestOrgACannotSeeOrgBsCurations(t *testing.T) {
	e := newEnv(t)
	pa := e.seedProducts(t, e.seed.A.ID, "ISO-A", 2)
	pb := e.seedProducts(t, e.seed.B.ID, "ISO-B", 3)
	if _, err := e.store.Replace(e.ctxA, pa); err != nil {
		t.Fatalf("fill A: %v", err)
	}
	if _, err := e.store.Replace(e.ctxB, pb); err != nil {
		t.Fatalf("fill B: %v", err)
	}

	// AS SUPERUSER: both sets really exist. A zero or short result below is
	// therefore RLS and not an empty table.
	var total int
	if err := e.d.AdminPool.QueryRow(context.Background(),
		`select count(*) from product_curations`).Scan(&total); err != nil {
		t.Fatalf("count: %v", err)
	}
	if total != 5 {
		t.Fatalf("superuser sees %d rows, want 5", total)
	}

	listA, err := e.store.List(e.ctxA)
	if err != nil {
		t.Fatalf("list A: %v", err)
	}
	if len(listA) != 2 {
		t.Fatalf("org A sees %d entries, want 2", len(listA))
	}
	for _, entry := range listA {
		for _, foreign := range pb {
			if entry.Product.ID == foreign {
				t.Fatalf("org A sees org B's product %s", foreign)
			}
		}
	}

	// Positions and Strip go through the same policy.
	pos, err := db.WithTenantTx(e.ctxA, e.d.Pool,
		func(tx pgx.Tx) (map[uuid.UUID]int, error) { return Positions(e.ctxA, tx) })
	if err != nil {
		t.Fatalf("positions: %v", err)
	}
	if len(pos) != 2 {
		t.Fatalf("Positions returned %d rows, want 2", len(pos))
	}
	strip, err := db.WithTenantTx(e.ctxA, e.d.Pool,
		func(tx pgx.Tx) ([]StripItem, error) { return Strip(e.ctxA, tx, 8) })
	if err != nil {
		t.Fatalf("strip: %v", err)
	}
	if len(strip) != 2 {
		t.Fatalf("Strip returned %d items, want 2", len(strip))
	}
}

// A replace in org A must not delete org B's rows: the delete-not-in is
// RLS-scoped, and an unscoped one would silently clear every other tenant's list.
func TestReplaceInOneOrgDoesNotTouchAnother(t *testing.T) {
	e := newEnv(t)
	pa := e.seedProducts(t, e.seed.A.ID, "RPL-A", 2)
	pb := e.seedProducts(t, e.seed.B.ID, "RPL-B", 3)
	if _, err := e.store.Replace(e.ctxB, pb); err != nil {
		t.Fatalf("fill B: %v", err)
	}

	if _, err := e.store.Replace(e.ctxA, pa); err != nil {
		t.Fatalf("fill A: %v", err)
	}
	// Clearing A must leave B intact.
	if _, err := e.store.Replace(e.ctxA, []uuid.UUID{}); err != nil {
		t.Fatalf("clear A: %v", err)
	}

	var n int
	if err := e.d.AdminPool.QueryRow(context.Background(),
		`select count(*) from product_curations where organization_id = $1`,
		e.seed.B.ID).Scan(&n); err != nil {
		t.Fatalf("count B: %v", err)
	}
	if n != 3 {
		t.Fatalf("org B has %d rows after org A cleared its list, want 3", n)
	}

	// And B's positions are untouched: 0,1,2 in B's chosen order.
	listB, err := e.store.List(e.ctxB)
	if err != nil {
		t.Fatalf("list B: %v", err)
	}
	assertOrder(t, listB, pb)
}

func TestOrgACannotDeleteOrgBsCurationRow(t *testing.T) {
	e := newEnv(t)
	pb := e.seedProduct(t, e.seed.B.ID, "Org B", "DEL-B", "active")
	e.seedCuration(t, e.seed.B.ID, pb, 0)

	affected, err := db.WithTenantTx(e.ctxA, e.d.Pool, func(tx pgx.Tx) (int64, error) {
		tag, err := tx.Exec(e.ctxA,
			`delete from product_curations where product_id = $1`, pb)
		if err != nil {
			return 0, err
		}
		return tag.RowsAffected(), nil
	})
	if err != nil {
		t.Fatalf("delete: %v", err)
	}
	if affected != 0 {
		t.Fatalf("org A deleted %d of org B's rows", affected)
	}
	var n int
	if err := e.d.AdminPool.QueryRow(context.Background(),
		`select count(*) from product_curations where organization_id = $1`,
		e.seed.B.ID).Scan(&n); err != nil {
		t.Fatalf("count: %v", err)
	}
	if n != 1 {
		t.Fatalf("org B's row is gone")
	}
}

// ISO-T06 — an UNTENANTED app_rw connection sees zero rows. FORCE ROW LEVEL
// SECURITY plus a NOBYPASSRLS role means an untenanted read is silently empty, so
// this probe is the only thing that distinguishes "correct" from "broken".
func TestUntenantedAppRoleSeesNothing(t *testing.T) {
	e := newEnv(t)
	p := e.seedProducts(t, e.seed.A.ID, "UNT", 2)
	if _, err := e.store.Replace(e.ctxA, p); err != nil {
		t.Fatalf("fill: %v", err)
	}
	// AS SUPERUSER: the rows exist.
	var total int
	if err := e.d.AdminPool.QueryRow(context.Background(),
		`select count(*) from product_curations`).Scan(&total); err != nil {
		t.Fatalf("count: %v", err)
	}
	if total != 2 {
		t.Fatalf("superuser sees %d rows, want 2 — the probe below would be vacuous", total)
	}

	n, err := testutil.RawQueryAsApp(context.Background(), e.d,
		`select count(*) from product_curations`)
	if err != nil {
		t.Fatalf("untenanted read: %v", err)
	}
	if n != 0 {
		t.Fatalf("an untenanted app_rw connection saw %d rows, want 0", n)
	}
}

// A store call with no organization in the context must never run untenanted SQL:
// db.WithTenantTx refuses at BEGIN.
func TestStoreRefusesAnUntenantedContext(t *testing.T) {
	e := newEnv(t)
	if _, err := e.store.List(context.Background()); err == nil {
		t.Error("List ran with no tenant in context")
	}
	if _, err := e.store.Replace(context.Background(), []uuid.UUID{uuid.New()}); err == nil {
		t.Error("Replace ran with no tenant in context")
	}
}

// The advisory lock key derives from the RLS session variable. With no tenant it
// must REFUSE rather than take no lock at all: pg_advisory_xact_lock is STRICT, so
// a NULL key silently locks nothing and reports success.
func TestLockCurationRefusesWithNoTenant(t *testing.T) {
	e := newEnv(t)
	_, err := db.WithTx(context.Background(), e.d.Pool, func(tx pgx.Tx) (struct{}, error) {
		return struct{}{}, lockCuration(context.Background(), tx)
	})
	if err == nil {
		t.Fatal("lockCuration succeeded with no tenant — it took no lock at all")
	}
	if !strings.Contains(err.Error(), "no tenant") {
		t.Fatalf("err = %v, want a no-tenant error", err)
	}
}

// ---------------------------------------------------------------------------
// The schema-level obligations
// ---------------------------------------------------------------------------

func TestRLSIsEnabledAndForcedWithTheStandardPolicy(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()

	var enabled, forced bool
	if err := e.d.AdminPool.QueryRow(ctx, `
		select relrowsecurity, relforcerowsecurity
		  from pg_class where relname = 'product_curations'`).Scan(&enabled, &forced); err != nil {
		t.Fatalf("probe pg_class: %v", err)
	}
	if !enabled {
		t.Error("ENABLE ROW LEVEL SECURITY is missing")
	}
	if !forced {
		t.Error("FORCE ROW LEVEL SECURITY is missing — the table owner would bypass the policy")
	}

	var name, using, check string
	if err := e.d.AdminPool.QueryRow(ctx, `
		select polname, pg_get_expr(polqual, polrelid), pg_get_expr(polwithcheck, polrelid)
		  from pg_policy p join pg_class c on c.oid = p.polrelid
		 where c.relname = 'product_curations'`).Scan(&name, &using, &check); err != nil {
		t.Fatalf("probe pg_policy: %v", err)
	}
	if name != "tenant_isolation" {
		t.Errorf("policy name = %q, want tenant_isolation", name)
	}
	for label, expr := range map[string]string{"USING": using, "WITH CHECK": check} {
		if !strings.Contains(expr, "app_current_org") {
			t.Errorf("%s does not reference app_current_org(): %s", label, expr)
		}
		if !strings.Contains(expr, "organization_id") {
			t.Errorf("%s does not constrain organization_id: %s", label, expr)
		}
	}

	// app_rw must be NOBYPASSRLS, or FORCE is decorative.
	var bypass bool
	if err := e.d.AdminPool.QueryRow(ctx,
		`select rolbypassrls from pg_roles where rolname = 'app_rw'`).Scan(&bypass); err != nil {
		t.Fatalf("probe app_rw: %v", err)
	}
	if bypass {
		t.Error("app_rw has BYPASSRLS")
	}
}

func TestAppRoleHasExactlyTheFourGrants(t *testing.T) {
	e := newEnv(t)
	rows, err := e.d.AdminPool.Query(context.Background(), `
		select privilege_type from information_schema.role_table_grants
		 where table_name = 'product_curations' and grantee = 'app_rw'
		 order by 1`)
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	defer rows.Close()
	got := map[string]bool{}
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			t.Fatalf("scan: %v", err)
		}
		got[p] = true
	}
	for _, want := range []string{"SELECT", "INSERT", "UPDATE", "DELETE"} {
		if !got[want] {
			t.Errorf("app_rw is missing %s on product_curations", want)
		}
	}
	for p := range got {
		switch p {
		case "SELECT", "INSERT", "UPDATE", "DELETE":
		default:
			t.Errorf("app_rw has an unexpected privilege %s on product_curations", p)
		}
	}
}
