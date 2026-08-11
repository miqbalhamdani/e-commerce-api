package tests

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	"github.com/google/uuid"

	"github.com/escape/e-commerce-api/web"
)

func mustUnmarshal(t *testing.T, raw json.RawMessage, dst any) {
	t.Helper()
	if err := json.Unmarshal(raw, dst); err != nil {
		t.Fatalf("decode details %s: %v", raw, err)
	}
}

// categories_test.go exercises the category routes through the real middleware
// chain: Authenticate -> RateLimitUser -> CSRF -> Tenant -> ReadOnlyGuard ->
// RequireRole. Everything here is about the HTTP contract phase 3 builds
// against; the SQL rules are covered by category/store_test.go.

type categoryBody struct {
	ID                uuid.UUID  `json:"id"`
	Name              string     `json:"name"`
	Slug              string     `json:"slug"`
	ParentID          *uuid.UUID `json:"parent_id"`
	Depth             int        `json:"depth"`
	SortOrder         int        `json:"sort_order"`
	Status            string     `json:"status"`
	Description       *string    `json:"description"`
	ImageURL          *string    `json:"image_url"`
	ProductCount      int        `json:"product_count"`
	TotalProductCount int        `json:"total_product_count"`
	Children          []struct {
		ID   uuid.UUID `json:"id"`
		Name string    `json:"name"`
	} `json:"children"`
}

func (h *harness) createCategory(t *testing.T, name string, parent *uuid.UUID) categoryBody {
	t.Helper()
	body := map[string]any{"name": name}
	if parent != nil {
		body["parent_id"] = parent.String()
	}
	resp := h.do(http.MethodPost, "/v1/categories", body)
	if resp.Status != http.StatusCreated {
		t.Fatalf("create %q: status %d body %s", name, resp.Status, resp.Body)
	}
	var out categoryBody
	resp.JSON(t, &out)
	return out
}

