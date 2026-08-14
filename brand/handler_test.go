package brand

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/escape/e-commerce-api/db"
	"github.com/escape/e-commerce-api/feature"
	"github.com/escape/e-commerce-api/web"
)

// handler_test.go exercises the five routes through the real gate stack
// (ReadOnlyGuard → RequireFeature → RequireRole) and asserts the WIRE shapes the
// frontend and the contract doc depend on.
//
// Authenticate, RateLimitUser, CSRF and Tenant are upstream of this package and
// covered by tests/auth_test.go; the middleware under test here is the part
// Mount owns, so identity is injected directly rather than logged in for.

type apiEnv struct {
	*env
	ident  web.Identity
	router http.Handler
}

func newAPI(t *testing.T) *apiEnv {
	t.Helper()
	e := newEnv(t)
	a := &apiEnv{env: e}
	a.ident = web.Identity{
		UserID:   e.seed.A.Admin.ID,
		OrgID:    e.seed.A.ID,
		Role:     web.RoleAdmin,
		Features: feature.Set{feature.Brands: true},
	}

	r := chi.NewRouter()
	r.Use(web.RequestID)
	// Stands in for Authenticate + Tenant: it populates exactly what they
	// populate, from the mutable ident above.
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			ctx := web.WithIdentity(req.Context(), a.ident)
			ctx = db.WithOrg(ctx, a.ident.OrgID, a.ident.UserID)
			next.ServeHTTP(w, req.WithContext(ctx))
		})
	})
	NewHandler(e.store).Mount(r)
	a.router = r
	return a
}

type reply struct {
	Status int
	Body   []byte
}

func (r reply) decode(t *testing.T, dst any) {
	t.Helper()
	if err := json.Unmarshal(r.Body, dst); err != nil {
		t.Fatalf("decode %s: %v", r.Body, err)
	}
}

type errBody struct {
	Error struct {
		Code    string          `json:"code"`
		Message string          `json:"message"`
		Details json.RawMessage `json:"details"`
	} `json:"error"`
}

func (r reply) apiError(t *testing.T) errBody {
	t.Helper()
	var out errBody
	r.decode(t, &out)
	return out
}

func (a *apiEnv) do(t *testing.T, method, path string, body any) reply {
	t.Helper()
	var buf *bytes.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		buf = bytes.NewReader(raw)
	} else {
		buf = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, path, buf)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	w := httptest.NewRecorder()
	a.router.ServeHTTP(w, req)
	return reply{Status: w.Code, Body: w.Body.Bytes()}
}

// raw sends a body verbatim, for the unknown-field case.
func (a *apiEnv) raw(t *testing.T, method, path, body string) reply {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	a.router.ServeHTTP(w, req)
	return reply{Status: w.Code, Body: w.Body.Bytes()}
}

// ---------------------------------------------------------------------------
// Happy paths and wire shapes
// ---------------------------------------------------------------------------

func TestHandlerCreateAndListWireShape(t *testing.T) {
	a := newAPI(t)

	res := a.do(t, http.MethodPost, "/brands", map[string]any{
		"name": "Acme Apparel", "website_url": "https://acme.test"})
	if res.Status != http.StatusCreated {
		t.Fatalf("POST /brands = %d: %s", res.Status, res.Body)
	}
	var created Brand
	res.decode(t, &created)
	if created.Slug != "acme-apparel" || created.ProductCount != 0 {
		t.Fatalf("created = %+v", created)
	}

	res = a.do(t, http.MethodGet, "/brands", nil)
	if res.Status != http.StatusOK {
		t.Fatalf("GET /brands = %d: %s", res.Status, res.Body)
	}
	// Unpaginated: {"data":[…]} and NO meta key. The 1,000 ceiling is what makes
	// that safe, so the two are one decision.
	var envelope map[string]json.RawMessage
	res.decode(t, &envelope)
	if _, hasData := envelope["data"]; !hasData {
		t.Fatalf("body %s has no data key", res.Body)
	}
	if _, hasMeta := envelope["meta"]; hasMeta {
		t.Fatalf("body %s carries meta; GET /brands is not paginated", res.Body)
	}

	res = a.do(t, http.MethodGet, "/brands/"+created.ID.String(), nil)
	if res.Status != http.StatusOK {
		t.Fatalf("GET /brands/{id} = %d: %s", res.Status, res.Body)
	}
}

