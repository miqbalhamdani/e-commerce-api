package platform

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/escape/e-commerce-api/web"
)

// tenantMutation is one row of the MUTATING ENDPOINT TABLE. PLAT-T08 and IMP-T02
// are enumerated over it rather than spot-checked: that is what proves the guard
// is a single chokepoint and not N copies of a check.
//
// denied marks the governance deny-list (SU-41b): members, invitations,
// organization settings, plan and session revocation.
type tenantMutation struct {
	name   string
	method string
	path   string
	body   any
	denied bool
}

func tenantMutations(h *harness) []tenantMutation {
	productID := seedProduct(h, h.seed.A.ID, "MUT-1")
	categoryID := seedCategory(h, h.seed.A.ID, "mut-1")
	memberID := membershipID(h, h.seed.A.ID, h.seed.A.Viewer.ID)
	return []tenantMutation{
		{name: "create product", method: http.MethodPost, path: "/v1/products",
			body: map[string]any{"name": "Guarded", "sku": "GUARD-1", "price": "9.99", "status": "active"}},
		{name: "update product", method: http.MethodPatch, path: "/v1/products/" + productID.String(),
			body: map[string]any{"name": "Renamed"}},
		{name: "delete product", method: http.MethodDelete, path: "/v1/products/" + productID.String()},
		{name: "duplicate product", method: http.MethodPost,
			path: "/v1/products/" + productID.String() + "/duplicate"},
		{name: "bulk product", method: http.MethodPost, path: "/v1/products/bulk",
			body: map[string]any{"action": "archive", "product_ids": []string{productID.String()}}},
		{name: "create category", method: http.MethodPost, path: "/v1/categories",
			body: map[string]any{"name": "Guarded Cat"}},
		{name: "update category", method: http.MethodPatch, path: "/v1/categories/" + categoryID.String(),
			body: map[string]any{"name": "Renamed Cat"}},
		{name: "delete category", method: http.MethodDelete, path: "/v1/categories/" + categoryID.String()},

		// The governance deny-list.
		{name: "update organization", method: http.MethodPatch, path: "/v1/organization",
			body: map[string]any{"name": "Renamed Org"}, denied: true},
		{name: "change member role", method: http.MethodPatch, path: "/v1/members/" + memberID.String(),
			body: map[string]any{"role": "admin"}, denied: true},
		{name: "remove member", method: http.MethodDelete, path: "/v1/members/" + memberID.String(),
			denied: true},
		{name: "invite member", method: http.MethodPost, path: "/v1/invitations",
			body: map[string]any{"email": "new@example.test", "role": "viewer"}, denied: true},
		{name: "revoke invitation", method: http.MethodDelete,
			path: "/v1/invitations/" + uuid.New().String(), denied: true},
		// Plan and payment state: under the `manual` provider the only billing
		// route registered at all is GET /billing, so the deny-list's billing
		// half is asserted by TestIMP_T11_GovernanceDenyList rather than here —
		// suspension blocks WRITES, and there is no billing write to block.
		{name: "logout (session revocation)", method: http.MethodPost, path: "/v1/auth/logout",
			denied: true},
	}
}

func seedProduct(h *harness, orgID uuid.UUID, sku string) uuid.UUID {
	h.t.Helper()
	var id uuid.UUID
	if err := h.db.AdminPool.QueryRow(context.Background(), `
		insert into products (organization_id, name, sku, price, status, created_by)
		values ($1, $2, $3, 5.00, 'active',
		        (select user_id from memberships where organization_id = $1 limit 1))
		returning id`, orgID, "Seeded "+sku, sku).Scan(&id); err != nil {
		h.t.Fatalf("seedProduct: %v", err)
	}
	return id
}

