// Package org owns the organization profile, its members and its invitations.
//
// Two layers, per the foundation contract: handler.go speaks HTTP and never
// writes SQL; store.go writes SQL and never touches an http.ResponseWriter.
//
// It adds NO migration and NO SECURITY DEFINER function. memberships,
// invitations, both enums and accept_invitation all shipped in 0001. The one
// operation that is genuinely cross-tenant — reading an invitation's own
// organization before the holder is a member of it — is served by re-entering
// under that organization with db.WithTenantTxAs once possession of the token
// is proven, which is the same authorisation a definer function would have
// performed but transaction-local and RLS-enforced for everything else.
package org

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/escape/e-commerce-api/activity"
	"github.com/escape/e-commerce-api/db"
	"github.com/escape/e-commerce-api/plan"
	"github.com/escape/e-commerce-api/web"
)

// InvitationTTL is how long an invitation link stays usable (TEAM-T02).
const InvitationTTL = 7 * 24 * time.Hour

// init teaches plan that a seat is a member OR a live invitation.
//
// Without this the plan-limit signal lands on the wrong person: an admin on
// Starter with three members could send twenty invitations and every one of
// them would 402 at accept time, in the invitee's browser, where nobody can
// upgrade anything. Counting pending invitations moves the 402 to the moment
// the admin clicks Send.
//
// It is also self-maintaining and needs no cron: revoking deletes the row, and
// a lapsed invitation drops out of the count on its own because of the
// expires_at predicate.
//
// Consequence, stated here because it is easy to miss elsewhere:
// plan.Usage()["users"] is now a SEAT count, not a headcount.
func init() {
	plan.RegisterCount(plan.ResourceUsers, "memberships", `
		select (select count(*) from memberships)
		     + (select count(*) from invitations
		         where status = 'pending' and expires_at > now())`)
}

// ---------------------------------------------------------------------------
// Wire shapes
// ---------------------------------------------------------------------------

// Seats is the seat block of the organization resource. Limit nil = unlimited.
type Seats struct {
	Used  int    `json:"used"`
	Limit *int   `json:"limit"`
	Plan  string `json:"plan"`
}

// Organization is GET/PATCH /organization.
type Organization struct {
	ID                     uuid.UUID `json:"id"`
	Name                   string    `json:"name"`
	Slug                   string    `json:"slug"`
	LogoURL                *string   `json:"logo_url"`
	CreatedAt              time.Time `json:"created_at"`
	MemberCount            int       `json:"member_count"`
	PendingInvitationCount int       `json:"pending_invitation_count"`
	Seats                  Seats     `json:"seats"`
}

// Member is one row of GET /members.
type Member struct {
	ID           uuid.UUID  `json:"id"` // membership id — the {id} in the routes
	UserID       uuid.UUID  `json:"user_id"`
	Email        string     `json:"email"`
	FullName     string     `json:"full_name"`
	AvatarURL    *string    `json:"avatar_url"`
	Role         web.Role   `json:"role"`
	JoinedAt     time.Time  `json:"joined_at"`
	LastActiveAt *time.Time `json:"last_active_at"`
	IsYou        bool       `json:"is_you"`
}

// InvitedBy is the inviter stub embedded in an invitation.
type InvitedBy struct {
	ID       uuid.UUID `json:"id"`
	FullName string    `json:"full_name"`
}

// Invitation is one row of GET /invitations. status is DERIVED: the database
// still says 'pending' after expires_at, which is what gives Resend something
// to act on.
type Invitation struct {
	ID        uuid.UUID  `json:"id"`
	Email     string     `json:"email"`
	Role      web.Role   `json:"role"`
	Status    string     `json:"status"` // "pending" | "expired"
	ExpiresAt time.Time  `json:"expires_at"`
	CreatedAt time.Time  `json:"created_at"`
	InvitedBy *InvitedBy `json:"invited_by"`
}

// OrgBrief is the unauthenticated slice of an organization the accept-invite
// screen renders. No id, no member list, no invitation id.
type OrgBrief struct {
	Name    string  `json:"name"`
	LogoURL *string `json:"logo_url"`
}

// InvitationPreview is the public lookup response.
type InvitationPreview struct {
	Organization OrgBrief  `json:"organization"`
	Role         web.Role  `json:"role"`
	Email        string    `json:"email"`
	ExpiresAt    time.Time `json:"expires_at"`
	InvitedBy    string    `json:"invited_by"`
}

