package web

import (
	"context"
	"crypto/subtle"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"path"
	"runtime/debug"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/escape/e-commerce-api/db"
	"github.com/escape/e-commerce-api/feature"
)

type requestIDKey struct{}
type claimsKey struct{}
type realIPKey struct{}

// RequestIDOf returns the request id attached by RequestID, or "".
func RequestIDOf(ctx context.Context) string {
	v, _ := ctx.Value(requestIDKey{}).(string)
	return v
}

// ClaimsOf returns the verified access-token claims, if any.
func ClaimsOf(ctx context.Context) (*Claims, bool) {
	v, ok := ctx.Value(claimsKey{}).(*Claims)
	return v, ok
}

// ClientIP returns the client IP resolved by RealIP.
func ClientIP(ctx context.Context) string {
	v, _ := ctx.Value(realIPKey{}).(string)
	return v
}

// RequestID assigns or propagates X-Request-Id.
func RequestID(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.Header.Get("X-Request-Id")
		if id == "" || len(id) > 64 {
			id = uuid.NewString()
		}
		w.Header().Set("X-Request-Id", id)
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), requestIDKey{}, id)))
	})
}

// RealIP resolves the client IP from X-Forwarded-For / X-Real-IP, falling back
// to RemoteAddr. Only trust this behind a proxy you control.
func RealIP(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ip := r.RemoteAddr
		if host, _, err := net.SplitHostPort(ip); err == nil {
			ip = host
		}
		if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
			ip = strings.TrimSpace(strings.SplitN(xff, ",", 2)[0])
		} else if xr := r.Header.Get("X-Real-Ip"); xr != "" {
			ip = strings.TrimSpace(xr)
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), realIPKey{}, ip)))
	})
}

// Recoverer turns a panic into a logged 500 with the canonical envelope.
func Recoverer(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if p := recover(); p != nil {
				if err, ok := p.(error); ok && errors.Is(err, http.ErrAbortHandler) {
					panic(p)
				}
				slog.ErrorContext(r.Context(), "panic recovered",
					"request_id", RequestIDOf(r.Context()),
					"panic", p, "stack", string(debug.Stack()))
				ErrorFrom(w, r, Internal(errors.New("panic")))
			}
		}()
		next.ServeHTTP(w, r)
	})
}

// SecureHeaders sets the standard hardening headers for a JSON API.
func SecureHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Strict-Transport-Security", "max-age=63072000; includeSubDomains; preload")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "strict-origin-when-cross-origin")
		h.Set("Permissions-Policy", "camera=(), microphone=(), geolocation=(), payment=()")
		h.Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'; base-uri 'none'")
		h.Set("Cross-Origin-Resource-Policy", "same-site")
		next.ServeHTTP(w, r)
	})
}

