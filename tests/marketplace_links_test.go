package tests

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/escape/e-commerce-api/db"
	"github.com/escape/e-commerce-api/feature"
	"github.com/escape/e-commerce-api/importer"
	"github.com/escape/e-commerce-api/marketplacelink"
	"github.com/escape/e-commerce-api/web"
)

// marketplace_links_test.go drives MKT-T01..T08 through the real middleware
// chain: Authenticate -> RateLimitUser -> CSRF -> Tenant -> ReadOnlyGuard ->
// RequireRole. Links have NO routes of their own — they are a replace-set field
// on the product payload — so every case below goes through /v1/products.
//
// The SQL rules live in marketplacelink/store_test.go and the store wiring in
// product/marketplace_links_test.go. What is asserted here is the WIRE CONTRACT.

type linkBody struct {
	ID          uuid.UUID `json:"id"`
	Marketplace string    `json:"marketplace"`
	Label       *string   `json:"label"`
	URL         string    `json:"url"`
	Position    int       `json:"position"`
}

// linkedProduct decodes only what these tests need, plus the raw payload so the
// three-state key rule can be asserted on bytes rather than on a decoded struct
// (a decoder cannot distinguish an absent key from a null one).
type linkedProduct struct {
	ID               uuid.UUID   `json:"id"`
	SKU              string      `json:"sku"`
	MarketplaceLinks *[]linkBody `json:"marketplace_links"`
}

func link(marketplace, url string) map[string]any {
	return map[string]any{"marketplace": marketplace, "url": url}
}

func labelledLink(marketplace, url, label string) map[string]any {
	return map[string]any{"marketplace": marketplace, "url": url, "label": label}
}

func (h *harness) linkedProduct(t *testing.T, path string) (linkedProduct, []byte) {
	t.Helper()
	resp := h.do(http.MethodGet, path, nil)
	if resp.Status != http.StatusOK {
		t.Fatalf("GET %s: status %d body %s", path, resp.Status, resp.Body)
	}
	var out linkedProduct
	resp.JSON(t, &out)
	return out, resp.Body
}

// disableModule writes the platform-admin override directly. The admin console's
// own route is covered by features_test.go; what is needed here is the resolved
// state.
func (h *harness) disableModule(t *testing.T, org uuid.UUID, key feature.Key) {
	t.Helper()
	h.exec(`insert into organization_features (organization_id, feature, enabled)
	        values ($1, $2::feature_key, false)
	        on conflict (organization_id, feature) do update set enabled = false`, org, string(key))
}

// ---------------------------------------------------------------------------
// MKT-T01 / MKT-T05 — the happy path and the replace-set
// ---------------------------------------------------------------------------