func TestCategoriesAPI_CRUD(t *testing.T) {
	h := newHarness(t)
	h.signupAndVerify("Admin", "admin@acme.test", "Acme")

	root := h.createCategory(t, "Apparel", nil)
	child := h.createCategory(t, "Men", &root.ID)

	t.Run("create returns the full object", func(t *testing.T) {
		if root.Slug != "apparel" || root.Depth != 0 || root.Status != "active" {
			t.Errorf("root = %+v", root)
		}
		if child.Depth != 1 || child.ParentID == nil || *child.ParentID != root.ID {
			t.Errorf("child = %+v", child)
		}
	})

	t.Run("GET /categories defaults to the tree view", func(t *testing.T) {
		resp := h.do(http.MethodGet, "/v1/categories", nil)
		if resp.Status != http.StatusOK {
			t.Fatalf("status %d body %s", resp.Status, resp.Body)
		}
		var out struct {
			Data []categoryBody `json:"data"`
		}
		resp.JSON(t, &out)
		if len(out.Data) != 1 {
			t.Fatalf("roots = %d, want 1 (children must be nested, not listed)", len(out.Data))
		}
		if len(out.Data[0].Children) != 1 || out.Data[0].Children[0].Name != "Men" {
			t.Errorf("children = %+v", out.Data[0].Children)
		}
	})

	t.Run("GET /categories?view=flat paginates and carries meta", func(t *testing.T) {
		resp := h.do(http.MethodGet, "/v1/categories?view=flat&limit=25", nil)
		if resp.Status != http.StatusOK {
			t.Fatalf("status %d body %s", resp.Status, resp.Body)
		}
		var out struct {
			Data []struct {
				categoryBody
				Path []string `json:"path"`
			} `json:"data"`
			Meta web.Meta `json:"meta"`
		}
		resp.JSON(t, &out)
		if out.Meta.Total != 2 || out.Meta.Page != 1 || out.Meta.TotalPages != 1 {
			t.Errorf("meta = %+v", out.Meta)
		}
		if len(out.Data) != 2 {
			t.Fatalf("items = %d", len(out.Data))
		}
		for _, item := range out.Data {
			if item.Name == "Men" && (len(item.Path) != 2 || item.Path[0] != "Apparel") {
				t.Errorf("path = %v, want [Apparel Men]", item.Path)
			}
		}
	})

	t.Run("an unknown view or status is 400", func(t *testing.T) {
		for _, q := range []string{"?view=graph", "?status=deleted"} {
			resp := h.do(http.MethodGet, "/v1/categories"+q, nil)
			if resp.Status != http.StatusBadRequest {
				t.Errorf("%s: status %d body %s", q, resp.Status, resp.Body)
			}
		}
	})

	t.Run("GET /categories/:id returns path and child_count", func(t *testing.T) {
		resp := h.do(http.MethodGet, "/v1/categories/"+root.ID.String(), nil)
		if resp.Status != http.StatusOK {
			t.Fatalf("status %d body %s", resp.Status, resp.Body)
		}
		var out struct {
			categoryBody
			Path       []string `json:"path"`
			ChildCount int      `json:"child_count"`
		}
		resp.JSON(t, &out)
		if out.ChildCount != 1 || len(out.Path) != 1 {
			t.Errorf("detail = %+v", out)
		}
	})

	t.Run("an unknown id is 404 NOT_FOUND", func(t *testing.T) {
		resp := h.do(http.MethodGet, "/v1/categories/"+uuid.NewString(), nil)
		if resp.Status != http.StatusNotFound {
			t.Fatalf("status %d body %s", resp.Status, resp.Body)
		}
		if got := resp.APIError(t).Error.Code; got != web.CodeNotFound {
			t.Errorf("code = %s", got)
		}
	})

	t.Run("PATCH updates and does not re-slug", func(t *testing.T) {
		resp := h.do(http.MethodPatch, "/v1/categories/"+child.ID.String(),
			map[string]any{"name": "Menswear", "description": "For men"})
		if resp.Status != http.StatusOK {
			t.Fatalf("status %d body %s", resp.Status, resp.Body)
		}
		var out categoryBody
		resp.JSON(t, &out)
		if out.Name != "Menswear" || out.Slug != "men" {
			t.Errorf("updated = %+v", out)
		}
	})

	t.Run("DELETE of an empty category is 204", func(t *testing.T) {
		leaf := h.createCategory(t, "Temporary", nil)
		resp := h.do(http.MethodDelete, "/v1/categories/"+leaf.ID.String(), nil)
		if resp.Status != http.StatusNoContent {
			t.Fatalf("status %d body %s", resp.Status, resp.Body)
		}
	})

	t.Run("DELETE with children is 409 has_children", func(t *testing.T) {
		resp := h.do(http.MethodDelete, "/v1/categories/"+root.ID.String(), nil)
		if resp.Status != http.StatusConflict {
			t.Fatalf("status %d body %s", resp.Status, resp.Body)
		}
		var details struct {
			Issue      string `json:"issue"`
			ChildCount int    `json:"child_count"`
		}
		body := resp.APIError(t)
		if body.Error.Code != web.CodeConflict {
			t.Fatalf("code = %s", body.Error.Code)
		}
		mustUnmarshal(t, body.Error.Details, &details)
		if details.Issue != "has_children" || details.ChildCount != 1 {
			t.Errorf("details = %+v", details)
		}
	})

	t.Run("a duplicate name is 409 already_exists", func(t *testing.T) {
		resp := h.do(http.MethodPost, "/v1/categories", map[string]any{"name": "Apparel"})
		if resp.Status != http.StatusConflict {
			t.Fatalf("status %d body %s", resp.Status, resp.Body)
		}
		var issues []web.FieldIssue
		mustUnmarshal(t, resp.APIError(t).Error.Details, &issues)
		if len(issues) != 1 || issues[0].Field != "name" || issues[0].Issue != "already_exists" {
			t.Errorf("details = %+v", issues)
		}
	})
}

// A client must not be able to smuggle depth, slug, sort_order or
// organization_id past the decoder (threat T6).
func TestCategoriesAPI_RejectsMassAssignment(t *testing.T) {
	h := newHarness(t)
	h.signupAndVerify("Admin", "admin@acme.test", "Acme")

	for _, field := range []string{"depth", "slug", "sort_order", "status", "organization_id", "id"} {
		t.Run(field, func(t *testing.T) {
			resp := h.do(http.MethodPost, "/v1/categories",
				map[string]any{"name": "Smuggle " + field, field: 0})
			if resp.Status != http.StatusBadRequest {
				t.Fatalf("%s was accepted: status %d body %s", field, resp.Status, resp.Body)
			}
		})
	}
}

// Depth is enforced at the boundary, not only in the UI.
func TestCategoriesAPI_DepthCap(t *testing.T) {
	h := newHarness(t)
	h.signupAndVerify("Admin", "admin@acme.test", "Acme")

	l0 := h.createCategory(t, "L0", nil)
	l1 := h.createCategory(t, "L1", &l0.ID)
	l2 := h.createCategory(t, "L2", &l1.ID)

	resp := h.do(http.MethodPost, "/v1/categories",
		map[string]any{"name": "L3", "parent_id": l2.ID.String()})
	if resp.Status != http.StatusBadRequest {
		t.Fatalf("status %d body %s", resp.Status, resp.Body)
	}
	body := resp.APIError(t)
	if body.Error.Code != web.CodeValidation {
		t.Fatalf("code = %s", body.Error.Code)
	}
	var issues []web.FieldIssue
	mustUnmarshal(t, body.Error.Details, &issues)
	if len(issues) != 1 || issues[0].Field != "parent_id" || issues[0].Issue != "max_depth_exceeded" {
		t.Errorf("details = %+v", issues)
	}
}

