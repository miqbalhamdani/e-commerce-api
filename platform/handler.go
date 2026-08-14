package platform

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/netip"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"

	"github.com/escape/e-commerce-api/auth"
	"github.com/escape/e-commerce-api/billing"
	"github.com/escape/e-commerce-api/web"
)

// Config is everything the console needs from the environment. Every field is
// required; nothing here has a fallback that silently disables the console.
type Config struct {
	JWTSecret  []byte
	JWTKID     string
	TOTPKey    []byte // exactly 32 bytes: AES-256-GCM
	TOTPIssuer string

	SessionTTL   time.Duration
	IdleTTL      time.Duration
	EnrolmentTTL time.Duration

	// RateLimit is the per-admin ceiling on /admin/*.
	RateLimit int
	// Insecure drops Secure and the __Host- prefix. Local dev only.
	Insecure bool
}

// Deps are the two pools and the sibling services.
//
// Billing is the billing-port Provider; the feature-flag calls go straight to
// the feature package's admin API. Neither is wrapped in a local interface: the
// sibling contracts define concrete signatures, and an adapter layer would only
// be one more place for them to drift.
type Deps struct {
	// Platform is connected as app_platform.
	Platform *pgxpool.Pool
	// Tenant is connected as app_rw — the SAME pool tenant routes use. Every
	// tenant read this feature performs goes through db.WithTenantTxAs on it,
	// scoped to exactly one organization.
	Tenant  *pgxpool.Pool
	Redis   *redis.Client
	Limiter *web.Limiter
	Billing billing.Provider
	Config  Config
}

// Handler is the /admin surface.
type Handler struct {
	store   *Store
	codec   *web.TokenCodec
	cookies web.CookieWriter
	rdb     *redis.Client
	limiter *web.Limiter
	billing billing.Provider
	cfg     Config
}

// NewHandler builds the handler, validating the configuration up front. A
// missing or wrong-length key is a construction error, not a request-time
// surprise.
func NewHandler(d Deps) (*Handler, error) {
	if d.Platform == nil || d.Tenant == nil {
		return nil, errors.New("platform: both the platform and tenant pools are required")
	}
	if len(d.Config.TOTPKey) != 32 {
		return nil, errors.New("platform: PLATFORM_TOTP_KEY must be exactly 32 bytes")
	}
	codec, err := web.NewTokenCodecFor(d.Config.JWTSecret, d.Config.JWTKID, web.AudPlatform)
	if err != nil {
		return nil, err
	}
	cfg := d.Config
	if cfg.SessionTTL == 0 {
		cfg.SessionTTL = 8 * time.Hour
	}
	if cfg.IdleTTL == 0 {
		cfg.IdleTTL = 30 * time.Minute
	}
	if cfg.EnrolmentTTL == 0 {
		cfg.EnrolmentTTL = 48 * time.Hour
	}
	if cfg.RateLimit == 0 {
		cfg.RateLimit = 100
	}
	return &Handler{
		store:   NewStore(d.Platform, d.Tenant),
		codec:   codec,
		cookies: web.CookieWriter{Insecure: cfg.Insecure},
		rdb:     d.Redis,
		limiter: d.Limiter,
		billing: d.Billing,
		cfg:     cfg,
	}, nil
}

// Store exposes the store for the operator CLI and for tests that assert on rows
// without going through HTTP.
func (h *Handler) Store() *Store { return h.store }

// ---------------------------------------------------------------------------
// Mounting
// ---------------------------------------------------------------------------

// MountPublic registers the three unauthenticated routes. They belong in the
// existing IP-limited public group.
func (h *Handler) MountPublic(r chi.Router) {
	r.Post("/admin/auth/login", h.Login)
	r.Post("/admin/auth/totp", h.TOTP)
	r.Post("/admin/auth/enroll", h.Enroll)
}