func TestMKTT01MarketplaceLinksOnTheProductPayload(t *testing.T) {
	h := newHarness(t)
	h.signupAndVerify("Admin", "admin@links.test", "Links Co")

	created := h.createProduct(t, map[string]any{
		"name": "Blue Tee", "sku": "TEE-BLUE", "price": "19.99", "status": "active",
		"marketplace_links": []map[string]any{
			labelledLink("tokopedia", "https://www.tokopedia.com/acme/blue-tee", "Official Store"),
			link("shopee", "https://shopee.co.id/acme/blue-tee"),
			// MKT-T05: the same marketplace twice is legal — two storefronts.
			labelledLink("shopee", "https://shopee.co.id/acme-outlet/blue-tee", "Outlet"),
		},
	})

	t.Run("POST echoes the links in order with server-assigned positions", func(t *testing.T) {
		var out linkedProduct
		resp := h.do(http.MethodGet, "/v1/products/"+created.ID.String(), nil)
		resp.JSON(t, &out)
		if out.MarketplaceLinks == nil {
			t.Fatal("marketplace_links is absent")
		}
		got := *out.MarketplaceLinks
		if len(got) != 3 {
			t.Fatalf("%d links, want 3", len(got))
		}
		for i, l := range got {
			if l.Position != i {
				t.Errorf("link %d has position %d; positions are contiguous from 0", i, l.Position)
			}
			if l.ID == uuid.Nil {
				t.Errorf("link %d has no id", i)
			}
		}
		if got[0].Marketplace != "tokopedia" || got[1].Marketplace != "shopee" ||
			got[2].Marketplace != "shopee" {
			t.Errorf("order = %s/%s/%s", got[0].Marketplace, got[1].Marketplace, got[2].Marketplace)
		}
		if got[0].Label == nil || *got[0].Label != "Official Store" {
			t.Errorf("label = %v", got[0].Label)
		}
		if got[1].Label != nil {
			t.Errorf("an omitted label serialised as %q, want null", *got[1].Label)
		}
	})

	t.Run("the LIST response carries them too", func(t *testing.T) {
		// docs/03 §4 puts marketplace_links in the list response, not only in the
		// detail response, which is why MKT-06's count needs no extra request.
		resp := h.do(http.MethodGet, "/v1/products?limit=25", nil)
		if resp.Status != http.StatusOK {
			t.Fatalf("status %d body %s", resp.Status, resp.Body)
		}
		var page struct {
			Data []linkedProduct `json:"data"`
		}
		resp.JSON(t, &page)
		var found bool
		for _, p := range page.Data {
			if p.ID != created.ID {
				continue
			}
			found = true
			if p.MarketplaceLinks == nil || len(*p.MarketplaceLinks) != 3 {
				t.Fatalf("list links = %v, want 3", p.MarketplaceLinks)
			}
		}
		if !found {
			t.Fatal("the product is missing from the list")
		}
	})

	t.Run("an omitted key leaves the links untouched", func(t *testing.T) {
		resp := h.do(http.MethodPatch, "/v1/products/"+created.ID.String(),
			map[string]any{"name": "Blue Tee (renamed)"})
		if resp.Status != http.StatusOK {
			t.Fatalf("status %d body %s", resp.Status, resp.Body)
		}
		var out linkedProduct
		resp.JSON(t, &out)
		if out.MarketplaceLinks == nil || len(*out.MarketplaceLinks) != 3 {
			t.Fatalf("links = %v, want the original three", out.MarketplaceLinks)
		}
	})

	t.Run("a list replaces the whole set and renumbers from zero", func(t *testing.T) {
		resp := h.do(http.MethodPatch, "/v1/products/"+created.ID.String(), map[string]any{
			"marketplace_links": []map[string]any{
				link("amazon", "https://www.amazon.com/dp/AAA"),
				link("blibli", "https://www.blibli.com/p/bbb"),
			},
		})
		if resp.Status != http.StatusOK {
			t.Fatalf("status %d body %s", resp.Status, resp.Body)
		}
		var out linkedProduct
		resp.JSON(t, &out)
		got := *out.MarketplaceLinks
		if len(got) != 2 || got[0].Marketplace != "amazon" || got[1].Position != 1 {
			t.Fatalf("links = %+v", got)
		}
	})

	t.Run("an empty array clears them and serialises as [], never null", func(t *testing.T) {
		resp := h.do(http.MethodPatch, "/v1/products/"+created.ID.String(),
			map[string]any{"marketplace_links": []map[string]any{}})
		if resp.Status != http.StatusOK {
			t.Fatalf("status %d body %s", resp.Status, resp.Body)
		}
		if !strings.Contains(string(resp.Body), `"marketplace_links":[]`) {
			t.Fatalf("payload = %s, want an empty ARRAY", resp.Body)
		}
	})

	t.Run("null is identical to an empty array", func(t *testing.T) {
		// THE CURATION BUG'S SHAPE, at the wire level: pgx sends a nil slice as SQL
		// NULL, and a clear-the-set path written with `<> ALL` silently no-ops and
		// still answers 200.
		if resp := h.do(http.MethodPatch, "/v1/products/"+created.ID.String(),
			map[string]any{"marketplace_links": []map[string]any{
				link("lazada", "https://www.lazada.co.id/products/x"),
			}}); resp.Status != http.StatusOK {
			t.Fatalf("re-seed: status %d body %s", resp.Status, resp.Body)
		}
		resp := h.do(http.MethodPatch, "/v1/products/"+created.ID.String(),
			map[string]any{"marketplace_links": nil})
		if resp.Status != http.StatusOK {
			t.Fatalf("status %d body %s", resp.Status, resp.Body)
		}
		var out linkedProduct
		resp.JSON(t, &out)
		if out.MarketplaceLinks == nil || len(*out.MarketplaceLinks) != 0 {
			t.Fatalf("links = %v; null must really clear the set", out.MarketplaceLinks)
		}
	})
}

