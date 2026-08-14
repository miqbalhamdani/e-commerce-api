package platform

import (
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/escape/e-commerce-api/auth"
	"github.com/escape/e-commerce-api/db"
	"github.com/escape/e-commerce-api/web"
)

// ---------------------------------------------------------------------------
// Platform admins — Owner only, every route
// ---------------------------------------------------------------------------

// ListAdmins renders the staff list. Not paginated; there is no meta block.
func (h *Handler) ListAdmins(w http.ResponseWriter, r *http.Request) {
	admins, err := h.store.ListAdmins(r.Context())
	if err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	web.Collection(w, admins)
}

type newAdminInput struct {
	Email    string `json:"email"     validate:"required,email,max=254"`
	FullName string `json:"full_name" validate:"required,min=1,max=120"`
	Role     string `json:"role"      validate:"required,oneof=owner support"`
}

// CreateAdmin creates a row that CANNOT LOG IN and returns the enrolment block
// exactly once, to the creating Owner.
//
// No route anywhere creates a platform admin from a tenant action, an
// invitation, or an OAuth link (PLAT-T03). web.Decode uses
// DisallowUnknownFields, so an injected `role` on some other endpoint's body is
// a 400 rather than a silent set.
func (h *Handler) CreateAdmin(w http.ResponseWriter, r *http.Request) {
	actor := mustActor(r.Context())
	var in newAdminInput
	if err := web.Decode(r, &in); err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	email := auth.NormalizeEmail(in.Email)
	role := Role(in.Role)

	secret, uri, err := newTOTPSecret(h.cfg.TOTPIssuer, email)
	if err != nil {
		web.ErrorFrom(w, r, web.Internal(err))
		return
	}
	sealed, err := sealSecret(h.cfg.TOTPKey, secret)
	if err != nil {
		web.ErrorFrom(w, r, web.Internal(err))
		return
	}
	token, err := newToken()
	if err != nil {
		web.ErrorFrom(w, r, web.Internal(err))
		return
	}
	expires := time.Now().Add(h.cfg.EnrolmentTTL).UTC()

	admin, err := h.store.CreateAdmin(r.Context(), actor,
		NewAdmin{Email: email, FullName: strings.TrimSpace(in.FullName), Role: role},
		sealed, web.HashToken(token), expires)
	if err != nil {
		if db.IsUniqueViolation(err, "") {
			web.ErrorFrom(w, r, web.Conflict("That email already has a platform account.",
				map[string]any{"issue": "already_exists"}))
			return
		}
		web.ErrorFrom(w, r, err)
		return
	}

	// The ONLY time the token and the otpauth URI leave the process. Neither is
	// logged, stored in plaintext, or returned again.
	web.JSON(w, http.StatusCreated, map[string]any{
		"id": admin.ID, "email": admin.Email, "role": admin.Role,
		"enrolment": Enrolment{Token: token, ExpiresAt: expires, OtpauthURI: uri},
	})
}

type updateAdminInput struct {
	Role string `json:"role" validate:"required,oneof=owner support"`
}

// UpdateAdmin changes a role. The target's sessions are revoked in the SAME
// transaction, so the role in their JWT claim cannot outlive the change.
func (h *Handler) UpdateAdmin(w http.ResponseWriter, r *http.Request) {
	actor := mustActor(r.Context())
	id, err := pathUUID(r, "id")
	if err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	var in updateAdminInput
	if err := web.Decode(r, &in); err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	admin, err := h.store.SetAdminRole(r.Context(), actor, id, Role(in.Role))
	if err != nil {
		web.ErrorFrom(w, r, lastOwnerOr(err, "platform admin"))
		return
	}
	web.JSON(w, http.StatusOK, map[string]any{"id": admin.ID, "role": admin.Role})
}

// DisableAdmin revokes every live platform session AND ends every open
// impersonation session the target holds (PLAT-T07). Admins are disabled, never
// deleted, so the audit trail keeps its actor.
func (h *Handler) DisableAdmin(w http.ResponseWriter, r *http.Request) {
	actor := mustActor(r.Context())
	id, err := pathUUID(r, "id")
	if err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	admin, err := h.store.DisableAdmin(r.Context(), actor, id)
	if err != nil {
		web.ErrorFrom(w, r, lastOwnerOr(err, "platform admin"))
		return
	}
	web.JSON(w, http.StatusOK, map[string]any{"id": admin.ID, "disabled_at": admin.DisabledAt})
}