// MountAdmin registers everything behind a platform session. Every route names
// its own roles, so the authorization matrix is greppable.
func (h *Handler) MountAdmin(r chi.Router) {

	r.Post("/admin/auth/logout", h.Logout)
	r.Get("/admin/auth/me", h.Me)

	r.Get("/admin/overview", h.Overview)
	r.Get("/admin/orgs", h.ListOrgs)
	r.Get("/admin/orgs/{id}", h.GetOrg)
	r.Get("/admin/orgs/{id}/features", h.ListFeatures)
	r.Get("/admin/orgs/{id}/impersonations", h.ListImpersonations)
	r.Get("/admin/audit", h.SearchAudit)
	r.Get("/admin/admins", h.requireOwner(h.ListAdmins))

	r.With(h.ownerOnly).Post("/admin/orgs/{id}/suspend", h.Suspend)
	r.With(h.ownerOnly).Post("/admin/orgs/{id}/unsuspend", h.Unsuspend)
	r.With(h.ownerOnly).Delete("/admin/orgs/{id}", h.DeleteOrg)
	r.With(h.ownerOnly).Put("/admin/orgs/{id}/plan", h.AssignPlan)
	r.With(h.ownerOnly).Patch("/admin/orgs/{id}/features/{key}", h.ToggleFeature)
	r.With(h.ownerOnly).Post("/admin/features/{key}/bulk", h.BulkFeature)

	r.With(h.ownerOnly).Post("/admin/admins", h.CreateAdmin)
	r.With(h.ownerOnly).Patch("/admin/admins/{id}", h.UpdateAdmin)
	r.With(h.ownerOnly).Post("/admin/admins/{id}/disable", h.DisableAdmin)
	r.With(h.ownerOnly).Post("/admin/admins/{id}/reissue-enrolment", h.ReissueEnrolment)

	// Impersonation. Starting a session is Owner AND Support — that is the
	// primary support workflow. ESCALATION to writable is Owner only (SU-41a).
	r.Post("/admin/orgs/{id}/impersonate", h.StartImpersonation)
	r.With(h.ownerOnly).Post("/admin/impersonate/escalate", h.EscalateImpersonation)
	r.Post("/admin/impersonate/end", h.EndImpersonation)
}

// ---------------------------------------------------------------------------
// Middleware
// ---------------------------------------------------------------------------

type actorKey struct{}

// ActorFrom returns the acting platform admin.
func ActorFrom(ctx context.Context) (Actor, bool) {
	v, ok := ctx.Value(actorKey{}).(Actor)
	return v, ok
}

func mustActor(ctx context.Context) Actor {
	a, ok := ActorFrom(ctx)
	if !ok {
		panic("platform: mustActor called outside an authenticated /admin route")
	}
	return a
}

// Authenticate verifies the platform cookie and re-reads the session row on
// EVERY request: revocation, absolute expiry, idle expiry and disablement are
// all re-checked, so a disable or a role change takes effect immediately.
//
// It is deliberately unrelated to web.Authenticate. A tenant cookie is not
// consulted here at all, and impersonation is ignored entirely — impersonation
// grants TENANT access, never platform access.
func (h *Handler) Authenticate() func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw := web.CookieValue(r, web.CookiePlatformAccess)
			if raw == "" {
				web.ErrorFrom(w, r, web.Unauthenticated("Your session has expired."))
				return
			}
			claims, err := h.codec.ParseAccess(raw)
			if err != nil {
				web.ErrorFrom(w, r, web.Unauthenticated("Your session has expired."))
				return
			}
			sess, admin, err := h.store.SessionByHash(r.Context(), web.HashToken(raw), h.cfg.IdleTTL)
			if err != nil {
				web.ErrorFrom(w, r, web.Unauthenticated("Your session has expired."))
				return
			}
			if sid, err := uuid.Parse(claims.SID); err != nil || sid != sess.ID {
				web.ErrorFrom(w, r, web.Unauthenticated("Your session has expired."))
				return
			}
			// The role comes from the DATABASE row, not the claim. The claim
			// carries it too, but only so the frontend can render; the check is
			// always against the row that was just read.
			if err := h.store.TouchSession(r.Context(), sess.ID); err != nil {
				web.ErrorFrom(w, r, web.Internal(err))
				return
			}
			actor := Actor{AdminID: admin.ID, Email: admin.Email, Role: admin.Role, IP: clientAddr(r)}
			ctx := context.WithValue(r.Context(), actorKey{}, actor)
			ctx = web.WithClaims(ctx, claims)
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

