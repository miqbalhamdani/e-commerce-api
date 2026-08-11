package tests

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/escape/e-commerce-api/web"
)

// products_test.go exercises the eight product routes through the real
// middleware chain: Authenticate -> RateLimitUser -> CSRF -> Tenant ->
// ReadOnlyGuard -> RequireRole. This is the HTTP contract phase 3 builds
// against; the SQL rules are covered by product/store_test.go.

type productBody struct {
	ID             uuid.UUID `json:"id"`
	Name           string    `json:"name"`
	SKU            string    `json:"sku"`
	Description    *string   `json:"description"`
	Price          string    `json:"price"`
	CompareAtPrice *string   `json:"compare_at_price"`
	Cost           *string   `json:"cost"`
	Status         string    `json:"status"`
	Tags           []string  `json:"tags"`
	Categories     []struct {
		ID   uuid.UUID `json:"id"`
		Name string    `json:"name"`
	} `json:"categories"`
	Images    []any  `json:"images"`
	CreatedAt string `json:"created_at"`
	UpdatedAt string `json:"updated_at"`
}

type productList struct {
	Data []productBody `json:"data"`
	Meta web.Meta      `json:"meta"`
}

type bulkResult struct {
	Succeeded int `json:"succeeded"`
	Failed    int `json:"failed"`
	Errors    []struct {
		ID      uuid.UUID `json:"id"`
		Code    string    `json:"code"`
		Message string    `json:"message"`
	} `json:"errors"`
}

func (h *harness) createProduct(t *testing.T, body map[string]any) productBody {
	t.Helper()
	resp := h.do(http.MethodPost, "/v1/products", body)
	if resp.Status != http.StatusCreated {
		t.Fatalf("create %v: status %d body %s", body["sku"], resp.Status, resp.Body)
	}
	var out productBody
	resp.JSON(t, &out)
	return out
}

func (h *harness) createProductCategory(t *testing.T, name string) uuid.UUID {
	t.Helper()
	resp := h.do(http.MethodPost, "/v1/categories", map[string]any{"name": name})
	if resp.Status != http.StatusCreated {
		t.Fatalf("create category %q: status %d body %s", name, resp.Status, resp.Body)
	}
	var out struct {
		ID uuid.UUID `json:"id"`
	}
	resp.JSON(t, &out)
	return out.ID
}

// ---------------------------------------------------------------------------
// The eight endpoints
// ---------------------------------------------------------------------------

