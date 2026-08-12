package org

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"

	"github.com/escape/e-commerce-api/dashboard"
	"github.com/escape/e-commerce-api/media"
	"github.com/escape/e-commerce-api/web"
)

// InviteMailer is the one thing this feature needs from the mail path.
// *auth.AsynqMailer satisfies it; the task type and the payload are owned by
// auth so the invitations table and its mail stay together.
type InviteMailer interface {
	SendInvitation(ctx context.Context, to, orgName, token string) error
}

// Promoter is the narrow slice of media this feature uses for the org logo.
// *media.Handler satisfies it. We reuse media's generic presign
// (POST /media/uploads) verbatim and its verify-and-promote sequence, and
// deliberately do NOT reuse POST /media/images, which would write a
// product_images row for an organization logo — a lie in the data model.
type Promoter interface {
	Promote(ctx context.Context, orgID uuid.UUID, key string, opt media.PromoteOptions) (media.Promoted, error)
	DiscardURL(ctx context.Context, url string)
}

// Logo rules. SVG stays banned at every step: it is script-capable and a logo
// is rendered into every member's app shell, so it would be a stored-XSS vector
// with no upside. 1024x1024 is generous for something drawn at <= 32px.
const (
	LogoMaxBytes     int64 = 2 << 20
	LogoMaxDimension       = 1024
	LogoMaxPixels          = 1024 * 1024
	LogoPrefix             = "logos"
)

// LogoAcceptedTypes is the closed set, sniffed and not declared.
var LogoAcceptedTypes = []string{"image/png", "image/jpeg", "image/webp"}

// Rate limits.
const (
	// DefaultInvitesPerHour is per organization.
	DefaultInvitesPerHour = 20
	// DefaultMailsPerHour is per destination address, shared with auth's
	// verification and reset mail budget.
	DefaultMailsPerHour = 3
)

// epochTTL matches web.RefreshTTL: the epoch cache is only useful for as long
// as a refresh token could still be presented.
const epochTTL = 30 * 24 * time.Hour

// Config tunes the handler.
type Config struct {
	InvitesPerHour int
	MailsPerHour   int
}

// Handler is the HTTP layer. It writes no SQL.
//
// It owns exactly two post-commit side effects, both of which are wrong inside
// a transaction: the Redis epoch rewrite after a removal, and the invitation
// email after a create or resend.
type Handler struct {
	store   *Store
	rdb     *redis.Client
	mailer  InviteMailer
	media   Promoter
	limiter *web.Limiter
	cfg     Config
}

// NewHandler builds the handler. mailer and media may be nil: a missing mailer
// downgrades an invitation to "created, tell them to Resend", and a missing
// object store makes the logo field unavailable rather than failing every
// other route.
func NewHandler(store *Store, rdb *redis.Client, mailer InviteMailer, promoter Promoter,
	limiter *web.Limiter, cfg Config) *Handler {
	if cfg.InvitesPerHour <= 0 {
		cfg.InvitesPerHour = DefaultInvitesPerHour
	}
	if cfg.MailsPerHour <= 0 {
		cfg.MailsPerHour = DefaultMailsPerHour
	}
	h := &Handler{store: store, rdb: rdb, limiter: limiter, cfg: cfg}
	if mailer != nil {
		h.mailer = mailer
	}
	if promoter != nil {
		h.media = promoter
	}
	return h
}

// ---------------------------------------------------------------------------
// Mounting
// ---------------------------------------------------------------------------

// MountPublic registers the unauthenticated invitation preview. Mount it in the
// IP-limited public group alongside the auth routes.
func (h *Handler) MountPublic(r chi.Router) {
	// Both spellings of the same read. GET matches the link the accept-invite
	// screen is loaded with; POST keeps the token out of the query string,
	// server logs and browser history, and is what a client should prefer.
	r.Get("/invitations/lookup", h.LookupInvitation)
	r.Post("/invitations/lookup", h.LookupInvitation)
}

// MountSession registers POST /invitations/accept.
//
// It needs a session but deliberately NOT web.Tenant and NOT RequireRole. The
// accepting user is either scoped to a DIFFERENT organization or to none, so
// running Tenant would either 401 them or put the wrong organization in
// db.OrgFrom while the store writes to the inviting one. The handler
// establishes the target tenant itself, from the invitation row.
func (h *Handler) MountSession(r chi.Router) {
	r.Post("/invitations/accept", h.AcceptInvitation)
}

