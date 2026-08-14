package platform

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/escape/e-commerce-api/web"
)

// adminRoute is one row of the platform-admin authorization matrix
// (docs/05 §4.3). ownerOnly marks the rows where Support must get 403.
type adminRoute struct {
	method    string
	path      func(h *harness) string
	body      any
	ownerOnly bool
	// supportOK is the status Support may legitimately receive on a shared
	// route. Anything in the 2xx range, or a 4xx that is NOT 401/403, proves the
	// route was reached and authorized.
	name string
}

func adminRoutes() []adminRoute {
	orgPath := func(suffix string) func(*harness) string {
		return func(h *harness) string { return "/v1/admin/orgs/" + h.seed.A.ID.String() + suffix }
	}
	return []adminRoute{
		{name: "list orgs", method: http.MethodGet, path: func(*harness) string { return "/v1/admin/orgs" }},
		{name: "read org", method: http.MethodGet, path: orgPath("")},
		{name: "overview", method: http.MethodGet, path: func(*harness) string { return "/v1/admin/overview" }},
		{name: "read audit", method: http.MethodGet, path: func(*harness) string { return "/v1/admin/audit" }},
		{name: "read features", method: http.MethodGet, path: orgPath("/features")},
		{name: "impersonation history", method: http.MethodGet, path: orgPath("/impersonations")},
		{name: "me", method: http.MethodGet, path: func(*harness) string { return "/v1/admin/auth/me" }},

		{name: "start impersonation", method: http.MethodPost, path: orgPath("/impersonate"),
			body: map[string]string{"reason": "matrix probe"}},
		{name: "escalate impersonation", method: http.MethodPost, ownerOnly: true,
			path: func(*harness) string { return "/v1/admin/impersonate/escalate" },
			body: map[string]string{"reason": "matrix probe"}},

		{name: "assign plan", method: http.MethodPut, ownerOnly: true, path: orgPath("/plan"),
			body: map[string]string{"plan": "starter", "reason": "matrix probe"}},
		{name: "toggle feature", method: http.MethodPatch, ownerOnly: true,
			path: orgPath("/features/brands"),
			body: map[string]any{"enabled": false, "reason": "matrix probe"}},
		{name: "bulk feature", method: http.MethodPost, ownerOnly: true,
			path: func(h *harness) string { return "/v1/admin/features/brands/bulk" },
			body: map[string]any{"organization_ids": []string{}, "enabled": true, "reason": "matrix probe"}},

		{name: "suspend", method: http.MethodPost, ownerOnly: true, path: orgPath("/suspend"),
			body: map[string]string{"reason": "matrix probe"}},
		{name: "unsuspend", method: http.MethodPost, ownerOnly: true, path: orgPath("/unsuspend"),
			body: map[string]string{"reason": "matrix probe"}},
		{name: "delete org", method: http.MethodDelete, ownerOnly: true, path: orgPath(""),
			body: map[string]string{"reason": "matrix probe"}},

		{name: "list admins", method: http.MethodGet, ownerOnly: true,
			path: func(*harness) string { return "/v1/admin/admins" }},
		{name: "create admin", method: http.MethodPost, ownerOnly: true,
			path: func(*harness) string { return "/v1/admin/admins" },
			body: map[string]string{"email": "matrix@ours.example", "full_name": "Matrix", "role": "support"}},
		{name: "change admin role", method: http.MethodPatch, ownerOnly: true,
			path: func(h *harness) string { return "/v1/admin/admins/" + uuid.New().String() },
			body: map[string]string{"role": "support"}},
		{name: "disable admin", method: http.MethodPost, ownerOnly: true,
			path: func(h *harness) string { return "/v1/admin/admins/" + uuid.New().String() + "/disable" }},
		{name: "reissue enrolment", method: http.MethodPost, ownerOnly: true,
			path: func(h *harness) string { return "/v1/admin/admins/" + uuid.New().String() + "/reissue-enrolment" }},
	}
}