// AcceptedOrg is the session-shaped organization returned by accept.
type AcceptedOrg struct {
	ID      uuid.UUID `json:"id"`
	Name    string    `json:"name"`
	Slug    string    `json:"slug"`
	LogoURL *string   `json:"logo_url"`
}

// AcceptResult is POST /invitations/accept.
type AcceptResult struct {
	Organization AcceptedOrg `json:"organization"`
	Role         web.Role    `json:"role"`
}

// PendingInvite is the definer function's bounded result.
type PendingInvite struct {
	ID    uuid.UUID
	OrgID uuid.UUID
	Role  web.Role
	Email string
}

// RemovalResult is what the handler needs for its two post-commit side
// effects. The user id comes from DELETE ... RETURNING, never from the request.
type RemovalResult struct {
	MembershipID uuid.UUID
	UserID       uuid.UUID
	Epoch        int
}

// ---------------------------------------------------------------------------
// Ready-made business errors
// ---------------------------------------------------------------------------

// ErrInvalidToken is the single indistinguishable answer for an unknown,
// revoked, expired, already-accepted or empty invitation token (TEAM-T02).
func ErrInvalidToken() *web.APIError {
	return web.Validation("That invitation link is no longer valid.",
		web.FieldIssue{Field: "token", Issue: "invalid_or_expired"})
}

func errLastAdmin(field string) *web.APIError {
	return web.Conflict("An organization must always have at least one admin.",
		[]web.FieldIssue{{Field: field, Issue: "last_admin"}})
}

func errCannotRemoveSelf() *web.APIError {
	return web.Conflict("You can't remove yourself from the organization.",
		[]web.FieldIssue{{Field: "id", Issue: "cannot_remove_self"}})
}

func errAlreadyMember() *web.APIError {
	return web.Conflict("That person is already a member of your organization.",
		[]web.FieldIssue{{Field: "email", Issue: "already_member"}})
}

func errInvitationExists() *web.APIError {
	return web.Conflict("There is already a pending invitation for that address.",
		[]web.FieldIssue{{Field: "email", Issue: "already_exists"}})
}

// ---------------------------------------------------------------------------
// Store
// ---------------------------------------------------------------------------

// Store owns every SQL statement in this feature.
type Store struct {
	pool *pgxpool.Pool
}

// NewStore builds the store.
func NewStore(pool *pgxpool.Pool) *Store { return &Store{pool: pool} }

// classify maps the two lock failures the admin-set guard can produce to 503.
//
// web.ErrorFrom does not know about them, and a 500 would be a lie: "too much
// concurrent admin churn, retry in a moment" is exactly what 503 means, and the
// frontend's mutation hook already renders a working Retry for it.
//
//	55P03 lock_not_available (lock_timeout, a 5s app_rw session default)
//	40P01 deadlock_detected
func classify(err error) error {
	if err == nil {
		return nil
	}
	var apiErr *web.APIError
	if errors.As(err, &apiErr) {
		return err
	}
	if pg, ok := db.PgError(err); ok {
		switch pg.Code {
		case "55P03", "40P01":
			return web.Unavailable()
		}
	}
	return err
}

// ---------------------------------------------------------------------------
// Organization profile
// ---------------------------------------------------------------------------

const orgSelectSQL = `
select o.id, o.name, o.slug::text, o.logo_url, o.created_at,
       (select count(*) from memberships m where m.organization_id = o.id),
       (select count(*) from invitations i
         where i.organization_id = o.id and i.status = 'pending' and i.expires_at > now())
  from organizations o
 where o.id = (select app_current_org())`

func readOrganization(ctx context.Context, tx pgx.Tx) (Organization, error) {
	var out Organization
	err := tx.QueryRow(ctx, orgSelectSQL).Scan(&out.ID, &out.Name, &out.Slug,
		&out.LogoURL, &out.CreatedAt, &out.MemberCount, &out.PendingInvitationCount)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return out, web.NotFound("organization")
		}
		return out, err
	}
	usage, err := plan.Usage(ctx, tx)
	if err != nil {
		return out, err
	}
	current, err := plan.Current(ctx, tx)
	if err != nil {
		return out, err
	}
	entry := usage[plan.ResourceUsers]
	out.Seats = Seats{Used: entry.Used, Limit: entry.Limit, Plan: string(current.ID)}
	return out, nil
}