// RateLimitAdmin is the general /admin ceiling, keyed on the admin id. It fails
// OPEN like its tenant counterpart: availability wins on the general path, and
// the credential paths (login, totp, enroll) fail CLOSED instead.
func (h *Handler) RateLimitAdmin() func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			actor, ok := ActorFrom(r.Context())
			if !ok {
				next.ServeHTTP(w, r)
				return
			}
			allowed, retry, err := h.limiter.Allow(r.Context(),
				"rl:pa:"+actor.AdminID.String(), h.cfg.RateLimit, time.Minute)
			if err != nil {
				slog.WarnContext(r.Context(), "ratelimit: redis unavailable, failing open",
					"error", err, "scope", "platform_admin")
				next.ServeHTTP(w, r)
				return
			}
			if !allowed {
				web.ErrorFrom(w, r, web.RateLimited(retry))
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// ownerOnly is the Owner gate. Support gets 403 with {required_roles:["owner"]},
// exactly as web.RequireRole does on the tenant side.
func (h *Handler) ownerOnly(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		actor, ok := ActorFrom(r.Context())
		if !ok {
			web.ErrorFrom(w, r, web.Unauthenticated("Authentication required."))
			return
		}
		if actor.Role != RoleOwner {
			slog.WarnContext(r.Context(), "platform_role_denied",
				"request_id", web.RequestIDOf(r.Context()),
				"admin_id", actor.AdminID, "path", r.URL.Path)
			web.ErrorFrom(w, r, web.ForbiddenWith("You don't have permission to do that.",
				map[string]any{"required_roles": []string{string(RoleOwner)}}))
			return
		}
		next.ServeHTTP(w, r)
	})
}

// requireOwner wraps a handler func in the Owner gate, for routes registered
// with r.Get rather than r.With.
func (h *Handler) requireOwner(fn http.HandlerFunc) http.HandlerFunc {
	guarded := h.ownerOnly(fn)
	return guarded.ServeHTTP
}

// ---------------------------------------------------------------------------
// The impersonation bridge — web.IdentityFallback
// ---------------------------------------------------------------------------

// Resolve lets a live impersonation session authenticate TENANT routes with the
// platform cookie, scoped to the one organization named in the row.
//
// It is consulted only when the tenant access cookie is ABSENT (see
// web.AuthenticateWith), and the impersonation row is re-read from the database
// on every request, so ending or expiring a session stops tenant access
// immediately rather than at the next token refresh.
//
// The returned Identity carries UserID = uuid.Nil deliberately: a platform admin
// has no users row and gets no membership row, so an impersonated write lands in
// activity_logs with user_id NULL and the admin's id and email beside it.
func (h *Handler) Resolve(r *http.Request) (web.Identity, web.Impersonation, error) {
	raw := web.CookieValue(r, web.CookiePlatformAccess)
	if raw == "" {
		return web.Identity{}, web.Impersonation{}, web.Unauthenticated("Your session has expired.")
	}
	claims, err := h.codec.ParseAccess(raw)
	if err != nil {
		return web.Identity{}, web.Impersonation{}, web.Unauthenticated("Your session has expired.")
	}
	sess, admin, err := h.store.SessionByHash(r.Context(), web.HashToken(raw), h.cfg.IdleTTL)
	if err != nil {
		return web.Identity{}, web.Impersonation{}, web.Unauthenticated("Your session has expired.")
	}
	if sid, err := uuid.Parse(claims.SID); err != nil || sid != sess.ID {
		return web.Identity{}, web.Impersonation{}, web.Unauthenticated("Your session has expired.")
	}

	imp, err := h.store.LiveImpersonation(r.Context(), admin.ID)
	if err != nil {
		// A valid platform session with NO live impersonation is a 401 on a
		// tenant route, not a 403: outside impersonation the platform identity
		// simply does not exist over here.
		return web.Identity{}, web.Impersonation{}, web.Unauthenticated("Your session has expired.")
	}
	_ = h.store.TouchSession(r.Context(), sess.ID)

	ident := web.Identity{
		UserID: uuid.Nil,
		OrgID:  imp.OrgID,
		Email:  admin.Email,
	}
	return ident, web.Impersonation{
		ID:        imp.ID,
		AdminID:   admin.ID,
		Email:     admin.Email,
		OrgID:     imp.OrgID,
		OrgName:   imp.OrgName,
		Writable:  imp.Writable,
		StartedAt: imp.StartedAt,
		ExpiresAt: imp.ExpiresAt,
	}, nil
}