// ReissueEnrolment is the documented lockout recovery (docs/04 §12.1). It is
// Owner-driven and never email-triggered, it rotates the TOTP secret, it revokes
// live sessions, and it CANNOT TARGET THE CALLER'S OWN ACCOUNT — otherwise it
// would be a self-service way to re-arm one's own second factor.
func (h *Handler) ReissueEnrolment(w http.ResponseWriter, r *http.Request) {
	actor := mustActor(r.Context())
	id, err := pathUUID(r, "id")
	if err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	if id == actor.AdminID {
		web.ErrorFrom(w, r, web.ForbiddenWith("An Owner cannot reissue their own enrolment.",
			map[string]any{"issue": "self_reissue"}))
		return
	}
	target, err := h.store.AdminByID(r.Context(), id)
	if err != nil {
		web.ErrorFrom(w, r, notFoundOr(err, "Platform admin"))
		return
	}
	secret, uri, err := newTOTPSecret(h.cfg.TOTPIssuer, target.Email)
	if err != nil {
		web.ErrorFrom(w, r, web.Internal(err))
		return
	}
	sealed, err := sealSecret(h.cfg.TOTPKey, secret)
	if err != nil {
		web.ErrorFrom(w, r, web.Internal(err))
		return
	}
	token, err := newToken()
	if err != nil {
		web.ErrorFrom(w, r, web.Internal(err))
		return
	}
	expires := time.Now().Add(h.cfg.EnrolmentTTL).UTC()
	if err := h.store.ReissueEnrolment(r.Context(), actor, id, sealed, web.HashToken(token), expires); err != nil {
		web.ErrorFrom(w, r, notFoundOr(err, "Platform admin"))
		return
	}
	web.JSON(w, http.StatusOK, map[string]any{
		"enrolment": Enrolment{Token: token, ExpiresAt: expires, OtpauthURI: uri},
	})
}

func lastOwnerOr(err error, resource string) error {
	if errors.Is(err, ErrLastOwner) {
		return web.Conflict("The last owner cannot be demoted or disabled.",
			map[string]any{"issue": "last_owner"})
	}
	return notFoundOr(err, resource)
}

// ---------------------------------------------------------------------------
// Impersonation
// ---------------------------------------------------------------------------

// impersonateInput has NO `writable` field, deliberately. Support is read-only,
// always; escalation is a separate Owner-only call with its own reason and its
// own audit entry (SU-41a). web.Decode's DisallowUnknownFields means a body that
// sends "writable" is a 400, not a silently ignored field.
type impersonateInput struct {
	Reason string `json:"reason" validate:"required,min=3,max=500"`
}

// StartImpersonation opens a READ-ONLY session, capped at 60 minutes by both Go
// and a database CHECK. Owner and Support alike: this is the primary support
// workflow.
func (h *Handler) StartImpersonation(w http.ResponseWriter, r *http.Request) {
	actor := mustActor(r.Context())
	orgID, err := pathUUID(r, "id")
	if err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	var in impersonateInput
	if err := web.Decode(r, &in); err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	org, err := h.store.OrgOverview(r.Context(), orgID)
	if err != nil {
		web.ErrorFrom(w, r, notFoundOr(err, "Organization"))
		return
	}
	if org.DeletedAt != nil {
		web.ErrorFrom(w, r, web.Conflict("This organization is deleted.",
			map[string]any{"issue": "org_deleted"}))
		return
	}

	imp, err := h.store.StartImpersonation(r.Context(), actor, orgID,
		strings.TrimSpace(in.Reason), MaxImpersonation)
	if err != nil {
		if errors.Is(err, ErrImpersonationActive) {
			live, lookupErr := h.store.LiveImpersonation(r.Context(), actor.AdminID)
			details := map[string]any{"issue": "impersonation_active"}
			if lookupErr == nil {
				details["id"] = live.ID
			}
			web.ErrorFrom(w, r, web.Conflict("You already have a live support session.", details))
			return
		}
		web.ErrorFrom(w, r, err)
		return
	}
	imp.OrgName = org.Name
	web.JSON(w, http.StatusCreated, impersonationDTO(imp))
}