// GetOrganization is viewer-readable and carries no member emails.
func (s *Store) GetOrganization(ctx context.Context) (Organization, error) {
	out, err := db.WithTenantTx(ctx, s.pool, func(tx pgx.Tx) (Organization, error) {
		return readOrganization(ctx, tx)
	})
	return out, classify(err)
}

// OrgUpdate is a PATCH /organization payload after the handler has verified the
// bytes behind logo_storage_key and derived the URL. LogoURL is never taken
// from the client.
type OrgUpdate struct {
	Name    *string
	SetLogo bool
	LogoURL *string // nil with SetLogo true clears the logo
}

// UpdateOrganization writes name and/or logo_url and returns the fresh resource
// plus the PREVIOUS logo URL, so the handler can drop the replaced object after
// the transaction commits.
func (s *Store) UpdateOrganization(ctx context.Context, in OrgUpdate) (Organization, string, error) {
	type result struct {
		org     Organization
		oldLogo string
	}
	out, err := db.WithTenantTx(ctx, s.pool, func(tx pgx.Tx) (result, error) {
		var res result
		var oldName string
		var oldLogo *string
		err := tx.QueryRow(ctx, `
			select name, logo_url from organizations
			 where id = (select app_current_org()) for update`).Scan(&oldName, &oldLogo)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return res, web.NotFound("organization")
			}
			return res, err
		}
		if oldLogo != nil {
			res.oldLogo = *oldLogo
		}

		diff := activity.Diff{}
		if in.Name != nil && *in.Name != oldName {
			diff["name"] = activity.Change{Old: oldName, New: *in.Name}
		}
		if in.SetLogo && !sameLogo(oldLogo, in.LogoURL) {
			diff["logo_url"] = activity.Change{Old: oldLogo, New: in.LogoURL}
		}

		if _, err := tx.Exec(ctx, `
			update organizations
			   set name     = coalesce($1, name),
			       logo_url = case when $2::boolean then $3 else logo_url end
			 where id = (select app_current_org())`,
			in.Name, in.SetLogo, in.LogoURL); err != nil {
			return res, err
		}

		if len(diff) > 0 {
			org, err := readOrganization(ctx, tx)
			if err != nil {
				return res, err
			}
			if err := activity.Record(ctx, tx, activity.EntityOrganization, org.ID,
				activity.ActionUpdated, diff); err != nil {
				return res, err
			}
			res.org = org
			return res, nil
		}
		org, err := readOrganization(ctx, tx)
		if err != nil {
			return res, err
		}
		res.org = org
		res.oldLogo = "" // nothing changed, so nothing to clean up
		return res, nil
	})
	if err != nil {
		return Organization{}, "", classify(err)
	}
	// Only report a replaced object when the logo actually moved.
	if !in.SetLogo {
		return out.org, "", nil
	}
	if out.org.LogoURL != nil && *out.org.LogoURL == out.oldLogo {
		return out.org, "", nil
	}
	return out.org, out.oldLogo, nil
}

func sameLogo(a, b *string) bool {
	switch {
	case a == nil && b == nil:
		return true
	case a == nil || b == nil:
		return false
	default:
		return *a == *b
	}
}

// ---------------------------------------------------------------------------
// Members
// ---------------------------------------------------------------------------

const memberColumns = `
	m.id, m.user_id, u.email::text, u.full_name, u.avatar_url,
	m.role::text, m.created_at, m.last_used_at`

func scanMember(row pgx.Row, self uuid.UUID) (Member, error) {
	var m Member
	var role string
	err := row.Scan(&m.ID, &m.UserID, &m.Email, &m.FullName, &m.AvatarURL,
		&role, &m.JoinedAt, &m.LastActiveAt)
	if err != nil {
		return m, err
	}
	m.Role = web.Role(role)
	m.IsYou = m.UserID == self
	return m, nil
}

// ListMembers returns one page ordered admins-first then by name. member_role
// is a Postgres enum, so ORDER BY role already sorts in declaration order.
func (s *Store) ListMembers(ctx context.Context, p web.PageParams, self uuid.UUID) ([]Member, int, error) {
	type page struct {
		rows  []Member
		total int
	}
	out, err := db.WithTenantTx(ctx, s.pool, func(tx pgx.Tx) (page, error) {
		var res page
		if err := tx.QueryRow(ctx, `
			select count(*) from memberships
			 where organization_id = (select app_current_org())`).Scan(&res.total); err != nil {
			return res, err
		}
		rows, err := tx.Query(ctx, `
			select `+memberColumns+`
			  from memberships m
			  join users u on u.id = m.user_id
			 where m.organization_id = (select app_current_org())
			 order by m.role, u.full_name, m.id
			 limit $1 offset $2`, p.Limit, p.Offset())
		if err != nil {
			return res, err
		}
		defer rows.Close()
		for rows.Next() {
			m, err := scanMember(rows, self)
			if err != nil {
				return res, err
			}
			res.rows = append(res.rows, m)
		}
		return res, rows.Err()
	})
	if err != nil {
		return nil, 0, classify(err)
	}
	return out.rows, out.total, nil
}