// ---------------------------------------------------------------------------
// Auth routes
// ---------------------------------------------------------------------------

type loginInput struct {
	Email    string `json:"email"    validate:"required,email,max=254"`
	Password string `json:"password" validate:"required,max=128"`
}

type loginOutput struct {
	TOTPRequired bool   `json:"totp_required"`
	Challenge    string `json:"challenge"`
}

// Login is step 1. It NEVER issues a session and never returns an admin object.
//
// The 200 body is byte-identical for a good password, a bad one, an unknown
// email and a disabled admin: password_ok lives only in the Redis challenge, and
// a dummy argon2 verify runs on the lookup miss so the timing matches. A wrong
// password still costs the caller a full TOTP round trip and a rate-limit slot
// (PLAT-T02).
func (h *Handler) Login(w http.ResponseWriter, r *http.Request) {
	var in loginInput
	if err := web.Decode(r, &in); err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	email := strings.ToLower(strings.TrimSpace(in.Email))

	// Both limits fail CLOSED: brute-force protection wins on the credential
	// path. The email bucket is keyed on a hash — an address never appears in a
	// Redis key.
	if err := h.credentialLimit(r, "rl:padmin:ip:"+web.ClientIP(r.Context()), 5, time.Minute); err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	if err := h.credentialLimit(r, "rl:padmin:email:"+web.HashEmail(email), 10, time.Hour); err != nil {
		web.ErrorFrom(w, r, err)
		return
	}

	c := challenge{}
	admin, err := h.store.AdminByEmail(r.Context(), email)
	switch {
	case err == nil:
		ok, _, verifyErr := auth.VerifyPassword(in.Password, admin.passwordHash)
		c.AdminID = admin.ID.String()
		c.PasswordOK = ok && verifyErr == nil && admin.Active()
	case errors.Is(err, pgx.ErrNoRows):
		// Spend the same CPU so an unknown email is indistinguishable from a
		// wrong password.
		auth.BurnDummyHash(in.Password)
	default:
		web.ErrorFrom(w, r, err)
		return
	}

	raw, err := newChallenge(r.Context(), h.rdb, c)
	if err != nil {
		web.ErrorFrom(w, r, web.Internal(err))
		return
	}
	// Audited as an ATTEMPT, with no statement about whether it succeeded.
	h.auditQuiet(r, AuditEntry{
		Email: email, Action: ActionLoginAttempt, TargetTyp: "platform_admin",
		IP: clientAddr(r),
	})
	web.JSON(w, http.StatusOK, loginOutput{TOTPRequired: true, Challenge: raw})
}

type totpInput struct {
	Challenge string `json:"challenge" validate:"required,max=128"`
	Code      string `json:"code"      validate:"required,len=6,number"`
}

// signinFailed is the ONE message every failure gets: bad password, bad code,
// unknown email, disabled admin, unenrolled admin, replayed code, and an expired
// or consumed challenge. details is null.
func signinFailed() *web.APIError { return web.Unauthenticated("Sign-in failed.") }