// `reorder` is a literal segment and must never be parsed as an id.
func TestCategoriesAPI_Reorder(t *testing.T) {
	h := newHarness(t)
	h.signupAndVerify("Admin", "admin@acme.test", "Acme")

	a := h.createCategory(t, "A", nil)
	b := h.createCategory(t, "B", nil)
	c := h.createCategory(t, "C", nil)

	resp := h.do(http.MethodPut, "/v1/categories/reorder", map[string]any{
		"parent_id":   nil,
		"ordered_ids": []string{c.ID.String(), b.ID.String(), a.ID.String()},
	})
	if resp.Status != http.StatusOK {
		t.Fatalf("status %d body %s", resp.Status, resp.Body)
	}
	var out struct {
		Updated int `json:"updated"`
	}
	resp.JSON(t, &out)
	if out.Updated != 3 {
		t.Fatalf("updated = %d, want 3", out.Updated)
	}

	list := h.do(http.MethodGet, "/v1/categories", nil)
	var tree struct {
		Data []categoryBody `json:"data"`
	}
	list.JSON(t, &tree)
	want := []string{"C", "B", "A"}
	for i, name := range want {
		if tree.Data[i].Name != name {
			t.Fatalf("order = %v, want %v", []string{tree.Data[0].Name, tree.Data[1].Name, tree.Data[2].Name}, want)
		}
	}

	t.Run("an incomplete set is 400", func(t *testing.T) {
		resp := h.do(http.MethodPut, "/v1/categories/reorder", map[string]any{
			"parent_id": nil, "ordered_ids": []string{a.ID.String()},
		})
		if resp.Status != http.StatusBadRequest {
			t.Fatalf("status %d body %s", resp.Status, resp.Body)
		}
		var issues []web.FieldIssue
		mustUnmarshal(t, resp.APIError(t).Error.Details, &issues)
		if len(issues) != 1 || issues[0].Issue != "incomplete_sibling_set" {
			t.Errorf("details = %+v", issues)
		}
	})
}

// RBAC is asserted per-route, not assumed from the UI hiding buttons (threat T4).
func TestCategoriesAPI_ViewerIsReadOnly(t *testing.T) {
	h := newHarness(t)
	h.signupAndVerify("Admin", "admin@acme.test", "Acme")
	existing := h.createCategory(t, "Apparel", nil)

	// Role is resolved per request from memberships, so demoting the caller
	// takes effect on the very next request.
	h.exec(`update memberships set role = 'viewer' where user_id = $1`,
		h.userIDOf("admin@acme.test"))

	t.Run("reads still work", func(t *testing.T) {
		if resp := h.do(http.MethodGet, "/v1/categories", nil); resp.Status != http.StatusOK {
			t.Fatalf("GET: status %d body %s", resp.Status, resp.Body)
		}
		if resp := h.do(http.MethodGet, "/v1/categories/"+existing.ID.String(), nil); resp.Status != http.StatusOK {
			t.Fatalf("GET by id: status %d body %s", resp.Status, resp.Body)
		}
	})

	mutations := []struct {
		name   string
		method string
		path   string
		body   any
	}{
		{"create", http.MethodPost, "/v1/categories", map[string]any{"name": "Nope"}},
		{"update", http.MethodPatch, "/v1/categories/" + existing.ID.String(), map[string]any{"name": "Nope"}},
		{"delete", http.MethodDelete, "/v1/categories/" + existing.ID.String(), nil},
		{"reorder", http.MethodPut, "/v1/categories/reorder",
			map[string]any{"parent_id": nil, "ordered_ids": []string{existing.ID.String()}}},
	}
	for _, m := range mutations {
		t.Run(m.name, func(t *testing.T) {
			resp := h.do(m.method, m.path, m.body)
			if resp.Status != http.StatusForbidden {
				t.Fatalf("status %d body %s, want 403", resp.Status, resp.Body)
			}
			if got := resp.APIError(t).Error.Code; got != web.CodeForbidden {
				t.Errorf("code = %s", got)
			}
		})
	}
}