func TestProductsAPI_CRUD(t *testing.T) {
	h := newHarness(t)
	h.signupAndVerify("Admin", "admin@acme.test", "Acme")
	catID := h.createProductCategory(t, "Apparel")

	created := h.createProduct(t, map[string]any{
		"name": "Blue Cotton T-Shirt", "sku": "TSHIRT-BLU-M",
		"description": "<p>Soft cotton tee.</p><script>alert(1)</script>",
		"price":       "19.99", "compare_at_price": "24.99", "cost": "7.50",
		"status": "active", "tags": []string{"summer", "cotton"},
		"category_ids": []string{catID.String()},
	})

	t.Run("POST returns 201 and the full object", func(t *testing.T) {
		if created.ID == uuid.Nil || created.SKU != "TSHIRT-BLU-M" || created.Status != "active" {
			t.Fatalf("created = %+v", created)
		}
		// Money is a JSON string, never a number.
		if created.Price != "19.99" || created.CompareAtPrice == nil || *created.CompareAtPrice != "24.99" {
			t.Errorf("money = %q / %v", created.Price, created.CompareAtPrice)
		}
		if len(created.Categories) != 1 || created.Categories[0].ID != catID {
			t.Errorf("categories = %+v", created.Categories)
		}
		if created.Images == nil || created.Tags == nil {
			t.Error("images/tags serialised as null; both must be arrays")
		}
		// The script tag never reaches storage.
		if created.Description == nil || strings.Contains(strings.ToLower(*created.Description), "<script") {
			t.Errorf("description = %v", created.Description)
		}
	})

	t.Run("GET /products/{id} returns the same shape", func(t *testing.T) {
		resp := h.do(http.MethodGet, "/v1/products/"+created.ID.String(), nil)
		if resp.Status != http.StatusOK {
			t.Fatalf("status %d body %s", resp.Status, resp.Body)
		}
		var got productBody
		resp.JSON(t, &got)
		if got.ID != created.ID || got.SKU != created.SKU || got.Price != created.Price {
			t.Errorf("got %+v, want %+v", got, created)
		}
	})

	t.Run("GET /products lists with meta", func(t *testing.T) {
		resp := h.do(http.MethodGet, "/v1/products", nil)
		if resp.Status != http.StatusOK {
			t.Fatalf("status %d body %s", resp.Status, resp.Body)
		}
		var out productList
		resp.JSON(t, &out)
		if out.Meta.Total != 1 || out.Meta.Page != 1 || out.Meta.Limit != 25 || out.Meta.TotalPages != 1 {
			t.Errorf("meta = %+v", out.Meta)
		}
		if len(out.Data) != 1 {
			t.Fatalf("data = %d items", len(out.Data))
		}
	})

	t.Run("PATCH updates and returns 200", func(t *testing.T) {
		resp := h.do(http.MethodPatch, "/v1/products/"+created.ID.String(),
			map[string]any{"name": "Renamed", "price": "22.00"})
		if resp.Status != http.StatusOK {
			t.Fatalf("status %d body %s", resp.Status, resp.Body)
		}
		var got productBody
		resp.JSON(t, &got)
		if got.Name != "Renamed" || got.Price != "22.00" {
			t.Errorf("patched = %+v", got)
		}
		// An omitted field survives.
		if got.CompareAtPrice == nil || *got.CompareAtPrice != "24.99" {
			t.Errorf("an omitted field was wiped: %v", got.CompareAtPrice)
		}
	})

	t.Run("PATCH with an explicit null clears the field", func(t *testing.T) {
		resp := h.do(http.MethodPatch, "/v1/products/"+created.ID.String(),
			map[string]any{"compare_at_price": nil})
		if resp.Status != http.StatusOK {
			t.Fatalf("status %d body %s", resp.Status, resp.Body)
		}
		var got productBody
		resp.JSON(t, &got)
		if got.CompareAtPrice != nil {
			t.Errorf("compare_at_price = %v, want null", got.CompareAtPrice)
		}
	})

	t.Run("PATCH with an empty body is 400", func(t *testing.T) {
		resp := h.do(http.MethodPatch, "/v1/products/"+created.ID.String(), map[string]any{})
		if resp.Status != http.StatusBadRequest {
			t.Fatalf("status %d body %s", resp.Status, resp.Body)
		}
		var issues []web.FieldIssue
		mustUnmarshal(t, resp.APIError(t).Error.Details, &issues)
		if len(issues) != 1 || issues[0].Field != "body" || issues[0].Issue != "required" {
			t.Errorf("details = %+v", issues)
		}
	})

	t.Run("POST /products/{id}/duplicate returns 201 with a draft copy", func(t *testing.T) {
		resp := h.do(http.MethodPost, "/v1/products/"+created.ID.String()+"/duplicate", nil)
		if resp.Status != http.StatusCreated {
			t.Fatalf("status %d body %s", resp.Status, resp.Body)
		}
		var copied productBody
		resp.JSON(t, &copied)
		if copied.ID == created.ID {
			t.Fatal("duplicate returned the original")
		}
		if copied.Status != "draft" {
			t.Errorf("status = %q, want draft", copied.Status)
		}
		if copied.SKU != "TSHIRT-BLU-M-copy" {
			t.Errorf("sku = %q", copied.SKU)
		}
		if !strings.HasSuffix(copied.Name, "(copy)") {
			t.Errorf("name = %q", copied.Name)
		}
		if len(copied.Categories) != 1 {
			t.Errorf("categories were not copied: %+v", copied.Categories)
		}
	})

	t.Run("GET /products/{id}/activity is paginated and attributed", func(t *testing.T) {
		resp := h.do(http.MethodGet, "/v1/products/"+created.ID.String()+"/activity", nil)
		if resp.Status != http.StatusOK {
			t.Fatalf("status %d body %s", resp.Status, resp.Body)
		}
		var out struct {
			Data []struct {
				ID     uuid.UUID `json:"id"`
				Action string    `json:"action"`
				User   *struct {
					ID       uuid.UUID `json:"id"`
					FullName string    `json:"full_name"`
				} `json:"user"`
				Diff      map[string]struct{ Old, New any } `json:"diff"`
				CreatedAt string                            `json:"created_at"`
			} `json:"data"`
			Meta web.Meta `json:"meta"`
		}
		resp.JSON(t, &out)
		if out.Meta.Total < 2 {
			t.Fatalf("meta = %+v, want at least created + updated", out.Meta)
		}
		if out.Data[0].User == nil || out.Data[0].User.FullName != "Admin" {
			t.Errorf("attribution = %+v", out.Data[0].User)
		}
		// Newest first.
		if out.Data[len(out.Data)-1].Action != "created" {
			t.Errorf("the oldest entry is %q, want created", out.Data[len(out.Data)-1].Action)
		}
	})

	t.Run("DELETE returns 204 and then 404", func(t *testing.T) {
		target := h.createProduct(t, map[string]any{"name": "Doomed", "sku": "DOOM-1", "price": "1.00"})
		if resp := h.do(http.MethodDelete, "/v1/products/"+target.ID.String(), nil); resp.Status != http.StatusNoContent {
			t.Fatalf("delete: status %d body %s", resp.Status, resp.Body)
		}
		if resp := h.do(http.MethodGet, "/v1/products/"+target.ID.String(), nil); resp.Status != http.StatusNotFound {
			t.Fatalf("get after delete: status %d body %s", resp.Status, resp.Body)
		}
	})
}