func TestHandlerEmptyListIsAnEmptyArrayNotNull(t *testing.T) {
	a := newAPI(t)
	res := a.do(t, http.MethodGet, "/brands", nil)
	if got := strings.TrimSpace(string(res.Body)); got != `{"data":[]}` {
		t.Fatalf("body = %s, want {\"data\":[]}", got)
	}
}

func TestHandlerDeleteWithDetachQueryParam(t *testing.T) {
	a := newAPI(t)
	b := a.mustCreate(t, a.ctxA, "Acme")
	a.attach(t, a.seed.A.ID, b.ID, "active", 2)

	res := a.do(t, http.MethodDelete, "/brands/"+b.ID.String(), nil)
	if res.Status != http.StatusConflict {
		t.Fatalf("DELETE without detach = %d: %s", res.Status, res.Body)
	}
	// The 409's details is an OBJECT on the wire.
	var details HasProductsDetails
	if err := json.Unmarshal(res.apiError(t).Error.Details, &details); err != nil {
		t.Fatalf("details: %v", err)
	}
	if details.Issue != "in_use" || details.ProductCount != 2 ||
		len(details.Options) != 1 || details.Options[0] != "detach" {
		t.Fatalf("details = %+v", details)
	}

	// Any value other than the literal "true" must NOT detach.
	res = a.do(t, http.MethodDelete, "/brands/"+b.ID.String()+"?detach=1", nil)
	if res.Status != http.StatusConflict {
		t.Fatalf("DELETE ?detach=1 = %d, want 409: %s", res.Status, res.Body)
	}

	res = a.do(t, http.MethodDelete, "/brands/"+b.ID.String()+"?detach=true", nil)
	if res.Status != http.StatusNoContent {
		t.Fatalf("DELETE ?detach=true = %d: %s", res.Status, res.Body)
	}
	if a.brandExists(t, b.ID) {
		t.Fatal("brand still present")
	}
}

// ---------------------------------------------------------------------------
// Validation and error mapping
// ---------------------------------------------------------------------------

func TestHandlerValidationAndNotFound(t *testing.T) {
	a := newAPI(t)

	tests := []struct {
		name       string
		method     string
		path       string
		body       any
		wantStatus int
		wantField  string
		wantIssue  string
	}{
		{"malformed uuid", http.MethodGet, "/brands/not-a-uuid", nil,
			http.StatusBadRequest, "id", "invalid_uuid"},
		{"unknown sort key", http.MethodGet, "/brands?sort=b.name%3B+drop", nil,
			http.StatusBadRequest, "sort", "unsupported_value"},
		{"search too long", http.MethodGet, "/brands?search=" + strings.Repeat("a", MaxSearchLen+1), nil,
			http.StatusBadRequest, "search", "too_long"},
		{"blank name", http.MethodPost, "/brands", map[string]any{"name": "  "},
			http.StatusBadRequest, "name", "required"},
		{"non-https website", http.MethodPost, "/brands", map[string]any{"name": "X", "website_url": "http://x.test"},
			http.StatusBadRequest, "website_url", "invalid_url"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res := a.do(t, tt.method, tt.path, tt.body)
			if res.Status != tt.wantStatus {
				t.Fatalf("status = %d, want %d: %s", res.Status, tt.wantStatus, res.Body)
			}
			var issues []web.FieldIssue
			if err := json.Unmarshal(res.apiError(t).Error.Details, &issues); err != nil {
				t.Fatalf("details: %v", err)
			}
			if len(issues) != 1 || issues[0].Field != tt.wantField || issues[0].Issue != tt.wantIssue {
				t.Fatalf("issues = %+v, want [{%s %s}]", issues, tt.wantField, tt.wantIssue)
			}
		})
	}

	t.Run("unknown id is 404 with no details", func(t *testing.T) {
		res := a.do(t, http.MethodGet, "/brands/"+uuid.NewString(), nil)
		if res.Status != http.StatusNotFound {
			t.Fatalf("status = %d: %s", res.Status, res.Body)
		}
		body := res.apiError(t)
		if body.Error.Code != "NOT_FOUND" || len(body.Error.Details) != 0 {
			t.Fatalf("body = %s", res.Body)
		}
	})

	t.Run("slug cannot be smuggled in", func(t *testing.T) {
		res := a.raw(t, http.MethodPost, "/brands", `{"name":"Acme","slug":"mine"}`)
		if res.Status != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400: %s", res.Status, res.Body)
		}
	})

	t.Run("empty PATCH body", func(t *testing.T) {
		b := a.mustCreate(t, a.ctxA, "Patchable")
		res := a.raw(t, http.MethodPatch, "/brands/"+b.ID.String(), `{}`)
		if res.Status != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400: %s", res.Status, res.Body)
		}
		var issues []web.FieldIssue
		if err := json.Unmarshal(res.apiError(t).Error.Details, &issues); err != nil {
			t.Fatalf("details: %v", err)
		}
		if len(issues) != 1 || issues[0].Field != "body" {
			t.Fatalf("issues = %+v, want [{body required}]", issues)
		}
	})
}

