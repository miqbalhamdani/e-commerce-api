package platform

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/escape/e-commerce-api/db"
	"github.com/escape/e-commerce-api/web"
)

// IMP-T01 — starting a session requires a reason of at least three characters,
// and `writable` is not accepted on the start call at all (SU-41a).
func TestIMP_T01_StartRequiresAReasonAndIsAlwaysReadOnly(t *testing.T) {
	h := newHarness(t)
	owner := h.seedAdmin(RoleOwner, "owner@ours.example")
	h.signIn(owner)
	path := "/v1/admin/orgs/" + h.seed.A.ID.String() + "/impersonate"

	t.Run("no reason is a 400", func(t *testing.T) {
		resp := h.do(http.MethodPost, path, map[string]any{})
		if resp.Status != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400 (%s)", resp.Status, resp.Body)
		}
	})

	t.Run("a two-character reason is a 400", func(t *testing.T) {
		resp := h.do(http.MethodPost, path, map[string]string{"reason": "ab"})
		if resp.Status != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400 (%s)", resp.Status, resp.Body)
		}
		if !strings.Contains(string(resp.APIError(t).Error.Details), "too_short") {
			t.Fatalf("details = %s", resp.APIError(t).Error.Details)
		}
	})

	// IMP-T10 (first half) — `writable` is not a field on the start call. A body
	// that sends it is a 400, not a silently ignored field.
	t.Run("IMP-T10 writable is not accepted on the start call", func(t *testing.T) {
		for _, body := range []map[string]any{
			{"reason": "ticket #482", "writable": true},
			{"reason": "ticket #482", "writable": false},
		} {
			resp := h.do(http.MethodPost, path, body)
			if resp.Status != http.StatusBadRequest {
				t.Fatalf("writable accepted on start: %d %s", resp.Status, resp.Body)
			}
			if !strings.Contains(string(resp.APIError(t).Error.Details), "unknown_field") {
				t.Fatalf("details = %s, want unknown_field", resp.APIError(t).Error.Details)
			}
		}
	})

	t.Run("a valid start yields a READ-ONLY session", func(t *testing.T) {
		resp := h.do(http.MethodPost, path,
			map[string]string{"reason": "ticket #482 — CSV import fails at row 40"})
		if resp.Status != http.StatusCreated {
			t.Fatalf("status = %d, want 201 (%s)", resp.Status, resp.Body)
		}
		var out struct {
			ID       uuid.UUID `json:"id"`
			Writable bool      `json:"writable"`
		}
		resp.JSON(t, &out)
		if out.Writable {
			t.Fatal("a session started writable")
		}
	})

	t.Run("a second live session for one admin is a 409", func(t *testing.T) {
		resp := h.do(http.MethodPost, path, map[string]string{"reason": "another ticket"})
		if resp.Status != http.StatusConflict {
			t.Fatalf("status = %d, want 409 (%s)", resp.Status, resp.Body)
		}
		if !strings.Contains(string(resp.APIError(t).Error.Details), "impersonation_active") {
			t.Fatalf("details = %s", resp.APIError(t).Error.Details)
		}
	})
}

// IMP-T02 — a write in a read-only session is 403 IMPERSONATION_READ_ONLY,
// enumerated across the mutating endpoints. And IMP-T11 — the governance
// deny-list holds for every impersonated session, writable or not.
func TestIMP_T02_ReadOnlySessionRefusesEveryWrite(t *testing.T) {
	h := newHarness(t)
	owner := h.seedAdmin(RoleOwner, "owner@ours.example")
	mutations := tenantMutations(h)
	h.signIn(owner)
	h.impersonate(owner, h.seed.A.ID, false)

	for _, m := range mutations {
		resp := h.do(m.method, m.path, m.body)
		if resp.Status != http.StatusForbidden {
			t.Errorf("%s: %s %s = %d, want 403 (%s)", m.name, m.method, m.path,
				resp.Status, resp.Body)
			continue
		}
		code := resp.APIError(t).Error.Code
		want := web.CodeImpersonationReadOnly
		if m.denied {
			want = web.CodeImpersonationForbidden
		}
		if code != want {
			t.Errorf("%s: code = %s, want %s", m.name, code, want)
		}
	}

	// Reads are exactly what the session is FOR, and they work.
	for _, path := range []string{"/v1/products", "/v1/categories", "/v1/organization", "/v1/auth/me"} {
		if resp := h.do(http.MethodGet, path, nil); resp.Status != http.StatusOK {
			t.Errorf("GET %s during a read-only session = %d, want 200 (%s)",
				path, resp.Status, resp.Body)
		}
	}
}