// CORS is an exact-match allowlist with credentials. Never emits "*".
func CORS(origins []string) func(http.Handler) http.Handler {
	allowed := make(map[string]struct{}, len(origins))
	for _, o := range origins {
		allowed[strings.TrimRight(strings.TrimSpace(o), "/")] = struct{}{}
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			origin := strings.TrimRight(r.Header.Get("Origin"), "/")
			if origin != "" {
				if _, ok := allowed[origin]; ok {
					h := w.Header()
					h.Set("Access-Control-Allow-Origin", origin)
					h.Set("Access-Control-Allow-Credentials", "true")
					h.Set("Access-Control-Allow-Headers", "Content-Type, "+HeaderCSRF+", X-Request-Id")
					h.Set("Access-Control-Allow-Methods", "GET, POST, PATCH, PUT, DELETE, OPTIONS")
					// The impersonation banner reads this header, so it has to
					// be readable cross-origin.
					h.Set("Access-Control-Expose-Headers", HeaderImpersonation+", X-Request-Id")
					h.Set("Access-Control-Max-Age", "600")
					h.Add("Vary", "Origin")
				}
			}
			if r.Method == http.MethodOptions {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// EpochFunc reads the session-revocation epoch for a user. Implemented by the
// auth package (Redis with a Postgres fallback) and injected here so web does
// not depend on auth.
type EpochFunc func(ctx context.Context, userID uuid.UUID) (int, error)

// IdentityFallback resolves a tenant identity from something other than the
// tenant access cookie. The platform handler implements it: while an
// impersonation session is live, the admin's PLATFORM cookie authenticates
// TENANT routes, scoped to that one organization, through this seam.
//
// Resolve must return an error when there is no live session. It is consulted
// ONLY when the tenant cookie is absent — see AuthenticateWith.
type IdentityFallback interface {
	Resolve(r *http.Request) (Identity, Impersonation, error)
}

// Authenticate verifies the access cookie and the session epoch. On success the
// context carries *Claims plus a partially-filled Identity (no role yet) and
// the db tenant keys.
func Authenticate(codec *TokenCodec, epoch EpochFunc) func(http.Handler) http.Handler {
	return AuthenticateWith(codec, epoch, nil)
}

// AuthenticateWith is Authenticate plus an optional impersonation fallback.
//
// ORDER IS LOAD-BEARING: the tenant cookie is tried first, and the fallback is
// consulted only when that cookie is ABSENT. A present-but-invalid tenant cookie
// is a 401, full stop — never an escalation into the platform path. Otherwise an
// expired tenant session would silently upgrade into whatever the fallback
// grants.
//
// Pass a nil fb (not a nil *T in an interface — that is the classic Go trap and
// would panic here) to get the plain tenant behaviour.
func AuthenticateWith(codec *TokenCodec, epoch EpochFunc, fb IdentityFallback) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw := CookieValue(r, CookieAccess)
			if raw == "" {
				if fb == nil {
					ErrorFrom(w, r, Unauthenticated("Your session has expired."))
					return
				}
				ident, imp, err := fb.Resolve(r)
				if err != nil {
					ErrorFrom(w, r, err)
					return
				}
				// Set the header HERE, at the moment the identity is
				// established, so no handler downstream can omit it (IMP-T07).
				w.Header().Set(HeaderImpersonation, imp.ID.String())

				ctx := WithIdentity(r.Context(), ident)
				ctx = WithImpersonation(ctx, imp)
				ctx = db.WithOrg(ctx, imp.OrgID, uuid.Nil)
				next.ServeHTTP(w, r.WithContext(ctx))
				return
			}
			claims, err := codec.ParseAccess(raw)
			if err != nil {
				ErrorFrom(w, r, Unauthenticated("Your session has expired."))
				return
			}
			userID, err := uuid.Parse(claims.Subject)
			if err != nil {
				ErrorFrom(w, r, Unauthenticated("Your session has expired."))
				return
			}
			orgID, err := uuid.Parse(claims.OrgID)
			if err != nil {
				ErrorFrom(w, r, Unauthenticated("No organization selected."))
				return
			}
			sid, _ := uuid.Parse(claims.SID)

			if epoch != nil {
				current, err := epoch(r.Context(), userID)
				if err != nil {
					ErrorFrom(w, r, Internal(err))
					return
				}
				if current != claims.Epoch {
					ErrorFrom(w, r, Unauthenticated("Your session has expired."))
					return
				}
			}

			ident := Identity{
				UserID:    userID,
				OrgID:     orgID,
				SessionID: sid,
				Email:     claims.Email,
				Epoch:     claims.Epoch,
			}
			ctx := context.WithValue(r.Context(), claimsKey{}, claims)
			ctx = WithIdentity(ctx, ident)
			ctx = db.WithOrg(ctx, orgID, userID)
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

// TenantConfig tunes the Tenant middleware.
type TenantConfig struct {
	// PastDueGrace is how long a past_due organization keeps write access.
	PastDueGrace time.Duration
}

// tenantResolveSQL loads everything the request context needs in ONE round trip
// inside the tenant transaction: the membership role, the billing state that
// drives ReadOnlyGuard, and the sparse feature-flag override map.
//
// The flag column is feature.ResolveColumn, spliced in rather than duplicated.
// It carries no organization_id predicate and none may be added — RLS is what
// scopes it, and a hand-written predicate here is exactly the bug ISO-T11 exists
// to catch.
const tenantResolveSQL = `
select resolve_membership($1::uuid, $2::uuid)::text,
       (select s.status::text     from subscriptions s where s.organization_id = $2::uuid),
       (select s.past_due_since   from subscriptions s where s.organization_id = $2::uuid),
       (select o.suspended_at     from organizations o where o.id = $2::uuid),
       ` + feature.ResolveColumn

// impersonationResolveSQL is the same round trip WITHOUT resolve_membership.
//
// A platform admin has no memberships row, so the ordinary query would return a
// NULL role and 401 every impersonated request. The role comes from the
// impersonation grant instead. We deliberately do NOT insert a membership row
// for the admin: that would put a platform identity inside the tenant's own team
// list and make the two identity stores meet.
const impersonationResolveSQL = `
select null::text,
       (select s.status::text     from subscriptions s where s.organization_id = $1::uuid),
       (select s.past_due_since   from subscriptions s where s.organization_id = $1::uuid),
       (select o.suspended_at     from organizations o where o.id = $1::uuid),
       ` + feature.ResolveColumn

// Tenant resolves the caller's role for the JWT's organization and marks the
// context read-only when the organization is past due beyond its grace window.
// A caller whose membership has been removed gets 401 on the very next request.
func Tenant(pool *pgxpool.Pool, cfg TenantConfig) func(http.Handler) http.Handler {
	if cfg.PastDueGrace == 0 {
		cfg.PastDueGrace = 7 * 24 * time.Hour
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ident, ok := Ident(r.Context())
			if !ok {
				ErrorFrom(w, r, Unauthenticated("Authentication required."))
				return
			}

			imp, impersonating := ImpersonationFrom(r.Context())

			// The governance deny-list. Refused for EVERY impersonated session
			// regardless of role and regardless of `writable`: these are the
			// levers by which a support session could lock the real owner out of
			// their own account. Support fixes catalogues, not tenant governance.
			if impersonating && impersonationDenied(r.Method, r.URL.Path) {
				slog.WarnContext(r.Context(), "impersonation_denied",
					"request_id", RequestIDOf(r.Context()),
					"impersonation_id", imp.ID, "admin_id", imp.AdminID,
					"method", r.Method, "path", r.URL.Path)
				ErrorFrom(w, r, ImpersonationForbidden())
				return
			}

			type resolved struct {
				role         *string
				status       *string
				pastDueSince *time.Time
				suspendedAt  *time.Time
				flags        []byte
			}
			res, err := db.WithTenantTxAs(r.Context(), pool, ident.OrgID, ident.UserID,
				func(tx pgx.Tx) (resolved, error) {
					var out resolved
					var err error
					if impersonating {
						err = tx.QueryRow(r.Context(), impersonationResolveSQL, ident.OrgID).
							Scan(&out.role, &out.status, &out.pastDueSince, &out.suspendedAt, &out.flags)
					} else {
						err = tx.QueryRow(r.Context(), tenantResolveSQL, ident.UserID, ident.OrgID).
							Scan(&out.role, &out.status, &out.pastDueSince, &out.suspendedAt, &out.flags)
					}
					return out, err
				})
			if err != nil {
				// Fail closed and loudly. A failure resolving flags fails the
				// request rather than proceeding with an empty or assumed Set.
				ErrorFrom(w, r, err)
				return
			}

			if impersonating {
				// The role comes from the impersonation grant, not from
				// memberships. Tenant Admin rights, minus the deny-list above.
				ident.Role = RoleAdmin
			} else {
				if res.role == nil || !Role(*res.role).Valid() {
					// Membership revoked, or the org no longer exists.
					ErrorFrom(w, r, Unauthenticated("Your access to this organization has ended."))
					return
				}
				ident.Role = Role(*res.role)
			}

			overrides, err := feature.DecodeOverrides(res.flags)
			if err != nil {
				ErrorFrom(w, r, Internal(err))
				return
			}
			ident.Features = feature.Overlay(overrides)

			if res.status != nil && *res.status == "past_due" && res.pastDueSince != nil {
				ident.ReadOnly = time.Since(*res.pastDueSince) > cfg.PastDueGrace
			}

			// The two transaction-level guards. Suspension outranks
			// read-only impersonation: it is the more fundamental fact and the
			// more actionable message.
			var guards db.Guards
			var earlyErr *APIError
			switch {
			case res.suspendedAt != nil:
				guards = db.Guards{ReadOnly: true, Cause: db.ErrOrgSuspended}
				earlyErr = OrgSuspended()
			case impersonating && !imp.Writable:
				guards = db.Guards{ReadOnly: true, Cause: db.ErrImpersonationReadOnly}
				earlyErr = ImpersonationReadOnly(imp.ID.String())
			}
			if impersonating {
				guards.Impersonation = &db.ImpersonationRef{AdminID: imp.AdminID, Email: imp.Email}
			}

			// Belt and braces. The DB guard below is what actually enforces
			// this; refusing a non-safe method up front just gets the common
			// case a clean early 403 instead of a rolled-back transaction.
			if earlyErr != nil && !isSafeMethod(r.Method) {
				ErrorFrom(w, r, earlyErr)
				return
			}

			ctx := WithIdentity(r.Context(), ident)
			ctx = db.WithGuards(ctx, guards)
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

// ---------------------------------------------------------------------------
// The impersonation governance deny-list
// ---------------------------------------------------------------------------

// denyRule is one entry of the deny-list. Matching is SEGMENT-WISE on the
// cleaned path, never a string prefix: `strings.HasPrefix(path, "/v1/members")`
// is defeated by `//`, `..` and `%2f`, because the router and the string check
// normalise differently. path.Clean plus an exact segment comparison does not
// have that gap, and chi's own routing is case-sensitive so a case flip cannot
// reach the handler either.
type denyRule struct {
	methods []string // empty = every method
	// segments are matched against the path after the /v1 prefix. A rule with
	// one segment matches that segment and everything under it.
	segments []string
}

func (d denyRule) matches(method string, segs []string) bool {
	if len(d.methods) > 0 && !slices.Contains(d.methods, method) {
		return false
	}
	if len(segs) < len(d.segments) {
		return false
	}
	for i, want := range d.segments {
		if segs[i] != want {
			return false
		}
	}
	return true
}

var mutatingMethods = []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete}

// impersonationDenyList is the ratified governance set (PRD SU-41b): members,
// invitations, organization settings, plan, and session revocation. Anything
// here is refused for every impersonated session, writable or not, Owner or
// Support.
var impersonationDenyList = []denyRule{
	{methods: mutatingMethods, segments: []string{"members"}},
	{methods: mutatingMethods, segments: []string{"invitations"}},
	{methods: []string{http.MethodPatch}, segments: []string{"organization"}},
	// Plan and payment state. /billing covers checkout, portal and the plan the
	// tenant is on; there is no tenant-facing plan endpoint besides it.
	{segments: []string{"billing"}},
	// Session revocation: logging the tenant out from under them.
	{methods: []string{http.MethodPost}, segments: []string{"auth", "logout"}},
}

// impersonationDenied reports whether method+rawPath is on the deny-list.
func impersonationDenied(method, rawPath string) bool {
	cleaned := path.Clean("/" + strings.TrimPrefix(rawPath, "/"))
	segs := strings.Split(strings.Trim(cleaned, "/"), "/")
	// Every route this middleware guards is mounted under /v1.
	if len(segs) > 0 && segs[0] == "v1" {
		segs = segs[1:]
	}
	for _, rule := range impersonationDenyList {
		if rule.matches(method, segs) {
			return true
		}
	}
	return false
}

// ReadOnlyGuard rejects mutating requests from an organization that is past due
// beyond its grace window. Mount it after Tenant on every group except
// /billing* and /auth*.
func ReadOnlyGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isSafeMethod(r.Method) {
			next.ServeHTTP(w, r)
			return
		}
		if ident, ok := Ident(r.Context()); ok && ident.ReadOnly {
			ErrorFrom(w, r, ForbiddenWith("Your organization is read-only until billing is resolved.",
				map[string]string{"issue": "org_read_only"}))
			return
		}
		next.ServeHTTP(w, r)
	})
}

// RequireRole is a variadic allowlist with no hierarchy. Every route names the
// roles it permits so the RBAC matrix is greppable.
func RequireRole(roles ...Role) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ident, ok := Ident(r.Context())
			if !ok {
				ErrorFrom(w, r, Unauthenticated("Authentication required."))
				return
			}
			if !slices.Contains(roles, ident.Role) {
				required := make([]string, 0, len(roles))
				for _, role := range roles {
					required = append(required, string(role))
				}
				slog.WarnContext(r.Context(), "role_denied",
					"request_id", RequestIDOf(r.Context()),
					"user_id", ident.UserID, "org_id", ident.OrgID,
					"role", ident.Role, "path", r.URL.Path)
				ErrorFrom(w, r, ForbiddenWith("You don't have permission to do that.",
					map[string]any{"required_roles": required}))
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// ---------------------------------------------------------------------------
// CSRF — double-submit, bound to the session by the access token's csrf claim
// ---------------------------------------------------------------------------

// CSRF enforces the double-submit check on state-changing methods. Requires
// Authenticate to have run first (the claims carry the expected hash).
func CSRF(allowedOrigins []string) func(http.Handler) http.Handler {
	allowed := make(map[string]struct{}, len(allowedOrigins))
	for _, o := range allowedOrigins {
		allowed[strings.TrimRight(strings.TrimSpace(o), "/")] = struct{}{}
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if isSafeMethod(r.Method) {
				next.ServeHTTP(w, r)
				return
			}
			if err := CheckCSRF(r, allowed); err != nil {
				slog.WarnContext(r.Context(), "csrf_failed",
					"request_id", RequestIDOf(r.Context()),
					"ip", ClientIP(r.Context()), "path", r.URL.Path)
				ErrorFrom(w, r, err)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// CheckCSRF performs the origin + double-submit checks. Exported so cookie-
// authenticated handlers outside the authenticated group (POST /auth/refresh)
// can run it explicitly. Pass nil for allowed to skip the origin check.
func CheckCSRF(r *http.Request, allowed map[string]struct{}) error {
	if isSafeMethod(r.Method) {
		return nil
	}

	if len(allowed) > 0 {
		origin := r.Header.Get("Origin")
		if origin == "" {
			if ref := r.Header.Get("Referer"); ref != "" {
				if u, err := url.Parse(ref); err == nil {
					origin = u.Scheme + "://" + u.Host
				}
			}
		}
		origin = strings.TrimRight(origin, "/")
		if origin == "" {
			return ForbiddenWith("Request origin is missing.",
				map[string]string{"issue": "csrf_invalid"})
		}
		if _, ok := allowed[origin]; !ok {
			return ForbiddenWith("Request origin is not allowed.",
				map[string]string{"issue": "csrf_invalid"})
		}
	}

	header := r.Header.Get(HeaderCSRF)
	if header == "" {
		return ForbiddenWith("Missing CSRF token.", map[string]string{"issue": "csrf_invalid"})
	}
	// The cookie is chosen by the token's AUDIENCE, not by the path. A tenant
	// CSRF cookie therefore cannot satisfy a platform mutation even if both
	// cookies are present in the same jar, and the JWT's csrf claim binds the
	// token to the cookie on top of that.
	cookieName := CookieCSRF
	claims, hasClaims := ClaimsOf(r.Context())
	if hasClaims && claims.HasAudience(AudPlatform) {
		cookieName = CookiePlatformCSRF
	}
	// An IMPERSONATED tenant request authenticated with the platform cookie, so
	// its CSRF pair is the platform pair. AuthenticateWith's fallback branch does
	// not parse the platform token into *Claims (that codec lives in another
	// package), so the impersonation in the context is what identifies the
	// surface here. The double-submit check still holds; only the extra
	// bind-to-the-jwt-claim step is unavailable on this path.
	if _, impersonating := ImpersonationFrom(r.Context()); impersonating {
		cookieName = CookiePlatformCSRF
	}
	cookie := CookieValue(r, cookieName)
	if cookie == "" {
		return ForbiddenWith("Missing CSRF cookie.", map[string]string{"issue": "csrf_invalid"})
	}
	if subtle.ConstantTimeCompare([]byte(header), []byte(cookie)) != 1 {
		return ForbiddenWith("CSRF token mismatch.", map[string]string{"issue": "csrf_invalid"})
	}
	// Bind to the session when claims are available: an attacker who can set a
	// cookie on a sibling host still cannot produce a matching pair.
	if hasClaims && claims.CSRF != "" {
		if subtle.ConstantTimeCompare([]byte(HashCSRF(header)), []byte(claims.CSRF)) != 1 {
			return ForbiddenWith("CSRF token mismatch.", map[string]string{"issue": "csrf_invalid"})
		}
	}
	return nil
}

func isSafeMethod(m string) bool {
	switch m {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return true
	}
	return false
}