// ---------------------------------------------------------------------------
// BRA-T08 on the wire — never the upgrade path
// ---------------------------------------------------------------------------

func TestHandlerCeilingResponseCarriesNoUpgradeAffordance(t *testing.T) {
	a := newAPI(t)
	if _, err := a.d.AdminPool.Exec(context.Background(), `
		insert into brands (organization_id, name, slug)
		select $1, 'Brand ' || g, 'brand-' || g from generate_series(1, $2) g`,
		a.seed.A.ID, MaxBrandsPerOrg); err != nil {
		t.Fatalf("fill to ceiling: %v", err)
	}

	res := a.do(t, http.MethodPost, "/brands", map[string]any{"name": "One Too Many"})
	if res.Status != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422: %s", res.Status, res.Body)
	}
	body := res.apiError(t)
	if body.Error.Code != string(CodeLimitExceeded) {
		t.Fatalf("code = %q, want LIMIT_EXCEEDED", body.Error.Code)
	}
	banned := regexp.MustCompile(`(?i)upgrade|plan|billing|pricing`)
	if banned.Match(res.Body) {
		t.Fatalf("422 body must not hint at an upgrade path: %s", res.Body)
	}
}

// ---------------------------------------------------------------------------
// BRA-T10 (brand endpoints) and the rest of the gate stack
// ---------------------------------------------------------------------------

// TestBRA_T10_EveryRouteIs403WhenTheModuleIsOff covers the reason RequireFeature
// sits at route level rather than inside the mutating group: READS must 403 too.
func TestBRA_T10_EveryRouteIs403WhenTheModuleIsOff(t *testing.T) {
	a := newAPI(t)
	b := a.mustCreate(t, a.ctxA, "Acme")
	a.ident.Features = feature.Set{feature.Brands: false}

	routes := []struct{ method, path string }{
		{http.MethodGet, "/brands"},
		{http.MethodGet, "/brands/" + b.ID.String()},
		{http.MethodPost, "/brands"},
		{http.MethodPatch, "/brands/" + b.ID.String()},
		{http.MethodDelete, "/brands/" + b.ID.String()},
	}
	for _, rt := range routes {
		t.Run(rt.method+" "+rt.path, func(t *testing.T) {
			res := a.do(t, rt.method, rt.path, map[string]any{"name": "X"})
			if res.Status != http.StatusForbidden {
				t.Fatalf("status = %d, want 403: %s", res.Status, res.Body)
			}
			body := res.apiError(t)
			if body.Error.Code != string(web.CodeFeatureDisabled) {
				t.Fatalf("code = %q, want FEATURE_DISABLED", body.Error.Code)
			}
			// details carries {feature} and nothing else — never a hint that it
			// could be turned on.
			var details map[string]string
			if err := json.Unmarshal(body.Error.Details, &details); err != nil {
				t.Fatalf("details: %v", err)
			}
			if len(details) != 1 || details["feature"] != "brands" {
				t.Fatalf("details = %v, want {feature: brands}", details)
			}
		})
	}

	// A nil Set (a worker context, or Tenant never having run) fails closed.
	a.ident.Features = nil
	if res := a.do(t, http.MethodGet, "/brands", nil); res.Status != http.StatusForbidden {
		t.Fatalf("nil feature set: status = %d, want 403", res.Status)
	}
}