// IMP-T11 — the deny-list holds for a WRITABLE session too, and for an Owner.
// These are the levers by which a support session could lock the real owner out
// of their own account, so writability is not the question.
func TestIMP_T11_GovernanceDenyList(t *testing.T) {
	h := newHarness(t)
	owner := h.seedAdmin(RoleOwner, "owner@ours.example")
	mutations := tenantMutations(h)
	h.signIn(owner)
	h.impersonate(owner, h.seed.A.ID, true) // ESCALATED to writable

	t.Run("the deny-list is refused even when writable", func(t *testing.T) {
		for _, m := range mutations {
			if !m.denied {
				continue
			}
			resp := h.do(m.method, m.path, m.body)
			if resp.Status != http.StatusForbidden {
				t.Errorf("%s = %d, want 403 (%s)", m.name, resp.Status, resp.Body)
				continue
			}
			if code := resp.APIError(t).Error.Code; code != web.CodeImpersonationForbidden {
				t.Errorf("%s: code = %s, want IMPERSONATION_FORBIDDEN", m.name, code)
			}
		}
	})

	t.Run("billing is refused, reads included", func(t *testing.T) {
		resp := h.do(http.MethodGet, "/v1/billing", nil)
		if resp.Status != http.StatusForbidden ||
			resp.APIError(t).Error.Code != web.CodeImpersonationForbidden {
			t.Fatalf("GET /v1/billing = %d %s", resp.Status, resp.Body)
		}
	})

	t.Run("path tricks do not get round it", func(t *testing.T) {
		for _, path := range []string{
			"/v1//members/" + uuid.New().String(),
			"/v1/./members/" + uuid.New().String(),
			"/v1/foo/../members/" + uuid.New().String(),
			"/v1/members/../members/" + uuid.New().String(),
		} {
			resp := h.do(http.MethodDelete, path, nil)
			if resp.Status == http.StatusOK || resp.Status == http.StatusNoContent {
				t.Errorf("DELETE %s slipped past the deny-list: %d", path, resp.Status)
			}
		}
	})

	t.Run("the catalogue, which is what support is for, still works", func(t *testing.T) {
		resp := h.do(http.MethodPost, "/v1/products", map[string]any{
			"name": "Fixed By Support", "sku": "SUPPORT-FIX-1", "price": "12.34", "status": "active",
		})
		if resp.Status != http.StatusCreated {
			t.Fatalf("create in a writable session = %d, want 201 (%s)", resp.Status, resp.Body)
		}
	})
}

// IMP-T03 — the 60-minute ceiling is a DATABASE CHECK, not only a Go constant. A
// hand-crafted longer session is rejected at insert with SQLSTATE 23514.
func TestIMP_T03_SixtyMinuteCeilingIsADatabaseInvariant(t *testing.T) {
	h := newHarness(t)
	owner := h.seedAdmin(RoleOwner, "owner@ours.example")
	ctx := context.Background()

	_, err := h.db.AdminPool.Exec(ctx, `
		insert into impersonation_sessions
		    (platform_admin_id, organization_id, reason, expires_at)
		values ($1, $2, 'hand-written 61 minutes', now() + interval '61 minutes')`,
		owner.ID, h.seed.A.ID)
	if err == nil {
		t.Fatal("the database accepted a 61-minute impersonation session")
	}
	if !db.IsCheckViolation(err) {
		t.Fatalf("err = %v, want a 23514 check violation", err)
	}

	// And the reason CHECK is real too.
	_, err = h.db.AdminPool.Exec(ctx, `
		insert into impersonation_sessions
		    (platform_admin_id, organization_id, reason, expires_at)
		values ($1, $2, 'ab', now() + interval '10 minutes')`, owner.ID, h.seed.A.ID)
	if err == nil || !db.IsCheckViolation(err) {
		t.Fatalf("a two-character reason was accepted at the database: %v", err)
	}

	// A legitimate one is accepted, so the assertions above are not vacuous.
	if _, err := h.db.AdminPool.Exec(ctx, `
		insert into impersonation_sessions
		    (platform_admin_id, organization_id, reason, expires_at)
		values ($1, $2, 'legitimate', now() + interval '59 minutes')`,
		owner.ID, h.seed.A.ID); err != nil {
		t.Fatalf("a 59-minute session was rejected: %v", err)
	}
}