// lockAdminSet is the last-admin guard, and it is a concurrency control rather
// than a check.
//
// Two admins demoting each other at the same instant each read a pre-image
// count of two under READ COMMITTED and each succeed, leaving an organization
// with zero admins and nobody who can fix it. No CHECK constraint can express
// the invariant because it spans rows.
//
// Taking this lock FIRST — before the target row is read — makes any two
// transactions that could jointly break the invariant contend on the same
// physical rows. READ COMMITTED then re-qualifies the predicate after the lock
// is granted (EvalPlanQual), so a row the winner just demoted no longer
// satisfies role='admin' and drops out of the loser's result: the loser counts
// one, not two, and answers 409. That is precisely why the lock is taken with
// the role='admin' predicate and not by primary key.
//
// ORDER BY id makes the lock order deterministic so two transactions locking
// the same set cannot deadlock on each other. lock_timeout (5s, an app_rw
// session default) bounds any pathological wait, and classify() turns the
// resulting 55P03 into a 503 with a Retry rather than a 500.
//
// The lock is taken unconditionally, even when the target is not an admin: the
// set is a handful of rows and serialising every admin-set mutation for an
// organization through one queue is easier to reason about than a conditional.
func lockAdminSet(ctx context.Context, tx pgx.Tx) (int, error) {
	rows, err := tx.Query(ctx, `
		select id from memberships
		 where organization_id = (select app_current_org())
		   and role = 'admin'
		 order by id
		   for update`)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			return 0, err
		}
		n++
	}
	return n, rows.Err()
}

// UpdateMemberRole changes one member's role, refusing to demote the last admin.
func (s *Store) UpdateMemberRole(ctx context.Context, id uuid.UUID, role web.Role, self uuid.UUID) (Member, error) {
	out, err := db.WithTenantTx(ctx, s.pool, func(tx pgx.Tx) (Member, error) {
		admins, err := lockAdminSet(ctx, tx)
		if err != nil {
			return Member{}, err
		}

		var targetRole string
		err = tx.QueryRow(ctx, `
			select role::text from memberships
			 where id = $1 and organization_id = (select app_current_org())`, id).Scan(&targetRole)
		if errors.Is(err, pgx.ErrNoRows) {
			return Member{}, web.NotFound("member")
		}
		if err != nil {
			return Member{}, err
		}

		if web.Role(targetRole) == web.RoleAdmin && role != web.RoleAdmin && admins <= 1 {
			return Member{}, errLastAdmin("role")
		}

		if web.Role(targetRole) != role {
			if _, err := tx.Exec(ctx, `
				update memberships set role = $2::member_role
				 where id = $1 and organization_id = (select app_current_org())`,
				id, string(role)); err != nil {
				return Member{}, err
			}
			if err := activity.Record(ctx, tx, activity.EntityMember, id,
				activity.ActionUpdated, activity.Diff{
					"role": activity.Change{Old: targetRole, New: string(role)},
				}); err != nil {
				return Member{}, err
			}
		}

		return scanMember(tx.QueryRow(ctx, `
			select `+memberColumns+`
			  from memberships m join users u on u.id = m.user_id
			 where m.id = $1 and m.organization_id = (select app_current_org())`, id), self)
	})
	return out, classify(err)
}