// Mount registers the tenant-scoped routes.
//
// RequireRole is a flat allowlist with no hierarchy, so every route names its
// roles and the RBAC matrix stays greppable. Members, roles and organization
// settings are admin-only; the organization profile itself is viewer-readable
// because the app shell renders its name and logo for everyone.
func (h *Handler) Mount(r chi.Router) {
	r.With(web.RequireRole(web.RoleAdmin, web.RoleManager, web.RoleViewer)).
		Get("/organization", h.GetOrganization)

	r.With(web.RequireRole(web.RoleAdmin)).Get("/members", h.ListMembers)
	r.With(web.RequireRole(web.RoleAdmin)).Get("/invitations", h.ListInvitations)

	r.Group(func(r chi.Router) {
		r.Use(web.ReadOnlyGuard)
		r.Use(web.RequireRole(web.RoleAdmin))

		r.Patch("/organization", h.UpdateOrganization)
		r.Patch("/members/{id}", h.UpdateMemberRole)
		r.Delete("/members/{id}", h.RemoveMember)
		r.Post("/invitations", h.CreateInvitation)
		r.Post("/invitations/{id}/resend", h.ResendInvitation)
		r.Delete("/invitations/{id}", h.RevokeInvitation)
	})
}

// ---------------------------------------------------------------------------
// GET /organization, PATCH /organization
// ---------------------------------------------------------------------------

// GetOrganization returns the profile plus the seat ledger.
func (h *Handler) GetOrganization(w http.ResponseWriter, r *http.Request) {
	out, err := h.store.GetOrganization(r.Context())
	if err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	web.JSON(w, http.StatusOK, out)
}

// optionalString distinguishes an absent field from an explicit null, which is
// the difference between "leave the logo alone" and "clear the logo".
type optionalString struct {
	Set   bool
	Value *string
}

func (o *optionalString) UnmarshalJSON(b []byte) error {
	o.Set = true
	if string(b) == "null" {
		o.Value = nil
		return nil
	}
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return err
	}
	o.Value = &s
	return nil
}

type updateOrgBody struct {
	Name           *string        `json:"name"`
	LogoStorageKey optionalString `json:"logo_storage_key"`
}

// UpdateOrganization writes the name and/or the logo.
//
// logo_url is NEVER client-settable. The client sends a storage_key it obtained
// from POST /media/uploads and the server verifies the bytes and derives the
// URL. Accepting a URL would let an admin point every member's app shell at an
// attacker-controlled host — stored XSS, SSRF and IP logging in one field, with
// no upside. slug is not editable either: it is globally unique and is what
// every stored link resolves against.
func (h *Handler) UpdateOrganization(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	ident := web.MustIdent(ctx)

	var in updateOrgBody
	if err := web.Decode(r, &in); err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	if in.Name == nil && !in.LogoStorageKey.Set {
		web.ErrorFrom(w, r, web.Validation("Provide at least one field to update.",
			web.FieldIssue{Field: "", Issue: "required"}))
		return
	}
	if in.Name != nil {
		name := strings.TrimSpace(*in.Name)
		if name == "" {
			web.ErrorFrom(w, r, web.Validation("Enter an organization name.",
				web.FieldIssue{Field: "name", Issue: "required"}))
			return
		}
		if len([]rune(name)) > 80 {
			web.ErrorFrom(w, r, web.Validation("That organization name is too long.",
				web.FieldIssue{Field: "name", Issue: "too_long"}))
			return
		}
		in.Name = &name
	}

	upd := OrgUpdate{Name: in.Name, SetLogo: in.LogoStorageKey.Set}
	if in.LogoStorageKey.Set && in.LogoStorageKey.Value != nil {
		if h.media == nil {
			web.ErrorFrom(w, r, web.Unavailable())
			return
		}
		promoted, err := h.media.Promote(ctx, ident.OrgID, *in.LogoStorageKey.Value,
			media.PromoteOptions{
				Prefix:       LogoPrefix,
				MaxBytes:     LogoMaxBytes,
				Accept:       LogoAcceptedTypes,
				MaxPixels:    LogoMaxPixels,
				MaxDimension: LogoMaxDimension,
			})
		if err != nil {
			web.ErrorFrom(w, r, err)
			return
		}
		url := promoted.URL
		upd.LogoURL = &url
	}

	out, replaced, err := h.store.UpdateOrganization(ctx, upd)
	if err != nil {
		// The row lost; the promoted object would otherwise be orphaned.
		if upd.LogoURL != nil && h.media != nil {
			h.media.DiscardURL(ctx, *upd.LogoURL)
		}
		web.ErrorFrom(w, r, err)
		return
	}
	// After commit, best effort: a failed delete costs storage, never
	// correctness, and a rolled-back update must not have dropped the old logo.
	if replaced != "" && h.media != nil {
		h.media.DiscardURL(ctx, replaced)
	}
	web.JSON(w, http.StatusOK, out)
}

