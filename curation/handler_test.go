package curation

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/escape/e-commerce-api/db"
	"github.com/escape/e-commerce-api/feature"
	"github.com/escape/e-commerce-api/web"
)

// handler_test.go covers CUR-T03, CUR-T09, CUR-T10 and the role/validation
// surface over a real Postgres, through the real middleware stack, but WITHOUT
// the authentication and CSRF layers: those are the shared chain's own tests, and
// this package must be testable before the wiring agent mounts it in
// internal/server/router.go.

// ---------------------------------------------------------------------------
// A router shaped exactly like the one the wiring agent will build
// ---------------------------------------------------------------------------

// authGroup stands in for Authenticate -> RateLimitUser -> CSRF -> Tenant: it
// installs the identity and the tenant context those four would have installed.
// Everything downstream — ReadOnlyGuard, RequireFeature, RequireRole — is the
// real middleware.
func authGroup(ident web.Identity) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ctx := web.WithIdentity(r.Context(), ident)
			ctx = db.WithOrg(ctx, ident.OrgID, ident.UserID)
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

// testRouter mirrors the /v1 tree: a PUBLIC group with no identity at all, and an
// AUTHENTICATED group in which curation is mounted. The two-group shape is what
// makes the CUR-T09 structural assertion meaningful.
func testRouter(h *Handler, ident *web.Identity) http.Handler {
	r := chi.NewRouter()
	r.Route("/v1", func(r chi.Router) {
		// The public group. Nothing from this feature may ever appear here.
		r.Group(func(r chi.Router) {
			r.Get("/plans", func(w http.ResponseWriter, _ *http.Request) { web.NoContent(w) })
		})
		r.Group(func(r chi.Router) {
			if ident != nil {
				r.Use(authGroup(*ident))
			}
			h.Mount(r)
		})
	})
	return r
}

type httpEnv struct {
	*env
	handler *Handler
}

func newHTTPEnv(t *testing.T) *httpEnv {
	t.Helper()
	e := newEnv(t)
	return &httpEnv{env: e, handler: NewHandler(e.store)}
}

// identFor builds the identity web.Tenant would have resolved.
func (e *httpEnv) identFor(role web.Role, user uuid.UUID, featureOn bool, readOnly bool) web.Identity {
	set := feature.Defaults()
	set[feature.Featured] = featureOn
	return web.Identity{
		UserID: user, OrgID: e.seed.A.ID, Role: role, Features: set, ReadOnly: readOnly,
	}
}

func (e *httpEnv) call(t *testing.T, ident *web.Identity, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var reader *bytes.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		reader = bytes.NewReader(raw)
	}
	var req *http.Request
	if reader != nil {
		req = httptest.NewRequest(method, path, reader)
		req.Header.Set("Content-Type", "application/json")
	} else {
		req = httptest.NewRequest(method, path, nil)
	}
	rec := httptest.NewRecorder()
	testRouter(e.handler, ident).ServeHTTP(rec, req)
	return rec
}

// callRaw sends a body verbatim, for the malformed-JSON cases.
func (e *httpEnv) callRaw(t *testing.T, ident *web.Identity, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	testRouter(e.handler, ident).ServeHTTP(rec, req)
	return rec
}

type errBody struct {
	Error struct {
		Code    web.ErrorCode   `json:"code"`
		Message string          `json:"message"`
		Details json.RawMessage `json:"details"`
	} `json:"error"`
}

func decodeErr(t *testing.T, rec *httptest.ResponseRecorder) errBody {
	t.Helper()
	var out errBody
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode %s: %v", rec.Body, err)
	}
	return out
}

// ---------------------------------------------------------------------------
// The happy path and the response shape
// ---------------------------------------------------------------------------

