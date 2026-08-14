package platform

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/escape/e-commerce-api/activity"
	"github.com/escape/e-commerce-api/billing"
	"github.com/escape/e-commerce-api/db"
	"github.com/escape/e-commerce-api/feature"
	"github.com/escape/e-commerce-api/plan"
	"github.com/escape/e-commerce-api/web"
)

// MinReason is the floor on every reason field. It matches the database CHECK
// on impersonation_sessions.reason, so Go rejects with a clean 400 what the
// database would reject with a 23514.
const MinReason = 3

// MaxReason matches billing.MaxAssignmentReason and the database CHECKs.
const MaxReason = 500

// ---------------------------------------------------------------------------
// Overview and list
// ---------------------------------------------------------------------------

// Overview renders the single-row aggregate. COUNTS ONLY — adding a field here
// means adding a column to a reviewed view, which is the friction that keeps the
// cross-tenant surface small.
func (h *Handler) Overview(w http.ResponseWriter, r *http.Request) {
	totals, err := h.store.Totals(r.Context())
	if err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	web.JSON(w, http.StatusOK, totals)
}

// ListOrgs pages platform_org_overview.
//
// There is deliberately NO catalogue search here and none may be added
// (PLAT-T12): ?q= matches name, slug or MEMBER EMAIL, and the email half runs
// inside platform_org_search, which returns organization ids only. No product,
// category or user row crosses a tenant boundary anywhere on this route.
func (h *Handler) ListOrgs(w http.ResponseWriter, r *http.Request) {
	page, err := web.ParsePage(r)
	if err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	q := r.URL.Query()
	f := OrgFilter{Page: page.Page, Limit: page.Limit}

	f.Query = strings.TrimSpace(q.Get("q"))
	if len(f.Query) > MaxSearchQuery {
		web.ErrorFrom(w, r, web.Validation("Search is too long.",
			web.FieldIssue{Field: "q", Issue: "too_long"}))
		return
	}
	if v := q.Get("plan"); v != "" {
		if !validEnum(v, planCodes()) {
			web.ErrorFrom(w, r, web.Validation("Unknown plan.",
				web.FieldIssue{Field: "plan", Issue: "unsupported_value"}))
			return
		}
		f.Plan = v
	}
	if v := q.Get("status"); v != "" {
		if !validEnum(v, subscriptionStatuses) {
			web.ErrorFrom(w, r, web.Validation("Unknown status.",
				web.FieldIssue{Field: "status", Issue: "unsupported_value"}))
			return
		}
		f.Status = v
	}
	if v := q.Get("suspended"); v != "" {
		switch v {
		case "true":
			t := true
			f.Suspended = &t
		case "false":
			t := false
			f.Suspended = &t
		default:
			web.ErrorFrom(w, r, web.Validation("Unknown value.",
				web.FieldIssue{Field: "suspended", Issue: "unsupported_value"}))
			return
		}
	}

	rows, total, err := h.store.ListOrgs(r.Context(), f)
	if err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	web.Page(w, rows, web.NewMeta(page, total))
}

// planCodes is the closed ?plan= set, taken from the embedded plans.json rather
// than hardcoded — never hardcode a plan code or a limit.
func planCodes() []string {
	all := plan.All()
	out := make([]string, 0, len(all))
	for _, p := range all {
		out = append(out, string(p.ID))
	}
	return out
}

// orgMember is one row of the members block on the detail screen.
type orgMember struct {
	UserID     uuid.UUID `json:"user_id"`
	Email      string    `json:"email"`
	FullName   string    `json:"full_name"`
	Role       string    `json:"role"`
	LastUsedAt time.Time `json:"last_used_at"`
}

type orgActivity struct {
	ID                  uuid.UUID `json:"id"`
	EntityType          string    `json:"entity_type"`
	Action              string    `json:"action"`
	UserEmail           *string   `json:"user_email"`
	ImpersonatedByEmail *string   `json:"impersonated_by_email"`
	CreatedAt           time.Time `json:"created_at"`
}

type usageEntry struct {
	Resource string `json:"resource"`
	Used     int    `json:"used"`
	Limit    *int   `json:"limit"`
}