func seedCategory(h *harness, orgID uuid.UUID, slug string) uuid.UUID {
	h.t.Helper()
	var id uuid.UUID
	if err := h.db.AdminPool.QueryRow(context.Background(), `
		insert into categories (organization_id, name, slug, depth, sort_order)
		values ($1, $2, $3, 0, 99) returning id`, orgID, "Seeded "+slug, slug).Scan(&id); err != nil {
		h.t.Fatalf("seedCategory: %v", err)
	}
	return id
}

func membershipID(h *harness, orgID, userID uuid.UUID) uuid.UUID {
	h.t.Helper()
	var id uuid.UUID
	if err := h.db.AdminPool.QueryRow(context.Background(),
		`select id from memberships where organization_id = $1 and user_id = $2`,
		orgID, userID).Scan(&id); err != nil {
		h.t.Fatalf("membershipID: %v", err)
	}
	return id
}

// PLAT-T08 — suspension blocks EVERY mutation with 403 ORG_SUSPENDED while every
// read keeps working. Enumerated over the mutating endpoint table.
func TestPLAT_T08_SuspensionBlocksEveryMutationAndNoReads(t *testing.T) {
	h := newHarness(t)
	owner := h.seedAdmin(RoleOwner, "owner@ours.example")
	mutations := tenantMutations(h)

	h.signIn(owner)
	resp := h.do(http.MethodPost, "/v1/admin/orgs/"+h.seed.A.ID.String()+"/suspend",
		map[string]string{"reason": "Non-response to abuse report #77"})
	if resp.Status != http.StatusOK {
		t.Fatalf("suspend: %d %s", resp.Status, resp.Body)
	}

	h.clearCookies()
	h.signInTenant(h.seed.A.Admin)

	t.Run("every mutation is 403 ORG_SUSPENDED", func(t *testing.T) {
		for _, m := range mutations {
			resp := h.do(m.method, m.path, m.body)
			if resp.Status != http.StatusForbidden {
				t.Errorf("%s: %s %s = %d, want 403 (%s)", m.name, m.method, m.path,
					resp.Status, resp.Body)
				continue
			}
			if code := resp.APIError(t).Error.Code; code != web.CodeOrgSuspended {
				t.Errorf("%s: code = %s, want ORG_SUSPENDED", m.name, code)
			}
		}
	})

	t.Run("every read still works", func(t *testing.T) {
		for _, path := range []string{
			"/v1/auth/me", "/v1/products", "/v1/categories", "/v1/organization", "/v1/dashboard",
		} {
			resp := h.do(http.MethodGet, path, nil)
			if resp.Status == http.StatusForbidden {
				t.Errorf("GET %s = 403 under suspension; reads must keep working (%s)",
					path, resp.Body)
			}
		}
	})

	// PLAT-T09 — unsuspend restores full function immediately.
	t.Run("PLAT-T09 unsuspend restores writes on the next request", func(t *testing.T) {
		tenantJar := h.client.Jar
		h.clearCookies()
		h.signIn(owner)
		if resp := h.do(http.MethodPost, "/v1/admin/orgs/"+h.seed.A.ID.String()+"/unsuspend",
			map[string]string{"reason": "Resolved"}); resp.Status != http.StatusOK {
			t.Fatalf("unsuspend: %d %s", resp.Status, resp.Body)
		}
		h.client.Jar = tenantJar
		resp := h.do(http.MethodPost, "/v1/categories", map[string]any{"name": "After Unsuspend"})
		if resp.Status != http.StatusCreated {
			t.Fatalf("create after unsuspend = %d, want 201 (%s)", resp.Status, resp.Body)
		}
	})
}

