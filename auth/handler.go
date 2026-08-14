package auth

import (
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/escape/e-commerce-api/web"
)

// Handler owns the ten auth endpoints. It writes no SQL.
type Handler struct {
	store   *Store
	google  *GoogleClient
	cookies web.CookieWriter
	appBase string
	origins []string
}

// NewHandler builds the handler.
func NewHandler(store *Store, google *GoogleClient, cookies web.CookieWriter, appBase string, origins []string) *Handler {
	return &Handler{store: store, google: google, cookies: cookies, appBase: appBase, origins: origins}
}

func meta(r *http.Request) RequestMeta {
	return RequestMeta{UserAgent: r.UserAgent(), IP: web.ClientIP(r.Context())}
}

// MountPublic registers the routes that need no session. Mount behind
// web.RateLimitIP.
func (h *Handler) MountPublic(r chi.Router) {
	r.Post("/auth/signup", h.Signup)
	r.Post("/auth/login", h.Login)
	r.Post("/auth/refresh", h.Refresh)
	r.Post("/auth/verify-email", h.VerifyEmail)
	r.Post("/auth/verify-email/resend", h.ResendVerification)
	r.Post("/auth/forgot-password", h.ForgotPassword)
	r.Post("/auth/reset-password", h.ResetPassword)
	r.Get("/auth/google", h.GoogleStart)
	r.Get("/auth/google/callback", h.GoogleCallback)
}

// MountSession registers the routes that require a session. Mount behind
// Authenticate + RateLimitUser + CSRF + Tenant.
func (h *Handler) MountSession(r chi.Router) {
	r.Get("/auth/me", h.Me)
	r.Post("/auth/logout", h.Logout)
	// POST /invitations/accept is NOT mounted here. It is owned by the org
	// feature, which mounts it in a session-only group WITHOUT web.Tenant: the
	// accepting user is scoped to a different organization or to none, so
	// resolving a tenant first would either 401 them or put the wrong
	// organization in the context while the store writes to the inviting one.
	// AcceptInvite below is kept for the signup-time path's sibling logic and
	// for direct use in tests; the route itself must not be double-mounted.
	r.Post("/onboarding/organization", h.CreateOrganization)
}

// ---------------------------------------------------------------------------

// Signup — POST /auth/signup. 201. No cookies: verify email first.
func (h *Handler) Signup(w http.ResponseWriter, r *http.Request) {
	var in SignupInput
	if err := web.Decode(r, &in); err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	out, err := h.store.Signup(r.Context(), in)
	if err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	web.JSON(w, http.StatusCreated, out)
}

// Login — POST /auth/login. 200 + three cookies.
func (h *Handler) Login(w http.ResponseWriter, r *http.Request) {
	var in LoginInput
	if err := web.Decode(r, &in); err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	me, tokens, err := h.store.Login(r.Context(), in, meta(r))
	if err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	h.cookies.SetSession(w, tokens.Access, tokens.Refresh, tokens.CSRF)
	web.JSON(w, http.StatusOK, me)
}

// Refresh — POST /auth/refresh. Cookie-authenticated, so it is a CSRF target
// even though it sits in the public group; the check runs here explicitly.
func (h *Handler) Refresh(w http.ResponseWriter, r *http.Request) {
	allowed := make(map[string]struct{}, len(h.origins))
	for _, o := range h.origins {
		allowed[o] = struct{}{}
	}
	if err := web.CheckCSRF(r, allowed); err != nil {
		web.ErrorFrom(w, r, err)
		return
	}

	refresh := web.CookieValue(r, web.CookieRefresh)
	if refresh == "" {
		web.ErrorFrom(w, r, web.Unauthenticated("Your session has expired."))
		return
	}
	tokens, err := h.store.Refresh(r.Context(), refresh, meta(r))
	if err != nil {
		h.cookies.ClearSession(w)
		web.ErrorFrom(w, r, err)
		return
	}
	h.cookies.SetSession(w, tokens.Access, tokens.Refresh, tokens.CSRF)
	web.JSON(w, http.StatusOK, RefreshResult{ExpiresIn: int(web.AccessTTL.Seconds())})
}

// Logout — POST /auth/logout. Always 204.
func (h *Handler) Logout(w http.ResponseWriter, r *http.Request) {
	if refresh := web.CookieValue(r, web.CookieRefresh); refresh != "" {
		if err := h.store.Logout(r.Context(), refresh); err != nil {
			web.ErrorFrom(w, r, err)
			return
		}
	}
	h.cookies.ClearSession(w)
	web.NoContent(w)
}

// VerifyEmail — POST /auth/verify-email. 200 + cookies (auto-login).
func (h *Handler) VerifyEmail(w http.ResponseWriter, r *http.Request) {
	var in TokenInput
	if err := web.Decode(r, &in); err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	_, tokens, err := h.store.VerifyEmail(r.Context(), in.Token, meta(r))
	if err != nil {
		var apiErr *web.APIError
		if errors.As(err, &apiErr) && apiErr.Code == web.CodeValidation {
			apiErr.Details = map[string]any{
				"field":            "token",
				"issue":            "invalid_or_expired",
				"resend_available": true,
			}
		}
		web.ErrorFrom(w, r, err)
		return
	}
	h.cookies.SetSession(w, tokens.Access, tokens.Refresh, tokens.CSRF)
	web.JSON(w, http.StatusOK, VerifyEmailResult{Verified: true})
}

// ResendVerification — POST /auth/verify-email/resend. Always 202.
func (h *Handler) ResendVerification(w http.ResponseWriter, r *http.Request) {
	var in EmailInput
	if err := web.Decode(r, &in); err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	if err := h.store.ResendVerification(r.Context(), in.Email); err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	web.JSON(w, http.StatusAccepted, StatusResult{Status: "sent"})
}

