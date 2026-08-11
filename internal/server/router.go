// Package server builds the HTTP route tree. It lives outside cmd/ so that
// integration tests exercise the exact same middleware chain as production.
package server

import (
	"net/http"
	"slices"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"

	"github.com/escape/e-commerce-api/auth"
	"github.com/escape/e-commerce-api/category"
	"github.com/escape/e-commerce-api/db"
	"github.com/escape/e-commerce-api/internal/config"
	"github.com/escape/e-commerce-api/media"
	"github.com/escape/e-commerce-api/plan"
	"github.com/escape/e-commerce-api/product"
	"github.com/escape/e-commerce-api/web"
)

// Deps are everything the router needs.
type Deps struct {
	Config config.Config
	Pool   *pgxpool.Pool
	Redis  *redis.Client
	Codec  *web.TokenCodec
	Store  *auth.Store
	Auth   *auth.Handler

	// Media is nil when no object storage is configured. The media routes are
	// then simply absent rather than failing at request time.
	Media *media.Handler
	// MediaCDNHost, when set, is added to category.AllowedImageHosts so a
	// category image_url pointing at our own CDN validates. The categories
	// feature deliberately left the allowlist empty for the media feature to
	// populate, since media owns the bucket and the CDN host.
	MediaCDNHost string
}

// New builds the route tree.
//
// Middleware order on the authenticated group is fixed:
//
//	Authenticate -> RateLimitUser -> CSRF -> Tenant -> (ReadOnlyGuard) -> RequireRole
//
// Rate limiting sits after authentication so the key can be the user id; the
// public auth routes get the IP limiter instead.
func New(d Deps) http.Handler {
	cfg := d.Config
	limiter := web.NewLimiter(d.Redis)

	// The categories feature validates image_url against this allowlist. It is
	// empty by default — "any absolute https host" — and media owns the host
	// that should be on it. Registering it here neither weakens nor replaces
	// the absolute-https requirement; it narrows it.
	if d.MediaCDNHost != "" && !slices.Contains(category.AllowedImageHosts, d.MediaCDNHost) {
		category.AllowedImageHosts = append(category.AllowedImageHosts, d.MediaCDNHost)
	}

	r := chi.NewRouter()
	r.Use(web.RequestID, web.RealIP, web.Recoverer, web.SecureHeaders, web.CORS(cfg.AllowedOrigins))

	r.Get("/healthz", func(w http.ResponseWriter, req *http.Request) {
		if err := db.Health(req.Context(), d.Pool); err != nil {
			web.JSON(w, http.StatusServiceUnavailable, map[string]string{"status": "degraded"})
			return
		}
		web.JSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})

	r.Route("/v1", func(r chi.Router) {
		// Public plan catalogue, served straight from the embedded source of truth.
		r.Get("/plans", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.Header().Set("Cache-Control", "public, max-age=300")
			_, _ = w.Write(plan.Raw())
		})

		r.Group(func(r chi.Router) {
			r.Use(web.RateLimitIP(limiter, cfg.RateLimitIP))
			d.Auth.MountPublic(r)
		})

		r.Group(func(r chi.Router) {
			r.Use(web.Authenticate(d.Codec, d.Store.Epoch))
			r.Use(web.RateLimitUser(limiter, cfg.RateLimitUser))
			r.Use(web.CSRF(cfg.AllowedOrigins))
			r.Use(web.Tenant(d.Pool, web.TenantConfig{PastDueGrace: cfg.PastDueGrace}))
			d.Auth.MountSession(r)

			// Wave 2. Each feature owns its own role/ReadOnlyGuard wiring so
			// the RBAC matrix lives next to the routes it governs.
			category.NewHandler(category.NewStore(d.Pool)).Mount(r)
			product.NewHandler(product.NewStore(d.Pool, d.Redis)).Mount(r)
			if d.Media != nil {
				d.Media.Mount(r)
			}
		})
	})

	return r
}
