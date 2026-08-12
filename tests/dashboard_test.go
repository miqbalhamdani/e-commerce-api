package tests

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/escape/e-commerce-api/dashboard"
	"github.com/escape/e-commerce-api/db"
	"github.com/escape/e-commerce-api/plan"
)

// dashboard_test.go exercises GET /v1/dashboard/stats through the real
// middleware chain: Authenticate -> RateLimitUser -> CSRF -> Tenant ->
// RequireRole. There is no ReadOnlyGuard on this route by design — a past_due
// org must still be able to look at its own dashboard.
//
// The SQL is covered by dashboard/store_test.go. What is proved HERE is the
// thing that only the full stack can prove: that the counts a user sees are
// correct immediately after they change something, which is DASH-T01 and is
// the entire reason InvalidateCounts exists.

type statsBody struct {
	Totals struct {
		Products   int `json:"products"`
		Categories int `json:"categories"`
	} `json:"totals"`
	ProductsByStatus struct {
		Draft    int `json:"draft"`
		Active   int `json:"active"`
		Archived int `json:"archived"`
	} `json:"products_by_status"`
	RecentActivity []struct {
		ID            uuid.UUID `json:"id"`
		EntityType    string    `json:"entity_type"`
		EntityID      uuid.UUID `json:"entity_id"`
		EntityName    *string   `json:"entity_name"`
		EntityDeleted bool      `json:"entity_deleted"`
		Action        string    `json:"action"`
		User          *struct {
			ID       uuid.UUID `json:"id"`
			FullName string    `json:"full_name"`
		} `json:"user"`
		CreatedAt string `json:"created_at"`
	} `json:"recent_activity"`
}

func (h *harness) stats(t *testing.T) statsBody {
	t.Helper()
	resp := h.do(http.MethodGet, "/v1/dashboard/stats", nil)
	if resp.Status != http.StatusOK {
		t.Fatalf("GET /dashboard/stats: status %d body %s", resp.Status, resp.Body)
	}
	var out statsBody
	resp.JSON(t, &out)
	return out
}

// countsCacheKey is the key from the contract, written out longhand rather than
// imported. If the key builder ever changes shape, csv-import and
// team-settings — which invalidate by calling into dashboard — keep working,
// but anything reading the key directly does not, and this test says so.
func countsCacheKey(org uuid.UUID) string {
	return "cache:dash:" + org.String() + ":counts"
}

func (h *harness) cacheIsWarm(t *testing.T, org uuid.UUID) bool {
	t.Helper()
	n, err := h.rdb.Exists(context.Background(), countsCacheKey(org)).Result()
	if err != nil {
		t.Fatalf("redis exists: %v", err)
	}
	return n == 1
}

// ---------------------------------------------------------------------------
// DASH-T01 — totals and the status breakdown are correct after CRUD and bulk
// ---------------------------------------------------------------------------