// ---------------------------------------------------------------------------
// Members
// ---------------------------------------------------------------------------

// ListMembers returns one page, admins first.
func (h *Handler) ListMembers(w http.ResponseWriter, r *http.Request) {
	p, err := web.ParsePage(r)
	if err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	ident := web.MustIdent(r.Context())
	rows, total, err := h.store.ListMembers(r.Context(), p, ident.UserID)
	if err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	web.Page(w, rows, web.NewMeta(p, total))
}

type updateMemberBody struct {
	Role string `json:"role" validate:"required,oneof=admin manager viewer"`
}

// UpdateMemberRole changes one member's role.
//
// There is deliberately NO cache to invalidate here. role is absent from the
// access token by design and is resolved per request from memberships by
// web.Tenant, so the instant this UPDATE commits the affected user's very next
// request is evaluated under the new role. Adding any memoisation of the role
// or the membership would break that guarantee, which is why this feature holds
// no Redis key for either.
func (h *Handler) UpdateMemberRole(w http.ResponseWriter, r *http.Request) {
	id, err := parseUUIDParam(r, "id")
	if err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	var in updateMemberBody
	if err := web.Decode(r, &in); err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	ident := web.MustIdent(r.Context())
	out, err := h.store.UpdateMemberRole(r.Context(), id, web.Role(in.Role), ident.UserID)
	if err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	web.JSON(w, http.StatusOK, out)
}

// RemoveMember deletes the membership and ends that user's sessions.
func (h *Handler) RemoveMember(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id, err := parseUUIDParam(r, "id")
	if err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	ident := web.MustIdent(ctx)
	res, err := h.store.RemoveMember(ctx, id, ident.UserID)
	if err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	h.writeEpoch(ctx, res.UserID, res.Epoch)
	h.invalidateCounts(ctx, ident.OrgID)
	web.NoContent(w)
}

// writeEpoch refreshes the session-revocation cache AFTER the transaction has
// committed.
//
// This is the easiest step in the whole feature to forget and the most
// expensive to get wrong. web.Authenticate reads auth:epoch:{user} from Redis
// with a 30-day TTL and only falls back to Postgres on a miss, so without this
// write a stale epoch would keep accepting the removed member's access tokens
// for up to thirty days. Writing the new value rather than DEL also avoids a
// fallback stampede.
//
// It runs after commit because a rolled-back removal must not leave a bumped
// epoch in Redis, and a failed write is logged rather than fatal: the value
// self-heals on TTL expiry, and the membership row is already gone, which is
// the layer that rejects the next request regardless.
func (h *Handler) writeEpoch(ctx context.Context, userID uuid.UUID, epoch int) {
	if h.rdb == nil || userID == uuid.Nil {
		return
	}
	if err := h.rdb.Set(ctx, "auth:epoch:"+userID.String(), epoch, epochTTL).Err(); err != nil {
		slog.WarnContext(ctx, "org: refresh epoch cache", "user_id", userID, "error", err)
	}
}

// invalidateCounts drops the dashboard's cached blob. The users count moves
// whenever membership does, and billing reads the same blob.
func (h *Handler) invalidateCounts(ctx context.Context, orgID uuid.UUID) {
	_ = dashboard.InvalidateCounts(ctx, orgID)
}

// ---------------------------------------------------------------------------
// Invitations
// ---------------------------------------------------------------------------

type createInvitationBody struct {
	Email string `json:"email" validate:"required,email,max=254"`
	Role  string `json:"role"  validate:"required,oneof=admin manager viewer"`
}

// CreateInvitation inserts the invitation, then queues the mail.
//
// The response is byte-identical whether or not an account exists for that
// address: no user_exists flag, no invitee name, no timing fork. already_member
// is not an enumeration leak because an admin can already read the member list.
func (h *Handler) CreateInvitation(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	ident := web.MustIdent(ctx)

	var in createInvitationBody
	if err := web.Decode(r, &in); err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	email := strings.ToLower(strings.TrimSpace(in.Email))

	if h.limiter != nil {
		ok, retryAfter, err := h.limiter.Allow(ctx,
			"rl:invite:"+ident.OrgID.String(), h.cfg.InvitesPerHour, time.Hour)
		if err == nil && !ok {
			web.ErrorFrom(w, r, web.RateLimited(retryAfter))
			return
		}
		if err := h.limiter.AllowEmail(ctx, email, h.cfg.MailsPerHour); err != nil {
			web.ErrorFrom(w, r, err)
			return
		}
	}

	inv, token, err := h.store.CreateInvitation(ctx,
		NewInvitation{Email: email, Role: web.Role(in.Role)}, ident.Email)
	if err != nil {
		web.ErrorFrom(w, r, err)
		return
	}

	h.sendInvite(ctx, inv, token)
	web.JSON(w, http.StatusCreated, inv)
}

