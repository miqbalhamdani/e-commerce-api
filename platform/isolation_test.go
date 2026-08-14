package platform

import (
	"context"
	"sort"
	"strings"
	"testing"

	"github.com/escape/e-commerce-api/internal/testutil"
)

// definerFunctions is the CLOSED LIST of SECURITY DEFINER functions. It is nine
// as of migration 0009. Adding a tenth fails this test until the list is updated
// deliberately — which is the point.
//
// The register in ADR 0025 is the authority; this list mirrors it.
var definerFunctions = []string{
	// 0001
	"accept_invitation",
	"list_user_organizations",
	"resolve_membership",
	"resolve_pending_invitation",
	// 0005
	"csv_due_queued",
	"csv_reap_stale",
	// 0006
	"billing_org_for_customer",
	// 0009
	"platform_org_search",
	"platform_set_org_lifecycle",
}

// definerViews is the OTHER HALF of the closed list, and the half that did not
// exist before this migration.
//
// A view with security_invoker = off executes as its OWNER and leaks rows exactly
// as a SECURITY DEFINER function can — and is far easier to add unnoticed,
// because `off` is the DEFAULT for a new view. ISO-T12 therefore enumerates every
// view whose effective security_invoker is off, not merely the ones that say so.
var definerViews = []string{
	"platform_org_overview",
	"platform_totals",
}

// ISO-T12 — no role with LOGIN holds BYPASSRLS, and the set of privileged
// objects is closed, in two halves.
func TestISO_T12_NoLoginRoleBypassesRLSAndThePrivilegedListIsClosed(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()

	t.Run("no role that can log in holds BYPASSRLS", func(t *testing.T) {
		rows, err := h.db.AdminPool.Query(ctx, `
			select rolname, rolcanlogin, rolbypassrls, rolsuper
			  from pg_roles
			 where rolname in ('app_rw', 'app_platform', 'app_owner', 'app_definer')`)
		if err != nil {
			t.Fatalf("query: %v", err)
		}
		defer rows.Close()
		seen := map[string]bool{}
		for rows.Next() {
			var name string
			var canLogin, bypass, super bool
			if err := rows.Scan(&name, &canLogin, &bypass, &super); err != nil {
				t.Fatalf("scan: %v", err)
			}
			seen[name] = true
			if canLogin && bypass {
				t.Errorf("%s can log in AND holds BYPASSRLS", name)
			}
			if name == "app_platform" {
				if bypass {
					t.Error("app_platform holds BYPASSRLS")
				}
				if super {
					t.Error("app_platform is a superuser")
				}
			}
			// app_definer legitimately holds BYPASSRLS and MUST stay NOLOGIN:
			// that is what contains it to the named objects it owns.
			if name == "app_definer" {
				if !bypass {
					t.Error("app_definer lost BYPASSRLS; the views and functions will silently return zero rows")
				}
				if canLogin {
					t.Error("app_definer can log in; BYPASSRLS is no longer contained")
				}
			}
		}
		for _, want := range []string{"app_rw", "app_platform", "app_owner", "app_definer"} {
			if !seen[want] {
				t.Errorf("role %s does not exist", want)
			}
		}
	})

	t.Run("the SECURITY DEFINER function list is closed", func(t *testing.T) {
		var got []string
		rows, err := h.db.AdminPool.Query(ctx, `
			select p.proname from pg_proc p
			  join pg_namespace n on n.oid = p.pronamespace
			 where n.nspname = 'public' and p.prosecdef
			 order by 1`)
		if err != nil {
			t.Fatalf("query: %v", err)
		}
		defer rows.Close()
		for rows.Next() {
			var name string
			if err := rows.Scan(&name); err != nil {
				t.Fatalf("scan: %v", err)
			}
			got = append(got, name)
		}
		want := append([]string(nil), definerFunctions...)
		sort.Strings(want)
		sort.Strings(got)
		if strings.Join(got, ",") != strings.Join(want, ",") {
			t.Fatalf("definer functions =\n  %v\nwant\n  %v\n"+
				"Adding one is a reviewed change: update ADR 0025 and this list in the same commit.",
				got, want)
		}
	})

	t.Run("every view with security_invoker off is on the list", func(t *testing.T) {
		// A view with NO reloptions is security_invoker = off by default, so the
		// predicate is "does not explicitly opt in", not "explicitly opts out".
		// That is what makes the list closed against a view added carelessly.
		rows, err := h.db.AdminPool.Query(ctx, `
			select c.relname, pg_get_userbyid(c.relowner)
			  from pg_class c join pg_namespace n on n.oid = c.relnamespace
			 where n.nspname = 'public' and c.relkind = 'v'
			   and coalesce(array_to_string(c.reloptions, ','), '') not like '%security_invoker=true%'
			   and coalesce(array_to_string(c.reloptions, ','), '') not like '%security_invoker=on%'
			 order by 1`)
		if err != nil {
			t.Fatalf("query: %v", err)
		}
		defer rows.Close()
		var got []string
		owners := map[string]string{}
		for rows.Next() {
			var name, owner string
			if err := rows.Scan(&name, &owner); err != nil {
				t.Fatalf("scan: %v", err)
			}
			got = append(got, name)
			owners[name] = owner
		}
		want := append([]string(nil), definerViews...)
		sort.Strings(want)
		sort.Strings(got)
		if strings.Join(got, ",") != strings.Join(want, ",") {
			t.Fatalf("security_invoker=off views =\n  %v\nwant\n  %v\n"+
				"A view executes as its owner and leaks rows exactly as a definer function can.",
				got, want)
		}
		for _, name := range definerViews {
			if owners[name] != "app_definer" {
				t.Errorf("%s is owned by %q, want app_definer — an app_owner-owned view is "+
					"filtered by FORCE ROW LEVEL SECURITY and silently returns ZERO ROWS",
					name, owners[name])
			}
		}
	})
}

