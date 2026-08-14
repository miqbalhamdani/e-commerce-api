package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"

	"github.com/escape/e-commerce-api/auth"
	"github.com/escape/e-commerce-api/internal/config"
	"github.com/escape/e-commerce-api/platform"
	"github.com/escape/e-commerce-api/web"
)

// The route tree is built from lazily-connecting clients. Nothing here talks to
// Postgres or Redis: registration is a pure function of Deps, and that is
// exactly the property under test.
func lazyPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	p, err := pgxpool.New(context.Background(),
		"postgres://nobody:nobody@127.0.0.1:1/nothing?sslmode=disable")
	if err != nil {
		t.Fatalf("lazy pool: %v", err)
	}
	t.Cleanup(p.Close)
	return p
}

func testDeps(t *testing.T, withPlatform bool) Deps {
	t.Helper()
	pool := lazyPool(t)
	rdb := redis.NewClient(&redis.Options{Addr: "127.0.0.1:1"})
	t.Cleanup(func() { _ = rdb.Close() })

	codec, err := web.NewTokenCodec([]byte("tenant-secret-that-is-32-bytes!!"), "v1")
	if err != nil {
		t.Fatalf("codec: %v", err)
	}
	store := auth.NewStore(pool, rdb, codec, nil, 10)
	d := Deps{
		Config: config.Config{AllowedOrigins: []string{"http://localhost:3000"}},
		Pool:   pool,
		Redis:  rdb,
		Codec:  codec,
		Store:  store,
		Auth: auth.NewHandler(store, auth.NewGoogleClient(auth.GoogleConfig{}, rdb),
			web.CookieWriter{Insecure: true}, "http://localhost:3000",
			[]string{"http://localhost:3000"}),
	}
	if !withPlatform {
		return d
	}
	h, err := platform.NewHandler(platform.Deps{
		Platform: pool,
		Tenant:   pool,
		Redis:    rdb,
		Limiter:  web.NewLimiter(rdb),
		Config: platform.Config{
			JWTSecret:    []byte("platform-secret-that-is-32-bytes"),
			JWTKID:       "v1",
			TOTPKey:      []byte("0123456789abcdef0123456789abcdef"),
			TOTPIssuer:   "Platform Test",
			SessionTTL:   8 * time.Hour,
			IdleTTL:      30 * time.Minute,
			EnrolmentTTL: 48 * time.Hour,
			RateLimit:    100,
			Insecure:     true,
		},
	})
	if err != nil {
		t.Fatalf("platform handler: %v", err)
	}
	d.PlatformPool = pool
	d.Platform = h
	return d
}