// ListInvitations pages the live invitations, newest first.
func (h *Handler) ListInvitations(w http.ResponseWriter, r *http.Request) {
	p, err := web.ParsePage(r)
	if err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	rows, total, err := h.store.ListInvitations(r.Context(), p)
	if err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	web.Page(w, rows, web.NewMeta(p, total))
}

// ResendInvitation rotates the token and mails a fresh link. The previous link
// stops working immediately, which is the point: a forwarded or leaked old link
// must not survive a resend.
func (h *Handler) ResendInvitation(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id, err := parseUUIDParam(r, "id")
	if err != nil {
		web.ErrorFrom(w, r, err)
		return
	}

	inv, token, err := h.store.ResendInvitation(ctx, id)
	if err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	if h.limiter != nil {
		if err := h.limiter.AllowEmail(ctx, inv.Email, h.cfg.MailsPerHour); err != nil {
			web.ErrorFrom(w, r, err)
			return
		}
	}
	h.sendInvite(ctx, inv, token)
	web.JSON(w, http.StatusOK, inv)
}

// RevokeInvitation deletes a pending invitation. Idempotent by design.
func (h *Handler) RevokeInvitation(w http.ResponseWriter, r *http.Request) {
	id, err := parseUUIDParam(r, "id")
	if err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	if err := h.store.RevokeInvitation(r.Context(), id); err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	web.NoContent(w)
}

// sendInvite queues the mail AFTER the store transaction has committed.
// Enqueuing inside it would mail an invitation a later rollback erased. A
// failed enqueue does not fail the request: the invitation exists and the admin
// can Resend.
func (h *Handler) sendInvite(ctx context.Context, inv Invitation, token string) {
	if h.mailer == nil {
		return
	}
	orgName := ""
	if org, err := h.store.GetOrganization(ctx); err == nil {
		orgName = org.Name
	}
	if err := h.mailer.SendInvitation(ctx, inv.Email, orgName, token); err != nil {
		slog.WarnContext(ctx, "org: enqueue invitation mail", "invitation_id", inv.ID, "error", err)
	}
}

// ---------------------------------------------------------------------------
// Public lookup and accept
// ---------------------------------------------------------------------------

type tokenBody struct {
	// Deliberately NOT `required`: an absent token must be indistinguishable
	// from a wrong one, mirroring the foundation's verification-token rule.
	Token string `json:"token" validate:"omitempty,max=512"`
}

// LookupInvitation renders the pre-session preview: "You have been invited to
// Acme Inc as a Manager". Public and IP-rate-limited; the token is 32 random
// bytes, so this is not an enumeration oracle.
func (h *Handler) LookupInvitation(w http.ResponseWriter, r *http.Request) {
	token := r.URL.Query().Get("token")
	if r.Method == http.MethodPost {
		var in tokenBody
		if err := web.Decode(r, &in); err != nil {
			web.ErrorFrom(w, r, err)
			return
		}
		token = in.Token
	}
	out, err := h.store.LookupInvitation(r.Context(), token)
	if err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	web.JSON(w, http.StatusOK, out)
}

// AcceptInvitation joins the caller to the inviting organization.
func (h *Handler) AcceptInvitation(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	ident := web.MustIdent(ctx)

	var in tokenBody
	if err := web.Decode(r, &in); err != nil {
		web.ErrorFrom(w, r, err)
		return
	}

	out, orgID, err := h.store.AcceptInvitation(ctx, ident.UserID, ident.Email, in.Token)
	if err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	h.invalidateCounts(ctx, orgID)
	web.JSON(w, http.StatusOK, out)
}

// parseUUIDParam mirrors the rest of the API: a malformed uuid in the path is a
// client bug and answers 400, not 404. Answering 404 would hide it.
func parseUUIDParam(r *http.Request, name string) (uuid.UUID, error) {
	id, err := uuid.Parse(chi.URLParam(r, name))
	if err != nil {
		return uuid.Nil, web.Validation("The id in the path is not a valid uuid.",
			web.FieldIssue{Field: name, Issue: "invalid_uuid"})
	}
	return id, nil
}