func TestDASH_T01_StatsAreCorrectAfterEveryMutation(t *testing.T) {
	h := newHarness(t)
	h.signupAndVerify("Admin", "admin@acme.test", "Acme")
	org := h.orgIDOf("acme")

	t.Run("an empty catalog reports zeroes, not absent keys", func(t *testing.T) {
		got := h.stats(t)
		if got.Totals.Products != 0 || got.Totals.Categories != 0 {
			t.Errorf("totals = %+v, want zeroes", got.Totals)
		}
		if got.ProductsByStatus.Draft != 0 || got.ProductsByStatus.Active != 0 || got.ProductsByStatus.Archived != 0 {
			t.Errorf("products_by_status = %+v, want zeroes", got.ProductsByStatus)
		}
		if got.RecentActivity == nil {
			t.Error("recent_activity = null, want []")
		}
	})

	if !h.cacheIsWarm(t, org) {
		t.Fatal("setup: the first GET did not populate cache:dash:{org}:counts")
	}

	// Each step below warms the cache, mutates, and re-reads. Without
	// post-commit invalidation the re-read would serve the pre-mutation numbers
	// for up to 60 seconds and every one of these assertions would fail.
	steps := []struct {
		name         string
		mutate       func(t *testing.T)
		wantProducts int
		wantCats     int
		wantDraft    int
		wantActive   int
		wantArchived int
	}{
		{
			name:     "create a category",
			mutate:   func(t *testing.T) { h.createProductCategory(t, "Apparel") },
			wantCats: 1,
		},
		{
			name: "create three products",
			mutate: func(t *testing.T) {
				h.createProduct(t, map[string]any{"name": "One", "sku": "P-1", "price": "1.00", "status": "draft"})
				h.createProduct(t, map[string]any{"name": "Two", "sku": "P-2", "price": "2.00", "status": "active"})
				h.createProduct(t, map[string]any{"name": "Three", "sku": "P-3", "price": "3.00", "status": "active"})
			},
			wantProducts: 3, wantCats: 1, wantDraft: 1, wantActive: 2,
		},
		{
			name: "archive one by PATCH",
			mutate: func(t *testing.T) {
				id := h.productIDBySKU(t, "P-3")
				resp := h.do(http.MethodPatch, "/v1/products/"+id.String(), map[string]any{"status": "archived"})
				if resp.Status != http.StatusOK {
					t.Fatalf("patch: status %d body %s", resp.Status, resp.Body)
				}
			},
			wantProducts: 3, wantCats: 1, wantDraft: 1, wantActive: 1, wantArchived: 1,
		},
		{
			name: "duplicate one",
			mutate: func(t *testing.T) {
				id := h.productIDBySKU(t, "P-2")
				resp := h.do(http.MethodPost, "/v1/products/"+id.String()+"/duplicate", nil)
				if resp.Status != http.StatusCreated {
					t.Fatalf("duplicate: status %d body %s", resp.Status, resp.Body)
				}
			},
			// A duplicate lands as a draft.
			wantProducts: 4, wantCats: 1, wantDraft: 2, wantActive: 1, wantArchived: 1,
		},
		{
			name: "bulk set_status archives both drafts",
			mutate: func(t *testing.T) {
				ids := []string{h.productIDBySKU(t, "P-1").String(), h.productIDBySKU(t, "P-2-copy").String()}
				resp := h.do(http.MethodPost, "/v1/products/bulk", map[string]any{
					"ids": ids, "action": "set_status", "params": map[string]any{"status": "archived"},
				})
				if resp.Status != http.StatusOK {
					t.Fatalf("bulk: status %d body %s", resp.Status, resp.Body)
				}
				var out bulkResult
				resp.JSON(t, &out)
				if out.Succeeded != 2 {
					t.Fatalf("bulk succeeded = %d, want 2 (%+v)", out.Succeeded, out.Errors)
				}
			},
			wantProducts: 4, wantCats: 1, wantActive: 1, wantArchived: 3,
		},
		{
			name: "delete one",
			mutate: func(t *testing.T) {
				id := h.productIDBySKU(t, "P-1")
				if resp := h.do(http.MethodDelete, "/v1/products/"+id.String(), nil); resp.Status != http.StatusNoContent {
					t.Fatalf("delete: status %d body %s", resp.Status, resp.Body)
				}
			},
			wantProducts: 3, wantCats: 1, wantActive: 1, wantArchived: 2,
		},
		{
			name: "delete the category",
			mutate: func(t *testing.T) {
				id := h.categoryIDByName(t, "Apparel")
				if resp := h.do(http.MethodDelete, "/v1/categories/"+id.String(), nil); resp.Status != http.StatusNoContent {
					t.Fatalf("delete category: status %d body %s", resp.Status, resp.Body)
				}
			},
			wantProducts: 3, wantActive: 1, wantArchived: 2,
		},
	}

	for _, step := range steps {
		t.Run(step.name, func(t *testing.T) {
			// Warm the cache so a missing invalidation is a FAILURE and not a
			// coincidental miss.
			h.stats(t)
			if !h.cacheIsWarm(t, org) {
				t.Fatal("cache did not warm before the mutation")
			}

			step.mutate(t)

			if h.cacheIsWarm(t, org) {
				t.Error("cache:dash:{org}:counts survived the mutation; " +
					"the store did not call dashboard.InvalidateCounts after commit")
			}

			got := h.stats(t)
			if got.Totals.Products != step.wantProducts || got.Totals.Categories != step.wantCats {
				t.Errorf("totals = %+v, want products=%d categories=%d",
					got.Totals, step.wantProducts, step.wantCats)
			}
			if got.ProductsByStatus.Draft != step.wantDraft ||
				got.ProductsByStatus.Active != step.wantActive ||
				got.ProductsByStatus.Archived != step.wantArchived {
				t.Errorf("products_by_status = %+v, want draft=%d active=%d archived=%d",
					got.ProductsByStatus, step.wantDraft, step.wantActive, step.wantArchived)
			}
			// The catalog invariant, on every step.
			sum := got.ProductsByStatus.Draft + got.ProductsByStatus.Active + got.ProductsByStatus.Archived
			if sum != got.Totals.Products {
				t.Errorf("draft+active+archived = %d, totals.products = %d; "+
					"totals.products must include archived", sum, got.Totals.Products)
			}
		})
	}
}