func TestDuplicateCarriesTheLinksOverTheWire(t *testing.T) {
	h := newHarness(t)
	h.signupAndVerify("Admin", "admin@dup.test", "Dup Co")
	created := h.createProduct(t, map[string]any{
		"name": "Original", "sku": "DUP-ORIG", "price": "5.00",
		"marketplace_links": []map[string]any{
			labelledLink("tokopedia", "https://www.tokopedia.com/acme/a", "A"),
			link("shopee", "https://shopee.co.id/acme/b"),
		},
	})

	resp := h.do(http.MethodPost, "/v1/products/"+created.ID.String()+"/duplicate", nil)
	if resp.Status != http.StatusCreated {
		t.Fatalf("duplicate: status %d body %s", resp.Status, resp.Body)
	}
	var copied linkedProduct
	resp.JSON(t, &copied)
	if copied.MarketplaceLinks == nil || len(*copied.MarketplaceLinks) != 2 {
		t.Fatalf("copy links = %v, want 2", copied.MarketplaceLinks)
	}
	got := *copied.MarketplaceLinks
	if got[0].URL != "https://www.tokopedia.com/acme/a" || got[0].Position != 0 {
		t.Errorf("copy link 0 = %+v", got[0])
	}
	if got[0].Label == nil || *got[0].Label != "A" {
		t.Errorf("label = %v", got[0].Label)
	}
}

func TestDeletingAProductRemovesItsLinksOverTheWire(t *testing.T) {
	h := newHarness(t)
	h.signupAndVerify("Admin", "admin@del.test", "Del Co")
	created := h.createProduct(t, map[string]any{
		"name": "Doomed", "sku": "DEL-1", "price": "1.00",
		"marketplace_links": []map[string]any{link("shopee", "https://shopee.co.id/acme/x")},
	})
	if resp := h.do(http.MethodDelete, "/v1/products/"+created.ID.String(), nil); resp.Status != http.StatusNoContent {
		t.Fatalf("delete: status %d body %s", resp.Status, resp.Body)
	}
	var n int
	if err := h.db.AdminPool.QueryRow(context.Background(),
		`select count(*) from product_marketplace_links where product_id = $1`,
		created.ID).Scan(&n); err != nil {
		t.Fatalf("count: %v", err)
	}
	if n != 0 {
		t.Fatalf("%d links survived", n)
	}
}

// ---------------------------------------------------------------------------
// MKT-T02 — the ninth link
// ---------------------------------------------------------------------------

func TestMKTT02NinthLinkIs422AndNeverAPlanLimit(t *testing.T) {
	h := newHarness(t)
	h.signupAndVerify("Admin", "admin@cap.test", "Cap Co")

	nine := make([]map[string]any, 0, 9)
	for i := 0; i < 9; i++ {
		nine = append(nine, link("shopee", fmt.Sprintf("https://shopee.co.id/acme/%d", i)))
	}
	resp := h.do(http.MethodPost, "/v1/products", map[string]any{
		"name": "Too Many", "sku": "CAP-1", "price": "1.00", "marketplace_links": nine,
	})
	if resp.Status != http.StatusUnprocessableEntity {
		t.Fatalf("status %d body %s, want 422", resp.Status, resp.Body)
	}
	body := resp.APIError(t)
	if body.Error.Code != marketplacelink.CodeLimitExceeded {
		t.Fatalf("code = %q, want LIMIT_EXCEEDED", body.Error.Code)
	}
	// 402 PLAN_LIMIT_REACHED means "your plan won't allow more"; 422
	// LIMIT_EXCEEDED means "no plan raises this ceiling". IT MUST NEVER RENDER THE
	// UPGRADE MODAL, so `details` carries no `used` and no `plan`.
	var details map[string]any
	if err := json.Unmarshal(body.Error.Details, &details); err != nil {
		t.Fatalf("details is not an object: %s", body.Error.Details)
	}
	if details["field"] != "marketplace_links" || details["limit"] != float64(marketplacelink.MaxLinks) ||
		details["given"] != float64(9) {
		t.Fatalf("details = %v, want {field, limit: 8, given: 9}", details)
	}
	for _, forbidden := range []string{"used", "plan", "resource"} {
		if _, present := details[forbidden]; present {
			t.Errorf("details carries %q — a fixed ceiling must never reach the billing surface", forbidden)
		}
	}

	// Eight is fine, and the ceiling applies on PATCH identically.
	created := h.createProduct(t, map[string]any{
		"name": "Eight", "sku": "CAP-8", "price": "1.00",
		"marketplace_links": nine[:8],
	})
	if patched := h.do(http.MethodPatch, "/v1/products/"+created.ID.String(),
		map[string]any{"marketplace_links": nine}); patched.Status != http.StatusUnprocessableEntity {
		t.Fatalf("PATCH status %d body %s, want 422", patched.Status, patched.Body)
	}
	// The 422 rolled back: the product still has its eight.
	var out linkedProduct
	h.do(http.MethodGet, "/v1/products/"+created.ID.String(), nil).JSON(t, &out)
	if out.MarketplaceLinks == nil || len(*out.MarketplaceLinks) != 8 {
		t.Fatalf("links = %v, want the original eight", out.MarketplaceLinks)
	}
}