// RemoveMember deletes the membership and ends every session that user holds.
//
// All four statements run in ONE tenant transaction. refresh_tokens and users
// carry no RLS policy, so app.current_org being set is irrelevant to them; the
// foundation reserves db.WithTx for callers that have no tenant, not as a
// prohibition on writing unpoliced tables from a tenant transaction. What makes
// it safe is that the target user id comes from DELETE ... RETURNING and never
// from the request body: RLS already proved the row was in the caller's
// organization, so an admin cannot revoke sessions for a user they cannot see.
func (s *Store) RemoveMember(ctx context.Context, id uuid.UUID, self uuid.UUID) (RemovalResult, error) {
	out, err := db.WithTenantTx(ctx, s.pool, func(tx pgx.Tx) (RemovalResult, error) {
		var res RemovalResult
		admins, err := lockAdminSet(ctx, tx)
		if err != nil {
			return res, err
		}

		var targetRole string
		var targetUser uuid.UUID
		var targetEmail string
		err = tx.QueryRow(ctx, `
			select m.role::text, m.user_id, u.email::text
			  from memberships m join users u on u.id = m.user_id
			 where m.id = $1 and m.organization_id = (select app_current_org())`, id).
			Scan(&targetRole, &targetUser, &targetEmail)
		if errors.Is(err, pgx.ErrNoRows) {
			return res, web.NotFound("member")
		}
		if err != nil {
			return res, err
		}

		// Self-removal would revoke the caller's own session mid-request and
		// there is no "leave organization" flow in scope. Self-DEMOTION via
		// PATCH is the legitimate hand-over action and stays allowed.
		if targetUser == self {
			return res, errCannotRemoveSelf()
		}
		if web.Role(targetRole) == web.RoleAdmin && admins <= 1 {
			return res, errLastAdmin("id")
		}

		var deletedUser uuid.UUID
		if err := tx.QueryRow(ctx, `
			delete from memberships
			 where id = $1 and organization_id = (select app_current_org())
			returning user_id`, id).Scan(&deletedUser); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return res, web.NotFound("member")
			}
			return res, err
		}

		// Layer 3: no new access token can be minted.
		if _, err := tx.Exec(ctx, `
			update refresh_tokens set revoked_at = now()
			 where user_id = $1 and revoked_at is null`, deletedUser); err != nil {
			return res, err
		}
		// Layer 2: every live 15-minute access token stops verifying.
		var epoch int
		if err := tx.QueryRow(ctx, `
			update users set token_epoch = token_epoch + 1
			 where id = $1 returning token_epoch`, deletedUser).Scan(&epoch); err != nil {
			return res, err
		}

		if err := activity.Record(ctx, tx, activity.EntityMember, id,
			activity.ActionDeleted, activity.Diff{
				"email": activity.Change{Old: targetEmail, New: nil},
				"role":  activity.Change{Old: targetRole, New: nil},
			}); err != nil {
			return res, err
		}

		res = RemovalResult{MembershipID: id, UserID: deletedUser, Epoch: epoch}
		return res, nil
	})
	return out, classify(err)
}

// ---------------------------------------------------------------------------
// Invitations
// ---------------------------------------------------------------------------

const invitationColumns = `
	i.id, i.email::text, i.role::text, i.expires_at, i.created_at,
	i.invited_by, u.full_name`

func scanInvitation(row pgx.Row) (Invitation, error) {
	var inv Invitation
	var role string
	var inviterID *uuid.UUID
	var inviterName *string
	if err := row.Scan(&inv.ID, &inv.Email, &role, &inv.ExpiresAt, &inv.CreatedAt,
		&inviterID, &inviterName); err != nil {
		return inv, err
	}
	inv.Role = web.Role(role)
	inv.Status = "pending"
	if !inv.ExpiresAt.After(time.Now()) {
		inv.Status = "expired"
	}
	if inviterID != nil {
		name := ""
		if inviterName != nil {
			name = *inviterName
		}
		inv.InvitedBy = &InvitedBy{ID: *inviterID, FullName: name}
	}
	return inv, nil
}

// NewInvitation is the CreateInvitation input.
type NewInvitation struct {
	Email string
	Role  web.Role
}