// ---------------------------------------------------------------------------
// Error contract
// ---------------------------------------------------------------------------

func TestProductsAPI_ValidationErrors(t *testing.T) {
	h := newHarness(t)
	h.signupAndVerify("Admin", "admin@acme.test", "Acme")

	tests := []struct {
		name      string
		body      map[string]any
		wantField string
		wantIssue string
	}{
		{"missing name", map[string]any{"sku": "A", "price": "1.00"}, "name", "required"},
		{"missing sku", map[string]any{"name": "X", "price": "1.00"}, "sku", "required"},
		{"negative price", map[string]any{"name": "X", "sku": "A", "price": "-1.00"}, "price", "unsupported_value"},
		{"three decimal places", map[string]any{"name": "X", "sku": "A", "price": "1.234"}, "price", "unsupported_value"},
		{"bad sku alphabet", map[string]any{"name": "X", "sku": "has space", "price": "1"}, "sku", "unsupported_value"},
		{"unknown status", map[string]any{"name": "X", "sku": "A", "price": "1", "status": "deleted"}, "status", "unsupported_value"},
		{"name too long", map[string]any{"name": strings.Repeat("n", 201), "sku": "A", "price": "1"}, "name", "too_long"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp := h.do(http.MethodPost, "/v1/products", tt.body)
			if resp.Status != http.StatusBadRequest {
				t.Fatalf("status %d body %s, want 400", resp.Status, resp.Body)
			}
			body := resp.APIError(t)
			if body.Error.Code != web.CodeValidation {
				t.Fatalf("code = %s", body.Error.Code)
			}
			// details is an ARRAY of {field, issue}. This is normative.
			var issues []web.FieldIssue
			mustUnmarshal(t, body.Error.Details, &issues)
			found := false
			for _, i := range issues {
				if i.Field == tt.wantField && i.Issue == tt.wantIssue {
					found = true
				}
			}
			if !found {
				t.Errorf("details = %+v, want {%s %s}", issues, tt.wantField, tt.wantIssue)
			}
		})
	}
}

// PRD-T01 over HTTP: the 409 carries the id so the form can link straight to
// the product that already owns the SKU.
func TestProductsAPI_DuplicateSKUIs409(t *testing.T) {
	h := newHarness(t)
	h.signupAndVerify("Admin", "admin@acme.test", "Acme")
	first := h.createProduct(t, map[string]any{"name": "First", "sku": "TSHIRT-BLU-M", "price": "1.00"})

	for _, sku := range []string{"TSHIRT-BLU-M", "tshirt-blu-m", "TShirt-Blu-M"} {
		t.Run(sku, func(t *testing.T) {
			resp := h.do(http.MethodPost, "/v1/products",
				map[string]any{"name": "Clash", "sku": sku, "price": "1.00"})
			if resp.Status != http.StatusConflict {
				t.Fatalf("status %d body %s, want 409", resp.Status, resp.Body)
			}
			body := resp.APIError(t)
			if body.Error.Code != web.CodeConflict {
				t.Fatalf("code = %s", body.Error.Code)
			}
			var details struct {
				Issue             string    `json:"issue"`
				Field             string    `json:"field"`
				ExistingProductID uuid.UUID `json:"existing_product_id"`
			}
			mustUnmarshal(t, body.Error.Details, &details)
			if details.Field != "sku" || details.Issue != "already_exists" || details.ExistingProductID != first.ID {
				t.Errorf("details = %+v, want the existing product id %s", details, first.ID)
			}
		})
	}
}