// PLAT-T08b — a tenant CANNOT LIFT ITS OWN SUSPENSION, and neither can an
// impersonating admin, who runs as app_rw exactly like the tenant.
//
// Asserted at the database level as app_rw, not through the API: there is no
// endpoint to probe, so the question is whether the GRANT permits it at all.
func TestPLAT_T08b_NoTenantRoleCanLiftItsOwnSuspension(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	h.exec(`select platform_set_org_lifecycle($1, now(), 'test', null, null)`, h.seed.A.ID)

	t.Run("app_rw cannot write the lifecycle columns", func(t *testing.T) {
		_, err := h.db.Pool.Exec(ctx, `
			select set_config('app.current_org', $1, false)`, h.seed.A.ID.String())
		if err != nil {
			t.Fatalf("set tenant: %v", err)
		}
		for _, stmt := range []string{
			`update organizations set suspended_at = null`,
			`update organizations set deleted_at = null`,
			`update organizations set purge_after = null`,
			`update organizations set suspended_reason = 'nope'`,
		} {
			if _, err := h.db.Pool.Exec(ctx, stmt); err == nil {
				t.Errorf("app_rw executed %q", stmt)
			} else if !strings.Contains(err.Error(), "permission denied") {
				t.Errorf("%q: err = %v, want permission denied", stmt, err)
			}
		}
	})

	t.Run("app_rw cannot call the lifecycle function", func(t *testing.T) {
		_, err := h.db.Pool.Exec(ctx,
			`select platform_set_org_lifecycle($1, null, null, null, null)`, h.seed.A.ID)
		if err == nil {
			t.Fatal("app_rw executed platform_set_org_lifecycle")
		}
		if !strings.Contains(err.Error(), "permission denied") {
			t.Fatalf("err = %v, want permission denied", err)
		}
	})

	t.Run("the columns the tenant DOES write still work", func(t *testing.T) {
		h.clearCookies()
		h.exec(`select platform_set_org_lifecycle($1, null, null, null, null)`, h.seed.A.ID)
		h.signInTenant(h.seed.A.Admin)
		resp := h.do(http.MethodPatch, "/v1/organization", map[string]any{"name": "Renamed By Tenant"})
		if resp.Status != http.StatusOK {
			t.Fatalf("PATCH /organization = %d, want 200 — the column grant is too narrow (%s)",
				resp.Status, resp.Body)
		}
	})
}

// PLAT-T10 — a plan assignment below current usage SUCCEEDS WITH A WARNING,
// deletes nothing, and blocks only subsequent creates.
func TestPLAT_T10_DowngradeBelowUsageWarnsAndDeletesNothing(t *testing.T) {
	h := newHarness(t)
	owner := h.seedAdmin(RoleOwner, "owner@ours.example")
	h.signIn(owner)

	// Free allows 50 products; seed 60 so the downgrade is genuinely below usage.
	for i := 0; i < 60; i++ {
		seedProduct(h, h.seed.A.ID, "OVER-"+uuid.NewString()[:8])
	}
	before := countProducts(t, h, h.seed.A.ID)

	resp := h.do(http.MethodPut, "/v1/admin/orgs/"+h.seed.A.ID.String()+"/plan",
		map[string]string{"plan": "free", "reason": "Design-partner agreement ended"})
	if resp.Status != http.StatusOK {
		t.Fatalf("assign: %d %s", resp.Status, resp.Body)
	}
	var out struct {
		Plan       string `json:"plan"`
		Status     string `json:"status"`
		Provider   string `json:"provider"`
		AssignedBy string `json:"assigned_by"`
		Warnings   []struct {
			Code     string `json:"code"`
			Resource string `json:"resource"`
			Used     int    `json:"used"`
			Limit    int    `json:"limit"`
		} `json:"warnings"`
	}
	resp.JSON(t, &out)
	if out.Plan != "free" || out.Status != "active" {
		t.Fatalf("plan/status = %s/%s", out.Plan, out.Status)
	}
	if out.AssignedBy != owner.Email {
		t.Errorf("assigned_by = %q, want the admin's email", out.AssignedBy)
	}
	found := false
	for _, w := range out.Warnings {
		if w.Code == "USAGE_EXCEEDS_LIMIT" && w.Resource == "products" {
			found = true
			if w.Used <= w.Limit {
				t.Errorf("warning says used %d <= limit %d", w.Used, w.Limit)
			}
		}
	}
	if !found {
		t.Fatalf("no USAGE_EXCEEDS_LIMIT warning: %s", resp.Body)
	}
	if after := countProducts(t, h, h.seed.A.ID); after != before {
		t.Fatalf("products went from %d to %d; a downgrade must delete nothing", before, after)
	}

	// Only SUBSEQUENT creates are blocked, by the untouched 402 path.
	h.clearCookies()
	h.signInTenant(h.seed.A.Admin)
	resp = h.do(http.MethodPost, "/v1/products",
		map[string]any{"name": "One More", "sku": "ONEMORE-1", "price": "1.00", "status": "active"})
	if resp.Status != http.StatusPaymentRequired {
		t.Fatalf("create after downgrade = %d, want 402 (%s)", resp.Status, resp.Body)
	}
	// And the existing catalogue is still fully readable.
	if resp := h.do(http.MethodGet, "/v1/products?limit=100", nil); resp.Status != http.StatusOK {
		t.Fatalf("read after downgrade = %d, want 200", resp.Status)
	}
}