// The platform-admin authorization matrix (docs/05 §4.3).
//
// THE TENANT-SESSION COLUMN IS THE ONE THAT MATTERS MOST: it asserts that the
// audience claim, not the path prefix, is the boundary. A valid tenant session
// — an org Admin, the most privileged tenant role there is — must be rejected on
// EVERY /admin route.
func TestPlatformAuthorizationMatrix(t *testing.T) {
	routes := adminRoutes()

	t.Run("tenant session is 401 on every /admin route", func(t *testing.T) {
		h := newHarness(t)
		h.signInTenant(h.seed.A.Admin)
		// Sanity: the tenant session is genuinely valid on its own surface.
		if resp := h.do(http.MethodGet, "/v1/auth/me", nil); resp.Status != http.StatusOK {
			t.Fatalf("tenant session is not valid: %d %s", resp.Status, resp.Body)
		}
		for _, rt := range routes {
			resp := h.do(rt.method, rt.path(h), rt.body)
			if resp.Status != http.StatusUnauthorized {
				t.Errorf("%s %s as a tenant admin = %d, want 401 (%s)",
					rt.method, rt.path(h), resp.Status, resp.Body)
			}
		}
	})

	t.Run("a tenant token replayed as the platform cookie is 401", func(t *testing.T) {
		h := newHarness(t)
		h.signInTenant(h.seed.A.Admin)
		tenantToken := h.cookie(web.CookieAccess)
		if tenantToken == "" {
			t.Fatal("no tenant access cookie")
		}
		h.clearCookies()
		resp := h.doWith(http.MethodGet, "/v1/admin/auth/me", nil, func(r *http.Request) {
			r.AddCookie(&http.Cookie{
				Name: web.BareCookieName(web.CookiePlatformAccess), Value: tenantToken})
		})
		if resp.Status != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401 (%s)", resp.Status, resp.Body)
		}
	})

	// PLAT-T06 — Support cannot assign plans, toggle flags, suspend, delete or
	// manage admins, and cannot escalate an impersonation (IMP-T10).
	t.Run("PLAT-T06 support is 403 on every owner-only route", func(t *testing.T) {
		h := newHarness(t)
		support := h.seedAdmin(RoleSupport, "support@ours.example")
		h.signIn(support)
		for _, rt := range routes {
			if !rt.ownerOnly {
				continue
			}
			resp := h.do(rt.method, rt.path(h), rt.body)
			if resp.Status != http.StatusForbidden {
				t.Errorf("%s %s as support = %d, want 403 (%s)",
					rt.method, rt.path(h), resp.Status, resp.Body)
				continue
			}
			body := resp.APIError(t)
			if body.Error.Code != web.CodeForbidden ||
				!strings.Contains(string(body.Error.Details), `"owner"`) {
				t.Errorf("%s %s: details = %s, want required_roles [owner]",
					rt.method, rt.path(h), body.Error.Details)
			}
		}
	})

	t.Run("support reaches every shared route", func(t *testing.T) {
		h := newHarness(t)
		support := h.seedAdmin(RoleSupport, "support@ours.example")
		h.signIn(support)
		for _, rt := range routes {
			if rt.ownerOnly {
				continue
			}
			resp := h.do(rt.method, rt.path(h), rt.body)
			if resp.Status == http.StatusUnauthorized || resp.Status == http.StatusForbidden {
				t.Errorf("%s %s as support = %d, want it to be reachable (%s)",
					rt.method, rt.path(h), resp.Status, resp.Body)
			}
		}
	})

	t.Run("owner reaches every route", func(t *testing.T) {
		h := newHarness(t)
		owner := h.seedAdmin(RoleOwner, "owner@ours.example")
		h.signIn(owner)
		for _, rt := range routes {
			resp := h.do(rt.method, rt.path(h), rt.body)
			if resp.Status == http.StatusUnauthorized || resp.Status == http.StatusForbidden {
				t.Errorf("%s %s as owner = %d, want it to be reachable (%s)",
					rt.method, rt.path(h), resp.Status, resp.Body)
			}
		}
	})
}

// The MIRROR case: a platform token on a TENANT endpoint outside impersonation
// is 401. The platform identity simply does not exist over there.
func TestPlatformTokenOnTenantRoutesIsUnauthorizedOutsideImpersonation(t *testing.T) {
	h := newHarness(t)
	owner := h.seedAdmin(RoleOwner, "owner@ours.example")
	h.signIn(owner)

	for _, path := range []string{"/v1/auth/me", "/v1/products", "/v1/categories", "/v1/members"} {
		resp := h.do(http.MethodGet, path, nil)
		if resp.Status != http.StatusUnauthorized {
			t.Errorf("GET %s with only a platform cookie = %d, want 401 (%s)",
				path, resp.Status, resp.Body)
		}
	}

	// And it starts working the moment — and only for as long as — an
	// impersonation session is live.
	h.impersonate(owner, h.seed.A.ID, false)
	if resp := h.do(http.MethodGet, "/v1/products", nil); resp.Status != http.StatusOK {
		t.Fatalf("GET /v1/products during impersonation = %d, want 200 (%s)", resp.Status, resp.Body)
	}
}

// IMP-T04b — a present-but-INVALID tenant cookie is a 401, never an escalation
// into the platform fallback. Otherwise an expired tenant session would silently
// upgrade into whatever the fallback grants.
func TestIMP_T04b_InvalidTenantCookieNeverFallsThrough(t *testing.T) {
	h := newHarness(t)
	owner := h.seedAdmin(RoleOwner, "owner@ours.example")
	h.signIn(owner)
	h.impersonate(owner, h.seed.A.ID, false)

	// With the live impersonation AND a garbage tenant cookie, the tenant cookie
	// wins the ordering and the request is refused.
	resp := h.doWith(http.MethodGet, "/v1/products", nil, func(r *http.Request) {
		r.AddCookie(&http.Cookie{Name: web.BareCookieName(web.CookieAccess), Value: "not-a-jwt"})
	})
	if resp.Status != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401 (%s)", resp.Status, resp.Body)
	}
}