// The list surface rejects everything it cannot bind as a parameter.
func TestProductsAPI_ListQueryRejections(t *testing.T) {
	h := newHarness(t)
	h.signupAndVerify("Admin", "admin@acme.test", "Acme")

	tests := []struct {
		query     string
		wantField string
	}{
		{"?sort=sku", "sort"},
		{"?sort=relevance", "sort"},
		{"?sort=name%3B--", "sort"},
		{"?status=deleted", "status"},
		{"?price_min=-1", "price_min"},
		{"?price_min=20&price_max=10", "price_min"},
		{"?category_id=not-a-uuid", "category_id"},
		{"?limit=26", "limit"},
		{"?page=0", "page"},
	}
	for _, tt := range tests {
		t.Run(tt.query, func(t *testing.T) {
			resp := h.do(http.MethodGet, "/v1/products"+tt.query, nil)
			if resp.Status != http.StatusBadRequest {
				t.Fatalf("status %d body %s, want 400", resp.Status, resp.Body)
			}
			body := resp.APIError(t)
			if body.Error.Code != web.CodeValidation {
				t.Fatalf("code = %s", body.Error.Code)
			}
			var issues []web.FieldIssue
			mustUnmarshal(t, body.Error.Details, &issues)
			if len(issues) == 0 || issues[0].Field != tt.wantField {
				t.Errorf("details = %+v, want field %s", issues, tt.wantField)
			}
		})
	}

	// A malformed uuid in the path is a client bug, not a missing resource.
	t.Run("a malformed path id is 400, not 404", func(t *testing.T) {
		resp := h.do(http.MethodGet, "/v1/products/not-a-uuid", nil)
		if resp.Status != http.StatusBadRequest {
			t.Fatalf("status %d body %s", resp.Status, resp.Body)
		}
		var issues []web.FieldIssue
		mustUnmarshal(t, resp.APIError(t).Error.Details, &issues)
		if len(issues) != 1 || issues[0].Field != "id" || issues[0].Issue != "invalid_uuid" {
			t.Errorf("details = %+v", issues)
		}
	})
}