// ForgotPassword — POST /auth/forgot-password. Always 202, account or not.
func (h *Handler) ForgotPassword(w http.ResponseWriter, r *http.Request) {
	var in EmailInput
	if err := web.Decode(r, &in); err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	if err := h.store.ForgotPassword(r.Context(), in.Email); err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	web.JSON(w, http.StatusAccepted, StatusResult{Status: "sent"})
}

// ResetPassword — POST /auth/reset-password. 200, no cookies.
func (h *Handler) ResetPassword(w http.ResponseWriter, r *http.Request) {
	var in ResetPasswordInput
	if err := web.Decode(r, &in); err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	if err := h.store.ResetPassword(r.Context(), in); err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	h.cookies.ClearSession(w)
	web.JSON(w, http.StatusOK, map[string]bool{"reset": true})
}

// Me — GET /auth/me. The frontend's session probe.
func (h *Handler) Me(w http.ResponseWriter, r *http.Request) {
	ident := web.MustIdent(r.Context())
	// A request travelling the impersonation path has no users row and no
	// memberships row, by design. Me's user lookup would 401 it, and the tenant
	// shell would be unable to render for a support session at all.
	if imp, impersonating := web.ImpersonationFrom(r.Context()); impersonating {
		out, err := h.store.MeImpersonated(r.Context(), imp.OrgID, imp.Email)
		if err != nil {
			web.ErrorFrom(w, r, err)
			return
		}
		// The tenant shell renders its support banner from this (PRD SU-43).
		out.Impersonation = &ImpersonationState{
			ID:           imp.ID,
			Organization: OrgRef{ID: imp.OrgID, Name: imp.OrgName},
			Writable:     imp.Writable,
			StartedAt:    imp.StartedAt,
			ExpiresAt:    imp.ExpiresAt,
		}
		web.JSON(w, http.StatusOK, out)
		return
	}
	out, err := h.store.Me(r.Context(), ident.UserID, ident.OrgID)
	if err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	if out.Role == "" {
		out.Role = ident.Role
	}
	web.JSON(w, http.StatusOK, out)
}

// AcceptInvite — POST /invitations/accept, for an already-signed-in user.
func (h *Handler) AcceptInvite(w http.ResponseWriter, r *http.Request) {
	var in TokenInput
	if err := web.Decode(r, &in); err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	ident := web.MustIdent(r.Context())
	org, err := h.store.AcceptInvite(r.Context(), ident.UserID, in.Token)
	if err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	web.JSON(w, http.StatusOK, map[string]any{"organization": org})
}

// CreateOrganization — POST /onboarding/organization, for an OAuth user who has
// no organization yet.
func (h *Handler) CreateOrganization(w http.ResponseWriter, r *http.Request) {
	var in OrganizationInput
	if err := web.Decode(r, &in); err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	ident := web.MustIdent(r.Context())
	org, err := h.store.CreateOrganization(r.Context(), ident.UserID, in.Name)
	if err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	web.JSON(w, http.StatusCreated, map[string]any{"organization": org})
}

// ---------------------------------------------------------------------------
// Google OAuth
// ---------------------------------------------------------------------------

// GoogleStart — GET /auth/google. 302 to Google.
func (h *Handler) GoogleStart(w http.ResponseWriter, r *http.Request) {
	if h.google == nil || !h.google.Enabled() {
		web.ErrorFrom(w, r, web.Validation("Google sign-in is not available."))
		return
	}
	q := r.URL.Query()
	url, err := h.google.AuthURL(r.Context(), q.Get("return_to"), q.Get("invitation_token"))
	if err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	http.Redirect(w, r, url, http.StatusFound)
}

// GoogleCallback — GET /auth/google/callback. Always ends in a 302 back to the
// web app; errors are conveyed as query parameters, never as a JSON body.
func (h *Handler) GoogleCallback(w http.ResponseWriter, r *http.Request) {
	if h.google == nil || !h.google.Enabled() {
		h.redirect(w, r, "/login?error=oauth_unavailable")
		return
	}
	q := r.URL.Query()
	if q.Get("error") != "" {
		h.redirect(w, r, "/login?error=oauth_denied")
		return
	}

	state, err := h.google.ConsumeState(r.Context(), q.Get("state"))
	if err != nil {
		h.redirect(w, r, "/login?error=oauth_state")
		return
	}
	profile, err := h.google.Exchange(r.Context(), q.Get("code"), state.Verifier)
	if err != nil {
		h.redirect(w, r, "/login?error=oauth_failed")
		return
	}

	u, err := h.store.ResolveGoogleUser(r.Context(), profile)
	if err != nil {
		if errors.Is(err, ErrVerifyEmailFirst) {
			h.redirect(w, r, "/login?error=verify_email_first")
			return
		}
		h.redirect(w, r, "/login?error=oauth_failed")
		return
	}

	tokens, orgID, err := h.store.LoginGoogleUser(r.Context(), u, state.InvitationToken, meta(r))
	if err != nil {
		h.redirect(w, r, "/login?error=oauth_failed")
		return
	}
	h.cookies.SetSession(w, tokens.Access, tokens.Refresh, tokens.CSRF)

	target := SafeReturnTo(state.ReturnTo)
	if orgID.String() == "00000000-0000-0000-0000-000000000000" {
		target = "/onboarding/organization"
	}
	h.redirect(w, r, target)
}

func (h *Handler) redirect(w http.ResponseWriter, r *http.Request, path string) {
	http.Redirect(w, r, h.appBase+path, http.StatusFound)
}