// The counts are cached; the feed is NOT. A user who edits something and comes
// straight back must see their own action, even inside the 60s window.
func TestDashboardFeedIsNeverServedStale(t *testing.T) {
	h := newHarness(t)
	h.signupAndVerify("Admin", "admin@acme.test", "Acme")
	org := h.orgIDOf("acme")

	h.createProduct(t, map[string]any{"name": "First", "sku": "F-1", "price": "1.00"})
	before := h.stats(t)
	if !h.cacheIsWarm(t, org) {
		t.Fatal("setup: cache not warm")
	}

	// A rename moves no count, so the counts cache is deliberately NOT
	// invalidated and stays warm — which makes this the exact scenario the
	// design worried about.
	id := h.productIDBySKU(t, "F-1")
	if resp := h.do(http.MethodPatch, "/v1/products/"+id.String(),
		map[string]any{"name": "Renamed"}); resp.Status != http.StatusOK {
		t.Fatalf("patch: status %d body %s", resp.Status, resp.Body)
	}
	if !h.cacheIsWarm(t, org) {
		t.Error("a rename invalidated the counts cache; no count changed")
	}

	after := h.stats(t)
	if len(after.RecentActivity) <= len(before.RecentActivity) {
		t.Fatalf("feed did not grow after an edit: %d -> %d",
			len(before.RecentActivity), len(after.RecentActivity))
	}
	top := after.RecentActivity[0]
	if top.Action != "updated" || top.EntityID != id {
		t.Errorf("newest item = %+v, want the update just made", top)
	}
	if top.EntityName == nil || *top.EntityName != "Renamed" {
		t.Errorf("entity_name = %v, want the CURRENT name", top.EntityName)
	}
}

// ---------------------------------------------------------------------------
// DASH-T02 — org-wide, last 20, correctly attributed
// ---------------------------------------------------------------------------

func TestDASH_T02_RecentActivityIsOrgWideAndAttributed(t *testing.T) {
	h := newHarness(t)
	h.signupAndVerify("Jane Doe", "admin@acme.test", "Acme")
	jane := h.userIDOf("admin@acme.test")

	// Products AND categories, so "org-wide" means more than one entity type.
	h.createProductCategory(t, "Apparel")
	for i := 0; i < 25; i++ {
		h.createProduct(t, map[string]any{
			"name": fmt.Sprintf("P%d", i), "sku": fmt.Sprintf("SKU-%d", i), "price": "1.00",
		})
	}

	got := h.stats(t)

	t.Run("fenced at twenty, newest first", func(t *testing.T) {
		if len(got.RecentActivity) != 20 {
			t.Fatalf("recent_activity = %d items, want 20", len(got.RecentActivity))
		}
		for i := 1; i < len(got.RecentActivity); i++ {
			if got.RecentActivity[i-1].CreatedAt < got.RecentActivity[i].CreatedAt {
				t.Fatalf("item %d is older than item %d; the feed is not newest-first", i-1, i)
			}
		}
	})

	t.Run("every item is attributed to the acting user", func(t *testing.T) {
		for i, it := range got.RecentActivity {
			if it.User == nil {
				t.Fatalf("item %d has no user; every action here was taken by Jane", i)
			}
			if it.User.ID != jane {
				t.Errorf("item %d user.id = %s, want %s", i, it.User.ID, jane)
			}
			if it.User.FullName != "Jane Doe" {
				t.Errorf("item %d user.full_name = %q", i, it.User.FullName)
			}
		}
	})

	t.Run("no email is ever on the wire", func(t *testing.T) {
		resp := h.do(http.MethodGet, "/v1/dashboard/stats", nil)
		if bytes.Contains(resp.Body, []byte("admin@acme.test")) {
			t.Errorf("the response contains the actor's email:\n%s", resp.Body)
		}
		if bytes.Contains(resp.Body, []byte(`"email"`)) {
			t.Errorf("the response has an email field:\n%s", resp.Body)
		}
	})

	t.Run("a live entity carries its name and is not deleted", func(t *testing.T) {
		var seen bool
		for _, it := range got.RecentActivity {
			if it.EntityType != "product" {
				continue
			}
			seen = true
			if it.EntityName == nil {
				t.Errorf("live product %s has a null name", it.EntityID)
			}
			if it.EntityDeleted {
				t.Errorf("live product %s is flagged deleted", it.EntityID)
			}
		}
		if !seen {
			t.Fatal("no product entries in the feed")
		}
	})
}