// IMP-T04 — an expired session stops authorizing tenant requests IMMEDIATELY.
// The resolver's lookup is evaluated per request against the database, never
// read out of the JWT.
func TestIMP_T04_ExpiredSessionStopsAuthorizing(t *testing.T) {
	h := newHarness(t)
	owner := h.seedAdmin(RoleOwner, "owner@ours.example")
	h.signIn(owner)
	h.impersonate(owner, h.seed.A.ID, false)

	if resp := h.do(http.MethodGet, "/v1/products", nil); resp.Status != http.StatusOK {
		t.Fatalf("before expiry = %d, want 200", resp.Status)
	}
	h.exec(`update impersonation_sessions set expires_at = now() - interval '1 second'
	         where platform_admin_id = $1`, owner.ID)
	if resp := h.do(http.MethodGet, "/v1/products", nil); resp.Status != http.StatusUnauthorized {
		t.Fatalf("after expiry = %d, want 401 (%s)", resp.Status, resp.Body)
	}
	// The PLATFORM session is untouched: only the tenant bridge closed.
	if resp := h.do(http.MethodGet, "/v1/admin/auth/me", nil); resp.Status != http.StatusOK {
		t.Fatalf("admin/me after impersonation expiry = %d, want 200", resp.Status)
	}
}

// IMP-T09 — ending a session stops tenant access on the very next request.
func TestIMP_T09_EndingASessionStopsTenantAccess(t *testing.T) {
	h := newHarness(t)
	owner := h.seedAdmin(RoleOwner, "owner@ours.example")
	h.signIn(owner)
	h.impersonate(owner, h.seed.A.ID, false)

	if resp := h.do(http.MethodGet, "/v1/products", nil); resp.Status != http.StatusOK {
		t.Fatalf("before end = %d", resp.Status)
	}
	if resp := h.do(http.MethodPost, "/v1/admin/impersonate/end", nil); resp.Status != http.StatusNoContent {
		t.Fatalf("end: %d %s", resp.Status, resp.Body)
	}
	if resp := h.do(http.MethodGet, "/v1/products", nil); resp.Status != http.StatusUnauthorized {
		t.Fatalf("after end = %d, want 401 (%s)", resp.Status, resp.Body)
	}
	// Ending twice is a 404, not a crash, and a new session can be started.
	if resp := h.do(http.MethodPost, "/v1/admin/impersonate/end", nil); resp.Status != http.StatusNotFound {
		t.Fatalf("second end = %d, want 404", resp.Status)
	}
	if resp := h.do(http.MethodPost, "/v1/admin/orgs/"+h.seed.B.ID.String()+"/impersonate",
		map[string]string{"reason": "a second ticket"}); resp.Status != http.StatusCreated {
		t.Fatalf("new session after end = %d, want 201 (%s)", resp.Status, resp.Body)
	}
}