// TOTP is step 2 — the only step that issues a session.
func (h *Handler) TOTP(w http.ResponseWriter, r *http.Request) {
	var in totpInput
	if err := web.Decode(r, &in); err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	c, err := takeAttempt(r.Context(), h.rdb, in.Challenge)
	if err != nil {
		web.ErrorFrom(w, r, signinFailed())
		return
	}
	adminID, parseErr := uuid.Parse(c.AdminID)
	if !c.PasswordOK || parseErr != nil {
		h.auditQuiet(r, AuditEntry{Email: "", Action: ActionLoginFailed,
			TargetTyp: "platform_admin", IP: clientAddr(r)})
		web.ErrorFrom(w, r, signinFailed())
		return
	}
	admin, err := h.store.AdminByID(r.Context(), adminID)
	if err != nil || !admin.Active() {
		web.ErrorFrom(w, r, signinFailed())
		return
	}
	secret, err := openSecret(h.cfg.TOTPKey, admin.totpSecret)
	if err != nil {
		web.ErrorFrom(w, r, web.Internal(err))
		return
	}
	step, ok := verifyTOTP(secret, in.Code, time.Now())
	if !ok {
		h.auditQuiet(r, AuditEntry{Email: admin.Email, Action: ActionLoginFailed,
			TargetTyp: "platform_admin", TargetID: &admin.ID, IP: clientAddr(r)})
		web.ErrorFrom(w, r, signinFailed())
		return
	}
	// Replay defence. A single conditional UPDATE, so two concurrent
	// submissions of the same code cannot both win.
	fresh, err := h.store.BumpTOTPStep(r.Context(), admin.ID, step)
	if err != nil {
		web.ErrorFrom(w, r, web.Internal(err))
		return
	}
	if !fresh {
		slog.WarnContext(r.Context(), "platform_totp_replay",
			"admin_id", admin.ID, "step", formatStep(step))
		h.auditQuiet(r, AuditEntry{Email: admin.Email, Action: ActionLoginFailed,
			TargetTyp: "platform_admin", TargetID: &admin.ID, IP: clientAddr(r)})
		web.ErrorFrom(w, r, signinFailed())
		return
	}
	dropChallenge(r.Context(), h.rdb, in.Challenge)

	if err := h.issueSession(w, r, admin); err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	_ = h.store.MarkLogin(r.Context(), admin.ID)
	h.auditQuiet(r, AuditEntry{
		AdminID: &admin.ID, Email: admin.Email, Action: ActionLogin,
		TargetTyp: "platform_admin", TargetID: &admin.ID, IP: clientAddr(r),
	})
	web.JSON(w, http.StatusOK, map[string]any{"admin": admin})
}

// issueSession mints the JWT, stores its hash and writes the two cookies.
func (h *Handler) issueSession(w http.ResponseWriter, r *http.Request, admin Admin) error {
	sid := uuid.New()
	csrf, err := newToken()
	if err != nil {
		return web.Internal(err)
	}
	token, err := h.codec.SignPlatform(admin.ID, sid, string(admin.Role), admin.Email, csrf, h.cfg.SessionTTL)
	if err != nil {
		return web.Internal(err)
	}
	if err := h.store.CreateSession(r.Context(), sid, admin.ID, web.HashToken(token),
		clientAddr(r), r.UserAgent(), time.Now().Add(h.cfg.SessionTTL)); err != nil {
		return err
	}
	h.cookies.SetPlatformSession(w, token, csrf, h.cfg.SessionTTL)
	return nil
}

type enrollInput struct {
	Token    string `json:"token"    validate:"required,max=128"`
	Password string `json:"password" validate:"required"`
	Code     string `json:"code"     validate:"required,len=6,number"`
}