// PLAT-T11 / PLAT-T12 / AUD-T03 — negative tests over the ROUTE TABLE.
//
// Walking chi's table is what makes these durable: a route added later fails the
// test rather than quietly widening the surface.
func TestPlatformRouteTableIsClosed(t *testing.T) {
	h := newHarness(t)

	type route struct{ method, pattern string }
	var admin []route
	err := chi.Walk(h.srv.Config.Handler.(chi.Routes),
		func(method, pattern string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
			pattern = strings.ReplaceAll(pattern, "/*/", "/")
			if strings.Contains(pattern, "/admin") {
				admin = append(admin, route{method, pattern})
			}
			return nil
		})
	if err != nil {
		t.Fatalf("walk: %v", err)
	}
	if len(admin) == 0 {
		t.Fatal("no /admin routes found; the walk is vacuous")
	}

	// PLAT-T12 — there is no cross-tenant catalogue search endpoint, and no
	// admin-side product/category/brand editor. Not one route mentions them.
	t.Run("PLAT-T12 no catalogue surface exists under /admin", func(t *testing.T) {
		for _, r := range admin {
			for _, banned := range []string{"product", "categor", "brand", "variant", "media", "search"} {
				if strings.Contains(strings.ToLower(r.pattern), banned) {
					t.Errorf("%s %s: /admin must expose no catalogue surface (%q)",
						r.method, r.pattern, banned)
				}
			}
		}
	})

	// AUD-T03 — no method other than GET is registered under /admin/audit. There
	// is no edit route, no delete route, and no route that accepts an audit id.
	t.Run("AUD-T03 the audit log is read-only in the route table", func(t *testing.T) {
		found := false
		for _, r := range admin {
			if !strings.Contains(r.pattern, "/audit") {
				continue
			}
			found = true
			if r.method != http.MethodGet {
				t.Errorf("%s %s: only GET may exist under /admin/audit", r.method, r.pattern)
			}
			if strings.Contains(r.pattern, "{") {
				t.Errorf("%s %s: no audit route may take a path parameter", r.method, r.pattern)
			}
		}
		if !found {
			t.Fatal("no /admin/audit route found; the assertion is vacuous")
		}
	})

	// PLAT-T11 — the cross-tenant list is view-sourced. Asserted at the source:
	// the only cross-tenant SQL objects are the two reviewed views and the two
	// reviewed functions (ISO-T12 enumerates them), and the org list handler
	// reads platform_org_overview.
	t.Run("PLAT-T11 the org list exposes no catalogue rows", func(t *testing.T) {
		owner := h.seedAdmin(RoleOwner, "owner@ours.example")
		h.signIn(owner)
		// Give Org B a distinctively named product so a leak would be visible.
		h.exec(`insert into products (organization_id, name, sku, price, status, created_by)
		        values ($1, 'LEAKCANARY', 'LEAK-1', 1.00, 'active', $2)`,
			h.seed.B.ID, h.seed.B.Admin.ID)
		resp := h.do(http.MethodGet, "/v1/admin/orgs", nil)
		if resp.Status != http.StatusOK {
			t.Fatalf("list: %d %s", resp.Status, resp.Body)
		}
		body := string(resp.Body)
		for _, needle := range []string{"LEAKCANARY", "LEAK-1", "@example.test"} {
			if strings.Contains(body, needle) {
				t.Errorf("the org list leaked %q", needle)
			}
		}
	})
}

// AUD-T05 — a tenant cannot read the platform audit log by ANY route. Both
// halves are asserted: no route serves it to a tenant session, and (ISO-T13)
// app_rw holds no grant on the table.
func TestAUD_T05_TenantsCannotReadThePlatformAuditLog(t *testing.T) {
	h := newHarness(t)
	h.signInTenant(h.seed.A.Admin)

	for _, path := range []string{
		"/v1/admin/audit", "/v1/audit", "/v1/platform_audit_logs", "/v1/activity?platform=1",
	} {
		resp := h.do(http.MethodGet, path, nil)
		if resp.Status == http.StatusOK && strings.Contains(string(resp.Body), "admin_email") {
			t.Errorf("GET %s served platform audit data to a tenant session", path)
		}
	}

	// The database half. Asserted as app_rw directly, not through the API.
	_, err := h.db.Pool.Exec(context.Background(), `select count(*) from platform_audit_logs`)
	if err == nil {
		t.Fatal("app_rw could read platform_audit_logs")
	}
	if !strings.Contains(err.Error(), "permission denied") {
		t.Fatalf("err = %v, want permission denied", err)
	}
}