func countProducts(t *testing.T, h *harness, orgID uuid.UUID) int {
	t.Helper()
	var n int
	if err := h.db.AdminPool.QueryRow(context.Background(),
		`select count(*) from products where organization_id = $1`, orgID).Scan(&n); err != nil {
		t.Fatalf("countProducts: %v", err)
	}
	return n
}

// A plan code that is not in the embedded plans.json is a 400, and expires_at is
// rejected as an unknown field rather than accepted and dropped.
func TestPlanAssignmentValidation(t *testing.T) {
	h := newHarness(t)
	owner := h.seedAdmin(RoleOwner, "owner@ours.example")
	h.signIn(owner)
	path := "/v1/admin/orgs/" + h.seed.A.ID.String() + "/plan"

	t.Run("unknown plan", func(t *testing.T) {
		resp := h.do(http.MethodPut, path, map[string]string{"plan": "enterprise", "reason": "x y z"})
		if resp.Status != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400 (%s)", resp.Status, resp.Body)
		}
		if !strings.Contains(string(resp.APIError(t).Error.Details), "unsupported_value") {
			t.Fatalf("details = %s", resp.APIError(t).Error.Details)
		}
	})

	t.Run("missing reason", func(t *testing.T) {
		resp := h.do(http.MethodPut, path, map[string]string{"plan": "pro"})
		if resp.Status != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400 (%s)", resp.Status, resp.Body)
		}
	})

	t.Run("expires_at is an unknown field", func(t *testing.T) {
		resp := h.do(http.MethodPut, path,
			map[string]any{"plan": "pro", "reason": "design partner", "expires_at": nil})
		if resp.Status != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400 (%s)", resp.Status, resp.Body)
		}
		if !strings.Contains(string(resp.APIError(t).Error.Details), "unknown_field") {
			t.Fatalf("details = %s, want unknown_field", resp.APIError(t).Error.Details)
		}
	})

	t.Run("unknown organization is a 404", func(t *testing.T) {
		resp := h.do(http.MethodPut, "/v1/admin/orgs/"+uuid.New().String()+"/plan",
			map[string]string{"plan": "pro", "reason": "design partner"})
		if resp.Status != http.StatusNotFound {
			t.Fatalf("status = %d, want 404 (%s)", resp.Status, resp.Body)
		}
	})
}