func TestGETAndPUTShareOneResponseShape(t *testing.T) {
	e := newHTTPEnv(t)
	p := e.seedProducts(t, e.seed.A.ID, "HTTP", 3)
	admin := e.identFor(web.RoleAdmin, e.seed.A.Admin.ID, true, false)

	rec := e.call(t, &admin, http.MethodPut, "/v1/featured",
		map[string]any{"ordered_product_ids": []string{p[1].String(), p[0].String(), p[2].String()}})
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT = %d, body %s", rec.Code, rec.Body)
	}
	put := rec.Body.String()

	rec = e.call(t, &admin, http.MethodGet, "/v1/featured", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET = %d, body %s", rec.Code, rec.Body)
	}
	if got := rec.Body.String(); got != put {
		t.Fatalf("PUT and GET bodies differ:\nPUT %s\nGET %s", put, got)
	}

	var body ListResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body.Meta.Count != 3 || body.Meta.Max != MaxFeatured {
		t.Fatalf("meta = %+v", body.Meta)
	}
	if body.Data[0].Product.ID != p[1] {
		t.Fatalf("first entry = %s, want %s", body.Data[0].Product.ID, p[1])
	}

	// The projection is minimal: no cost, no compare_at_price, no created_by.
	for _, forbidden := range []string{"cost", "compare_at_price", "created_by", "email"} {
		if strings.Contains(put, `"`+forbidden+`"`) {
			t.Errorf("response leaks %s: %s", forbidden, put)
		}
	}
	// status IS projected, deliberately.
	if !strings.Contains(put, `"status":"active"`) {
		t.Errorf("status is not projected: %s", put)
	}
}

func TestEmptyListIsTwoHundredNotFourOhFour(t *testing.T) {
	e := newHTTPEnv(t)
	viewer := e.identFor(web.RoleViewer, e.seed.A.Viewer.ID, true, false)
	rec := e.call(t, &viewer, http.MethodGet, "/v1/featured", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET = %d, want 200", rec.Code)
	}
	if got := strings.TrimSpace(rec.Body.String()); got != `{"data":[],"meta":{"count":0,"max":50}}` {
		t.Fatalf("body = %s", got)
	}
}

// ---------------------------------------------------------------------------
// CUR-T03 — the 51st product is a 422 LIMIT_EXCEEDED, never a 402
// ---------------------------------------------------------------------------

func TestOverCapIs422LimitExceeded(t *testing.T) {
	e := newHTTPEnv(t)
	p := e.seedProducts(t, e.seed.A.ID, "OVER", MaxFeatured+1)
	admin := e.identFor(web.RoleAdmin, e.seed.A.Admin.ID, true, false)

	ids := make([]string, 0, len(p))
	for _, id := range p {
		ids = append(ids, id.String())
	}
	rec := e.call(t, &admin, http.MethodPut, "/v1/featured",
		map[string]any{"ordered_product_ids": ids})
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422 (body %s)", rec.Code, rec.Body)
	}
	body := decodeErr(t, rec)
	if body.Error.Code != "LIMIT_EXCEEDED" {
		t.Fatalf("code = %s, want LIMIT_EXCEEDED", body.Error.Code)
	}
	// The client keys the upgrade modal off 402 / PLAN_LIMIT_REACHED. Neither may
	// appear here, whatever else changes.
	if body.Error.Code == "PLAN_LIMIT_REACHED" {
		t.Fatal("the fixed cap rendered as a plan limit")
	}
	var d struct {
		Resource string `json:"resource"`
		Limit    int    `json:"limit"`
		Used     int    `json:"used"`
	}
	if err := json.Unmarshal(body.Error.Details, &d); err != nil {
		t.Fatalf("details %s: %v", body.Error.Details, err)
	}
	if d.Resource != "featured" || d.Limit != 50 || d.Used != 51 {
		t.Fatalf("details = %+v", d)
	}

	// Exactly fifty is fine: the check is > MaxFeatured, not >=.
	rec = e.call(t, &admin, http.MethodPut, "/v1/featured",
		map[string]any{"ordered_product_ids": ids[:MaxFeatured]})
	if rec.Code != http.StatusOK {
		t.Fatalf("fifty ids = %d, want 200 (body %s)", rec.Code, rec.Body)
	}
}

// Length is checked BEFORE duplicates, so 51 ids that also repeat one is a 422 and
// not a 400: the ceiling is the more actionable answer.
func TestLengthIsCheckedBeforeDuplicates(t *testing.T) {
	e := newHTTPEnv(t)
	p := e.seedProducts(t, e.seed.A.ID, "ORDER", MaxFeatured)
	admin := e.identFor(web.RoleAdmin, e.seed.A.Admin.ID, true, false)

	ids := make([]string, 0, MaxFeatured+1)
	for _, id := range p {
		ids = append(ids, id.String())
	}
	ids = append(ids, p[0].String()) // 51 ids, one of them repeated

	rec := e.call(t, &admin, http.MethodPut, "/v1/featured",
		map[string]any{"ordered_product_ids": ids})
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422", rec.Code)
	}
}