// IMP-T05 / ISO-T15 — during impersonation of Org A, Org B is unreachable by
// every route. The organization id comes from the impersonation row, never from
// a path, a header or a body.
//
// The cross-tenant facts are verified AS SUPERUSER so RLS cannot be credited for
// a check the code never made.
func TestIMP_T05_ImpersonatingOrgAReachesOnlyOrgA(t *testing.T) {
	h := newHarness(t)
	owner := h.seedAdmin(RoleOwner, "owner@ours.example")
	orgBProduct := seedProduct(h, h.seed.B.ID, "ORGB-ONLY-1")
	orgBCategory := seedCategory(h, h.seed.B.ID, "orgb-only")
	h.signIn(owner)
	h.impersonate(owner, h.seed.A.ID, true)

	t.Run("Org B rows are 404, exactly as they would be for an Org A user", func(t *testing.T) {
		for _, path := range []string{
			"/v1/products/" + orgBProduct.String(),
			"/v1/categories/" + orgBCategory.String(),
		} {
			resp := h.do(http.MethodGet, path, nil)
			if resp.Status != http.StatusNotFound {
				t.Errorf("GET %s = %d, want 404 (%s)", path, resp.Status, resp.Body)
			}
		}
	})

	t.Run("Org B rows cannot be written either", func(t *testing.T) {
		resp := h.do(http.MethodPatch, "/v1/products/"+orgBProduct.String(),
			map[string]any{"name": "Hijacked"})
		if resp.Status != http.StatusNotFound {
			t.Errorf("PATCH = %d, want 404 (%s)", resp.Status, resp.Body)
		}
		// Verified as SUPERUSER: the row is untouched.
		var name string
		if err := h.db.AdminPool.QueryRow(context.Background(),
			`select name from products where id = $1`, orgBProduct).Scan(&name); err != nil {
			t.Fatalf("query: %v", err)
		}
		if name == "Hijacked" {
			t.Fatal("an impersonated write crossed a tenant boundary")
		}
	})

	t.Run("the list contains only Org A", func(t *testing.T) {
		resp := h.do(http.MethodGet, "/v1/products?limit=100", nil)
		if resp.Status != http.StatusOK {
			t.Fatalf("list: %d %s", resp.Status, resp.Body)
		}
		if strings.Contains(string(resp.Body), "ORGB-ONLY-1") {
			t.Fatal("Org B's catalogue is visible during an Org A session")
		}
	})

	t.Run("the org id cannot be overridden by a header or a body field", func(t *testing.T) {
		resp := h.doWith(http.MethodGet, "/v1/products?limit=100", nil, func(r *http.Request) {
			r.Header.Set("X-Organization-Id", h.seed.B.ID.String())
			r.Header.Set("X-Org-Id", h.seed.B.ID.String())
		})
		if strings.Contains(string(resp.Body), "ORGB-ONLY-1") {
			t.Fatal("a header changed the impersonated organization")
		}
		bad := h.do(http.MethodPost, "/v1/products", map[string]any{
			"name": "Cross Tenant", "sku": "CROSS-1", "price": "1.00", "status": "active",
			"organization_id": h.seed.B.ID.String(),
		})
		if bad.Status != http.StatusBadRequest {
			t.Fatalf("organization_id in the body = %d, want 400 (%s)", bad.Status, bad.Body)
		}
	})
}

