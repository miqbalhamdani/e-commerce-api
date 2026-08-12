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
	"github.com/escape/e-commerce-api/billing"
	"github.com/escape/e-commerce-api/category"
	"github.com/escape/e-commerce-api/dashboard"
	"github.com/escape/e-commerce-api/db"
	"github.com/escape/e-commerce-api/exporter"
	"github.com/escape/e-commerce-api/importer"
	"github.com/escape/e-commerce-api/internal/config"
	"github.com/escape/e-commerce-api/media"
	"github.com/escape/e-commerce-api/org"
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
	// Importer and Exporter are nil when no object storage is configured, for
	// the same reason Media is: the routes are then simply absent rather than
	// failing at request time.
	Importer *importer.Handler
	Exporter *exporter.Handler

	// Billing is nil when no Stripe key is configured. The billing routes —
	// including the public webhook — are then simply absent rather than failing
	// at request time, for the same reason Media's are.
	Billing *billing.Handler

	// InviteMailer queues the invitation email. Nil in tests that do not care;
	// an invitation is then created without a mail and the admin can Resend.
	InviteMailer org.InviteMailer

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

	// GET /auth/me renders subscription.grace_ends_at for every role (the
	// past-due banner is not admin-only). Pinning it from the same config value
	// web.Tenant uses is what stops the countdown disagreeing with the moment
	// ReadOnlyGuard actually starts refusing writes.
	if cfg.PastDueGrace > 0 {
		auth.PastDueGrace = cfg.PastDueGrace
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

		// Wave 3 — team settings. Built once and mounted in three places,
		// because its three groups need three different middleware chains.
		orgHandler := newOrgHandler(d, limiter)

		r.Group(func(r chi.Router) {
			r.Use(web.RateLimitIP(limiter, cfg.RateLimitIP))
			d.Auth.MountPublic(r)

			// The invitation preview joins the public auth group: the visitor
			// may not have an account yet, so the accept-invite screen must be
			// able to render "You have been invited to Acme Inc" with no
			// session at all. The token is 32 random bytes, so this is not an
			// enumeration oracle, and the limiter here fails CLOSED.
			orgHandler.MountPublic(r)
		})

		// Wave 3 — the Stripe webhook. Registered HERE, on its own, as one exact
		// method and one exact path: not inside the authenticated group, and not
		// as a path-prefix exemption inside a middleware. There is deliberately
		// no `if strings.HasPrefix(path, "/billing/webhooks")` anywhere in the
		// codebase — that pattern is defeated by `//`, `%2f`, `..`, a trailing
		// `;` or a case difference, because the router and the string check
		// normalise differently. chi's route table is the only thing deciding.
		//
		// It is also NOT in the RateLimitIP group above: that limiter fails
		// CLOSED, and a Redis blip must never drop an invoice.payment_failed.
		// The handler caps the body at 256 KiB, times out at 10s, verifies the
		// HMAC signature before any database call, and takes its tenant only
		// from the verified payload.
		if d.Billing != nil {
			d.Billing.MountPublic(r)
		}

		// Authenticated but NOT tenant-scoped. POST /invitations/accept is
		// the one route in the API that has a session and deliberately no
		// organization context: the caller is either scoped to a DIFFERENT
		// organization or to none, so running web.Tenant would either 401
		// them or put the wrong organization in db.OrgFrom while the store
		// writes to the inviting one. The handler establishes the target
		// tenant itself, from the invitation row, once the token is proven.
		r.Group(func(r chi.Router) {
			r.Use(web.Authenticate(d.Codec, d.Store.Epoch))
			r.Use(web.RateLimitUser(limiter, cfg.RateLimitUser))
			r.Use(web.CSRF(cfg.AllowedOrigins))
			orgHandler.MountSession(r)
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

			// Wave 3. dashboard.New also registers d.Redis as the process-wide
			// client behind dashboard.InvalidateCounts, which the products and
			// categories stores call after every mutating commit. Constructing
			// it here is what makes that seam live.
			dashboard.New(d.Pool, d.Redis).Mount(r)

			// Wave 3 — CSV import/export. Each feature owns its own role and
			// ReadOnlyGuard wiring; note the asymmetry, which is deliberate:
			// imports are manager+, exports are viewer+.
			if d.Importer != nil {
				d.Importer.Mount(r)
			}
			if d.Exporter != nil {
				d.Exporter.Mount(r)
			}

			// Wave 3 — billing. Admin only, and deliberately WITHOUT
			// web.ReadOnlyGuard: a past-due organization must be able to pay
			// its way out.
			if d.Billing != nil {
				d.Billing.Mount(r)
			}

			// Wave 3 — team settings. Members, roles and organization settings
			// are admin only; the organization profile itself is viewer
			// readable because the app shell renders its name and logo for
			// everyone.
			orgHandler.Mount(r)
		})
	})

	return r
}

// newOrgHandler wires the team-settings handler.
//
// d.Media is a *media.Handler and may be nil when no object storage is
// configured. It must not be assigned straight into the interface field: a nil
// pointer in a non-nil interface is the classic Go trap, and the logo path
// would then panic instead of answering 503.
func newOrgHandler(d Deps, limiter *web.Limiter) *org.Handler {
	var promoter org.Promoter
	if d.Media != nil {
		promoter = d.Media
	}
	// MailsPerHour is the SAME per-address budget auth's verification and reset
	// mails draw on, deliberately: it is one address being mailed by one
	// product, and splitting the budget would let an attacker double it.
	return org.NewHandler(org.NewStore(d.Pool), d.Redis, d.InviteMailer, promoter,
		limiter, org.Config{MailsPerHour: d.Config.RateLimitMail})
}