// The feature-flag proxy. This feature owns no flag storage and no resolution
// logic: it owns the route, the role check, the reason and the audit entry.
func TestFeatureFlagProxy(t *testing.T) {
	h := newHarness(t)
	owner := h.seedAdmin(RoleOwner, "owner@ours.example")
	h.signIn(owner)
	base := "/v1/admin/orgs/" + h.seed.A.ID.String() + "/features"

	t.Run("the read returns every key in catalogue order", func(t *testing.T) {
		resp := h.do(http.MethodGet, base, nil)
		if resp.Status != http.StatusOK {
			t.Fatalf("list: %d %s", resp.Status, resp.Body)
		}
		var out struct {
			Data []struct {
				Key        string `json:"key"`
				Enabled    bool   `json:"enabled"`
				IsDefault  bool   `json:"is_default"`
				CanDisable bool   `json:"can_disable"`
			} `json:"data"`
		}
		resp.JSON(t, &out)
		want := []string{"brands", "variants", "featured", "marketplace_links"}
		if len(out.Data) != len(want) {
			t.Fatalf("got %d keys, want %d: %s", len(out.Data), len(want), resp.Body)
		}
		for i, k := range want {
			if out.Data[i].Key != k {
				t.Errorf("key[%d] = %s, want %s", i, out.Data[i].Key, k)
			}
		}
	})

	t.Run("an unknown key is a 404, never a 400", func(t *testing.T) {
		resp := h.do(http.MethodPatch, base+"/not-a-module",
			map[string]any{"enabled": false, "reason": "probe"})
		if resp.Status != http.StatusNotFound {
			t.Fatalf("status = %d, want 404 (%s)", resp.Status, resp.Body)
		}
	})

	t.Run("a reason is required", func(t *testing.T) {
		resp := h.do(http.MethodPatch, base+"/brands", map[string]any{"enabled": false})
		if resp.Status != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400 (%s)", resp.Status, resp.Body)
		}
	})

	t.Run("there is no force flag", func(t *testing.T) {
		// The shared fixture now seeds one variant per org, and variants is the
		// ONE module whose usage counter blocks a disable (FEAT-T05). Clear org
		// A's variant rows first: this subtest is about ?force=true being IGNORED,
		// and "ignored" is only observable against a disable that would otherwise
		// succeed — otherwise both arms are 409 and the assertion proves nothing.
		// The blocked-disable path has its own coverage in feature/ and in
		// tests/features_test.go; it is not what this subtest is for.
		if _, err := h.db.AdminPool.Exec(context.Background(),
			`delete from product_variants where organization_id = $1`, h.seed.A.ID); err != nil {
			t.Fatalf("clear seeded variants: %v", err)
		}
		for _, body := range []map[string]any{
			{"enabled": false, "reason": "GA rollback", "force": true},
			{"enabled": false, "reason": "GA rollback", "override": true},
		} {
			resp := h.do(http.MethodPatch, base+"/variants", body)
			if resp.Status != http.StatusBadRequest {
				t.Fatalf("a force-ish field was accepted: %d %s", resp.Status, resp.Body)
			}
		}
		resp := h.do(http.MethodPatch, base+"/variants?force=true",
			map[string]any{"enabled": false, "reason": "GA rollback"})
		if resp.Status != http.StatusOK {
			t.Fatalf("?force=true changed the outcome: %d %s", resp.Status, resp.Body)
		}
	})

	t.Run("a toggle flips is_default and writes the tenant's own activity log", func(t *testing.T) {
		resp := h.do(http.MethodPatch, base+"/brands",
			map[string]any{"enabled": true, "reason": "GA rollout wave 2"})
		if resp.Status != http.StatusOK {
			t.Fatalf("toggle: %d %s", resp.Status, resp.Body)
		}
		var after struct {
			Key       string `json:"key"`
			Enabled   bool   `json:"enabled"`
			IsDefault bool   `json:"is_default"`
		}
		resp.JSON(t, &after)
		// Setting a value EQUAL to the default still writes a row (FEAT-T02).
		if after.IsDefault {
			t.Error("is_default did not flip to false")
		}
		var n int
		if err := h.db.AdminPool.QueryRow(context.Background(), `
			select count(*) from activity_logs
			 where organization_id = $1 and impersonated_by_admin_id = $2`,
			h.seed.A.ID, owner.ID).Scan(&n); err != nil {
			t.Fatalf("query: %v", err)
		}
		if n == 0 {
			t.Error("no tenant activity_logs row attributed to the acting admin (FEAT-T10)")
		}
	})

	t.Run("bulk caps at 200 and is not transactional across orgs", func(t *testing.T) {
		ids := make([]string, MaxBulkOrgs+1)
		for i := range ids {
			ids[i] = uuid.New().String()
		}
		resp := h.do(http.MethodPost, "/v1/admin/features/brands/bulk",
			map[string]any{"organization_ids": ids, "enabled": true, "reason": "too many"})
		if resp.Status != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400 (%s)", resp.Status, resp.Body)
		}

		resp = h.do(http.MethodPost, "/v1/admin/features/featured/bulk", map[string]any{
			"organization_ids": []string{h.seed.A.ID.String(), h.seed.B.ID.String(), uuid.New().String()},
			"enabled":          false, "reason": "GA rollout wave 2",
		})
		if resp.Status != http.StatusOK {
			t.Fatalf("bulk: %d %s", resp.Status, resp.Body)
		}
		var out struct {
			Succeeded int `json:"succeeded"`
			Failed    int `json:"failed"`
			Errors    []struct {
				OrganizationID uuid.UUID `json:"organization_id"`
				Code           string    `json:"code"`
			} `json:"errors"`
		}
		resp.JSON(t, &out)
		if out.Succeeded != 2 || out.Failed != 1 {
			t.Fatalf("succeeded/failed = %d/%d, want 2/1 (%s)", out.Succeeded, out.Failed, resp.Body)
		}
		if out.Errors[0].Code != string(web.CodeNotFound) {
			t.Errorf("error code = %s, want NOT_FOUND", out.Errors[0].Code)
		}
		// The two that succeeded really did, independently of the one that failed.
		for _, orgID := range []uuid.UUID{h.seed.A.ID, h.seed.B.ID} {
			var enabled bool
			if err := h.db.AdminPool.QueryRow(context.Background(),
				`select enabled from organization_features
				  where organization_id = $1 and feature = 'featured'`, orgID).Scan(&enabled); err != nil {
				t.Fatalf("read %s: %v", orgID, err)
			}
			if enabled {
				t.Errorf("org %s was not toggled", orgID)
			}
		}
	})
}