// CAT-T08 through the HTTP boundary: the 11th category on Free is 402 with the
// payload the upgrade modal renders.
func TestCategoriesAPI_FreePlanLimit(t *testing.T) {
	h := newHarness(t)
	h.signupAndVerify("Admin", "admin@acme.test", "Acme")
	h.exec(`update subscriptions set plan = 'free' where organization_id = $1`, h.orgIDOf("acme"))

	for i := 1; i <= 10; i++ {
		h.createCategory(t, fmt.Sprintf("Cat %02d", i), nil)
	}

	resp := h.do(http.MethodPost, "/v1/categories", map[string]any{"name": "Cat 11"})
	if resp.Status != http.StatusPaymentRequired {
		t.Fatalf("status %d body %s, want 402", resp.Status, resp.Body)
	}
	body := resp.APIError(t)
	if body.Error.Code != web.CodePlanLimit {
		t.Fatalf("code = %s", body.Error.Code)
	}
	var details web.PlanLimitDetails
	mustUnmarshal(t, body.Error.Details, &details)
	if details.Resource != "categories" || details.Plan != "free" ||
		details.Limit == nil || *details.Limit != 10 || details.Used != 10 {
		t.Errorf("details = %+v", details)
	}
}

// The four cross-tenant vectors from the design's threat model, over HTTP.
func TestCategoriesAPI_TenantIsolation(t *testing.T) {
	h := newHarness(t)

	h.signupAndVerify("A Admin", "a@acme.test", "Acme")
	foreign := h.createCategory(t, "Acme Only", nil)

	h.clearCookies()
	h.signupAndVerify("B Admin", "b@globex.test", "Globex")
	own := h.createCategory(t, "Globex Root", nil)

	t.Run("foreign id as parent_id", func(t *testing.T) {
		resp := h.do(http.MethodPost, "/v1/categories",
			map[string]any{"name": "Smuggled", "parent_id": foreign.ID.String()})
		if resp.Status != http.StatusBadRequest {
			t.Fatalf("status %d body %s", resp.Status, resp.Body)
		}
		var issues []web.FieldIssue
		mustUnmarshal(t, resp.APIError(t).Error.Details, &issues)
		if len(issues) != 1 || issues[0].Field != "parent_id" || issues[0].Issue != "not_found" {
			t.Errorf("details = %+v", issues)
		}
	})

	t.Run("foreign id inside ordered_ids", func(t *testing.T) {
		resp := h.do(http.MethodPut, "/v1/categories/reorder", map[string]any{
			"parent_id": nil, "ordered_ids": []string{own.ID.String(), foreign.ID.String()},
		})
		if resp.Status != http.StatusBadRequest {
			t.Fatalf("status %d body %s", resp.Status, resp.Body)
		}
	})

	t.Run("foreign id as the path param is 404, never 403", func(t *testing.T) {
		for _, tc := range []struct {
			method string
			body   any
		}{
			{http.MethodGet, nil},
			{http.MethodPatch, map[string]any{"name": "Hijacked"}},
			{http.MethodDelete, nil},
		} {
			resp := h.do(tc.method, "/v1/categories/"+foreign.ID.String(), tc.body)
			if resp.Status != http.StatusNotFound {
				t.Errorf("%s: status %d body %s, want 404", tc.method, resp.Status, resp.Body)
			}
		}
	})

	t.Run("foreign id as reassign_to", func(t *testing.T) {
		resp := h.do(http.MethodDelete,
			"/v1/categories/"+own.ID.String()+"?reassign_to="+foreign.ID.String(), nil)
		// The category has no products, so the strategy is unused and the
		// delete succeeds — what matters is that nothing crossed tenants.
		if resp.Status != http.StatusNoContent {
			t.Fatalf("status %d body %s", resp.Status, resp.Body)
		}
		h.clearCookies()
		if lr := h.login("a@acme.test"); lr.Status != http.StatusOK {
			t.Fatalf("re-login: status %d body %s", lr.Status, lr.Body)
		}
		list := h.do(http.MethodGet, "/v1/categories", nil)
		var tree struct {
			Data []categoryBody `json:"data"`
		}
		list.JSON(t, &tree)
		if len(tree.Data) != 1 || tree.Data[0].Name != "Acme Only" {
			t.Errorf("Acme's tree was modified: %+v", tree.Data)
		}
	})

	t.Run("both together is 400 conflicting_options", func(t *testing.T) {
		cat := h.createCategory(t, "Both Options", nil)
		resp := h.do(http.MethodDelete,
			"/v1/categories/"+cat.ID.String()+"?detach=true&reassign_to="+uuid.NewString(), nil)
		if resp.Status != http.StatusBadRequest {
			t.Fatalf("status %d body %s", resp.Status, resp.Body)
		}
		var issues []web.FieldIssue
		mustUnmarshal(t, resp.APIError(t).Error.Details, &issues)
		if len(issues) != 1 || issues[0].Issue != "conflicting_options" {
			t.Errorf("details = %+v", issues)
		}
	})
}