// A client must not be able to smuggle server-owned columns past the decoder.
func TestProductsAPI_RejectsMassAssignment(t *testing.T) {
	h := newHarness(t)
	h.signupAndVerify("Admin", "admin@acme.test", "Acme")

	for _, field := range []string{"organization_id", "id", "created_by", "created_at", "updated_at", "search_vector"} {
		t.Run(field, func(t *testing.T) {
			resp := h.do(http.MethodPost, "/v1/products", map[string]any{
				"name": "Smuggle", "sku": "SMUG-" + field, "price": "1.00",
				field: uuid.NewString(),
			})
			if resp.Status != http.StatusBadRequest {
				t.Fatalf("%s was accepted: status %d body %s", field, resp.Status, resp.Body)
			}
			var issues []web.FieldIssue
			mustUnmarshal(t, resp.APIError(t).Error.Details, &issues)
			if len(issues) != 1 || issues[0].Issue != "unknown_field" {
				t.Errorf("details = %+v, want unknown_field", issues)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// PRD-T09 — bulk over HTTP
// ---------------------------------------------------------------------------

func TestProductsAPI_Bulk(t *testing.T) {
	h := newHarness(t)
	h.signupAndVerify("Admin", "admin@acme.test", "Acme")

	ids := make([]string, 0, 5)
	for i := 0; i < 5; i++ {
		p := h.createProduct(t, map[string]any{
			"name": fmt.Sprintf("Bulk %d", i), "sku": fmt.Sprintf("BULK-%d", i),
			"price": "5.00", "status": "active",
		})
		ids = append(ids, p.ID.String())
	}

	t.Run("set_status succeeds for every id", func(t *testing.T) {
		resp := h.do(http.MethodPost, "/v1/products/bulk", map[string]any{
			"ids": ids, "action": "set_status", "params": map[string]any{"status": "archived"},
		})
		if resp.Status != http.StatusOK {
			t.Fatalf("status %d body %s", resp.Status, resp.Body)
		}
		var out bulkResult
		resp.JSON(t, &out)
		if out.Succeeded != 5 || out.Failed != 0 {
			t.Fatalf("result = %+v", out)
		}
		if out.Errors == nil {
			t.Error("errors is null; it must serialise as []")
		}
	})

	t.Run("partial failures are reported per item", func(t *testing.T) {
		absent := uuid.NewString()
		mixed := append(append([]string{}, ids[:2]...), absent)
		resp := h.do(http.MethodPost, "/v1/products/bulk", map[string]any{
			"ids": mixed, "action": "set_status", "params": map[string]any{"status": "active"},
		})
		if resp.Status != http.StatusOK {
			t.Fatalf("status %d body %s, want 200 with partial failures", resp.Status, resp.Body)
		}
		var out bulkResult
		resp.JSON(t, &out)
		if out.Succeeded != 2 || out.Failed != 1 || len(out.Errors) != 1 {
			t.Fatalf("result = %+v", out)
		}
		if out.Errors[0].ID.String() != absent || out.Errors[0].Code != string(web.CodeNotFound) {
			t.Errorf("errors = %+v", out.Errors)
		}
	})

	t.Run("501 ids rejects the whole request before any work", func(t *testing.T) {
		many := make([]string, 501)
		for i := range many {
			many[i] = uuid.NewString()
		}
		resp := h.do(http.MethodPost, "/v1/products/bulk", map[string]any{
			"ids": many, "action": "delete",
		})
		if resp.Status != http.StatusBadRequest {
			t.Fatalf("status %d body %s, want 400", resp.Status, resp.Body)
		}
		var issues []web.FieldIssue
		mustUnmarshal(t, resp.APIError(t).Error.Details, &issues)
		if len(issues) != 1 || issues[0].Field != "ids" || issues[0].Issue != "too_long" {
			t.Errorf("details = %+v", issues)
		}
		// Nothing was touched.
		list := h.do(http.MethodGet, "/v1/products", nil)
		var out productList
		list.JSON(t, &out)
		if out.Meta.Total != 5 {
			t.Errorf("total = %d, want 5", out.Meta.Total)
		}
	})

	t.Run("500 ids is accepted", func(t *testing.T) {
		many := make([]string, 0, 500)
		many = append(many, ids...)
		for len(many) < 500 {
			many = append(many, uuid.NewString())
		}
		resp := h.do(http.MethodPost, "/v1/products/bulk", map[string]any{
			"ids": many, "action": "set_status", "params": map[string]any{"status": "draft"},
		})
		if resp.Status != http.StatusOK {
			t.Fatalf("status %d body %s", resp.Status, resp.Body)
		}
		var out bulkResult
		resp.JSON(t, &out)
		if out.Succeeded != 5 || out.Failed != 495 {
			t.Fatalf("result = %d/%d", out.Succeeded, out.Failed)
		}
	})

	t.Run("an empty id list is 400", func(t *testing.T) {
		resp := h.do(http.MethodPost, "/v1/products/bulk", map[string]any{
			"ids": []string{}, "action": "delete",
		})
		if resp.Status != http.StatusBadRequest {
			t.Fatalf("status %d body %s", resp.Status, resp.Body)
		}
	})

	t.Run("an unknown action is 400", func(t *testing.T) {
		resp := h.do(http.MethodPost, "/v1/products/bulk", map[string]any{
			"ids": ids[:1], "action": "nuke",
		})
		if resp.Status != http.StatusBadRequest {
			t.Fatalf("status %d body %s", resp.Status, resp.Body)
		}
		var issues []web.FieldIssue
		mustUnmarshal(t, resp.APIError(t).Error.Details, &issues)
		if len(issues) != 1 || issues[0].Field != "action" {
			t.Errorf("details = %+v", issues)
		}
	})

	t.Run("set_status without params is 400", func(t *testing.T) {
		resp := h.do(http.MethodPost, "/v1/products/bulk", map[string]any{
			"ids": ids[:1], "action": "set_status",
		})
		if resp.Status != http.StatusBadRequest {
			t.Fatalf("status %d body %s", resp.Status, resp.Body)
		}
		var issues []web.FieldIssue
		mustUnmarshal(t, resp.APIError(t).Error.Details, &issues)
		if len(issues) != 1 || issues[0].Field != "params.status" {
			t.Errorf("details = %+v", issues)
		}
	})

	t.Run("delete removes every id", func(t *testing.T) {
		resp := h.do(http.MethodPost, "/v1/products/bulk", map[string]any{
			"ids": ids, "action": "delete",
		})
		if resp.Status != http.StatusOK {
			t.Fatalf("status %d body %s", resp.Status, resp.Body)
		}
		var out bulkResult
		resp.JSON(t, &out)
		if out.Succeeded != 5 {
			t.Fatalf("result = %+v", out)
		}
		list := h.do(http.MethodGet, "/v1/products", nil)
		var listOut productList
		list.JSON(t, &listOut)
		if listOut.Meta.Total != 0 {
			t.Errorf("total = %d, want 0", listOut.Meta.Total)
		}
	})
}

// ---------------------------------------------------------------------------
// RBAC — asserted per route, not assumed from the UI hiding buttons.
// ---------------------------------------------------------------------------

func TestProductsAPI_ViewerIsReadOnly(t *testing.T) {
	h := newHarness(t)
	h.signupAndVerify("Admin", "admin@acme.test", "Acme")
	existing := h.createProduct(t, map[string]any{"name": "Existing", "sku": "EXIST-1", "price": "1.00"})

	// Role is resolved per request from memberships, so demoting the caller
	// takes effect on the very next request.
	h.exec(`update memberships set role = 'viewer' where user_id = $1`, h.userIDOf("admin@acme.test"))

	t.Run("reads still work", func(t *testing.T) {
		for _, path := range []string{
			"/v1/products",
			"/v1/products/" + existing.ID.String(),
			"/v1/products/" + existing.ID.String() + "/activity",
		} {
			if resp := h.do(http.MethodGet, path, nil); resp.Status != http.StatusOK {
				t.Errorf("GET %s: status %d body %s", path, resp.Status, resp.Body)
			}
		}
	})

	mutations := []struct {
		name   string
		method string
		path   string
		body   any
	}{
		{"create", http.MethodPost, "/v1/products", map[string]any{"name": "Nope", "sku": "NOPE-1", "price": "1"}},
		{"update", http.MethodPatch, "/v1/products/" + existing.ID.String(), map[string]any{"name": "Nope"}},
		{"delete", http.MethodDelete, "/v1/products/" + existing.ID.String(), nil},
		{"duplicate", http.MethodPost, "/v1/products/" + existing.ID.String() + "/duplicate", nil},
		{"bulk", http.MethodPost, "/v1/products/bulk",
			map[string]any{"ids": []string{existing.ID.String()}, "action": "delete"}},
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

func TestProductsAPI_RequiresAuthentication(t *testing.T) {
	h := newHarness(t)
	h.signupAndVerify("Admin", "admin@acme.test", "Acme")
	existing := h.createProduct(t, map[string]any{"name": "Existing", "sku": "EXIST-1", "price": "1.00"})
	h.clearCookies()

	for _, tc := range []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/v1/products"},
		{http.MethodGet, "/v1/products/" + existing.ID.String()},
		{http.MethodGet, "/v1/products/" + existing.ID.String() + "/activity"},
		{http.MethodPost, "/v1/products"},
		{http.MethodPatch, "/v1/products/" + existing.ID.String()},
		{http.MethodDelete, "/v1/products/" + existing.ID.String()},
		{http.MethodPost, "/v1/products/" + existing.ID.String() + "/duplicate"},
		{http.MethodPost, "/v1/products/bulk"},
	} {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			resp := h.do(tc.method, tc.path, nil)
			if resp.Status != http.StatusUnauthorized {
				t.Errorf("status %d body %s, want 401", resp.Status, resp.Body)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// Tenant isolation over HTTP
// ---------------------------------------------------------------------------

func TestProductsAPI_TenantIsolation(t *testing.T) {
	h := newHarness(t)

	h.signupAndVerify("A Admin", "a@acme.test", "Acme")
	foreignCat := h.createProductCategory(t, "Acme Only")
	foreign := h.createProduct(t, map[string]any{
		"name": "Acme Only", "sku": "ACME-1", "price": "10.00",
		"category_ids": []string{foreignCat.String()},
	})

	h.clearCookies()
	h.signupAndVerify("B Admin", "b@globex.test", "Globex")
	own := h.createProduct(t, map[string]any{"name": "Globex Only", "sku": "GLOBEX-1", "price": "5.00"})

	t.Run("the list shows only the caller's products", func(t *testing.T) {
		resp := h.do(http.MethodGet, "/v1/products", nil)
		var out productList
		resp.JSON(t, &out)
		if out.Meta.Total != 1 || len(out.Data) != 1 || out.Data[0].ID != own.ID {
			t.Fatalf("list leaked across tenants: %+v", out)
		}
	})

	t.Run("a foreign id in the path is 404 on every route, never 403", func(t *testing.T) {
		for _, tc := range []struct {
			method string
			path   string
			body   any
		}{
			{http.MethodGet, "/v1/products/" + foreign.ID.String(), nil},
			{http.MethodGet, "/v1/products/" + foreign.ID.String() + "/activity", nil},
			{http.MethodPatch, "/v1/products/" + foreign.ID.String(), map[string]any{"name": "Hijacked"}},
			{http.MethodDelete, "/v1/products/" + foreign.ID.String(), nil},
			{http.MethodPost, "/v1/products/" + foreign.ID.String() + "/duplicate", nil},
		} {
			resp := h.do(tc.method, tc.path, tc.body)
			if resp.Status != http.StatusNotFound {
				t.Errorf("%s %s: status %d body %s, want 404", tc.method, tc.path, resp.Status, resp.Body)
			}
			if got := resp.APIError(t).Error.Code; got != web.CodeNotFound {
				t.Errorf("%s %s: code = %s", tc.method, tc.path, got)
			}
		}
	})

	// The bulk endpoint is the highest-leverage oracle in the feature: 500 ids
	// per request. A cross-tenant id must be byte-identical to an absent one.
	t.Run("a foreign id inside bulk is NOT_FOUND, identical to an absent id", func(t *testing.T) {
		absent := uuid.New()
		resp := h.do(http.MethodPost, "/v1/products/bulk", map[string]any{
			"ids":    []string{own.ID.String(), foreign.ID.String(), absent.String()},
			"action": "set_status", "params": map[string]any{"status": "archived"},
		})
		if resp.Status != http.StatusOK {
			t.Fatalf("status %d body %s", resp.Status, resp.Body)
		}
		var out bulkResult
		resp.JSON(t, &out)
		if out.Succeeded != 1 || out.Failed != 2 || len(out.Errors) != 2 {
			t.Fatalf("result = %+v", out)
		}
		byID := map[uuid.UUID]string{}
		msgs := map[uuid.UUID]string{}
		for _, e := range out.Errors {
			byID[e.ID] = e.Code
			msgs[e.ID] = e.Message
		}
		if byID[foreign.ID] != string(web.CodeNotFound) || byID[absent] != string(web.CodeNotFound) {
			t.Fatalf("codes = %v, want NOT_FOUND for both", byID)
		}
		if msgs[foreign.ID] != msgs[absent] {
			t.Fatalf("messages differ (%q vs %q); bulk is a membership oracle",
				msgs[foreign.ID], msgs[absent])
		}
	})

	t.Run("bulk delete of a foreign id deletes nothing", func(t *testing.T) {
		resp := h.do(http.MethodPost, "/v1/products/bulk", map[string]any{
			"ids": []string{foreign.ID.String()}, "action": "delete",
		})
		if resp.Status != http.StatusOK {
			t.Fatalf("status %d body %s", resp.Status, resp.Body)
		}
		var out bulkResult
		resp.JSON(t, &out)
		if out.Succeeded != 0 || out.Failed != 1 {
			t.Fatalf("result = %+v", out)
		}

		h.clearCookies()
		if lr := h.login("a@acme.test"); lr.Status != http.StatusOK {
			t.Fatalf("re-login: status %d body %s", lr.Status, lr.Body)
		}
		if resp := h.do(http.MethodGet, "/v1/products/"+foreign.ID.String(), nil); resp.Status != http.StatusOK {
			t.Fatalf("Acme's product was deleted: status %d body %s", resp.Status, resp.Body)
		}
	})

	// ISO-T04 over HTTP.
	t.Run("ISO-T04 a foreign category_id is 422 INVALID_CATEGORY", func(t *testing.T) {
		h.clearCookies()
		if lr := h.login("b@globex.test"); lr.Status != http.StatusOK {
			t.Fatalf("re-login: status %d body %s", lr.Status, lr.Body)
		}

		resp := h.do(http.MethodPost, "/v1/products", map[string]any{
			"name": "Smuggler", "sku": "SMUG-1", "price": "1.00",
			"category_ids": []string{foreignCat.String()},
		})
		if resp.Status != http.StatusUnprocessableEntity {
			t.Fatalf("status %d body %s, want 422", resp.Status, resp.Body)
		}
		body := resp.APIError(t)
		if body.Error.Code != "INVALID_CATEGORY" {
			t.Fatalf("code = %s, want INVALID_CATEGORY", body.Error.Code)
		}
		var details struct {
			Field       string   `json:"field"`
			CategoryIDs []string `json:"category_ids"`
		}
		mustUnmarshal(t, body.Error.Details, &details)
		if details.Field != "category_ids" || len(details.CategoryIDs) != 1 ||
			details.CategoryIDs[0] != foreignCat.String() {
			t.Errorf("details = %+v", details)
		}

		// An id that exists nowhere gets the SAME response, so the endpoint is
		// not a category-membership oracle either.
		ghost := uuid.NewString()
		ghostResp := h.do(http.MethodPost, "/v1/products", map[string]any{
			"name": "Ghost", "sku": "GHOST-1", "price": "1.00",
			"category_ids": []string{ghost},
		})
		if ghostResp.Status != resp.Status {
			t.Fatalf("absent id returned %d, foreign id returned %d", ghostResp.Status, resp.Status)
		}
		if ghostResp.APIError(t).Error.Message != body.Error.Message {
			t.Fatal("the message distinguishes foreign from absent; that is an oracle")
		}
	})

	t.Run("ISO-T04 a foreign category in bulk assign is 422", func(t *testing.T) {
		resp := h.do(http.MethodPost, "/v1/products/bulk", map[string]any{
			"ids": []string{own.ID.String()}, "action": "assign_category",
			"params": map[string]any{"category_id": foreignCat.String()},
		})
		if resp.Status != http.StatusUnprocessableEntity {
			t.Fatalf("status %d body %s, want 422", resp.Status, resp.Body)
		}
		if got := resp.APIError(t).Error.Code; got != "INVALID_CATEGORY" {
			t.Errorf("code = %s", got)
		}
	})
}

// PRD-T11 over HTTP: the 402 payload the upgrade modal renders.
func TestProductsAPI_FreePlanLimit(t *testing.T) {
	h := newHarness(t)
	h.signupAndVerify("Admin", "admin@acme.test", "Acme")
	org := h.orgIDOf("acme")
	h.exec(`update subscriptions set plan = 'free' where organization_id = $1`, org)
	h.exec(`insert into products (organization_id, name, sku, price, status)
	        select $1, 'Filler ' || g, 'FILL-' || g, 1.00, 'active' from generate_series(1, 50) g`, org)

	resp := h.do(http.MethodPost, "/v1/products",
		map[string]any{"name": "One too many", "sku": "OVER-1", "price": "1.00"})
	if resp.Status != http.StatusPaymentRequired {
		t.Fatalf("status %d body %s, want 402", resp.Status, resp.Body)
	}
	body := resp.APIError(t)
	if body.Error.Code != web.CodePlanLimit {
		t.Fatalf("code = %s", body.Error.Code)
	}
	var details web.PlanLimitDetails
	mustUnmarshal(t, body.Error.Details, &details)
	if details.Resource != "products" || details.Plan != "free" ||
		details.Limit == nil || *details.Limit != 50 || details.Used != 50 {
		t.Errorf("details = %+v", details)
	}
}

// PRD-T04..T07 over HTTP: the list surface phase 3 drives from search params.
func TestProductsAPI_SearchFilterSortPaginate(t *testing.T) {
	h := newHarness(t)
	h.signupAndVerify("Admin", "admin@acme.test", "Acme")
	catID := h.createProductCategory(t, "Apparel")

	h.createProduct(t, map[string]any{
		"name": "Blue Cotton T-Shirt", "sku": "TSHIRT-BLU-M", "price": "19.99",
		"status": "active", "tags": []string{"summer"}, "category_ids": []string{catID.String()},
	})
	h.createProduct(t, map[string]any{
		"name": "Leather Boots", "sku": "BOOT-BRN-42", "price": "129.00",
		"status": "draft", "tags": []string{"winter"},
	})
	h.createProduct(t, map[string]any{
		"name": "Wool Scarf", "sku": "SCARF-GRY", "price": "35.00", "status": "archived",
	})

	tests := []struct {
		name  string
		query string
		want  []string
	}{
		{"no filters", "", []string{"TSHIRT-BLU-M", "BOOT-BRN-42", "SCARF-GRY"}},
		{"text query", "?q=boots", []string{"BOOT-BRN-42"}},
		{"sku partial", "?q=TSHI", []string{"TSHIRT-BLU-M"}},
		{"status", "?status=active", []string{"TSHIRT-BLU-M"}},
		{"price band", "?price_min=20&price_max=200", []string{"BOOT-BRN-42", "SCARF-GRY"}},
		{"tags", "?tags=winter", []string{"BOOT-BRN-42"}},
		{"category", "?category_id=" + catID.String(), []string{"TSHIRT-BLU-M"}},
		{"combination", "?status=draft&price_min=100", []string{"BOOT-BRN-42"}},
		{"no matches", "?q=zzzznothing", nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp := h.do(http.MethodGet, "/v1/products"+tt.query, nil)
			if resp.Status != http.StatusOK {
				t.Fatalf("status %d body %s", resp.Status, resp.Body)
			}
			var out productList
			resp.JSON(t, &out)
			if out.Meta.Total != len(tt.want) || len(out.Data) != len(tt.want) {
				t.Fatalf("total = %d items = %d, want %d", out.Meta.Total, len(out.Data), len(tt.want))
			}
			got := map[string]bool{}
			for _, p := range out.Data {
				got[p.SKU] = true
			}
			for _, sku := range tt.want {
				if !got[sku] {
					t.Errorf("missing %s", sku)
				}
			}
		})
	}

	t.Run("sort by price ascending", func(t *testing.T) {
		resp := h.do(http.MethodGet, "/v1/products?sort=price", nil)
		var out productList
		resp.JSON(t, &out)
		want := []string{"TSHIRT-BLU-M", "SCARF-GRY", "BOOT-BRN-42"}
		for i, sku := range want {
			if out.Data[i].SKU != sku {
				t.Fatalf("order = %s..., want %v", out.Data[0].SKU, want)
			}
		}
	})

	// PRD-T07 — a page past the end is an empty array with accurate meta.
	t.Run("a page past the end is 200 with empty data", func(t *testing.T) {
		resp := h.do(http.MethodGet, "/v1/products?page=9&limit=25", nil)
		if resp.Status != http.StatusOK {
			t.Fatalf("status %d body %s, want 200 not 404", resp.Status, resp.Body)
		}
		if !strings.Contains(string(resp.Body), `"data":[]`) {
			t.Errorf("data is not an empty array: %s", resp.Body)
		}
		var out productList
		resp.JSON(t, &out)
		if out.Meta.Total != 3 || out.Meta.Page != 9 || out.Meta.TotalPages != 1 {
			t.Errorf("meta = %+v", out.Meta)
		}
	})
}