// ---------------------------------------------------------------------------
// MKT-T03 / MKT-T04 — content validation over the wire
// ---------------------------------------------------------------------------

func TestMKTT03AndT04URLValidationOverTheWire(t *testing.T) {
	h := newHarness(t)
	h.signupAndVerify("Admin", "admin@urls.test", "URLs Co")

	for name, tt := range map[string]struct {
		url   string
		issue string
	}{
		"http":              {"http://www.tokopedia.com/acme", "must_be_https"},
		"javascript":        {"javascript:alert(document.cookie)", "must_be_https"},
		"data":              {"data:text/html;base64,PHNjcmlwdD4x", "must_be_https"},
		"protocol relative": {"//attacker.example/acme", "must_be_https"},
		"bare hostname":     {"example.com/acme", "must_be_https"},
		"uppercase scheme":  {"HTTPS://www.tokopedia.com/acme", "must_be_https"},
		"userinfo":          {"https://www.tokopedia.com@attacker.example/acme", "invalid_url"},
		"over length":       {"https://x.test/" + strings.Repeat("a", 2048), "too_long"},
	} {
		t.Run(name, func(t *testing.T) {
			resp := h.do(http.MethodPost, "/v1/products", map[string]any{
				"name": "Bad", "sku": "BAD-" + uuid.NewString(), "price": "1.00",
				"marketplace_links": []map[string]any{link("other", tt.url)},
			})
			if resp.Status != http.StatusBadRequest {
				t.Fatalf("status %d body %s, want 400", resp.Status, resp.Body)
			}
			body := resp.APIError(t)
			if body.Error.Code != web.CodeValidation {
				t.Fatalf("code = %q, want VALIDATION_ERROR", body.Error.Code)
			}
			var entries []struct {
				Field string `json:"field"`
				Issue string `json:"issue"`
			}
			if err := json.Unmarshal(body.Error.Details, &entries); err != nil {
				t.Fatalf("details is not an array: %s", body.Error.Details)
			}
			if len(entries) != 1 || entries[0].Field != "marketplace_links.0.url" ||
				entries[0].Issue != tt.issue {
				t.Fatalf("details = %+v, want marketplace_links.0.url / %s", entries, tt.issue)
			}
		})
	}

	t.Run("every bad item is reported in one response, dot-indexed", func(t *testing.T) {
		resp := h.do(http.MethodPost, "/v1/products", map[string]any{
			"name": "Three Bad", "sku": "BAD-MANY", "price": "1.00",
			"marketplace_links": []map[string]any{
				link("other", "http://a.example/x"),
				link("other", "https://ok.example/x"),
				labelledLink("other", "https://c.example/x", strings.Repeat("l", 81)),
			},
		})
		if resp.Status != http.StatusBadRequest {
			t.Fatalf("status %d body %s", resp.Status, resp.Body)
		}
		raw := string(resp.APIError(t).Error.Details)
		for _, want := range []string{`"marketplace_links.0.url"`, `"marketplace_links.2.label"`} {
			if !strings.Contains(raw, want) {
				t.Errorf("details = %s, want %s", raw, want)
			}
		}
		if strings.Contains(raw, "marketplace_links.1.") {
			t.Errorf("details = %s, the valid item must not be reported", raw)
		}
		// Dots, not brackets: useApiFormErrors hands `field` straight to
		// react-hook-form's setError, whose useFieldArray paths are dot-indexed.
		if strings.Contains(raw, "marketplace_links[") {
			t.Errorf("details = %s uses bracket notation", raw)
		}
	})

	t.Run("id and position are not input keys", func(t *testing.T) {
		// web.Decode's DisallowUnknownFields is what makes array order the ONLY
		// ordering channel and stops a client pinning an id.
		for _, extra := range []string{"id", "position"} {
			body := map[string]any{
				"name": "Extra", "sku": "EXTRA-" + extra, "price": "1.00",
				"marketplace_links": []map[string]any{{
					"marketplace": "shopee", "url": "https://shopee.co.id/acme/x",
					extra: "0",
				}},
			}
			resp := h.do(http.MethodPost, "/v1/products", body)
			if resp.Status != http.StatusBadRequest {
				t.Errorf("a link carrying %q answered %d, want 400", extra, resp.Status)
			}
		}
	})

	t.Run("an unknown marketplace is unsupported_value, not a 500", func(t *testing.T) {
		resp := h.do(http.MethodPost, "/v1/products", map[string]any{
			"name": "Etsy", "sku": "ETSY-1", "price": "1.00",
			"marketplace_links": []map[string]any{link("etsy", "https://www.etsy.com/listing/1")},
		})
		if resp.Status != http.StatusBadRequest {
			t.Fatalf("status %d body %s, want 400", resp.Status, resp.Body)
		}
		if !strings.Contains(string(resp.Body), "unsupported_value") {
			t.Fatalf("body = %s", resp.Body)
		}
	})
}