// ISO-T13 — app_rw has NO grants on any of the four platform tables, and access
// as app_rw ERRORS rather than returning zero rows.
func TestISO_T13_AppRwHasNoAccessToPlatformTables(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()

	platformTables := []string{
		"platform_admins", "platform_sessions", "impersonation_sessions", "platform_audit_logs",
	}

	t.Run("the grant set is empty", func(t *testing.T) {
		for _, table := range platformTables {
			for _, priv := range []string{"SELECT", "INSERT", "UPDATE", "DELETE", "TRUNCATE", "REFERENCES"} {
				var has bool
				if err := h.db.AdminPool.QueryRow(ctx,
					`select has_table_privilege('app_rw', $1, $2)`, table, priv).Scan(&has); err != nil {
					t.Fatalf("query: %v", err)
				}
				if has {
					t.Errorf("app_rw holds %s on %s", priv, table)
				}
			}
		}
	})

	t.Run("access ERRORS, it does not return zero rows", func(t *testing.T) {
		for _, table := range platformTables {
			_, err := h.db.Pool.Exec(ctx, `select count(*) from `+table)
			if err == nil {
				t.Errorf("app_rw read %s", table)
				continue
			}
			// "permission denied" and "zero rows" mean completely different
			// things, and the test asserts which one this is.
			if !strings.Contains(err.Error(), "permission denied") {
				t.Errorf("%s: err = %v, want permission denied", table, err)
			}
		}
	})

	t.Run("the sequence is out of reach too", func(t *testing.T) {
		if _, err := h.db.Pool.Exec(ctx,
			`select nextval('platform_audit_logs_id_seq')`); err == nil {
			t.Error("app_rw can advance the audit sequence")
		}
	})

	t.Run("none of them is a TenantTable, and none has RLS", func(t *testing.T) {
		for _, table := range platformTables {
			for _, tenant := range testutil.TenantTables {
				if tenant == table {
					t.Errorf("%s was added to testutil.TenantTables; it has no organization_id, "+
						"no RLS and no app_rw grant, so the isolation suite would fail for the "+
						"wrong reason", table)
				}
			}
			var enabled bool
			if err := h.db.AdminPool.QueryRow(ctx,
				`select relrowsecurity from pg_class where oid = $1::regclass`, table).
				Scan(&enabled); err != nil {
				t.Fatalf("query: %v", err)
			}
			if enabled {
				t.Errorf("%s has RLS enabled; isolation here is by GRANT", table)
			}
		}
	})
}

// ISO-T14 — app_platform has NO grants on tenant tables. A direct read must
// ERROR with permission denied, not return zero rows: the two failure modes mean
// different things and only one of them is the control.
func TestISO_T14_AppPlatformCannotTouchTenantTables(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()

	live, err := testutil.LiveTenantTables(ctx, h.db.AdminPool)
	if err != nil {
		t.Fatalf("list tables: %v", err)
	}
	if len(live) == 0 {
		t.Fatal("no tenant tables; the assertion is vacuous")
	}
	// The fixture seeds a row in every one of them, so a zero result would be a
	// real (and wrong) answer rather than an empty table.
	for _, table := range live {
		var n int
		if err := h.db.AdminPool.QueryRow(ctx, `select count(*) from `+table).Scan(&n); err != nil {
			t.Fatalf("%s: %v", table, err)
		}
		if n == 0 {
			t.Fatalf("%s is empty; ISO-T14 would prove nothing about it", table)
		}
	}

	for _, table := range live {
		for _, priv := range []string{"SELECT", "INSERT", "UPDATE", "DELETE"} {
			var has bool
			if err := h.db.AdminPool.QueryRow(ctx,
				`select has_table_privilege('app_platform', $1, $2)`, table, priv).Scan(&has); err != nil {
				t.Fatalf("query: %v", err)
			}
			if has {
				t.Errorf("app_platform holds %s on the tenant table %s", priv, table)
			}
		}
		_, err := h.platform.Exec(ctx, `select count(*) from `+table)
		if err == nil {
			t.Errorf("app_platform read the tenant table %s", table)
			continue
		}
		if !strings.Contains(err.Error(), "permission denied") {
			t.Errorf("%s: err = %v, want permission denied (NOT zero rows)", table, err)
		}
	}

	t.Run("app_platform cannot call the tenant definer functions either", func(t *testing.T) {
		_, err := h.platform.Exec(ctx,
			`select resolve_membership($1, $2)`, h.seed.A.Admin.ID, h.seed.A.ID)
		if err == nil {
			t.Error("app_platform executed resolve_membership")
		}
	})
}