// IMP-T06 — a write during impersonation appears in the TENANT'S OWN activity
// log with impersonated_by_admin_id and the admin email, and with user_id NULL
// so it can never be mis-attributed to a tenant user.
//
// Attribution is read from the CONTEXT, so there is no API by which a caller can
// suppress it.
func TestIMP_T06_ImpersonatedWritesAreAttributedInTheTenantsOwnLog(t *testing.T) {
	h := newHarness(t)
	owner := h.seedAdmin(RoleOwner, "owner@ours.example")
	h.signIn(owner)
	h.impersonate(owner, h.seed.A.ID, true)

	resp := h.do(http.MethodPost, "/v1/products", map[string]any{
		"name": "Support Created", "sku": "SUPPORT-1", "price": "3.21", "status": "active",
	})
	if resp.Status != http.StatusCreated {
		t.Fatalf("create: %d %s", resp.Status, resp.Body)
	}
	var created struct {
		ID uuid.UUID `json:"id"`
	}
	resp.JSON(t, &created)

	var userID *uuid.UUID
	var adminID *uuid.UUID
	var email *string
	if err := h.db.AdminPool.QueryRow(context.Background(), `
		select user_id, impersonated_by_admin_id, impersonated_by_email::text
		  from activity_logs
		 where organization_id = $1 and entity_id = $2
		 order by created_at desc limit 1`,
		h.seed.A.ID, created.ID).Scan(&userID, &adminID, &email); err != nil {
		t.Fatalf("read activity log: %v", err)
	}
	if userID != nil {
		t.Errorf("user_id = %v, want NULL during impersonation", userID)
	}
	if adminID == nil || *adminID != owner.ID {
		t.Errorf("impersonated_by_admin_id = %v, want %v", adminID, owner.ID)
	}
	if email == nil || *email != owner.Email {
		t.Errorf("impersonated_by_email = %v, want %q", email, owner.Email)
	}

	// The tenant can SEE it: it is their own log, served by their own route.
	tenantJar := h.client.Jar
	h.clearCookies()
	h.signInTenant(h.seed.A.Admin)
	act := h.do(http.MethodGet, "/v1/products/"+created.ID.String()+"/activity", nil)
	if act.Status != http.StatusOK {
		t.Fatalf("tenant activity read: %d %s", act.Status, act.Body)
	}
	h.client.Jar = tenantJar

	// A normal tenant write is NOT stamped: the columns mean what they say.
	h.clearCookies()
	h.signInTenant(h.seed.A.Admin)
	resp = h.do(http.MethodPost, "/v1/products", map[string]any{
		"name": "Tenant Created", "sku": "TENANT-1", "price": "1.00", "status": "active",
	})
	if resp.Status != http.StatusCreated {
		t.Fatalf("tenant create: %d %s", resp.Status, resp.Body)
	}
	resp.JSON(t, &created)
	if err := h.db.AdminPool.QueryRow(context.Background(), `
		select user_id, impersonated_by_admin_id
		  from activity_logs where organization_id = $1 and entity_id = $2
		 order by created_at desc limit 1`,
		h.seed.A.ID, created.ID).Scan(&userID, &adminID); err != nil {
		t.Fatalf("read: %v", err)
	}
	if userID == nil || *userID != h.seed.A.Admin.ID {
		t.Errorf("a normal write lost its user_id: %v", userID)
	}
	if adminID != nil {
		t.Errorf("a normal write was stamped with impersonated_by_admin_id %v", adminID)
	}
}

// IMP-T07 — EVERY tenant response during impersonation carries
// X-Impersonation-Session, so the banner cannot be missed. The header is set by
// middleware at the moment the identity is established, so no handler can omit
// it — including error responses.
func TestIMP_T07_EveryTenantResponseCarriesTheImpersonationHeader(t *testing.T) {
	h := newHarness(t)
	owner := h.seedAdmin(RoleOwner, "owner@ours.example")
	h.signIn(owner)
	impID := h.impersonate(owner, h.seed.A.ID, false)

	probes := []struct{ method, path string }{
		{http.MethodGet, "/v1/auth/me"},
		{http.MethodGet, "/v1/products"},
		{http.MethodGet, "/v1/categories"},
		{http.MethodGet, "/v1/organization"},
		{http.MethodGet, "/v1/products/" + uuid.New().String()}, // a 404
		{http.MethodPost, "/v1/products"},                       // a 403 (read-only)
	}
	for _, p := range probes {
		resp := h.do(p.method, p.path, nil)
		if got := resp.Headers.Get(web.HeaderImpersonation); got != impID.String() {
			t.Errorf("%s %s (status %d): header = %q, want %q",
				p.method, p.path, resp.Status, got, impID)
		}
	}

	// A NORMAL tenant request carries no such header.
	h.clearCookies()
	h.signInTenant(h.seed.A.Admin)
	if got := h.do(http.MethodGet, "/v1/products", nil).Headers.Get(web.HeaderImpersonation); got != "" {
		t.Errorf("a normal tenant response carried %s = %q", web.HeaderImpersonation, got)
	}
}