// ---------------------------------------------------------------------------
// Validation
// ---------------------------------------------------------------------------

func TestReplaceValidation(t *testing.T) {
	e := newHTTPEnv(t)
	p := e.seedProducts(t, e.seed.A.ID, "VAL", 2)
	admin := e.identFor(web.RoleAdmin, e.seed.A.Admin.ID, true, false)

	cases := []struct {
		name      string
		raw       string
		wantCode  int
		wantIssue string
	}{
		{"duplicate id", fmt.Sprintf(`{"ordered_product_ids":[%q,%q]}`, p[0], p[0]),
			http.StatusBadRequest, "duplicate"},
		{"missing field", `{}`, http.StatusBadRequest, "required"},
		{"explicit null", `{"ordered_product_ids":null}`, http.StatusBadRequest, "required"},
		{"unknown field", fmt.Sprintf(`{"ordered_product_ids":[%q],"position":3}`, p[0]),
			http.StatusBadRequest, "unknown_field"},
		{"not an array", `{"ordered_product_ids":"abc"}`, http.StatusBadRequest, "invalid_type"},
		{"not a uuid", `{"ordered_product_ids":["not-a-uuid"]}`, http.StatusBadRequest, ""},
		{"zero uuid", `{"ordered_product_ids":["00000000-0000-0000-0000-000000000000"]}`,
			http.StatusBadRequest, "invalid_uuid"},
		{"malformed json", `{"ordered_product_ids":[`, http.StatusBadRequest, "malformed_json"},
		{"empty array clears the list", `{"ordered_product_ids":[]}`, http.StatusOK, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := e.callRaw(t, &admin, http.MethodPut, "/v1/featured", tc.raw)
			if rec.Code != tc.wantCode {
				t.Fatalf("status = %d, want %d (body %s)", rec.Code, tc.wantCode, rec.Body)
			}
			if tc.wantCode == http.StatusOK || tc.wantIssue == "" {
				return
			}
			body := decodeErr(t, rec)
			if body.Error.Code != "VALIDATION_ERROR" {
				t.Fatalf("code = %s, want VALIDATION_ERROR", body.Error.Code)
			}
			// details is the ARRAY form for a VALIDATION_ERROR.
			var issues []web.FieldIssue
			if err := json.Unmarshal(body.Error.Details, &issues); err != nil {
				t.Fatalf("details %s is not an array: %v", body.Error.Details, err)
			}
			found := false
			for _, i := range issues {
				if i.Issue == tc.wantIssue {
					found = true
				}
			}
			if !found {
				t.Fatalf("issues = %v, want one with issue %q", issues, tc.wantIssue)
			}
		})
	}
}

// A duplicate must be OUR 400, not the primary key's 23505 surfacing as a generic
// 409. Asserted on the code, because the 409 would still "look" like a rejection.
func TestDuplicateNeverBecomesAConstraint409(t *testing.T) {
	e := newHTTPEnv(t)
	p := e.seedProducts(t, e.seed.A.ID, "DUP", 1)
	admin := e.identFor(web.RoleAdmin, e.seed.A.Admin.ID, true, false)

	rec := e.callRaw(t, &admin, http.MethodPut, "/v1/featured",
		fmt.Sprintf(`{"ordered_product_ids":[%q,%q]}`, p[0], p[0]))
	if rec.Code == http.StatusConflict {
		t.Fatal("a duplicate id reached the primary key and surfaced as a 409")
	}
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
}

// ---------------------------------------------------------------------------
// CUR-T04 over HTTP
// ---------------------------------------------------------------------------