// TestBRA_T10_TheFeatureGateAnswersEveryRoleIdentically is the RBAC-T10 property:
// with the module off, a viewer and a manager get the SAME code on the same
// route, so the role gate cannot be used as an oracle for provisioning state.
func TestBRA_T10_TheFeatureGateAnswersEveryRoleIdentically(t *testing.T) {
	a := newAPI(t)
	a.ident.Features = feature.Set{feature.Brands: false}

	var codes []string
	for _, role := range []web.Role{web.RoleAdmin, web.RoleManager, web.RoleViewer} {
		a.ident.Role = role
		res := a.do(t, http.MethodPost, "/brands", map[string]any{"name": "X"})
		if res.Status != http.StatusForbidden {
			t.Fatalf("%s: status = %d, want 403", role, res.Status)
		}
		codes = append(codes, res.apiError(t).Error.Code)
	}
	if codes[0] != codes[1] || codes[1] != codes[2] {
		t.Fatalf("codes differ by role: %v — the role gate is an oracle", codes)
	}
}

func TestHandlerRoleGating(t *testing.T) {
	a := newAPI(t)
	b := a.mustCreate(t, a.ctxA, "Acme")
	a.ident.Role = web.RoleViewer

	if res := a.do(t, http.MethodGet, "/brands", nil); res.Status != http.StatusOK {
		t.Fatalf("viewer GET /brands = %d: %s", res.Status, res.Body)
	}
	if res := a.do(t, http.MethodGet, "/brands/"+b.ID.String(), nil); res.Status != http.StatusOK {
		t.Fatalf("viewer GET /brands/{id} = %d: %s", res.Status, res.Body)
	}

	writes := []struct{ method, path string }{
		{http.MethodPost, "/brands"},
		{http.MethodPatch, "/brands/" + b.ID.String()},
		{http.MethodDelete, "/brands/" + b.ID.String()},
	}
	for _, w := range writes {
		res := a.do(t, w.method, w.path, map[string]any{"name": "X"})
		if res.Status != http.StatusForbidden {
			t.Fatalf("viewer %s %s = %d, want 403: %s", w.method, w.path, res.Status, res.Body)
		}
		if code := res.apiError(t).Error.Code; code != string(web.CodeForbidden) {
			t.Fatalf("viewer %s %s code = %q, want FORBIDDEN", w.method, w.path, code)
		}
	}
}

// TestHandlerReadOnlyGuardBlocksWritesOnly pins the gate ORDER: ReadOnlyGuard is
// above RequireFeature, so a past-due organization is refused on writes
// regardless of module state, and reads are untouched.
func TestHandlerReadOnlyGuardBlocksWritesOnly(t *testing.T) {
	a := newAPI(t)
	b := a.mustCreate(t, a.ctxA, "Acme")
	a.ident.ReadOnly = true

	if res := a.do(t, http.MethodGet, "/brands", nil); res.Status != http.StatusOK {
		t.Fatalf("read-only GET = %d, want 200: %s", res.Status, res.Body)
	}
	res := a.do(t, http.MethodPost, "/brands", map[string]any{"name": "New"})
	if res.Status != http.StatusForbidden {
		t.Fatalf("read-only POST = %d, want 403: %s", res.Status, res.Body)
	}
	var details map[string]string
	if err := json.Unmarshal(res.apiError(t).Error.Details, &details); err != nil {
		t.Fatalf("details: %v", err)
	}
	if details["issue"] != "org_read_only" {
		t.Fatalf("details = %v, want org_read_only — ReadOnlyGuard must win over the feature gate", details)
	}

	// And with the module ALSO off, ReadOnlyGuard is still the answer on a write.
	a.ident.Features = feature.Set{feature.Brands: false}
	res = a.do(t, http.MethodDelete, fmt.Sprintf("/brands/%s", b.ID), nil)
	if res.Status != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", res.Status)
	}
	if err := json.Unmarshal(res.apiError(t).Error.Details, &details); err != nil {
		t.Fatalf("details: %v", err)
	}
	if details["issue"] != "org_read_only" {
		t.Fatalf("details = %v, want org_read_only first", details)
	}
}

// The handler must never be reachable without an identity: RequireFeature returns
// 401 rather than treating an absent Identity as "every module on".
func TestHandlerWithoutIdentityIs401(t *testing.T) {
	e := newEnv(t)
	r := chi.NewRouter()
	r.Use(web.RequestID)
	NewHandler(e.store).Mount(r)

	req := httptest.NewRequest(http.MethodGet, "/brands", nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401: %s", w.Code, w.Body.String())
	}
}