// IMP-T08 / IMP-T10 — escalation is a SEPARATE act with its own reason, its own
// audit entry and its own columns, and it is OWNER ONLY.
func TestIMP_T08_EscalationIsSeparatelyAuditedAndOwnerOnly(t *testing.T) {
	h := newHarness(t)
	owner := h.seedAdmin(RoleOwner, "owner@ours.example")
	support := h.seedAdmin(RoleSupport, "support@ours.example")

	t.Run("IMP-T10 support cannot escalate", func(t *testing.T) {
		h.signIn(support)
		h.impersonate(support, h.seed.A.ID, false)
		resp := h.do(http.MethodPost, "/v1/admin/impersonate/escalate",
			map[string]string{"reason": "please let me write"})
		if resp.Status != http.StatusForbidden {
			t.Fatalf("status = %d, want 403 (%s)", resp.Status, resp.Body)
		}
		// And the session is still read-only, in the database.
		var writable bool
		if err := h.db.AdminPool.QueryRow(context.Background(),
			`select writable from impersonation_sessions
			  where platform_admin_id = $1 and ended_at is null`, support.ID).Scan(&writable); err != nil {
			t.Fatalf("query: %v", err)
		}
		if writable {
			t.Fatal("a refused escalation still flipped writable")
		}
	})

	t.Run("IMP-T08 start and escalate are audited separately", func(t *testing.T) {
		h.clearCookies()
		h.signIn(owner)
		h.impersonate(owner, h.seed.A.ID, false)
		if got := h.auditRows(ActionImpersonateEsc); got != 0 {
			t.Fatalf("escalate entries before escalating = %d", got)
		}
		resp := h.do(http.MethodPost, "/v1/admin/impersonate/escalate",
			map[string]string{"reason": "tenant asked us to fix the SKU"})
		if resp.Status != http.StatusOK {
			t.Fatalf("escalate: %d %s", resp.Status, resp.Body)
		}
		if got := h.auditRows(ActionImpersonateStart); got < 2 {
			t.Errorf("impersonation.start entries = %d, want at least 2", got)
		}
		if got := h.auditRows(ActionImpersonateEsc); got != 1 {
			t.Errorf("impersonation.escalate entries = %d, want 1", got)
		}
		// The escalation has its own reason and its own columns.
		var escalatedAt *string
		var reason *string
		if err := h.db.AdminPool.QueryRow(context.Background(), `
			select escalated_at::text, escalation_reason from impersonation_sessions
			 where platform_admin_id = $1 and ended_at is null`, owner.ID).
			Scan(&escalatedAt, &reason); err != nil {
			t.Fatalf("query: %v", err)
		}
		if escalatedAt == nil || reason == nil || *reason != "tenant asked us to fix the SKU" {
			t.Fatalf("escalated_at = %v, escalation_reason = %v", escalatedAt, reason)
		}
	})

	t.Run("escalating twice is a 409", func(t *testing.T) {
		resp := h.do(http.MethodPost, "/v1/admin/impersonate/escalate",
			map[string]string{"reason": "again"})
		if resp.Status != http.StatusConflict {
			t.Fatalf("status = %d, want 409 (%s)", resp.Status, resp.Body)
		}
		if !strings.Contains(string(resp.APIError(t).Error.Details), "already_writable") {
			t.Fatalf("details = %s", resp.APIError(t).Error.Details)
		}
	})

	t.Run("end is audited too", func(t *testing.T) {
		if resp := h.do(http.MethodPost, "/v1/admin/impersonate/end", nil); resp.Status != http.StatusNoContent {
			t.Fatalf("end: %d %s", resp.Status, resp.Body)
		}
		if got := h.auditRows(ActionImpersonateEnd); got != 1 {
			t.Errorf("impersonation.end entries = %d, want 1", got)
		}
	})
}