func TestALabelWithMarkupIsStoredAsTextAndEchoedEscapedByTheClient(t *testing.T) {
	// The server stores the label verbatim: it is plain text with no markup
	// semantics, rendered as a React text child, which HTML-escapes it. What must
	// be true server-side is that nothing sanitises it into something else and
	// nothing logs it.
	h := newHarness(t)
	h.signupAndVerify("Admin", "admin@label.test", "Label Co")
	payload := `<img src=x onerror=alert(1)>`
	created := h.createProduct(t, map[string]any{
		"name": "Labelled", "sku": "LABEL-1", "price": "1.00",
		"marketplace_links": []map[string]any{
			labelledLink("other", "https://shop.example/p/1", payload),
		},
	})
	var out linkedProduct
	h.do(http.MethodGet, "/v1/products/"+created.ID.String(), nil).JSON(t, &out)
	got := (*out.MarketplaceLinks)[0]
	if got.Label == nil || *got.Label != payload {
		t.Fatalf("label = %v, want the verbatim text", got.Label)
	}

	// The activity log is not a second copy of the catalogue: counts only.
	var diffs string
	if err := h.db.AdminPool.QueryRow(context.Background(), `
		select coalesce(string_agg(diff::text, ' '), '') from activity_logs
		 where entity_type = 'product' and entity_id = $1`, created.ID).Scan(&diffs); err != nil {
		t.Fatalf("read diffs: %v", err)
	}
	if strings.Contains(diffs, "onerror") || strings.Contains(diffs, "shop.example") {
		t.Fatalf("the activity diff carries a label or a URL: %s", diffs)
	}
}

// ---------------------------------------------------------------------------
// MKT-T08 — the module gate
// ---------------------------------------------------------------------------