// Enroll consumes an Owner-issued, single-use token. It NEVER inserts a row:
// enrolment completes an existing Owner-created admin. No signup, no invitation
// and no OAuth link can provision a platform admin (PLAT-T03).
func (h *Handler) Enroll(w http.ResponseWriter, r *http.Request) {
	var in enrollInput
	if err := web.Decode(r, &in); err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	if err := h.credentialLimit(r, "rl:padmin:enroll:"+web.ClientIP(r.Context()), 5, time.Minute); err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	// The password rules are auth's, unchanged: same minimum, same common-password
	// list, same argon2id parameters.
	if err := auth.ValidatePassword("password", in.Password); err != nil {
		web.ErrorFrom(w, r, err)
		return
	}

	tokenHash := web.HashToken(in.Token)
	admin, err := h.store.AdminByEnrolmentToken(r.Context(), tokenHash)
	if err != nil {
		web.ErrorFrom(w, r, signinFailed())
		return
	}
	secret, err := openSecret(h.cfg.TOTPKey, admin.totpSecret)
	if err != nil {
		web.ErrorFrom(w, r, web.Internal(err))
		return
	}
	step, ok := verifyTOTP(secret, in.Code, time.Now())
	if !ok {
		web.ErrorFrom(w, r, signinFailed())
		return
	}
	hash, err := auth.HashPassword(in.Password)
	if err != nil {
		web.ErrorFrom(w, r, web.Internal(err))
		return
	}
	// One statement sets the password, confirms TOTP and clears the token, so
	// the token is single-use even under concurrency.
	if _, err := h.store.CompleteEnrolment(r.Context(), tokenHash, hash, step); err != nil {
		web.ErrorFrom(w, r, signinFailed())
		return
	}
	web.JSON(w, http.StatusOK, map[string]any{"enrolled": true})
}

// Logout revokes exactly one session. The row is deleted, so the JWT is dead
// even before its exp.
func (h *Handler) Logout(w http.ResponseWriter, r *http.Request) {
	actor := mustActor(r.Context())
	claims, _ := web.ClaimsOf(r.Context())
	if claims != nil {
		if sid, err := uuid.Parse(claims.SID); err == nil {
			if err := h.store.RevokeSession(r.Context(), sid); err != nil {
				web.ErrorFrom(w, r, err)
				return
			}
		}
	}
	h.cookies.ClearPlatformSession(w)
	h.auditQuiet(r, AuditEntry{
		AdminID: &actor.AdminID, Email: actor.Email, Action: ActionLogout,
		TargetTyp: "platform_admin", TargetID: &actor.AdminID, IP: actor.IP,
	})
	web.NoContent(w)
}

// Me renders the admin plus any live impersonation, so the console can show
// where the operator currently is.
func (h *Handler) Me(w http.ResponseWriter, r *http.Request) {
	actor := mustActor(r.Context())
	admin, err := h.store.AdminByID(r.Context(), actor.AdminID)
	if err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	body := map[string]any{"admin": admin, "impersonation": nil}
	if imp, err := h.store.LiveImpersonation(r.Context(), actor.AdminID); err == nil {
		body["impersonation"] = impersonationDTO(imp)
	}
	web.JSON(w, http.StatusOK, body)
}

func impersonationDTO(imp Impersonation) map[string]any {
	return map[string]any{
		"id":           imp.ID,
		"organization": OrgRef{ID: imp.OrgID, Name: imp.OrgName},
		"writable":     imp.Writable,
		"started_at":   imp.StartedAt,
		"expires_at":   imp.ExpiresAt,
	}
}

// ---------------------------------------------------------------------------
// helpers
// ---------------------------------------------------------------------------

// credentialLimit fails CLOSED: a Redis blip must not open the sign-in path.
func (h *Handler) credentialLimit(r *http.Request, key string, limit int, window time.Duration) error {
	allowed, retry, err := h.limiter.Allow(r.Context(), key, limit, window)
	if err != nil {
		slog.ErrorContext(r.Context(), "ratelimit: redis unavailable, failing closed",
			"error", err, "scope", "platform_credential")
		return web.RateLimited(int(window.Seconds()))
	}
	if !allowed {
		return web.RateLimited(retry)
	}
	return nil
}

// auditQuiet writes an entry whose failure must not fail the request it
// describes — the login funnel, where refusing to answer would be a worse
// outcome than a missing attempt record. Every MUTATING action goes through the
// transactional path instead.
func (h *Handler) auditQuiet(r *http.Request, e AuditEntry) {
	if err := h.store.Audit(r.Context(), e); err != nil {
		slog.ErrorContext(r.Context(), "platform_audit_write_failed",
			"action", e.Action, "error", err)
	}
}

func clientAddr(r *http.Request) netip.Addr {
	addr, err := netip.ParseAddr(web.ClientIP(r.Context()))
	if err != nil {
		return netip.Addr{}
	}
	return addr
}