type escalateInput struct {
	Reason string `json:"reason" validate:"required,min=3,max=500"`
}

// EscalateImpersonation turns a read-only session writable. OWNER ONLY, and
// audited independently of the start (IMP-T08, IMP-T10).
//
// A writable session still carries the governance deny-list: members,
// invitations, organization settings, plan and session revocation are refused
// regardless of role and regardless of writability (web.Tenant, SU-41b). Those
// are the levers by which a support session could lock the real owner out.
func (h *Handler) EscalateImpersonation(w http.ResponseWriter, r *http.Request) {
	actor := mustActor(r.Context())
	var in escalateInput
	if err := web.Decode(r, &in); err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	imp, err := h.store.EscalateImpersonation(r.Context(), actor, strings.TrimSpace(in.Reason))
	switch {
	case errors.Is(err, ErrAlreadyWritable):
		web.ErrorFrom(w, r, web.Conflict("This session is already writable.",
			map[string]any{"issue": "already_writable"}))
		return
	case errors.Is(err, ErrNoImpersonation):
		web.ErrorFrom(w, r, web.NotFound("Support session"))
		return
	case err != nil:
		web.ErrorFrom(w, r, err)
		return
	}
	web.JSON(w, http.StatusOK, map[string]any{"id": imp.ID, "writable": imp.Writable})
}

// EndImpersonation closes the caller's session. Tenant access stops on the next
// request, because the resolver re-reads the row every time (IMP-T09).
func (h *Handler) EndImpersonation(w http.ResponseWriter, r *http.Request) {
	actor := mustActor(r.Context())
	if err := h.store.EndImpersonation(r.Context(), actor); err != nil {
		if errors.Is(err, ErrNoImpersonation) {
			web.ErrorFrom(w, r, web.NotFound("Support session"))
			return
		}
		web.ErrorFrom(w, r, err)
		return
	}
	web.NoContent(w)
}

// ListImpersonations is one organization's history.
func (h *Handler) ListImpersonations(w http.ResponseWriter, r *http.Request) {
	orgID, err := pathUUID(r, "id")
	if err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	page, err := web.ParsePage(r)
	if err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	rows, total, err := h.store.ListImpersonations(r.Context(), orgID, page.Page, page.Limit)
	if err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	web.Page(w, rows, web.NewMeta(page, total))
}

// ---------------------------------------------------------------------------
// Audit search — READ ONLY. There is no write, update or delete route, and no
// route accepts an id for mutation (AUD-T03).
// ---------------------------------------------------------------------------

func (h *Handler) SearchAudit(w http.ResponseWriter, r *http.Request) {
	page, err := web.ParsePage(r)
	if err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	q := r.URL.Query()
	f := AuditFilter{Page: page.Page, Limit: page.Limit, Action: strings.TrimSpace(q.Get("action"))}

	if v := q.Get("admin_id"); v != "" {
		id, err := uuid.Parse(v)
		if err != nil {
			web.ErrorFrom(w, r, web.Validation("Invalid filter.",
				web.FieldIssue{Field: "admin_id", Issue: "invalid_uuid"}))
			return
		}
		f.AdminID = &id
	}
	if v := q.Get("organization_id"); v != "" {
		id, err := uuid.Parse(v)
		if err != nil {
			web.ErrorFrom(w, r, web.Validation("Invalid filter.",
				web.FieldIssue{Field: "organization_id", Issue: "invalid_uuid"}))
			return
		}
		f.OrgID = &id
	}
	if f.From, err = parseTime(q.Get("from"), "from"); err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	if f.To, err = parseTime(q.Get("to"), "to"); err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	if f.From != nil && f.To != nil && f.From.After(*f.To) {
		web.ErrorFrom(w, r, web.Validation("Invalid range.",
			web.FieldIssue{Field: "from", Issue: "unsupported_value"}))
		return
	}

	rows, total, err := h.store.SearchAudit(r.Context(), f)
	if err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	web.Page(w, rows, web.NewMeta(page, total))
}

func parseTime(raw, field string) (*time.Time, error) {
	if raw == "" {
		return nil, nil
	}
	t, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		return nil, web.Validation("Invalid timestamp.",
			web.FieldIssue{Field: field, Issue: "unsupported_value"})
	}
	return &t, nil
}