func routeSet(t *testing.T, h http.Handler) map[string]bool {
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

// TestPlatformRoutesAreMounted is the wiring assertion the compiler cannot make.
// A console that compiles but is never mounted is the silent-absence failure
// this feature exists to prevent, so the route table itself is asserted.
func TestPlatformRoutesAreMounted(t *testing.T) {
	got := routeSet(t, New(testDeps(t, true)))

	want := []string{
		// Public group (IP-limited).
		"POST /v1/admin/auth/login",
		"POST /v1/admin/auth/totp",
		"POST /v1/admin/auth/enroll",
		// Admin group (platform session).
		"POST /v1/admin/auth/logout",
		"GET /v1/admin/auth/me",
		"GET /v1/admin/overview",
		"GET /v1/admin/orgs",
		"GET /v1/admin/orgs/{id}",
		"GET /v1/admin/orgs/{id}/features",
		"GET /v1/admin/orgs/{id}/impersonations",
		"GET /v1/admin/audit",
		"GET /v1/admin/admins",
		"POST /v1/admin/orgs/{id}/suspend",
		"POST /v1/admin/orgs/{id}/unsuspend",
		"DELETE /v1/admin/orgs/{id}",
		"PUT /v1/admin/orgs/{id}/plan",
		"PATCH /v1/admin/orgs/{id}/features/{key}",
		"POST /v1/admin/features/{key}/bulk",
		"POST /v1/admin/admins",
		"PATCH /v1/admin/admins/{id}",
		"POST /v1/admin/admins/{id}/disable",
		"POST /v1/admin/admins/{id}/reissue-enrolment",
		"POST /v1/admin/orgs/{id}/impersonate",
		"POST /v1/admin/impersonate/escalate",
		"POST /v1/admin/impersonate/end",
	}
	for _, w := range want {
		if !got[w] {
			t.Errorf("route not mounted: %s", w)
		}
	}
}

// TestTenantFeatureRoutesAreMounted is the same wiring assertion as
// TestPlatformRoutesAreMounted, for the two run-2 features that add a route tree
// of their own. A package that compiles but is never mounted is the silent
// absence the isolation and RBAC suites cannot see, so the route TABLE is
// asserted rather than the build.
//
// Deps.Platform is nil here on purpose: brands and featured curation are mounted
// unconditionally and must not depend on the console being configured.
//
// Note the TRAILING SLASH on the collection routes. r.Route("/brands", …) with
// Get("/", …) registers /v1/brands/ in chi's route table — both forms are served,
// but the walk reports the slashed one, and asserting the unslashed string fails.
//
// Variants deliberately has no entry of its own: its two routes live inside
// product.Handler.Mount, which router.go already called before this run. Marketplace
// links deliberately have none either — they are a field on the product payload
// and tests/no_outbound_fetch_test.go asserts no route ever appears for them.
func TestTenantFeatureRoutesAreMounted(t *testing.T) {
	got := routeSet(t, New(testDeps(t, false)))

	want := []string{
		// brands (migration 0010) — five routes, viewer-readable, manager+ writes.
		"GET /v1/brands/",
		"POST /v1/brands/",
		"GET /v1/brands/{id}",
		"PATCH /v1/brands/{id}",
		"DELETE /v1/brands/{id}",
		// featured curation (migration 0012) — read the list, replace the list.
		// There is no POST, no DELETE /{id} and no partial-order endpoint.
		"GET /v1/featured/",
		"PUT /v1/featured/",
	}
	for _, w := range want {
		if !got[w] {
			t.Errorf("route not mounted: %s", w)
		}
	}
}

// Mounted is not the same as reachable: chi must dispatch into the tenant chain
// rather than answering 404. No cookie is sent, so the expected answer is the
// Authenticate 401 — anything but a 404.
func TestTenantFeatureRoutesAreReachable(t *testing.T) {
	h := New(testDeps(t, false))

	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/v1/brands"},
		{http.MethodGet, "/v1/featured"},
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(tc.method, tc.path, nil))
		if rec.Code == http.StatusNotFound {
			t.Errorf("%s %s answered 404: the tree is not mounted", tc.method, tc.path)
			continue
		}
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("%s %s = %d, want 401 (no session)", tc.method, tc.path, rec.Code)
		}
	}
}

// CUR-T09 — "no unauthenticated route serves featured products" is a PROPERTY,
// and properties are lost silently. The route tree built with a nil
// Deps.Platform still contains the full public group, so any `featured` path
// that is reachable without Authenticate shows up here. This is the assertion
// that would catch a future curation.MountPublic, which the 401 test alone
// cannot.
func TestNoUnauthenticatedFeaturedRoute(t *testing.T) {
	h := New(testDeps(t, false))
	for route := range routeSet(t, h) {
		if !strings.Contains(strings.ToLower(route), "featured") {
			continue
		}
		// Every featured route must sit behind the authenticated chain. With no
		// session the answer is 401 — never a 200 and never a 404.
		method, path, _ := strings.Cut(route, " ")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(method, strings.TrimSuffix(path, "/"), nil))
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("%s answered %d with no session, want 401", route, rec.Code)
		}
	}
}

// A mounted route must also be REACHABLE: chi must dispatch to the platform
// chain rather than answering 404. No cookie is sent, so the expected answer is
// the platform Authenticate 401 — anything but a 404.
func TestPlatformRouteReachable(t *testing.T) {
	h := New(testDeps(t, true))

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/admin/overview", nil))
	if rec.Code == http.StatusNotFound {
		t.Fatalf("GET /v1/admin/overview answered 404: the /admin tree is not mounted")
	}
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("GET /v1/admin/overview = %d, want 401 (no platform cookie)", rec.Code)
	}
}

// Deps.Platform is nil in most harnesses. The router must then register no
// /admin routes and — critically — must not panic building the tree, which is
// what assigning a nil *platform.Handler straight into web.IdentityFallback
// would cause on the first request with no access cookie.
func TestNilPlatformMountsNothingAndDoesNotPanic(t *testing.T) {
	h := New(testDeps(t, false))
	for route := range routeSet(t, h) {
		if strings.Contains(route, "/v1/admin/") {
			t.Errorf("platform route mounted with a nil Deps.Platform: %s", route)
		}
	}

	// No access cookie: AuthenticateWith takes the fallback branch only when a
	// fallback exists. With none, this must be a plain 401, not a panic.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/auth/me", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("GET /v1/auth/me with no cookie = %d, want 401", rec.Code)
	}
}