func TestMKTT08ModuleOffRejectsWritesAndOmitsTheKey(t *testing.T) {
	h := newHarness(t)
	h.signupAndVerify("Admin", "admin@off.test", "Off Co")
	org := h.orgIDOf("off-co")

	created := h.createProduct(t, map[string]any{
		"name": "Gated", "sku": "OFF-1", "price": "1.00",
		"marketplace_links": []map[string]any{
			link("shopee", "https://shopee.co.id/acme/kept"),
		},
	})
	h.disableModule(t, org, feature.MarketplaceLinks)

	t.Run("the key is absent from every read, and no query is issued", func(t *testing.T) {
		_, raw := h.linkedProduct(t, "/v1/products/"+created.ID.String())
		if strings.Contains(string(raw), "marketplace_links") {
			t.Fatalf("detail payload names marketplace_links: %s", raw)
		}
		list := h.do(http.MethodGet, "/v1/products", nil)
		if strings.Contains(string(list.Body), "marketplace_links") {
			t.Fatalf("list payload names marketplace_links: %s", list.Body)
		}
	})

	t.Run("writes are rejected, not silently dropped", func(t *testing.T) {
		// Present with ANY value, including [] and null: a client must never believe
		// a write landed, and links must not be clearable through a disabled module.
		for name, value := range map[string]any{
			"a list":     []map[string]any{link("shopee", "https://shopee.co.id/acme/new")},
			"[]":         []map[string]any{},
			"null":       nil,
			"a bad list": []map[string]any{link("etsy", "javascript:alert(1)")},
		} {
			t.Run(name, func(t *testing.T) {
				resp := h.do(http.MethodPatch, "/v1/products/"+created.ID.String(),
					map[string]any{"marketplace_links": value})
				if resp.Status != http.StatusForbidden {
					t.Fatalf("status %d body %s, want 403", resp.Status, resp.Body)
				}
				body := resp.APIError(t)
				if body.Error.Code != web.CodeFeatureDisabled {
					t.Fatalf("code = %q, want FEATURE_DISABLED", body.Error.Code)
				}
				var details map[string]string
				if err := json.Unmarshal(body.Error.Details, &details); err != nil {
					t.Fatalf("details: %s", body.Error.Details)
				}
				if details["feature"] != "marketplace_links" || details["field"] != "marketplace_links" {
					t.Fatalf("details = %v, want {feature, field}", details)
				}
				// THE GATE RUNS BEFORE CONTENT VALIDATION, so a caller with the module
				// off learns nothing about which of their links was malformed.
				if strings.Contains(strings.ToLower(body.Error.Message), "https") {
					t.Errorf("message leaks a validation detail: %q", body.Error.Message)
				}
			})
		}
	})

	t.Run("POST is gated identically", func(t *testing.T) {
		resp := h.do(http.MethodPost, "/v1/products", map[string]any{
			"name": "New Gated", "sku": "OFF-2", "price": "1.00",
			"marketplace_links": []map[string]any{link("shopee", "https://shopee.co.id/acme/z")},
		})
		if resp.Status != http.StatusForbidden {
			t.Fatalf("status %d body %s, want 403", resp.Status, resp.Body)
		}
	})

	t.Run("the product routes stay reachable, and the rows are kept", func(t *testing.T) {
		// There is NO RequireFeature on the product routes: a disabled module hides a
		// field, it does not take the catalogue away.
		if resp := h.do(http.MethodPatch, "/v1/products/"+created.ID.String(),
			map[string]any{"name": "Still Editable"}); resp.Status != http.StatusOK {
			t.Fatalf("a plain rename answered %d: %s", resp.Status, resp.Body)
		}
		var n int
		if err := h.db.AdminPool.QueryRow(context.Background(),
			`select count(*) from product_marketplace_links where product_id = $1`,
			created.ID).Scan(&n); err != nil {
			t.Fatalf("count: %v", err)
		}
		if n != 1 {
			t.Fatalf("%d rows survive with the module off, want 1 — disabling must keep them", n)
		}
	})

	t.Run("re-enabling restores the links exactly", func(t *testing.T) {
		h.exec(`update organization_features set enabled = true
		         where organization_id = $1 and feature = 'marketplace_links'`, org)
		var out linkedProduct
		h.do(http.MethodGet, "/v1/products/"+created.ID.String(), nil).JSON(t, &out)
		if out.MarketplaceLinks == nil || len(*out.MarketplaceLinks) != 1 ||
			(*out.MarketplaceLinks)[0].URL != "https://shopee.co.id/acme/kept" {
			t.Fatalf("links = %v; 'hidden but kept' must be literally true", out.MarketplaceLinks)
		}
	})
}

func TestTheUsageCounterIsRegisteredInTheRealImportGraph(t *testing.T) {
	// The init() in marketplacelink/model.go only runs if something imports the
	// package. product does, and cmd/api, cmd/worker and the admin console all
	// import product — so the counter is registered in all three. This test lives
	// HERE, where the full import graph is present; inside marketplacelink it would
	// pass trivially.
	//
	// The count is what the admin console quotes back before a disable: "N
	// marketplace links will be hidden but kept".
	h := newHarness(t)
	h.signupAndVerify("Admin", "admin@usage.test", "Usage Co")
	org := h.orgIDOf("usage-co")
	user := h.userIDOf("admin@usage.test")

	h.createProduct(t, map[string]any{
		"name": "Counted", "sku": "USAGE-1", "price": "1.00",
		"marketplace_links": []map[string]any{
			link("shopee", "https://shopee.co.id/acme/1"),
			link("lazada", "https://www.lazada.co.id/products/2"),
		},
	})

	usage, err := db.WithTenantTxAs(context.Background(), h.db.Pool, org, user,
		func(tx pgx.Tx) (feature.Usage, error) {
			return feature.UsageFor(context.Background(), tx, feature.MarketplaceLinks)
		})
	if err != nil {
		t.Fatalf("usage: %v", err)
	}
	if got, ok := usage.Counts["links"]; !ok || got != 2 {
		t.Fatalf(`Counts = %v, want links: 2 — the init() did not run in this binary`, usage.Counts)
	}
	// BlocksDisable is unset: links hide freely. Only variants blocks (FEAT-T06).
	if usage.BlockingCount != 0 || usage.BlockedReason != nil {
		t.Fatalf("the counter blocks a disable (%d, %v)", usage.BlockingCount, usage.BlockedReason)
	}
}