// CreateInvitation inserts the invitation and returns the PLAINTEXT token as
// data. The token exists in plaintext exactly once more, in the email body: it
// is never logged, never in a response, never in an activity diff.
//
// The response is byte-identical whether or not an account exists for that
// address — there is no user_exists flag, no invitee name and no timing fork,
// because the row is inserted and the mail queued either way.
func (s *Store) CreateInvitation(ctx context.Context, in NewInvitation, callerEmail string) (Invitation, string, error) {
	email := strings.ToLower(strings.TrimSpace(in.Email))
	if email == "" || len(email) > 254 {
		return Invitation{}, "", web.Validation("Enter a valid email address.",
			web.FieldIssue{Field: "email", Issue: "invalid_email"})
	}
	if strings.EqualFold(email, strings.TrimSpace(callerEmail)) {
		return Invitation{}, "", errAlreadyMember()
	}

	token, err := web.NewOpaqueToken()
	if err != nil {
		return Invitation{}, "", web.Internal(err)
	}

	inv, err := db.WithTenantTx(ctx, s.pool, func(tx pgx.Tx) (Invitation, error) {
		// Constrained to THIS organization's memberships, so joining the
		// non-RLS users table leaks nothing about other tenants.
		var exists bool
		if err := tx.QueryRow(ctx, `
			select exists (
				select 1 from memberships m join users u on u.id = m.user_id
				 where m.organization_id = (select app_current_org())
				   and u.email = $1::citext)`, email).Scan(&exists); err != nil {
			return Invitation{}, err
		}
		if exists {
			return Invitation{}, errAlreadyMember()
		}

		// §3.6 — terminal states are represented by row deletion, not by a
		// terminal status value, because the shipped UNIQUE (organization_id,
		// email, status) permits only one row PER STATUS per address. Reaping
		// here keeps at most one row per (org, email) alive at any moment.
		//
		// It runs BEFORE CheckLimit so a just-reaped lapsed invitation does not
		// count against a seat it no longer occupies.
		if _, err := tx.Exec(ctx, `
			delete from invitations
			 where organization_id = (select app_current_org())
			   and email = $1::citext
			   and (status <> 'pending' or expires_at <= now())`, email); err != nil {
			return Invitation{}, err
		}

		if err := plan.CheckLimit(ctx, tx, plan.ResourceUsers); err != nil {
			return Invitation{}, err
		}

		out, err := scanInvitation(tx.QueryRow(ctx, `
			with ins as (
				insert into invitations
					(organization_id, email, role, token_hash, invited_by, expires_at)
				values ((select app_current_org()), $1::citext, $2::member_role, $3,
				        (select app_current_user()), now() + make_interval(secs => $4))
				returning id, email, role, expires_at, created_at, invited_by
			)
			select `+invitationColumns+`
			  from ins i left join users u on u.id = i.invited_by`,
			email, string(in.Role), web.HashToken(token), InvitationTTL.Seconds()))
		if err != nil {
			if db.IsUniqueViolation(err, "invitations_organization_id_email_status") {
				return Invitation{}, errInvitationExists()
			}
			return Invitation{}, err
		}

		if err := activity.Record(ctx, tx, activity.EntityMember, out.ID,
			activity.ActionCreated, activity.Diff{
				"email": activity.Change{Old: nil, New: email},
				"role":  activity.Change{Old: nil, New: string(in.Role)},
			}); err != nil {
			return Invitation{}, err
		}
		return out, nil
	})
	if err != nil {
		return Invitation{}, "", classify(err)
	}
	return inv, token, nil
}

// ListInvitations pages the live rows, newest first. A row past expires_at is
// still 'pending' in the database and is reported as "expired".
func (s *Store) ListInvitations(ctx context.Context, p web.PageParams) ([]Invitation, int, error) {
	type page struct {
		rows  []Invitation
		total int
	}
	out, err := db.WithTenantTx(ctx, s.pool, func(tx pgx.Tx) (page, error) {
		var res page
		if err := tx.QueryRow(ctx, `
			select count(*) from invitations
			 where organization_id = (select app_current_org()) and status = 'pending'`).
			Scan(&res.total); err != nil {
			return res, err
		}
		rows, err := tx.Query(ctx, `
			select `+invitationColumns+`
			  from invitations i left join users u on u.id = i.invited_by
			 where i.organization_id = (select app_current_org()) and i.status = 'pending'
			 order by i.created_at desc, i.id
			 limit $1 offset $2`, p.Limit, p.Offset())
		if err != nil {
			return res, err
		}
		defer rows.Close()
		for rows.Next() {
			inv, err := scanInvitation(rows)
			if err != nil {
				return res, err
			}
			res.rows = append(res.rows, inv)
		}
		return res, rows.Err()
	})
	if err != nil {
		return nil, 0, classify(err)
	}
	return out.rows, out.total, nil
}