// The entity_deleted path end to end: a hard-deleted product keeps its name
// (recovered from diff.name.old) AND is flagged, so the UI renders muted text
// with a "(deleted)" suffix instead of a link that 404s.
func TestDashboardEntityDeletedPath(t *testing.T) {
	h := newHarness(t)
	h.signupAndVerify("Admin", "admin@acme.test", "Acme")

	p := h.createProduct(t, map[string]any{"name": "Discontinued Mug", "sku": "MUG-1", "price": "5.00"})
	if resp := h.do(http.MethodDelete, "/v1/products/"+p.ID.String(), nil); resp.Status != http.StatusNoContent {
		t.Fatalf("delete: status %d body %s", resp.Status, resp.Body)
	}

	got := h.stats(t)
	var found bool
	for _, it := range got.RecentActivity {
		if it.EntityID != p.ID || it.Action != "deleted" {
			continue
		}
		found = true
		if it.EntityName == nil || *it.EntityName != "Discontinued Mug" {
			t.Errorf("entity_name = %v, want the name recovered from diff.name.old", it.EntityName)
		}
		if !it.EntityDeleted {
			t.Error("entity_deleted = false for a hard-deleted product")
		}
	}
	if !found {
		t.Fatal("the deleted entry is missing from the feed")
	}

	// The `created` entry for the same, now-absent product must also be
	// flagged. It kept no name, so it is the null-name/deleted case.
	for _, it := range got.RecentActivity {
		if it.EntityID == p.ID && it.Action == "created" {
			if !it.EntityDeleted {
				t.Error("the created entry for a since-deleted product is not flagged")
			}
			if it.EntityName != nil {
				t.Errorf("entity_name = %q; a created entry keeps no name to recover", *it.EntityName)
			}
		}
	}
}

// ---------------------------------------------------------------------------
// Authz
// ---------------------------------------------------------------------------

func TestDashboardAuthz(t *testing.T) {
	h := newHarness(t)
	h.signupAndVerify("Admin", "admin@acme.test", "Acme")

	t.Run("viewer can read", func(t *testing.T) {
		h.exec(`update memberships set role = 'viewer' where user_id = $1`, h.userIDOf("admin@acme.test"))
		t.Cleanup(func() {
			h.exec(`update memberships set role = 'admin' where user_id = $1`, h.userIDOf("admin@acme.test"))
		})
		if resp := h.do(http.MethodGet, "/v1/dashboard/stats", nil); resp.Status != http.StatusOK {
			t.Fatalf("viewer: status %d body %s", resp.Status, resp.Body)
		}
	})

	t.Run("a past_due org can still see its dashboard", func(t *testing.T) {
		// No ReadOnlyGuard on this route: billing state must not blind a tenant
		// to its own catalog.
		h.exec(`update subscriptions set status = 'past_due',
		        past_due_since = now() - interval '30 days' where organization_id = $1`, h.orgIDOf("acme"))
		t.Cleanup(func() {
			h.exec(`update subscriptions set status = 'active', past_due_since = null
			        where organization_id = $1`, h.orgIDOf("acme"))
		})
		if resp := h.do(http.MethodGet, "/v1/dashboard/stats", nil); resp.Status != http.StatusOK {
			t.Fatalf("past_due: status %d body %s", resp.Status, resp.Body)
		}
	})

	t.Run("unauthenticated is 401", func(t *testing.T) {
		h.clearCookies()
		resp := h.do(http.MethodGet, "/v1/dashboard/stats", nil)
		if resp.Status != http.StatusUnauthorized {
			t.Fatalf("status %d body %s", resp.Status, resp.Body)
		}
	})
}