// ---------------------------------------------------------------------------
// MKT-T06, LAYER 2 — the runtime assertion
// ---------------------------------------------------------------------------

// tripwire is a listener that must never receive a connection.
//
// IT ASSERTS AT TCP ACCEPT, before any TLS handshake and before any HTTP
// parsing. That is deliberate: a connection ATTEMPT is already the failure. A
// handler-level assertion would miss a client that dials, fails the handshake
// against a plaintext listener, and gives up — which is exactly what a naive
// "fetch the https URL" would do here, and it would still have leaked
// reachability.
type tripwire struct {
	ln       net.Listener
	accepted atomic.Int32
}

func newTripwire(t *testing.T) *tripwire {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("tripwire listen: %v", err)
	}
	tw := &tripwire{ln: ln}
	// Also registered with the deny-by-default RoundTripper (layer 3), so a request
	// to this address is refused twice over.
	registerForbiddenTarget(ln.Addr().String())

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			tw.accepted.Add(1)
			_ = conn.Close()
		}
	}()
	t.Cleanup(func() { _ = ln.Close() })
	return tw
}

func (tw *tripwire) url() string { return "https://" + tw.ln.Addr().String() + "/latest/meta-data/" }

// assertNeverDialled is called at the end of the test rather than from the accept
// loop, because t.Errorf from a goroutine after the test has finished panics. The
// counter is atomic and the loop is the only writer.
func (tw *tripwire) assertNeverDialled(t *testing.T, stage string) {
	t.Helper()
	if n := tw.accepted.Load(); n != 0 {
		t.Fatalf("%s: the tripwire accepted %d connection(s). THE SERVER MUST NEVER "+
			"DEREFERENCE A STORED MARKETPLACE URL (PRD §1.4). A link preview, favicon, "+
			"thumbnail or link-health badge is a separate feature with its own threat "+
			"model and its own ADR — not an addition to marketplace links.", stage, n)
	}
}