// ResendInvitation rotates the token and extends the expiry.
//
// Rotating is the point: a forwarded or leaked old link must stop working the
// moment an admin resends. Returns the invitation and the new plaintext token.
func (s *Store) ResendInvitation(ctx context.Context, id uuid.UUID) (Invitation, string, error) {
	token, err := web.NewOpaqueToken()
	if err != nil {
		return Invitation{}, "", web.Internal(err)
	}
	inv, err := db.WithTenantTx(ctx, s.pool, func(tx pgx.Tx) (Invitation, error) {
		out, err := scanInvitation(tx.QueryRow(ctx, `
			with upd as (
				update invitations
				   set token_hash = $2, expires_at = now() + make_interval(secs => $3)
				 where id = $1
				   and organization_id = (select app_current_org())
				   and status = 'pending'
				returning id, email, role, expires_at, created_at, invited_by
			)
			select `+invitationColumns+`
			  from upd i left join users u on u.id = i.invited_by`,
			id, web.HashToken(token), InvitationTTL.Seconds()))
		if errors.Is(err, pgx.ErrNoRows) {
			return Invitation{}, web.NotFound("invitation")
		}
		return out, err
	})
	if err != nil {
		return Invitation{}, "", classify(err)
	}
	return inv, token, nil
}

// RevokeInvitation deletes a pending invitation.
//
// Deletion rather than status='revoked' is deliberate and is documented in the
// contract: the shipped UNIQUE (organization_id, email, status) allows only one
// row per status per address, so writing a terminal status would make a second
// invite -> revoke -> re-invite cycle collide on a duplicate 'revoked' row. The
// durable audit trail is activity_logs, which records every create, revoke and
// acceptance.
//
// Idempotent: an absent, already-deleted or cross-tenant id answers 204,
// because the admin's intent already holds. An ACCEPTED invitation is a 409:
// revoking it is meaningless, the action they want is Remove member.
func (s *Store) RevokeInvitation(ctx context.Context, id uuid.UUID) error {
	_, err := db.WithTenantTx(ctx, s.pool, func(tx pgx.Tx) (struct{}, error) {
		var status, email string
		err := tx.QueryRow(ctx, `
			select status::text, email::text from invitations
			 where id = $1 and organization_id = (select app_current_org())`, id).
			Scan(&status, &email)
		if errors.Is(err, pgx.ErrNoRows) {
			return struct{}{}, nil
		}
		if err != nil {
			return struct{}{}, err
		}
		if status == "accepted" {
			return struct{}{}, web.Conflict(
				"That invitation has already been accepted. Remove the member instead.",
				map[string]string{"status": "accepted"})
		}
		if _, err := tx.Exec(ctx, `
			delete from invitations
			 where id = $1 and organization_id = (select app_current_org())`, id); err != nil {
			return struct{}{}, err
		}
		return struct{}{}, activity.Record(ctx, tx, activity.EntityMember, id,
			activity.ActionDeleted, activity.Diff{
				"email": activity.Change{Old: email, New: nil},
			})
	})
	return classify(err)
}

// resolveInvite reads a live invitation by token with NO organization context.
// This is what resolve_pending_invitation exists for; it is filtered to
// status='pending' AND expires_at > now(), so revoked (deleted), expired and
// already-accepted links are all simply absent.
func (s *Store) resolveInvite(ctx context.Context, token string) (PendingInvite, error) {
	var inv PendingInvite
	if token == "" || len(token) > 64 {
		return inv, ErrInvalidToken()
	}
	var role string
	err := s.pool.QueryRow(ctx, `
		select id, organization_id, role::text, email::text
		  from resolve_pending_invitation(null::citext, $1::text)`,
		web.HashToken(token)).Scan(&inv.ID, &inv.OrgID, &role, &inv.Email)
	if err != nil {
		if db.IsNoRows(err) {
			return inv, ErrInvalidToken()
		}
		return inv, fmt.Errorf("org: resolve invitation: %w", err)
	}
	inv.Role = web.Role(role)
	return inv, nil
}

