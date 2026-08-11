package web

import (
	"context"
	"crypto/subtle"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"runtime/debug"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/escape/e-commerce-api/db"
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

// Authenticate verifies the access cookie and the session epoch. On success the
// context carries *Claims plus a partially-filled Identity (no role yet) and
// the db tenant keys.
func Authenticate(codec *TokenCodec, epoch EpochFunc) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw := CookieValue(r, CookieAccess)
			if raw == "" {
				ErrorFrom(w, r, Unauthenticated("Your session has expired."))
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

const tenantResolveSQL = `
select resolve_membership($1::uuid, $2::uuid)::text,
       (select s.status::text     from subscriptions s where s.organization_id = $2::uuid),
       (select s.past_due_since   from subscriptions s where s.organization_id = $2::uuid)`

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

			type resolved struct {
				role         *string
				status       *string
				pastDueSince *time.Time
			}
			res, err := db.WithTenantTxAs(r.Context(), pool, ident.OrgID, ident.UserID,
				func(tx pgx.Tx) (resolved, error) {
					var out resolved
					err := tx.QueryRow(r.Context(), tenantResolveSQL,
						ident.UserID, ident.OrgID).
						Scan(&out.role, &out.status, &out.pastDueSince)
					return out, err
				})
			if err != nil {
				ErrorFrom(w, r, err)
				return
			}
			if res.role == nil || !Role(*res.role).Valid() {
				// Membership revoked, or the org no longer exists.
				ErrorFrom(w, r, Unauthenticated("Your access to this organization has ended."))
				return
			}

			ident.Role = Role(*res.role)
			if res.status != nil && *res.status == "past_due" && res.pastDueSince != nil {
				ident.ReadOnly = time.Since(*res.pastDueSince) > cfg.PastDueGrace
			}

			ctx := WithIdentity(r.Context(), ident)
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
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
	cookie := CookieValue(r, CookieCSRF)
	if cookie == "" {
		return ForbiddenWith("Missing CSRF cookie.", map[string]string{"issue": "csrf_invalid"})
	}
	if subtle.ConstantTimeCompare([]byte(header), []byte(cookie)) != 1 {
		return ForbiddenWith("CSRF token mismatch.", map[string]string{"issue": "csrf_invalid"})
	}
	// Bind to the session when claims are available: an attacker who can set a
	// cookie on a sibling host still cannot produce a matching pair.
	if claims, ok := ClaimsOf(r.Context()); ok && claims.CSRF != "" {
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