// ISO-T16 — the aggregate views return COUNTS AND ORGANIZATION METADATA ONLY,
// never tenant rows, and they RETURN ROWS rather than silently returning none.
//
// The zero-row case is the failure this test exists to catch: a view owned by
// app_owner is filtered by FORCE ROW LEVEL SECURITY, finds no app.current_org,
// and answers "no organizations exist" with no error at all.
func TestISO_T16_AggregateViewsAreCountsOnlyAndActuallyReturnRows(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()

	t.Run("platform_org_overview returns rows, not silence", func(t *testing.T) {
		var n int
		if err := h.platform.QueryRow(ctx,
			`select count(*) from platform_org_overview`).Scan(&n); err != nil {
			t.Fatalf("query: %v", err)
		}
		if n != 2 {
			t.Fatalf("platform_org_overview returned %d rows, want 2. Zero means the view is "+
				"owned by app_owner and is being filtered by FORCE ROW LEVEL SECURITY.", n)
		}
		// And the counts inside it are real, not zero — the sub-selects are
		// subject to the same mechanism.
		var products, members int
		if err := h.platform.QueryRow(ctx,
			`select product_count, member_count from platform_org_overview where id = $1`,
			h.seed.A.ID).Scan(&products, &members); err != nil {
			t.Fatalf("query: %v", err)
		}
		if products == 0 || members == 0 {
			t.Fatalf("counts are zero (products=%d members=%d); the sub-selects are being "+
				"filtered even though the outer query is not", products, members)
		}
	})

	t.Run("platform_totals returns one real row", func(t *testing.T) {
		var orgs, products, members int
		if err := h.platform.QueryRow(ctx,
			`select organizations_total, products_total, members_total from platform_totals`).
			Scan(&orgs, &products, &members); err != nil {
			t.Fatalf("query: %v", err)
		}
		if orgs == 0 || products == 0 || members == 0 {
			t.Fatalf("totals are zero: orgs=%d products=%d members=%d", orgs, products, members)
		}
	})

	// The column allowlist. Every output column must be organization metadata or
	// a count. Adding a leaky column fails here.
	t.Run("every output column is metadata or a count", func(t *testing.T) {
		allowed := map[string]bool{
			// metadata about the ORGANIZATION itself — never about its contents
			"id": true, "name": true, "slug": true, "logo_url": true, "created_at": true,
			"suspended_at": true, "suspended_reason": true, "deleted_at": true,
			"purge_after": true, "plan": true, "status": true, "provider": true,
			"last_activity_at": true,
			// counts
			"product_count": true, "category_count": true, "member_count": true,
			"organizations_total": true, "organizations_active": true,
			"organizations_suspended": true, "organizations_deleted": true,
			"by_plan": true, "products_total": true, "categories_total": true,
			"members_total": true, "signups_last_30d": true, "impersonations_last_30d": true,
		}
		banned := []string{"email", "sku", "price", "user", "token", "hash", "secret", "reason_text"}

		for _, view := range definerViews {
			rows, err := h.db.AdminPool.Query(ctx, `
				select attname from pg_attribute
				 where attrelid = $1::regclass and attnum > 0 and not attisdropped
				 order by attnum`, view)
			if err != nil {
				t.Fatalf("%s: %v", view, err)
			}
			cols := []string{}
			for rows.Next() {
				var col string
				if err := rows.Scan(&col); err != nil {
					rows.Close()
					t.Fatalf("scan: %v", err)
				}
				cols = append(cols, col)
			}
			rows.Close()
			if len(cols) == 0 {
				t.Fatalf("%s has no columns", view)
			}
			for _, col := range cols {
				if !allowed[col] {
					t.Errorf("%s.%s is not on the aggregate allowlist; adding a column here "+
						"is a reviewed change", view, col)
				}
				for _, bad := range banned {
					if strings.Contains(col, bad) {
						t.Errorf("%s.%s looks like tenant data", view, col)
					}
				}
			}
		}
	})

	t.Run("platform_org_search returns ids only", func(t *testing.T) {
		var typ string
		if err := h.db.AdminPool.QueryRow(ctx, `
			select pg_get_function_result(p.oid) from pg_proc p
			  join pg_namespace n on n.oid = p.pronamespace
			 where n.nspname = 'public' and p.proname = 'platform_org_search'`).Scan(&typ); err != nil {
			t.Fatalf("query: %v", err)
		}
		if typ != "SETOF uuid" {
			t.Fatalf("platform_org_search returns %q, want SETOF uuid", typ)
		}
		// It really does match on member email — and still returns only an id.
		var id string
		if err := h.platform.QueryRow(ctx,
			`select platform_org_search($1)::text`, "org-b-viewer@example.test").Scan(&id); err != nil {
			t.Fatalf("call: %v", err)
		}
		if id != h.seed.B.ID.String() {
			t.Fatalf("search returned %q, want Org B's id", id)
		}
	})

	t.Run("the views and functions are not granted to app_rw", func(t *testing.T) {
		for _, view := range definerViews {
			var has bool
			if err := h.db.AdminPool.QueryRow(ctx,
				`select has_table_privilege('app_rw', $1, 'SELECT')`, view).Scan(&has); err != nil {
				t.Fatalf("query: %v", err)
			}
			if has {
				t.Errorf("app_rw can select from %s", view)
			}
		}
		for _, fn := range []string{
			"platform_org_search(text)",
			"platform_set_org_lifecycle(uuid,timestamptz,text,timestamptz,timestamptz)",
		} {
			var has bool
			if err := h.db.AdminPool.QueryRow(ctx,
				`select has_function_privilege('app_rw', $1, 'EXECUTE')`, fn).Scan(&has); err != nil {
				t.Fatalf("query: %v", err)
			}
			if has {
				t.Errorf("app_rw can execute %s", fn)
			}
		}
	})
}