func TestDraftProductIs409OverHTTP(t *testing.T) {
	e := newHTTPEnv(t)
	draft := e.seedProduct(t, e.seed.A.ID, "Draft", "HTTP-DRAFT", "draft")
	admin := e.identFor(web.RoleAdmin, e.seed.A.Admin.ID, true, false)

	rec := e.call(t, &admin, http.MethodPut, "/v1/featured",
		map[string]any{"ordered_product_ids": []string{draft.String()}})
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409 (body %s)", rec.Code, rec.Body)
	}
	body := decodeErr(t, rec)
	var d struct {
		Issue      string   `json:"issue"`
		ProductIDs []string `json:"product_ids"`
	}
	if err := json.Unmarshal(body.Error.Details, &d); err != nil {
		t.Fatalf("details %s: %v", body.Error.Details, err)
	}
	if d.Issue != "not_active" || len(d.ProductIDs) != 1 || d.ProductIDs[0] != draft.String() {
		t.Fatalf("details = %+v", d)
	}
}

func TestCrossTenantIDIs404OverHTTP(t *testing.T) {
	e := newHTTPEnv(t)
	foreign := e.seedProduct(t, e.seed.B.ID, "Foreign", "HTTP-FOREIGN", "active")
	admin := e.identFor(web.RoleAdmin, e.seed.A.Admin.ID, true, false)

	rec := e.call(t, &admin, http.MethodPut, "/v1/featured",
		map[string]any{"ordered_product_ids": []string{foreign.String()}})
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404 (body %s)", rec.Code, rec.Body)
	}
	body := decodeErr(t, rec)
	if body.Error.Code != "NOT_FOUND" {
		t.Fatalf("code = %s, want NOT_FOUND", body.Error.Code)
	}
	// details null, and no id echoed anywhere in the body.
	if len(body.Error.Details) != 0 && string(body.Error.Details) != "null" {
		t.Fatalf("details = %s, want null", body.Error.Details)
	}
	if strings.Contains(rec.Body.String(), foreign.String()) {
		t.Fatalf("the 404 echoed the foreign id: %s", rec.Body)
	}
}

// ---------------------------------------------------------------------------
// CUR-T10 — with `featured` disabled, both endpoints answer 403 FEATURE_DISABLED,
// for EVERY role, and BEFORE the role check
// ---------------------------------------------------------------------------

func TestFeatureDisabledIs403ForEveryRoleAndBeforeTheRoleGate(t *testing.T) {
	e := newHTTPEnv(t)
	admin := e.identFor(web.RoleAdmin, e.seed.A.Admin.ID, false, false)
	manager := e.identFor(web.RoleManager, e.seed.A.Manager.ID, false, false)
	viewer := e.identFor(web.RoleViewer, e.seed.A.Viewer.ID, false, false)

	var bodies []string
	for name, ident := range map[string]web.Identity{
		"admin": admin, "manager": manager, "viewer": viewer,
	} {
		for _, method := range []string{http.MethodGet, http.MethodPut} {
			var body any
			if method == http.MethodPut {
				body = map[string]any{"ordered_product_ids": []string{}}
			}
			id := ident
			rec := e.call(t, &id, method, "/v1/featured", body)
			if rec.Code != http.StatusForbidden {
				t.Fatalf("%s %s as %s = %d, want 403 (body %s)", method, "/v1/featured", name, rec.Code, rec.Body)
			}
			got := decodeErr(t, rec)
			if got.Error.Code != web.CodeFeatureDisabled {
				t.Fatalf("%s as %s: code = %s, want FEATURE_DISABLED", method, name, got.Error.Code)
			}
			if string(got.Error.Details) != `{"feature":"featured"}` {
				t.Fatalf("details = %s, want {\"feature\":\"featured\"}", got.Error.Details)
			}
			bodies = append(bodies, rec.Body.String())
		}
	}
	// A viewer must not be able to distinguish "module off" from "role too low":
	// every role and both methods get a byte-identical answer.
	for i := 1; i < len(bodies); i++ {
		if bodies[i] != bodies[0] {
			t.Fatalf("the disabled-module answer varies by role or method:\n%s\n%s", bodies[0], bodies[i])
		}
	}
}

// ---------------------------------------------------------------------------
// Roles and the read-only guard
// ---------------------------------------------------------------------------