// GetOrg is the org detail screen.
//
// counts and plan come from the aggregate view on the PLATFORM pool. members,
// usage and recent activity are a SINGLE-ORG TENANT READ:
// db.WithTenantTxAs(ctx, tenantPool, orgID, uuid.Nil, ...) on the app_rw pool —
// the ordinary RLS path, scoped to exactly one organization, with no bypass
// anywhere.
//
// The read is itself audited (org.view) because it exposes member email
// addresses. It is not gated behind an impersonation session: SU-10 requires
// support to find an organization BY member email, so requiring impersonation
// first would break the primary entry point.
func (h *Handler) GetOrg(w http.ResponseWriter, r *http.Request) {
	actor := mustActor(r.Context())
	orgID, err := pathUUID(r, "id")
	if err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	overview, err := h.store.OrgOverview(r.Context(), orgID)
	if err != nil {
		web.ErrorFrom(w, r, notFoundOr(err, "Organization"))
		return
	}

	type detail struct {
		Members  []orgMember
		Usage    []usageEntry
		Activity []orgActivity
	}
	d, err := db.WithTenantTxAs(r.Context(), h.store.TenantPool(), orgID, uuid.Nil,
		func(tx pgx.Tx) (detail, error) {
			var out detail
			rows, err := tx.Query(r.Context(), `
				select m.user_id, u.email::text, u.full_name, m.role::text, m.last_used_at
				  from memberships m join users u on u.id = m.user_id
				 order by m.last_used_at desc`)
			if err != nil {
				return out, err
			}
			for rows.Next() {
				var m orgMember
				if err := rows.Scan(&m.UserID, &m.Email, &m.FullName, &m.Role, &m.LastUsedAt); err != nil {
					rows.Close()
					return out, err
				}
				out.Members = append(out.Members, m)
			}
			rows.Close()
			if err := rows.Err(); err != nil {
				return out, err
			}

			// plan.Usage is the single authority for every quota number
			// (ADR 0024) — read in-transaction and uncached.
			usage, err := plan.Usage(r.Context(), tx)
			if err != nil {
				return out, err
			}
			for _, res := range []plan.Resource{plan.ResourceProducts, plan.ResourceCategories, plan.ResourceUsers} {
				e := usage[res]
				out.Usage = append(out.Usage, usageEntry{Resource: string(res), Used: e.Used, Limit: e.Limit})
			}

			arows, err := tx.Query(r.Context(), `
				select a.id, a.entity_type::text, a.action::text,
				       (select u.email::text from users u where u.id = a.user_id),
				       a.impersonated_by_email::text, a.created_at
				  from activity_logs a
				 order by a.created_at desc
				 limit 20`)
			if err != nil {
				return out, err
			}
			defer arows.Close()
			for arows.Next() {
				var e orgActivity
				if err := arows.Scan(&e.ID, &e.EntityType, &e.Action, &e.UserEmail,
					&e.ImpersonatedByEmail, &e.CreatedAt); err != nil {
					return out, err
				}
				out.Activity = append(out.Activity, e)
			}
			return out, arows.Err()
		})
	if err != nil {
		web.ErrorFrom(w, r, err)
		return
	}

	h.auditQuiet(r, AuditEntry{
		AdminID: &actor.AdminID, Email: actor.Email, Action: ActionOrgView,
		TargetTyp: "organization", TargetID: &orgID, OrgID: &orgID, IP: actor.IP,
	})

	if d.Members == nil {
		d.Members = []orgMember{}
	}
	if d.Activity == nil {
		d.Activity = []orgActivity{}
	}
	web.JSON(w, http.StatusOK, map[string]any{
		"id": overview.ID, "name": overview.Name, "slug": overview.Slug,
		"logo_url": overview.LogoURL, "created_at": overview.CreatedAt,
		"suspended_at": overview.SuspendedAt, "suspended_reason": overview.SuspendedReason,
		"deleted_at": overview.DeletedAt, "purge_after": overview.PurgeAfter,
		"plan": overview.Plan, "plan_status": overview.Status, "plan_provider": overview.Provider,
		"counts": map[string]int{
			"members": overview.MemberCount, "products": overview.ProductCount,
			"categories": overview.CategoryCount,
		},
		"usage":           d.Usage,
		"members":         d.Members,
		"recent_activity": d.Activity,
	})
}

// ---------------------------------------------------------------------------
// Lifecycle
// ---------------------------------------------------------------------------

type reasonInput struct {
	Reason string `json:"reason" validate:"required,min=3,max=500"`
}

// Suspend blocks every WRITE for the organization while leaving reads working.
// Enforcement is the transaction-level guard in db, not a check in each handler.
func (h *Handler) Suspend(w http.ResponseWriter, r *http.Request) {
	h.lifecycle(w, r, ActionOrgSuspend, func(cur OrgRow, reason string) (Lifecycle, error) {
		if cur.SuspendedAt != nil {
			return Lifecycle{}, web.Conflict("This organization is already suspended.",
				map[string]any{"issue": "already_suspended"})
		}
		now := time.Now().UTC()
		return Lifecycle{
			SuspendedAt: &now, SuspendedReason: &reason,
			DeletedAt: cur.DeletedAt, PurgeAfter: cur.PurgeAfter,
		}, nil
	})
}