func TestMKTT06NoCodePathFetchesAStoredMarketplaceURL(t *testing.T) {
	h := newHarness(t, harnessOpts{withCSV: true, withMedia: true})
	h.signupAndVerify("Admin", "admin@ssrf.test", "SSRF Co")
	org := h.orgIDOf("ssrf-co")
	user := h.userIDOf("admin@ssrf.test")

	tw := newTripwire(t)

	// ALL THREE OF THESE PASS THE https CHECK, WHICH IS THE POINT. The CHECK
	// defends the browser's href; abstention defends the network. A filtering
	// control would have to reject these, and rejecting them is not what protects
	// us — not fetching them is.
	hostile := []map[string]any{
		labelledLink("other", tw.url(), "loopback"),
		labelledLink("other", "https://169.254.169.254/latest/meta-data/iam/security-credentials/", "cloud metadata"),
		labelledLink("other", "https://links-must-never-be-fetched.internal/health", "internal hostname"),
	}
	registerForbiddenTarget("169.254.169.254")
	registerForbiddenTarget("links-must-never-be-fetched.internal")

	// 1. CREATE with all three.
	created := h.createProduct(t, map[string]any{
		"name": "Hostile", "sku": "SSRF-1", "price": "12.34", "status": "active",
		"marketplace_links": hostile,
	})
	tw.assertNeverDialled(t, "create")

	// 2. UPDATE, replacing the set (a replace re-reads and re-writes every row).
	if resp := h.do(http.MethodPatch, "/v1/products/"+created.ID.String(),
		map[string]any{"marketplace_links": hostile}); resp.Status != http.StatusOK {
		t.Fatalf("patch: status %d body %s", resp.Status, resp.Body)
	}
	tw.assertNeverDialled(t, "update")

	// 3. LIST and 4. DETAIL — the two hydration paths.
	if resp := h.do(http.MethodGet, "/v1/products?limit=25", nil); resp.Status != http.StatusOK {
		t.Fatalf("list: status %d", resp.Status)
	}
	detail, _ := h.linkedProduct(t, "/v1/products/"+created.ID.String())
	if detail.MarketplaceLinks == nil || len(*detail.MarketplaceLinks) != 3 {
		t.Fatalf("links = %v, want the three hostile URLs stored intact", detail.MarketplaceLinks)
	}
	tw.assertNeverDialled(t, "read")

	// 5. DUPLICATE — CopyTo moves the rows.
	if resp := h.do(http.MethodPost, "/v1/products/"+created.ID.String()+"/duplicate",
		nil); resp.Status != http.StatusCreated {
		t.Fatalf("duplicate: status %d body %s", resp.Status, resp.Body)
	}
	tw.assertNeverDialled(t, "duplicate")

	// 6. EXPORT — enqueue and run a job covering the product.
	exp := h.do(http.MethodPost, "/v1/exports", map[string]any{"filters": map[string]string{}})
	if exp.Status != http.StatusAccepted {
		t.Fatalf("create export: status %d body %s", exp.Status, exp.Body)
	}
	var exportJob struct {
		ID uuid.UUID `json:"id"`
	}
	exp.JSON(t, &exportJob)
	if err := h.runExport(t, org, user, exportJob.ID); err != nil {
		t.Fatalf("export worker: %v", err)
	}
	tw.assertNeverDialled(t, "export")

	// 7. IMPORT — upsert the same product by SKU, so the importer touches a row
	//    that carries the hostile links.
	csvBody := "sku,name,price\nSSRF-1,Hostile Renamed,15.00\n"
	key := h.uploadCSV(t, "ssrf.csv", csvBody)
	job := h.startImport(t, key, []string{"sku", "name", "price"},
		map[string]any{"update_existing_by_sku": true, "create_missing_categories": false})
	if err := h.runImport(t, org, user, job.ID); err != nil {
		t.Fatalf("import worker: %v", err)
	}
	tw.assertNeverDialled(t, "import")

	// 8. THE WORKERS' sweeps. The stale-job reaper runs untenanted through a
	//    SECURITY DEFINER function and is the path most likely to grow a "check
	//    every link" cron.
	if err := h.importWorker.HandleReap(context.Background(), importer.NewReapTask()); err != nil {
		t.Fatalf("reaper: %v", err)
	}
	tw.assertNeverDialled(t, "reaper")

	// 9. THE ADMIN FEATURE-USAGE READ, which counts link rows.
	if _, err := db.WithTenantTxAs(context.Background(), h.db.Pool, org, user,
		func(tx pgx.Tx) (feature.Usage, error) {
			return feature.UsageFor(context.Background(), tx, feature.MarketplaceLinks)
		}); err != nil {
		t.Fatalf("usage: %v", err)
	}
	tw.assertNeverDialled(t, "admin usage")

	// 10. And the links survived every one of those paths byte-for-byte: nothing
	//     rewrote, normalised or "cleaned" a hostile URL, because nothing needed to.
	final, _ := h.linkedProduct(t, "/v1/products/"+created.ID.String())
	if final.MarketplaceLinks == nil {
		t.Fatal("links vanished")
	}
	stored := map[string]bool{}
	for _, l := range *final.MarketplaceLinks {
		stored[l.URL] = true
	}
	for _, want := range hostile {
		if !stored[want["url"].(string)] {
			t.Errorf("%q is no longer stored; nothing may rewrite a URL", want["url"])
		}
	}

	// A last grace period: an asynchronous fetch fired during any of the above
	// would land here rather than being missed entirely.
	time.Sleep(150 * time.Millisecond)
	tw.assertNeverDialled(t, "after a grace period")
}

// TestTheDenyByDefaultTransportActuallyDenies proves layer 3 is not vacuous.
//
// A guard nobody has ever seen fire is indistinguishable from a guard that does
// not work, and this one only ever fires on a bug. So: fire it deliberately,
// assert it refused, and then forget the recorded violation so TestMain does not
// fail the binary for this test's own probe.
func TestTheDenyByDefaultTransportActuallyDenies(t *testing.T) {
	const probe = "https://links-must-never-be-fetched.invalid/probe"
	before := outboundViolations.count()

	resp, err := http.Get(probe)
	if err == nil {
		_ = resp.Body.Close()
		t.Fatal("an outbound request to a non-allowlisted host succeeded; " +
			"layer 3 of MKT-T06 is not installed")
	}
	if !strings.Contains(err.Error(), "denied by default") {
		t.Fatalf("err = %v, want the deny-by-default refusal", err)
	}
	if outboundViolations.count() <= before {
		t.Fatal("the refusal was not recorded, so TestMain would not fail the binary")
	}
	outboundViolations.forget("links-must-never-be-fetched.invalid")
}