// The endpoint takes no parameters, so no input can make it 400.
func TestDashboardIgnoresUnknownQueryStrings(t *testing.T) {
	h := newHarness(t)
	h.signupAndVerify("Admin", "admin@acme.test", "Acme")

	for _, q := range []string{"?limit=abc", "?page=-1", "?organization_id=" + uuid.New().String(), "?limit=999999"} {
		t.Run(q, func(t *testing.T) {
			resp := h.do(http.MethodGet, "/v1/dashboard/stats"+q, nil)
			if resp.Status != http.StatusOK {
				t.Fatalf("status %d body %s; this endpoint can never 400", resp.Status, resp.Body)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// The counts guard — one screen must never show two different product numbers
// ---------------------------------------------------------------------------

// TestCatalogCountsMatchPlanUsage is the guard that keeps the catalog measure
// and the quota measure reconciled.
//
// plan.Usage is the single authority on quota and products has registered
// archived-excluded semantics (product/model.go). The dashboard exposes the
// by-status split precisely so that quota number stays derivable from the same
// response: quota_products == draft + active. If products ever changes its
// registered query, this test fails loudly rather than letting billing's usage
// bar and the dashboard's stat card disagree on the same screen.
//
// Categories and users need no derivation: the catalog total and the quota
// count are the same count(*).
func TestCatalogCountsMatchPlanUsage(t *testing.T) {
	h := newHarness(t)
	h.signupAndVerify("Admin", "admin@acme.test", "Acme")
	org := h.orgIDOf("acme")
	user := h.userIDOf("admin@acme.test")
	ctx := context.Background()

	h.createProductCategory(t, "Apparel")
	h.createProductCategory(t, "Footwear")
	h.createProduct(t, map[string]any{"name": "D1", "sku": "D-1", "price": "1.00", "status": "draft"})
	h.createProduct(t, map[string]any{"name": "D2", "sku": "D-2", "price": "1.00", "status": "draft"})
	h.createProduct(t, map[string]any{"name": "A1", "sku": "A-1", "price": "1.00", "status": "active"})
	h.createProduct(t, map[string]any{"name": "Z1", "sku": "Z-1", "price": "1.00", "status": "archived"})
	h.createProduct(t, map[string]any{"name": "Z2", "sku": "Z-2", "price": "1.00", "status": "archived"})

	type pair struct {
		counts dashboard.Counts
		usage  map[plan.Resource]plan.UsageEntry
	}
	got, err := db.WithTenantTxAs(ctx, h.db.Pool, org, user, func(tx pgx.Tx) (pair, error) {
		c, err := dashboard.CountCatalog(ctx, tx)
		if err != nil {
			return pair{}, err
		}
		u, err := plan.Usage(ctx, tx)
		if err != nil {
			return pair{}, err
		}
		return pair{counts: c, usage: u}, nil
	})
	if err != nil {
		t.Fatalf("count: %v", err)
	}

	t.Run("products: quota == draft + active", func(t *testing.T) {
		derived := got.counts.ByStatus["draft"] + got.counts.ByStatus["active"]
		if derived != got.usage[plan.ResourceProducts].Used {
			t.Fatalf("draft+active = %d, plan.Usage products.used = %d.\n"+
				"The registered quota query and this endpoint's by-status split have diverged; "+
				"the dashboard and billing would show two different product counts.",
				derived, got.usage[plan.ResourceProducts].Used)
		}
	})

	t.Run("products: the catalog total is deliberately larger", func(t *testing.T) {
		if got.counts.Products <= got.usage[plan.ResourceProducts].Used {
			t.Fatalf("totals.products = %d, quota used = %d; the catalog measure must "+
				"include the archived rows the quota measure excludes",
				got.counts.Products, got.usage[plan.ResourceProducts].Used)
		}
		if got.counts.Products != got.usage[plan.ResourceProducts].Used+got.counts.ByStatus["archived"] {
			t.Errorf("totals.products (%d) != quota used (%d) + archived (%d)",
				got.counts.Products, got.usage[plan.ResourceProducts].Used, got.counts.ByStatus["archived"])
		}
	})

	t.Run("categories and users: same number, no derivation", func(t *testing.T) {
		if got.counts.Categories != got.usage[plan.ResourceCategories].Used {
			t.Errorf("categories: catalog %d, quota %d",
				got.counts.Categories, got.usage[plan.ResourceCategories].Used)
		}
		if got.counts.Users != got.usage[plan.ResourceUsers].Used {
			t.Errorf("users: catalog %d, quota %d", got.counts.Users, got.usage[plan.ResourceUsers].Used)
		}
	})
}

// ---------------------------------------------------------------------------
// Tenant isolation on the aggregates
// ---------------------------------------------------------------------------

// A count must never include another org's rows, and one org's cache entry must
// never be reachable by another. Both orgs are populated, so a passing
// assertion proves scoping rather than an empty neighbour.
func TestDashboardAggregatesNeverCrossTenants(t *testing.T) {
	h := newHarness(t)

	h.signupAndVerify("A Admin", "a@acme.test", "Acme")
	acme := h.orgIDOf("acme")
	h.createProductCategory(t, "A cat")
	h.createProduct(t, map[string]any{"name": "A1", "sku": "A-1", "price": "1.00", "status": "active"})
	h.createProduct(t, map[string]any{"name": "A2", "sku": "A-2", "price": "1.00", "status": "draft"})
	acmeStats := h.stats(t)

	h.clearCookies()
	h.signupAndVerify("B Admin", "b@globex.test", "Globex")
	globex := h.orgIDOf("globex")
	for i := 0; i < 7; i++ {
		h.createProduct(t, map[string]any{
			"name": fmt.Sprintf("B%d", i), "sku": fmt.Sprintf("B-%d", i), "price": "1.00", "status": "active",
		})
	}
	globexStats := h.stats(t)

	if globexStats.Totals.Products != 7 || globexStats.Totals.Categories != 0 {
		t.Errorf("globex totals = %+v, want products=7 categories=0", globexStats.Totals)
	}
	for _, it := range globexStats.RecentActivity {
		if it.EntityName != nil && (*it.EntityName == "A1" || *it.EntityName == "A2" || *it.EntityName == "A cat") {
			t.Errorf("globex's feed names an Acme entity: %q", *it.EntityName)
		}
	}

	// Acme's numbers are unchanged by everything Globex just did.
	h.clearCookies()
	if resp := h.login("a@acme.test"); resp.Status != http.StatusOK {
		t.Fatalf("re-login: status %d body %s", resp.Status, resp.Body)
	}
	again := h.stats(t)
	if again.Totals != acmeStats.Totals {
		t.Errorf("acme totals changed after Globex wrote rows: %+v -> %+v", acmeStats.Totals, again.Totals)
	}
	if again.Totals.Products != 2 || again.Totals.Categories != 1 {
		t.Errorf("acme totals = %+v, want products=2 categories=1", again.Totals)
	}

	// Two distinct cache entries, and neither org can address the other's.
	ctx := context.Background()
	for name, key := range map[string]string{"acme": countsCacheKey(acme), "globex": countsCacheKey(globex)} {
		n, err := h.rdb.Exists(ctx, key).Result()
		if err != nil {
			t.Fatalf("redis exists %s: %v", name, err)
		}
		if n != 1 {
			t.Errorf("%s has no cache entry at its own key", name)
		}
	}
	if countsCacheKey(acme) == countsCacheKey(globex) {
		t.Fatal("both orgs share one cache key")
	}

	// Invalidating one org must not touch the other.
	if err := dashboard.InvalidateCounts(ctx, acme); err != nil {
		t.Fatalf("invalidate acme: %v", err)
	}
	if n, _ := h.rdb.Exists(ctx, countsCacheKey(globex)).Result(); n != 1 {
		t.Error("invalidating acme dropped globex's counts")
	}
	if n, _ := h.rdb.Exists(ctx, countsCacheKey(acme)).Result(); n != 0 {
		t.Error("invalidating acme did not drop acme's counts")
	}
}

// ---------------------------------------------------------------------------
// helpers
// ---------------------------------------------------------------------------

func (h *harness) productIDBySKU(t *testing.T, sku string) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	if err := h.db.AdminPool.QueryRow(context.Background(),
		`select id from products where sku = $1::citext`, sku).Scan(&id); err != nil {
		t.Fatalf("productIDBySKU(%s): %v", sku, err)
	}
	return id
}

func (h *harness) categoryIDByName(t *testing.T, name string) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	if err := h.db.AdminPool.QueryRow(context.Background(),
		`select id from categories where name = $1`, name).Scan(&id); err != nil {
		t.Fatalf("categoryIDByName(%s): %v", name, err)
	}
	return id
}