// Unsuspend restores full function immediately: the next transaction is no
// longer opened READ ONLY.
func (h *Handler) Unsuspend(w http.ResponseWriter, r *http.Request) {
	h.lifecycle(w, r, ActionOrgUnsuspend, func(cur OrgRow, reason string) (Lifecycle, error) {
		if cur.SuspendedAt == nil {
			return Lifecycle{}, web.Conflict("This organization is not suspended.",
				map[string]any{"issue": "not_suspended"})
		}
		return Lifecycle{DeletedAt: cur.DeletedAt, PurgeAfter: cur.PurgeAfter}, nil
	})
}

// DeleteOrg is a SOFT delete with a 30-day retention window. The purge itself is
// an operator task, not a background job.
func (h *Handler) DeleteOrg(w http.ResponseWriter, r *http.Request) {
	h.lifecycle(w, r, ActionOrgDelete, func(cur OrgRow, reason string) (Lifecycle, error) {
		if cur.DeletedAt != nil {
			return Lifecycle{}, web.Conflict("This organization is already deleted.",
				map[string]any{"issue": "already_deleted"})
		}
		now := time.Now().UTC()
		purge := now.Add(DeletionRetention)
		return Lifecycle{
			SuspendedAt: cur.SuspendedAt, SuspendedReason: cur.SuspendedReason,
			DeletedAt: &now, PurgeAfter: &purge,
		}, nil
	})
}

func (h *Handler) lifecycle(w http.ResponseWriter, r *http.Request, action string,
	next func(OrgRow, string) (Lifecycle, error)) {

	actor := mustActor(r.Context())
	orgID, err := pathUUID(r, "id")
	if err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	var in reasonInput
	if err := web.Decode(r, &in); err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	reason := strings.TrimSpace(in.Reason)

	cur, err := h.store.OrgOverview(r.Context(), orgID)
	if err != nil {
		web.ErrorFrom(w, r, notFoundOr(err, "Organization"))
		return
	}
	lc, err := next(cur, reason)
	if err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	out, err := h.store.SetLifecycle(r.Context(), actor, orgID, lc, action, reason)
	if err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	web.JSON(w, http.StatusOK, map[string]any{
		"id": out.ID, "suspended_at": out.SuspendedAt,
		"suspended_reason": out.SuspendedReason,
		"deleted_at":       out.DeletedAt, "purge_after": out.PurgeAfter,
	})
}

// ---------------------------------------------------------------------------
// Plan assignment
// ---------------------------------------------------------------------------

// planInput deliberately has NO expires_at field. It does not exist in 0007,
// nothing acts on it, and web.Decode's DisallowUnknownFields therefore rejects
// it with a 400 rather than accepting and dropping it.
type planInput struct {
	Plan   string `json:"plan"   validate:"required"`
	Reason string `json:"reason" validate:"required,min=3,max=500"`
}

// AssignPlan goes through the billing port. A DOWNGRADE BELOW CURRENT USAGE
// SUCCEEDS WITH A WARNING (PLAT-T10): nothing is deleted, nothing is hidden, and
// creation stays blocked by the existing 402 until usage is back under the
// limit. Warnings come from plan.Usage inside the assignment's own transaction.
func (h *Handler) AssignPlan(w http.ResponseWriter, r *http.Request) {
	actor := mustActor(r.Context())
	orgID, err := pathUUID(r, "id")
	if err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	var in planInput
	if err := web.Decode(r, &in); err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	// Validated against the EMBEDDED plans.json, never a hardcoded list.
	if !validEnum(in.Plan, planCodes()) {
		web.ErrorFrom(w, r, web.Validation("That plan does not exist.",
			web.FieldIssue{Field: "plan", Issue: "unsupported_value"}))
		return
	}
	if h.billing == nil {
		web.ErrorFrom(w, r, web.Unavailable())
		return
	}
	if _, err := h.store.OrgOverview(r.Context(), orgID); err != nil {
		web.ErrorFrom(w, r, notFoundOr(err, "Organization"))
		return
	}
	reason := strings.TrimSpace(in.Reason)

	var res billing.SetPlanResult
	err = h.store.act(r.Context(), AuditEntry{
		AdminID: &actor.AdminID, Email: actor.Email, Action: ActionPlanAssign,
		TargetTyp: "organization", TargetID: &orgID, OrgID: &orgID,
		Reason: reason, IP: actor.IP,
	}, func(ctx context.Context) (any, any, error) {
		out, err := h.billing.SetPlan(ctx, billing.OrgRef{ID: orgID}, plan.Code(in.Plan),
			billing.Assignment{AdminID: actor.AdminID, Reason: reason})
		if err != nil {
			return nil, nil, err
		}
		res = out
		return out.Before, out.After, nil
	})
	if err != nil {
		if errors.Is(err, billing.ErrOrgNotFound) {
			web.ErrorFrom(w, r, web.NotFound("Organization"))
			return
		}
		web.ErrorFrom(w, r, err)
		return
	}
	if res.Warnings == nil {
		res.Warnings = []billing.Warning{}
	}
	web.JSON(w, http.StatusOK, map[string]any{
		"plan": res.After.Plan, "status": res.After.Status, "provider": res.After.Provider,
		"assigned_by": actor.Email, "assigned_at": res.AssignedAt,
		"warnings": res.Warnings,
	})
}