// Cross-tenant is 404, never 403, and a purged organization is indistinguishable
// from one that never existed.
func TestOrgLookupIsNotAnEnumerationOracle(t *testing.T) {
	h := newHarness(t)
	owner := h.seedAdmin(RoleOwner, "owner@ours.example")
	h.signIn(owner)

	unknown := h.do(http.MethodGet, "/v1/admin/orgs/"+uuid.New().String(), nil)
	if unknown.Status != http.StatusNotFound {
		t.Fatalf("unknown id = %d, want 404", unknown.Status)
	}

	h.exec(`select platform_set_org_lifecycle($1, null, null, now() - interval '31 days',
	                                          now() - interval '1 day')`, h.seed.B.ID)
	purged := h.do(http.MethodGet, "/v1/admin/orgs/"+h.seed.B.ID.String(), nil)
	if purged.Status != http.StatusNotFound {
		t.Fatalf("purged org = %d, want 404 (%s)", purged.Status, purged.Body)
	}
	if unknown.APIError(t).Error.Message != purged.APIError(t).Error.Message {
		t.Fatalf("messages differ: %q vs %q",
			unknown.APIError(t).Error.Message, purged.APIError(t).Error.Message)
	}
}

// Deletion is soft, with a 30-day retention window recorded on the row. The
// purge itself is an operator task, not a background job.
func TestOrgDeletionIsSoftWithRetention(t *testing.T) {
	h := newHarness(t)
	owner := h.seedAdmin(RoleOwner, "owner@ours.example")
	h.signIn(owner)

	resp := h.do(http.MethodDelete, "/v1/admin/orgs/"+h.seed.B.ID.String(),
		map[string]string{"reason": "Customer request #91"})
	if resp.Status != http.StatusOK {
		t.Fatalf("delete: %d %s", resp.Status, resp.Body)
	}
	var out struct {
		DeletedAt  *string `json:"deleted_at"`
		PurgeAfter *string `json:"purge_after"`
	}
	resp.JSON(t, &out)
	if out.DeletedAt == nil || out.PurgeAfter == nil {
		t.Fatalf("deleted_at/purge_after not set: %s", resp.Body)
	}

	// The rows are still there — nothing is destroyed by the API.
	var products int
	if err := h.db.AdminPool.QueryRow(context.Background(),
		`select count(*) from products where organization_id = $1`, h.seed.B.ID).Scan(&products); err != nil {
		t.Fatalf("query: %v", err)
	}
	if products == 0 {
		t.Error("a soft delete destroyed catalogue rows")
	}

	// A deleted org cannot be impersonated.
	imp := h.do(http.MethodPost, "/v1/admin/orgs/"+h.seed.B.ID.String()+"/impersonate",
		map[string]string{"reason": "should be refused"})
	if imp.Status != http.StatusConflict {
		t.Fatalf("impersonate deleted org = %d, want 409 (%s)", imp.Status, imp.Body)
	}
	if !strings.Contains(string(imp.APIError(t).Error.Details), "org_deleted") {
		t.Fatalf("details = %s", imp.APIError(t).Error.Details)
	}
}