// A NORMAL tenant request must be completely unaffected by the web.Tenant change
// that makes impersonation work. The role still comes from resolve_membership, a
// revoked membership still 401s on the very next request, and RBAC is unchanged.
func TestNormalTenantRequestsAreUnaffectedByTheImpersonationChange(t *testing.T) {
	h := newHarness(t)

	t.Run("roles still come from memberships", func(t *testing.T) {
		h.clearCookies()
		h.signInTenant(h.seed.A.Viewer)
		// A viewer may read.
		if resp := h.do(http.MethodGet, "/v1/products", nil); resp.Status != http.StatusOK {
			t.Fatalf("viewer read = %d, want 200", resp.Status)
		}
		// A viewer may not write, and gets FORBIDDEN with required_roles — not
		// the impersonation code, and not admin rights.
		resp := h.do(http.MethodPost, "/v1/products", map[string]any{
			"name": "Nope", "sku": "NOPE-1", "price": "1.00", "status": "active"})
		if resp.Status != http.StatusForbidden {
			t.Fatalf("viewer write = %d, want 403 (%s)", resp.Status, resp.Body)
		}
		if code := resp.APIError(t).Error.Code; code != web.CodeForbidden {
			t.Fatalf("code = %s, want FORBIDDEN", code)
		}
		if !strings.Contains(string(resp.APIError(t).Error.Details), "required_roles") {
			t.Fatalf("details = %s", resp.APIError(t).Error.Details)
		}
	})

	t.Run("a revoked membership 401s on the next request", func(t *testing.T) {
		h.clearCookies()
		h.signInTenant(h.seed.A.Manager)
		if resp := h.do(http.MethodGet, "/v1/products", nil); resp.Status != http.StatusOK {
			t.Fatalf("before removal = %d", resp.Status)
		}
		h.exec(`delete from memberships where organization_id = $1 and user_id = $2`,
			h.seed.A.ID, h.seed.A.Manager.ID)
		if resp := h.do(http.MethodGet, "/v1/products", nil); resp.Status != http.StatusUnauthorized {
			t.Fatalf("after removal = %d, want 401 (%s)", resp.Status, resp.Body)
		}
	})

	t.Run("no membership row is ever created for an admin", func(t *testing.T) {
		owner := h.seedAdmin(RoleOwner, "owner@ours.example")
		h.clearCookies()
		h.signIn(owner)
		h.impersonate(owner, h.seed.A.ID, true)
		h.do(http.MethodPost, "/v1/products", map[string]any{
			"name": "X", "sku": "MEMBERSHIP-PROBE", "price": "1.00", "status": "active"})

		var n int
		if err := h.db.AdminPool.QueryRow(context.Background(),
			`select count(*) from memberships where user_id = $1`, owner.ID).Scan(&n); err != nil {
			t.Fatalf("query: %v", err)
		}
		if n != 0 {
			t.Fatalf("%d membership rows exist for a platform admin", n)
		}
		// And the tenant's own team list does not grow. Org B is untouched by
		// the sibling subtests, so its count is a stable baseline.
		var members int
		if err := h.db.AdminPool.QueryRow(context.Background(),
			`select count(*) from memberships where organization_id = $1`, h.seed.B.ID).
			Scan(&members); err != nil {
			t.Fatalf("query: %v", err)
		}
		if members != 3 {
			t.Fatalf("Org B has %d members, want the original 3", members)
		}
	})
}

// The read-only guard is enforced by POSTGRES, not by Go. A handler that never
// heard of suspension still cannot write.
func TestReadOnlyGuardIsEnforcedByTheDatabase(t *testing.T) {
	h := newHarness(t)
	ctx := db.WithGuards(context.Background(), db.Guards{
		ReadOnly: true, Cause: db.ErrOrgSuspended,
	})
	_, err := db.WithTenantTxAs(ctx, h.db.Pool, h.seed.A.ID, h.seed.A.Admin.ID,
		func(tx pgx.Tx) (int, error) {
			_, err := tx.Exec(ctx, `insert into categories
				(organization_id, name, slug, depth, sort_order)
				values ((select app_current_org()), 'Sneaky', 'sneaky', 0, 0)`)
			return 0, err
		})
	if err == nil {
		t.Fatal("a write succeeded inside a read-only transaction")
	}
	if !strings.Contains(err.Error(), "suspended") {
		t.Fatalf("err = %v, want the ErrOrgSuspended sentinel", err)
	}

	// set_config is not a write and still works, so tenancy itself is unaffected.
	got, err := db.WithTenantTxAs(ctx, h.db.Pool, h.seed.A.ID, h.seed.A.Admin.ID,
		func(tx pgx.Tx) (int, error) {
			var n int
			return n, tx.QueryRow(ctx, `select count(*) from products`).Scan(&n)
		})
	if err != nil {
		t.Fatalf("a read inside a read-only transaction failed: %v", err)
	}
	_ = got
}