// LookupInvitation is the PUBLIC preview the accept-invite screen renders
// before the visitor has a session (they may not have an account yet).
//
// It needs NO new SECURITY DEFINER function. Once possession of a 32-byte token
// bound to one exact organization is proven, the read re-enters under that
// organization with db.WithTenantTxAs — the same authorisation a definer would
// have performed, but transaction-local and with RLS still enforcing every
// other table the transaction could touch. uuid.Nil as the acting user is fine:
// app.current_user is only consumed by activity.Record and this path writes
// nothing.
//
// Every failure — unknown, revoked, expired, already accepted, empty — is one
// indistinguishable 400, so the four modes are not distinguishable to whoever
// holds the link.
func (s *Store) LookupInvitation(ctx context.Context, token string) (InvitationPreview, error) {
	inv, err := s.resolveInvite(ctx, token)
	if err != nil {
		return InvitationPreview{}, err
	}
	out, err := db.WithTenantTxAs(ctx, s.pool, inv.OrgID, uuid.Nil,
		func(tx pgx.Tx) (InvitationPreview, error) {
			var p InvitationPreview
			var inviter *string
			err := tx.QueryRow(ctx, `
				select o.name, o.logo_url, i.expires_at, u.full_name
				  from invitations i
				  join organizations o on o.id = i.organization_id
				  left join users u on u.id = i.invited_by
				 where i.id = $1 and i.organization_id = (select app_current_org())`, inv.ID).
				Scan(&p.Organization.Name, &p.Organization.LogoURL, &p.ExpiresAt, &inviter)
			if errors.Is(err, pgx.ErrNoRows) {
				return p, ErrInvalidToken()
			}
			if err != nil {
				return p, err
			}
			if inviter != nil {
				p.InvitedBy = *inviter
			}
			p.Role = inv.Role
			p.Email = inv.Email
			return p, nil
		})
	if err != nil {
		return InvitationPreview{}, classify(err)
	}
	return out, nil
}

// AcceptInvitation joins an already-authenticated caller to the inviting
// organization. It requires a session but NO tenant context and NO role:
// authorization here is possession of the token plus an email match.
//
// Ordering inside the transaction is load-bearing:
//
//  1. accept_invitation FIRST. Pending invitations consume seats, so consuming
//     the invitation removes it from the count and CheckLimit then measures
//     "members, excluding me" against the limit. The reverse order double-counts
//     the accepting user and 402s every acceptance on a full-but-legal
//     organization.
//  2. It is also the single-use enforcement: two simultaneous accepts of one
//     link give one true and one false, with no read-then-write race.
//  3. A 402 rolls the acceptance back, so the invitation stays pending and the
//     invitee can retry once the admin upgrades.
//  4. ON CONFLICT DO NOTHING never changes an existing role. A stale admin
//     invitation must not silently re-promote a since-demoted member.
func (s *Store) AcceptInvitation(ctx context.Context, userID uuid.UUID, email, token string) (AcceptResult, uuid.UUID, error) {
	inv, err := s.resolveInvite(ctx, token)
	if err != nil {
		return AcceptResult{}, uuid.Nil, err
	}
	if !strings.EqualFold(strings.TrimSpace(inv.Email), strings.TrimSpace(email)) {
		return AcceptResult{}, uuid.Nil, web.ForbiddenWith(
			"That invitation was sent to a different email address.",
			[]web.FieldIssue{{Field: "token", Issue: "invitation_mismatch"}})
	}

	out, err := db.WithTenantTxAs(ctx, s.pool, inv.OrgID, userID, func(tx pgx.Tx) (AcceptResult, error) {
		var res AcceptResult

		var accepted *bool
		if err := tx.QueryRow(ctx, `select accept_invitation($1)`, inv.ID).Scan(&accepted); err != nil {
			if db.IsNoRows(err) {
				return res, ErrInvalidToken()
			}
			return res, err
		}
		if accepted == nil || !*accepted {
			return res, ErrInvalidToken()
		}

		if err := plan.CheckLimit(ctx, tx, plan.ResourceUsers); err != nil {
			return res, err
		}

		var insertedID *uuid.UUID
		err := tx.QueryRow(ctx, `
			insert into memberships (organization_id, user_id, role)
			values ((select app_current_org()), $1, $2::member_role)
			on conflict (organization_id, user_id) do nothing
			returning id`, userID, string(inv.Role)).Scan(&insertedID)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return res, err
		}

		var membershipID uuid.UUID
		var role string
		if err := tx.QueryRow(ctx, `
			select id, role::text from memberships
			 where organization_id = (select app_current_org()) and user_id = $1`, userID).
			Scan(&membershipID, &role); err != nil {
			return res, err
		}
		res.Role = web.Role(role)

		if insertedID != nil {
			if err := activity.Record(ctx, tx, activity.EntityMember, membershipID,
				activity.ActionCreated, nil); err != nil {
				return res, err
			}
		}

		if err := tx.QueryRow(ctx, `
			select id, name, slug::text, logo_url from organizations
			 where id = (select app_current_org())`).
			Scan(&res.Organization.ID, &res.Organization.Name,
				&res.Organization.Slug, &res.Organization.LogoURL); err != nil {
			return res, err
		}
		return res, nil
	})
	if err != nil {
		return AcceptResult{}, uuid.Nil, classify(err)
	}
	return out, inv.OrgID, nil
}