// The list obeys the house pagination contract exactly.
func TestOrgListPagination(t *testing.T) {
	h := newHarness(t)
	owner := h.seedAdmin(RoleOwner, "owner@ours.example")
	h.signIn(owner)

	t.Run("an unsupported limit is rejected, not clamped", func(t *testing.T) {
		resp := h.do(http.MethodGet, "/v1/admin/orgs?limit=30", nil)
		if resp.Status != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400", resp.Status)
		}
		if !strings.Contains(string(resp.APIError(t).Error.Details), "unsupported_value") {
			t.Fatalf("details = %s", resp.APIError(t).Error.Details)
		}
	})

	t.Run("a page past the end is an empty data array with correct meta", func(t *testing.T) {
		resp := h.do(http.MethodGet, "/v1/admin/orgs?page=99", nil)
		if resp.Status != http.StatusOK {
			t.Fatalf("status = %d, want 200", resp.Status)
		}
		var out struct {
			Data []any `json:"data"`
			Meta struct {
				Page, Limit, Total, TotalPages int
			} `json:"meta"`
		}
		resp.JSON(t, &out)
		if out.Data == nil || len(out.Data) != 0 {
			t.Fatalf("data = %v, want []", out.Data)
		}
		if out.Meta.Page != 99 || out.Meta.Total != 2 {
			t.Fatalf("meta = %+v", out.Meta)
		}
	})

	t.Run("?q matches a member email without ever returning one", func(t *testing.T) {
		resp := h.do(http.MethodGet, "/v1/admin/orgs?q=org-b-manager@example.test", nil)
		if resp.Status != http.StatusOK {
			t.Fatalf("status = %d %s", resp.Status, resp.Body)
		}
		var out struct {
			Data []struct {
				ID uuid.UUID `json:"id"`
			} `json:"data"`
		}
		resp.JSON(t, &out)
		if len(out.Data) != 1 || out.Data[0].ID != h.seed.B.ID {
			t.Fatalf("q by member email returned %+v, want only Org B", out.Data)
		}
		if strings.Contains(string(resp.Body), "@example.test") {
			t.Fatal("the response echoed a member email")
		}
	})

	t.Run("?q is capped", func(t *testing.T) {
		resp := h.do(http.MethodGet, "/v1/admin/orgs?q="+strings.Repeat("a", MaxSearchQuery+1), nil)
		if resp.Status != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400", resp.Status)
		}
	})
}