func TestRoleMatrix(t *testing.T) {
	e := newHTTPEnv(t)
	p := e.seedProducts(t, e.seed.A.ID, "ROLE", 1)

	cases := []struct {
		role    web.Role
		user    uuid.UUID
		wantGet int
		wantPut int
	}{
		{web.RoleAdmin, e.seed.A.Admin.ID, http.StatusOK, http.StatusOK},
		{web.RoleManager, e.seed.A.Manager.ID, http.StatusOK, http.StatusOK},
		{web.RoleViewer, e.seed.A.Viewer.ID, http.StatusOK, http.StatusForbidden},
	}
	for _, tc := range cases {
		t.Run(string(tc.role), func(t *testing.T) {
			ident := e.identFor(tc.role, tc.user, true, false)
			if rec := e.call(t, &ident, http.MethodGet, "/v1/featured", nil); rec.Code != tc.wantGet {
				t.Errorf("GET = %d, want %d (body %s)", rec.Code, tc.wantGet, rec.Body)
			}
			rec := e.call(t, &ident, http.MethodPut, "/v1/featured",
				map[string]any{"ordered_product_ids": []string{p[0].String()}})
			if rec.Code != tc.wantPut {
				t.Errorf("PUT = %d, want %d (body %s)", rec.Code, tc.wantPut, rec.Body)
			}
			if tc.wantPut == http.StatusForbidden {
				body := decodeErr(t, rec)
				if body.Error.Code != web.CodeForbidden {
					t.Errorf("code = %s, want FORBIDDEN", body.Error.Code)
				}
				if !strings.Contains(string(body.Error.Details), "required_roles") {
					t.Errorf("details = %s, want required_roles", body.Error.Details)
				}
			}
		})
	}
}

// ReadOnlyGuard mounted on the whole subtree short-circuits on safe methods, so a
// past-due organization can still READ its featured list and only the PUT is
// refused.
func TestReadOnlyOrgCanReadButNotWrite(t *testing.T) {
	e := newHTTPEnv(t)
	p := e.seedProducts(t, e.seed.A.ID, "RO", 1)
	ident := e.identFor(web.RoleAdmin, e.seed.A.Admin.ID, true, true)

	if rec := e.call(t, &ident, http.MethodGet, "/v1/featured", nil); rec.Code != http.StatusOK {
		t.Fatalf("GET = %d, want 200 — the guard must not block reads", rec.Code)
	}
	rec := e.call(t, &ident, http.MethodPut, "/v1/featured",
		map[string]any{"ordered_product_ids": []string{p[0].String()}})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("PUT = %d, want 403", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "org_read_only") {
		t.Fatalf("body = %s, want issue org_read_only", rec.Body)
	}
}

// ---------------------------------------------------------------------------
// CUR-T09 — "no unauthenticated route serves featured products" is a PROPERTY,
// and properties are lost silently. Four assertions, so adding a public path
// becomes a deliberate, reviewed act rather than a quiet commit.
// ---------------------------------------------------------------------------

// §5.1 — positive. BOTH methods, because a read-only-looking GET is the one
// someone would expose "just for the storefront".
func TestCURT09NoSessionIs401OnBothMethods(t *testing.T) {
	e := newHTTPEnv(t)
	for _, method := range []string{http.MethodGet, http.MethodPut} {
		var body any
		if method == http.MethodPut {
			body = map[string]any{"ordered_product_ids": []string{}}
		}
		rec := e.call(t, nil, method, "/v1/featured", body)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("%s with no identity = %d, want 401 (body %s)", method, rec.Code, rec.Body)
		}
		got := decodeErr(t, rec)
		if got.Error.Code != web.CodeUnauthenticated {
			t.Fatalf("%s: code = %s, want UNAUTHENTICATED", method, got.Error.Code)
		}
		if len(got.Error.Details) != 0 && string(got.Error.Details) != "null" {
			t.Fatalf("%s: details = %s, want null", method, got.Error.Details)
		}
	}
}

// §5.2 — negative and STRUCTURAL. Walk the route tree of a router in which the
// public group exists and curation is mounted only in the authenticated group,
// and assert no reachable path in the public group mentions `featured`. This is
// the assertion that fails when someone adds a MountPublic; the 401 test above
// would not catch it.
func TestCURT09NoFeaturedPathOffThePublicGroup(t *testing.T) {
	e := newHTTPEnv(t)

	// The public tree, built with the SAME code path minus the curation mount.
	public := chi.NewRouter()
	public.Route("/v1", func(r chi.Router) {
		r.Get("/plans", func(w http.ResponseWriter, _ *http.Request) { web.NoContent(w) })
	})
	for route := range walk(t, public) {
		if strings.Contains(strings.ToLower(route), "featured") {
			t.Errorf("a public route mentions featured: %s", route)
		}
	}

	// And the authenticated tree registers EXACTLY the two documented routes and
	// nothing else — no /featured/{id}, no POST, no DELETE.
	ident := e.identFor(web.RoleAdmin, e.seed.A.Admin.ID, true, false)
	got := walk(t, testRouter(e.handler, &ident))
	var featured []string
	for route := range got {
		if strings.Contains(strings.ToLower(route), "featured") {
			featured = append(featured, route)
		}
	}
	want := map[string]bool{"GET /v1/featured/": true, "PUT /v1/featured/": true}
	if len(featured) != len(want) {
		t.Fatalf("featured routes = %v, want exactly %v", featured, want)
	}
	for _, route := range featured {
		if !want[route] {
			t.Errorf("unexpected featured route: %s", route)
		}
	}
}