// ---------------------------------------------------------------------------
// Feature flags — a thin proxy. This feature owns NO flag storage and NO
// resolution logic; it owns the route, the role check, the reason requirement
// and the audit entry.
// ---------------------------------------------------------------------------

// ListFeatures delegates to the feature package's admin API, which opens the
// single-org tenant transaction itself.
func (h *Handler) ListFeatures(w http.ResponseWriter, r *http.Request) {
	orgID, err := pathUUID(r, "id")
	if err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	if _, err := h.store.OrgOverview(r.Context(), orgID); err != nil {
		web.ErrorFrom(w, r, notFoundOr(err, "Organization"))
		return
	}
	states, err := feature.ListForOrg(r.Context(), h.store.TenantPool(), orgID)
	if err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	web.Collection(w, states)
}

type toggleInput struct {
	Enabled *bool  `json:"enabled" validate:"required"`
	Reason  string `json:"reason"  validate:"required,min=3,max=500"`
}

// ToggleFeature sets one flag for one organization.
//
// An unknown key is a 404, not a 400: the key set is a path segment, not user
// input we echo. There is NO force flag and none may be added.
func (h *Handler) ToggleFeature(w http.ResponseWriter, r *http.Request) {
	actor := mustActor(r.Context())
	orgID, err := pathUUID(r, "id")
	if err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	key, err := feature.ParseKey(chi.URLParam(r, "key"))
	if err != nil {
		web.ErrorFrom(w, r, web.NotFound("Module"))
		return
	}
	var in toggleInput
	if err := web.Decode(r, &in); err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	if _, err := h.store.OrgOverview(r.Context(), orgID); err != nil {
		web.ErrorFrom(w, r, notFoundOr(err, "Organization"))
		return
	}
	reason := strings.TrimSpace(in.Reason)

	var change feature.Change
	err = h.store.act(r.Context(), AuditEntry{
		AdminID: &actor.AdminID, Email: actor.Email, Action: ActionFeatureToggle,
		TargetTyp: "organization", TargetID: &orgID, OrgID: &orgID,
		Reason: reason, IP: actor.IP,
	}, func(ctx context.Context) (any, any, error) {
		ch, err := h.setFeature(ctx, actor, orgID, key, *in.Enabled)
		if err != nil {
			return nil, nil, err
		}
		change = ch
		return ch.Before, ch.After, nil
	})
	if err != nil {
		web.ErrorFrom(w, r, featureError(err))
		return
	}
	web.JSON(w, http.StatusOK, change.After)
}

// setFeature is the one write path: ONE tenant transaction per organization,
// opened for the target org, with the flag write and the tenant's own
// activity_logs entry inside it (FEAT-T10). Never a WHERE organization_id =
// ANY($1) sweep, which would write outside a tenant scope.
func (h *Handler) setFeature(ctx context.Context, actor Actor, orgID uuid.UUID,
	key feature.Key, enabled bool) (feature.Change, error) {

	// Attribution for the tenant's own log. activity.Record reads it from the
	// context, so it cannot be omitted by a caller or a request field.
	ctx = db.WithGuards(ctx, db.Guards{
		Impersonation: &db.ImpersonationRef{AdminID: actor.AdminID, Email: actor.Email},
	})
	return db.WithTenantTxAs(ctx, h.store.TenantPool(), orgID, uuid.Nil,
		func(tx pgx.Tx) (feature.Change, error) {
			ch, err := feature.SetForOrg(ctx, tx, orgID, key, enabled, actor.AdminID)
			if err != nil {
				return feature.Change{}, err
			}
			diff := activity.Diff{string(key): activity.Change{
				Old: ch.Before.Enabled, New: ch.After.Enabled,
			}}
			return ch, activity.Record(ctx, tx, activity.EntityOrganization, orgID,
				activity.ActionUpdated, diff)
		})
}