// ISO-T15 — the cross-tenant half of the impersonation story, verified AS
// SUPERUSER so RLS cannot be credited for a check the code never made.
func TestISO_T15_ImpersonationTouchesExactlyOneOrganization(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	owner := h.seedAdmin(RoleOwner, "owner@ours.example")

	beforeB := snapshotOrg(t, h, h.seed.B.ID)

	h.signIn(owner)
	h.impersonate(owner, h.seed.A.ID, true)
	for i := 0; i < 3; i++ {
		resp := h.do("POST", "/v1/products", map[string]any{
			"name": "Support Work", "sku": "ISO15-" + string(rune('a'+i)),
			"price": "1.00", "status": "active"})
		if resp.Status != 201 {
			t.Fatalf("create: %d %s", resp.Status, resp.Body)
		}
	}

	afterB := snapshotOrg(t, h, h.seed.B.ID)
	if afterB != beforeB {
		t.Fatalf("Org B changed during an Org A impersonation: %+v -> %+v", beforeB, afterB)
	}

	// The impersonation row itself names exactly one organization, and nothing
	// anywhere widened it.
	var orgs int
	if err := h.db.AdminPool.QueryRow(ctx,
		`select count(distinct organization_id) from impersonation_sessions
		  where platform_admin_id = $1`, owner.ID).Scan(&orgs); err != nil {
		t.Fatalf("query: %v", err)
	}
	if orgs != 1 {
		t.Fatalf("the admin's sessions span %d organizations, want 1", orgs)
	}

	// Every activity row the admin produced belongs to Org A. Asserted across the
	// WHOLE database, as superuser.
	var stray int
	if err := h.db.AdminPool.QueryRow(ctx, `
		select count(*) from activity_logs
		 where impersonated_by_admin_id = $1 and organization_id <> $2`,
		owner.ID, h.seed.A.ID).Scan(&stray); err != nil {
		t.Fatalf("query: %v", err)
	}
	if stray != 0 {
		t.Fatalf("%d impersonated activity rows landed outside Org A", stray)
	}
}

type orgSnapshot struct{ products, categories, members, activity int }

func snapshotOrg(t *testing.T, h *harness, orgID any) orgSnapshot {
	t.Helper()
	var s orgSnapshot
	if err := h.db.AdminPool.QueryRow(context.Background(), `
		select (select count(*) from products      where organization_id = $1),
		       (select count(*) from categories    where organization_id = $1),
		       (select count(*) from memberships   where organization_id = $1),
		       (select count(*) from activity_logs where organization_id = $1)`, orgID).
		Scan(&s.products, &s.categories, &s.members, &s.activity); err != nil {
		t.Fatalf("snapshotOrg: %v", err)
	}
	return s
}
