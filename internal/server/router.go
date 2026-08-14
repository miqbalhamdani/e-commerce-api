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
	"github.com/escape/e-commerce-api/brand"
	"github.com/escape/e-commerce-api/category"
	"github.com/escape/e-commerce-api/curation"
	"github.com/escape/e-commerce-api/dashboard"
	"github.com/escape/e-commerce-api/db"
	"github.com/escape/e-commerce-api/exporter"
	"github.com/escape/e-commerce-api/importer"
	"github.com/escape/e-commerce-api/internal/config"
	"github.com/escape/e-commerce-api/media"
	"github.com/escape/e-commerce-api/org"
	"github.com/escape/e-commerce-api/plan"
	"github.com/escape/e-commerce-api/platform"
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

	// Billing is never nil in production. GET /billing is mounted in every
	// deployment — it is the endpoint that tells the client whether this
	// deployment sells anything — while checkout, portal and the public webhook
	// are gated on the configured adapter's Caps inside Mount/MountPublic. The
	// capability gate lives in ONE place, not in a nil check here.
	//
	// The nil checks that remain cover only "no billing handler was constructed
	// at all", which cmd/api no longer produces but most test harnesses do.
	Billing *billing.Handler

	// PlatformPool is a SECOND pool, connected as app_platform. It is NOT optional:
	// cmd/api refuses to boot without PLATFORM_DATABASE_URL (config.Load enforces
	// it). A console that is quietly absent is how a deploy looks healthy while
	// support has no tooling — the opposite of Media, whose routes are legitimately
	// absent when object storage is unconfigured.
	//
	// Both fields are nonetheless nil-checked below, for the same reason Billing
	// is: cmd/api always constructs them, but most test harnesses do not, and an
	// unguarded method call on a nil *platform.Handler panics.
	PlatformPool *pgxpool.Pool
	Platform     *platform.Handler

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

	// GET /auth/me renders subscription.purchasable for EVERY role: the app-wide
	// 402 modal renders for viewers, and /billing is admin-only, so a viewer can
	// never learn it from there. Pinning it from the SAME Caps GET /billing reports
	// is what stops the session and the billing screen disagreeing.
	if d.Billing != nil {
		auth.Purchasable = billing.Purchasable(d.Billing.Capabilities())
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

			// Track P — the three unauthenticated platform routes. They belong
			// in this IP-limited group; the handler applies its own tighter,
			// fail-CLOSED credential limits on top (5/min/IP and 10/hour/email
			// hash on login, 5/min/IP on enrol, 5 attempts per TOTP challenge).
			if d.Platform != nil {
				d.Platform.MountPublic(r)
			}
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
		//
		// It is now also capability-gated: an adapter that declares no webhooks
		// registers no route at all, which is a registration-time decision and
		// not a request-time string comparison.
		if d.Billing != nil {
			d.Billing.MountPublic(r)
		}

		// Track P — the impersonation bridge. This is the ONLY change to the
		// tenant chain: one extra argument on the two authenticating groups.
		// It lets an impersonating admin reach tenant routes through the
		// identical middleware stack — as app_rw, with app.current_org set,
		// under the same RLS policies.
		//
		// The fallback is consulted ONLY when the tenant access cookie is
		// absent; a present-but-invalid tenant cookie is a 401, never an
		// escalation into the platform path.
		//
		// NEVER assign the *Handler directly: a nil pointer in a non-nil
		// interface is the classic Go trap and would panic on every request
		// with no access cookie.
		var platformFallback web.IdentityFallback
		if d.Platform != nil {
			platformFallback = d.Platform
		}

		// Authenticated but NOT tenant-scoped. POST /invitations/accept is
		// the one route in the API that has a session and deliberately no
		// organization context: the caller is either scoped to a DIFFERENT
		// organization or to none, so running web.Tenant would either 401
		// them or put the wrong organization in db.OrgFrom while the store
		// writes to the inviting one. The handler establishes the target
		// tenant itself, from the invitation row, once the token is proven.
		r.Group(func(r chi.Router) {
			r.Use(web.AuthenticateWith(d.Codec, d.Store.Epoch, platformFallback))
			r.Use(web.RateLimitUser(limiter, cfg.RateLimitUser))
			r.Use(web.CSRF(cfg.AllowedOrigins))
			orgHandler.MountSession(r)
		})

		r.Group(func(r chi.Router) {
			r.Use(web.AuthenticateWith(d.Codec, d.Store.Epoch, platformFallback))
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

			// Wave 3 run 2 — brands and featured curation. Both are mounted
			// UNCONDITIONALLY: neither has an unconfigured dependency (no bucket,
			// no Stripe key), so the "absent rather than failing at request time"
			// rule that gates Media/Importer/Exporter does not apply. Each is
			// gated per TENANT by web.RequireFeature inside its own Mount —
			// feature.Brands and feature.Featured — never by the router.
			//
			// Both install their own ReadOnlyGuard -> RequireFeature ->
			// RequireRole chain at route level, deliberately, so that READS also
			// pass through the feature gate (BRA-T10, CUR-T09). Do not wrap
			// either call in a group that adds ReadOnlyGuard or RequireRole.
			//
			// Variants needs no line here: both variant routes live inside
			// product.Handler.Mount above. Marketplace links need no line at all
			// — they are a replace-set field on the product payload and
			// tests/no_outbound_fetch_test.go fails if a route ever appears.
			brand.NewHandler(brand.NewStore(d.Pool)).Mount(r)
			curation.NewHandler(curation.NewStore(d.Pool)).Mount(r)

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

		// Track P — the platform console. A FOURTH top-level group, and
		// deliberately not a variant of the tenant chain: there is no
		// web.Tenant and no web.ReadOnlyGuard here. No /admin route touches a
		// tenant table through app_rw except via an explicit db.WithTenantTxAs
		// inside the handler's own store call, scoped to exactly one
		// organization.
		if d.Platform != nil {
			r.Group(func(r chi.Router) {
				r.Use(d.Platform.Authenticate())    // platform codec + session row + role
				r.Use(d.Platform.RateLimitAdmin())  // 100/min keyed on admin id, fails open
				r.Use(web.CSRF(cfg.AllowedOrigins)) // picks __Host-pcsrf from the aud claim
				d.Platform.MountAdmin(r)            // routes name their own roles
			})
		}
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