// featureError maps the feature package's typed sentinels onto HTTP. The mapping
// lives here because feature sits BELOW web and cannot construct a *web.APIError.
func featureError(err error) error {
	var inUse *feature.InUseError
	if errors.As(err, &inUse) {
		return web.FeatureInUse(inUse.Reason, string(inUse.Key), inUse.Count)
	}
	if errors.Is(err, feature.ErrUnknownKey) {
		return web.NotFound("Module")
	}
	return err
}

type bulkInput struct {
	OrganizationIDs []uuid.UUID `json:"organization_ids" validate:"required,min=1"`
	Enabled         *bool       `json:"enabled"          validate:"required"`
	Reason          string      `json:"reason"           validate:"required,min=3,max=500"`
}

// MaxBulkOrgs caps a bulk toggle. It is a DoS bound, not a policy.
const MaxBulkOrgs = 200

type bulkError struct {
	OrganizationID uuid.UUID `json:"organization_id"`
	Code           string    `json:"code"`
	Message        string    `json:"message"`
}

// BulkFeature toggles one module across many organizations.
//
// It is NOT transactional across organizations, deliberately: each org is its
// own tenant transaction and its own audit entry, plus one summary entry. A
// sweep would have to write outside any tenant scope.
func (h *Handler) BulkFeature(w http.ResponseWriter, r *http.Request) {
	actor := mustActor(r.Context())
	key, err := feature.ParseKey(chi.URLParam(r, "key"))
	if err != nil {
		web.ErrorFrom(w, r, web.NotFound("Module"))
		return
	}
	var in bulkInput
	if err := web.Decode(r, &in); err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	if len(in.OrganizationIDs) > MaxBulkOrgs {
		web.ErrorFrom(w, r, web.Validation("Too many organizations in one call.",
			web.FieldIssue{Field: "organization_ids", Issue: "too_many"}))
		return
	}
	reason := strings.TrimSpace(in.Reason)

	succeeded := 0
	failures := []bulkError{}
	for _, orgID := range in.OrganizationIDs {
		orgID := orgID
		err := h.store.act(r.Context(), AuditEntry{
			AdminID: &actor.AdminID, Email: actor.Email, Action: ActionFeatureToggle,
			TargetTyp: "organization", TargetID: &orgID, OrgID: &orgID,
			Reason: reason, IP: actor.IP,
		}, func(ctx context.Context) (any, any, error) {
			if _, err := h.store.OrgOverview(ctx, orgID); err != nil {
				return nil, nil, notFoundOr(err, "Organization")
			}
			ch, err := h.setFeature(ctx, actor, orgID, key, *in.Enabled)
			if err != nil {
				return nil, nil, err
			}
			return ch.Before, ch.After, nil
		})
		if err == nil {
			succeeded++
			continue
		}
		mapped := featureError(err)
		code := string(web.CodeInternal)
		message := "Something went wrong."
		var apiErr *web.APIError
		if errors.As(mapped, &apiErr) {
			code = string(apiErr.Code)
			message = apiErr.Message
		}
		failures = append(failures, bulkError{OrganizationID: orgID, Code: code, Message: message})
	}

	// One summary entry on top of the per-organization ones, so the shape of the
	// operation is visible without reconstructing it from N rows.
	h.auditQuiet(r, AuditEntry{
		AdminID: &actor.AdminID, Email: actor.Email, Action: ActionFeatureBulk,
		TargetTyp: "feature", Reason: reason, IP: actor.IP,
		After: map[string]any{
			"feature": string(key), "enabled": *in.Enabled,
			"requested": len(in.OrganizationIDs), "succeeded": succeeded,
			"failed": len(failures),
		},
	})

	web.JSON(w, http.StatusOK, map[string]any{
		"succeeded": succeeded, "failed": len(failures), "errors": failures,
	})
}

// ---------------------------------------------------------------------------
// shared helpers
// ---------------------------------------------------------------------------

func pathUUID(r *http.Request, name string) (uuid.UUID, error) {
	id, err := uuid.Parse(chi.URLParam(r, name))
	if err != nil {
		// An unparseable id is indistinguishable from an unknown one: a 400 here
		// would be a free oracle for the id format.
		return uuid.Nil, web.NotFound("Resource")
	}
	return id, nil
}

// notFoundOr renders pgx.ErrNoRows as a 404 with the SAME message an unknown id
// gets, so a purged organization and a nonexistent one are indistinguishable.
func notFoundOr(err error, resource string) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return web.NotFound(resource)
	}
	return err
}