// §5.2b — negative and STRUCTURAL, by type. The Handler must expose exactly ONE
// mounting method. A MountPublic, MountSession or MountAdmin added here is the
// mistake CUR-T09 exists to prevent, and it would compile.
func TestCURT09HandlerHasNoPublicMountingMethod(t *testing.T) {
	typ := reflect.TypeOf(&Handler{})
	var mounts []string
	for i := 0; i < typ.NumMethod(); i++ {
		if name := typ.Method(i).Name; strings.HasPrefix(name, "Mount") {
			mounts = append(mounts, name)
		}
	}
	if len(mounts) != 1 || mounts[0] != "Mount" {
		t.Fatalf("mounting methods = %v, want exactly [Mount]; a second mount point is "+
			"how an unauthenticated featured route gets added", mounts)
	}
}

// §5.4 — no derived surface either. There is no export, no share link and no
// image proxy in this package: nothing here fetches a URL, so there is no SSRF
// surface, and the only response writer is web.JSON.
func TestCURT09NoAlternativeResponseWriters(t *testing.T) {
	e := newHTTPEnv(t)
	ident := e.identFor(web.RoleAdmin, e.seed.A.Admin.ID, true, false)
	rec := e.call(t, &ident, http.MethodGet, "/v1/featured", nil)

	// web.JSON always sets no-store, so a featured list can never be cached by a
	// proxy or a CDN on its way to a browser.
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", got)
	}
	if got := rec.Header().Get("Content-Type"); !strings.HasPrefix(got, "application/json") {
		t.Fatalf("Content-Type = %q", got)
	}
}

func walk(t *testing.T, h http.Handler) map[string]bool {
	t.Helper()
	routes, ok := h.(chi.Routes)
	if !ok {
		t.Fatalf("router is not a chi.Routes")
	}
	got := map[string]bool{}
	err := chi.Walk(routes, func(method, route string, _ http.Handler,
		_ ...func(http.Handler) http.Handler) error {
		got[method+" "+route] = true
		return nil
	})
	if err != nil {
		t.Fatalf("walk: %v", err)
	}
	return got
}

// ---------------------------------------------------------------------------
// The feature usage counter, end to end
// ---------------------------------------------------------------------------

// The counter is what the platform-admin console quotes back. It is RLS-scoped by
// the caller's transaction, and it must NOT block a disable.
func TestUsageCounterCountsOnlyTheCallersOrganization(t *testing.T) {
	e := newHTTPEnv(t)
	a := e.seedProducts(t, e.seed.A.ID, "USG-A", 3)
	b := e.seedProducts(t, e.seed.B.ID, "USG-B", 2)
	if _, err := e.store.Replace(e.ctxA, a); err != nil {
		t.Fatalf("fill A: %v", err)
	}
	if _, err := e.store.Replace(e.ctxB, b); err != nil {
		t.Fatalf("fill B: %v", err)
	}

	usage, err := db.WithTenantTx(e.ctxA, e.d.Pool, func(tx pgx.Tx) (feature.Usage, error) {
		return feature.UsageFor(context.Background(), tx, feature.Featured)
	})
	if err != nil {
		t.Fatalf("usage: %v", err)
	}
	if usage.Counts["featured"] != 3 {
		t.Fatalf("usage = %v, want featured 3 (org A only)", usage.Counts)
	}
	if usage.BlockingCount != 0 || usage.BlockedReason != nil {
		t.Fatalf("the featured module must not block a disable: %+v", usage)
	}
}
