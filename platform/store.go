package platform

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/escape/e-commerce-api/db"
)

// Store is every SQL statement this feature runs against the PLATFORM pool
// (connected as app_platform). It never touches an http.ResponseWriter.
//
// The tenant pool is held here too, but only so a handler can hand it to
// db.WithTenantTxAs for the one organization a platform session has named. That
// is the "re-enter under a tenant the caller already proved" containment rule,
// not a second privileged path.
type Store struct {
	pool   *pgxpool.Pool
	tenant *pgxpool.Pool
}

// NewStore builds a store over the two pools.
func NewStore(platform, tenant *pgxpool.Pool) *Store {
	return &Store{pool: platform, tenant: tenant}
}

// TenantPool is the app_rw pool, for handlers that must re-enter a tenant.
func (s *Store) TenantPool() *pgxpool.Pool { return s.tenant }

// ErrLastOwner is the 409 last_owner condition.
var ErrLastOwner = errors.New("platform: the last enabled owner cannot be demoted or disabled")

// ErrImpersonationActive is the 409 impersonation_active condition.
var ErrImpersonationActive = errors.New("platform: an impersonation session is already live")

// ErrNoImpersonation is returned when there is nothing live to escalate or end.
var ErrNoImpersonation = errors.New("platform: no live impersonation session")

// ErrAlreadyWritable is the 409 already_writable condition.
var ErrAlreadyWritable = errors.New("platform: session is already writable")

// ---------------------------------------------------------------------------
// Admins
// ---------------------------------------------------------------------------

const adminColumns = `
    a.id, a.email::text, a.full_name, a.role::text,
    a.totp_confirmed_at is not null, a.disabled_at, a.last_login_at, a.created_at,
    (select c.email::text from platform_admins c where c.id = a.created_by),
    a.password_hash, a.totp_secret, a.totp_last_step`

func scanAdmin(row pgx.Row) (Admin, error) {
	var a Admin
	var role string
	err := row.Scan(&a.ID, &a.Email, &a.FullName, &role, &a.Enrolled, &a.DisabledAt,
		&a.LastLoginAt, &a.CreatedAt, &a.CreatedByEmail,
		&a.passwordHash, &a.totpSecret, &a.totpLastStep)
	a.Role = Role(role)
	return a, err
}

// AdminByEmail looks up one admin. A miss is pgx.ErrNoRows; the caller must burn
// a dummy hash so the response time matches a hit.
func (s *Store) AdminByEmail(ctx context.Context, email string) (Admin, error) {
	return scanAdmin(s.pool.QueryRow(ctx,
		`select `+adminColumns+` from platform_admins a where a.email = $1::citext`, email))
}

// AdminByID looks up one admin by id.
func (s *Store) AdminByID(ctx context.Context, id uuid.UUID) (Admin, error) {
	return scanAdmin(s.pool.QueryRow(ctx,
		`select `+adminColumns+` from platform_admins a where a.id = $1`, id))
}

// ListAdmins returns every admin, newest first. Not paginated: the console has a
// handful of staff accounts, not a directory.
func (s *Store) ListAdmins(ctx context.Context) ([]Admin, error) {
	rows, err := s.pool.Query(ctx,
		`select `+adminColumns+` from platform_admins a order by a.created_at desc`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Admin{}
	for rows.Next() {
		a, err := scanAdmin(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// CreateAdmin inserts a row that is ALREADY UNABLE TO LOG IN: totp_confirmed_at
// is NULL and password_hash is a sentinel no password verifies against. Only
// POST /admin/auth/enroll, with the token returned here exactly once, can make
// it usable.
//
// The audit entry is written in the SAME transaction, so an admin cannot come
// into existence without a record of who created them.
func (s *Store) CreateAdmin(ctx context.Context, a Actor, in NewAdmin, secret []byte,
	enrolTokenHash string, enrolExpires time.Time) (Admin, error) {

	return withTx(ctx, s.pool, func(tx pgx.Tx) (Admin, error) {
		sentinel, err := randomSentinelHash()
		if err != nil {
			return Admin{}, err
		}
		var id uuid.UUID
		if err := tx.QueryRow(ctx, `
			insert into platform_admins
			    (email, password_hash, full_name, role, totp_secret,
			     enrolment_token_hash, enrolment_expires_at, created_by)
			values ($1::citext, $2, $3, $4::platform_role, $5, $6, $7, $8)
			returning id`,
			in.Email, sentinel, in.FullName, string(in.Role), secret,
			enrolTokenHash, enrolExpires, a.AdminID).Scan(&id); err != nil {
			return Admin{}, err
		}
		created, err := scanAdmin(tx.QueryRow(ctx,
			`select `+adminColumns+` from platform_admins a where a.id = $1`, id))
		if err != nil {
			return Admin{}, err
		}
		if err := insertAudit(ctx, tx, AuditEntry{
			AdminID: &a.AdminID, Email: a.Email, Action: ActionAdminCreate,
			TargetTyp: "platform_admin", TargetID: &id, IP: a.IP,
			After: map[string]any{"email": in.Email, "role": string(in.Role)},
		}); err != nil {
			return Admin{}, err
		}
		return created, nil
	})
}

// SetAdminRole changes a role and REVOKES the target's sessions in the same
// transaction, so the role in their JWT claim cannot outlive the change.
//
// The last-owner guard takes SELECT ... FOR UPDATE on the owner rows first, so
// two concurrent demotions serialise and cannot both pass.
func (s *Store) SetAdminRole(ctx context.Context, a Actor, id uuid.UUID, role Role) (Admin, error) {
	return withTx(ctx, s.pool, func(tx pgx.Tx) (Admin, error) {
		before, err := scanAdmin(tx.QueryRow(ctx,
			`select `+adminColumns+` from platform_admins a where a.id = $1 for update`, id))
		if err != nil {
			return Admin{}, err
		}
		if before.Role == RoleOwner && role != RoleOwner {
			if err := assertNotLastOwner(ctx, tx, id); err != nil {
				return Admin{}, err
			}
		}
		if _, err := tx.Exec(ctx,
			`update platform_admins set role = $2::platform_role where id = $1`, id, string(role)); err != nil {
			return Admin{}, err
		}
		if _, err := tx.Exec(ctx,
			`delete from platform_sessions where platform_admin_id = $1`, id); err != nil {
			return Admin{}, err
		}
		after, err := scanAdmin(tx.QueryRow(ctx,
			`select `+adminColumns+` from platform_admins a where a.id = $1`, id))
		if err != nil {
			return Admin{}, err
		}
		if err := insertAudit(ctx, tx, AuditEntry{
			AdminID: &a.AdminID, Email: a.Email, Action: ActionAdminRoleChange,
			TargetTyp: "platform_admin", TargetID: &id, IP: a.IP,
			Before: map[string]any{"role": string(before.Role)},
			After:  map[string]any{"role": string(after.Role)},
		}); err != nil {
			return Admin{}, err
		}
		return after, nil
	})
}

// DisableAdmin disables an admin, deletes every one of their platform sessions
// AND ends every open impersonation session they hold (PLAT-T07). All three in
// one transaction: a disabled admin must not still be inside a tenant.
func (s *Store) DisableAdmin(ctx context.Context, a Actor, id uuid.UUID) (Admin, error) {
	return withTx(ctx, s.pool, func(tx pgx.Tx) (Admin, error) {
		before, err := scanAdmin(tx.QueryRow(ctx,
			`select `+adminColumns+` from platform_admins a where a.id = $1 for update`, id))
		if err != nil {
			return Admin{}, err
		}
		if before.DisabledAt != nil {
			return before, nil
		}
		if before.Role == RoleOwner {
			if err := assertNotLastOwner(ctx, tx, id); err != nil {
				return Admin{}, err
			}
		}
		if _, err := tx.Exec(ctx,
			`update platform_admins set disabled_at = now() where id = $1`, id); err != nil {
			return Admin{}, err
		}
		if _, err := tx.Exec(ctx,
			`delete from platform_sessions where platform_admin_id = $1`, id); err != nil {
			return Admin{}, err
		}
		if _, err := tx.Exec(ctx,
			`update impersonation_sessions set ended_at = now()
			  where platform_admin_id = $1 and ended_at is null`, id); err != nil {
			return Admin{}, err
		}
		after, err := scanAdmin(tx.QueryRow(ctx,
			`select `+adminColumns+` from platform_admins a where a.id = $1`, id))
		if err != nil {
			return Admin{}, err
		}
		if err := insertAudit(ctx, tx, AuditEntry{
			AdminID: &a.AdminID, Email: a.Email, Action: ActionAdminDisable,
			TargetTyp: "platform_admin", TargetID: &id, IP: a.IP,
			Before: map[string]any{"disabled": false},
			After:  map[string]any{"disabled": true},
		}); err != nil {
			return Admin{}, err
		}
		return after, nil
	})
}

// assertNotLastOwner locks the enabled owner rows and refuses when target is the
// only one left. FOR UPDATE is what makes it race-free.
func assertNotLastOwner(ctx context.Context, tx pgx.Tx, target uuid.UUID) error {
	rows, err := tx.Query(ctx,
		`select id from platform_admins where role = 'owner' and disabled_at is null for update`)
	if err != nil {
		return err
	}
	defer rows.Close()
	owners := 0
	found := false
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			return err
		}
		owners++
		if id == target {
			found = true
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if found && owners <= 1 {
		return ErrLastOwner
	}
	return nil
}

// ReissueEnrolment is the documented lockout recovery. It revokes live sessions,
// clears totp_confirmed_at, ROTATES the secret and re-arms the token. Owner-only,
// audited, and the handler refuses to let it target the caller's own account.
func (s *Store) ReissueEnrolment(ctx context.Context, a Actor, id uuid.UUID,
	secret []byte, tokenHash string, expires time.Time) error {

	_, err := withTx(ctx, s.pool, func(tx pgx.Tx) (struct{}, error) {
		tag, err := tx.Exec(ctx, `
			update platform_admins
			   set totp_secret = $2, totp_confirmed_at = null, totp_last_step = null,
			       enrolment_token_hash = $3, enrolment_expires_at = $4
			 where id = $1`, id, secret, tokenHash, expires)
		if err != nil {
			return struct{}{}, err
		}
		if tag.RowsAffected() == 0 {
			return struct{}{}, pgx.ErrNoRows
		}
		if _, err := tx.Exec(ctx,
			`delete from platform_sessions where platform_admin_id = $1`, id); err != nil {
			return struct{}{}, err
		}
		if _, err := tx.Exec(ctx,
			`update impersonation_sessions set ended_at = now()
			  where platform_admin_id = $1 and ended_at is null`, id); err != nil {
			return struct{}{}, err
		}
		return struct{}{}, insertAudit(ctx, tx, AuditEntry{
			AdminID: &a.AdminID, Email: a.Email, Action: ActionEnrolmentReissued,
			TargetTyp: "platform_admin", TargetID: &id, IP: a.IP,
		})
	})
	return err
}

// AdminByEnrolmentToken resolves a live, unexpired, unconsumed enrolment token.
func (s *Store) AdminByEnrolmentToken(ctx context.Context, tokenHash string) (Admin, error) {
	return scanAdmin(s.pool.QueryRow(ctx, `select `+adminColumns+`
		  from platform_admins a
		 where a.enrolment_token_hash = $1
		   and a.enrolment_expires_at > now()
		   and a.disabled_at is null`, tokenHash))
}

// CompleteEnrolment sets the password, confirms TOTP and CLEARS the enrolment
// token in ONE statement, so the token is single-use even under concurrency: the
// second caller's WHERE clause no longer matches.
func (s *Store) CompleteEnrolment(ctx context.Context, tokenHash, passwordHash string, step int64) (Admin, error) {
	return withTx(ctx, s.pool, func(tx pgx.Tx) (Admin, error) {
		var id uuid.UUID
		var email string
		err := tx.QueryRow(ctx, `
			update platform_admins
			   set password_hash = $2, totp_confirmed_at = now(), totp_last_step = $3,
			       enrolment_token_hash = null, enrolment_expires_at = null
			 where enrolment_token_hash = $1
			   and enrolment_expires_at > now()
			   and disabled_at is null
			returning id, email::text`, tokenHash, passwordHash, step).Scan(&id, &email)
		if err != nil {
			return Admin{}, err
		}
		if err := insertAudit(ctx, tx, AuditEntry{
			Email: email, Action: ActionEnrolled,
			TargetTyp: "platform_admin", TargetID: &id,
			AdminID: &id,
		}); err != nil {
			return Admin{}, err
		}
		return scanAdmin(tx.QueryRow(ctx,
			`select `+adminColumns+` from platform_admins a where a.id = $1`, id))
	})
}

// BumpTOTPStep advances the replay watermark. It is a SINGLE conditional
// statement, so two concurrent submissions of one code cannot both win: the
// second one affects zero rows and is reported as a replay.
func (s *Store) BumpTOTPStep(ctx context.Context, id uuid.UUID, step int64) (bool, error) {
	tag, err := s.pool.Exec(ctx, `
		update platform_admins set totp_last_step = $2
		 where id = $1 and (totp_last_step is null or totp_last_step < $2)`, id, step)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

// MarkLogin records a successful sign-in.
func (s *Store) MarkLogin(ctx context.Context, id uuid.UUID) error {
	_, err := s.pool.Exec(ctx, `update platform_admins set last_login_at = now() where id = $1`, id)
	return err
}

// ---------------------------------------------------------------------------
// Sessions
// ---------------------------------------------------------------------------

// CreateSession stores the hash of the signed token. The plaintext never lands
// in the database.
func (s *Store) CreateSession(ctx context.Context, id, adminID uuid.UUID, tokenHash string,
	ip netip.Addr, ua string, expires time.Time) error {

	var ipArg any
	if ip.IsValid() {
		ipArg = ip.String()
	}
	_, err := s.pool.Exec(ctx, `
		insert into platform_sessions (id, platform_admin_id, token_hash, ip, user_agent, expires_at)
		values ($1, $2, $3, $4, $5, $6)`, id, adminID, tokenHash, ipArg, truncate(ua, 500), expires)
	return err
}

// SessionByHash loads the session row AND its admin, re-checking revocation,
// absolute expiry, idle expiry and disablement on EVERY request. This is why
// disabling an admin or changing their role takes effect immediately rather than
// at the next token refresh — there is no refresh.
func (s *Store) SessionByHash(ctx context.Context, tokenHash string, idle time.Duration) (Session, Admin, error) {
	var sess Session
	var a Admin
	var role string
	err := s.pool.QueryRow(ctx, `
		select ps.id, ps.platform_admin_id, ps.expires_at, ps.last_seen_at, ps.revoked_at,
		       `+adminColumns+`
		  from platform_sessions ps
		  join platform_admins a on a.id = ps.platform_admin_id
		 where ps.token_hash = $1`, tokenHash).
		Scan(&sess.ID, &sess.AdminID, &sess.ExpiresAt, &sess.LastSeenAt, &sess.RevokedAt,
			&a.ID, &a.Email, &a.FullName, &role, &a.Enrolled, &a.DisabledAt,
			&a.LastLoginAt, &a.CreatedAt, &a.CreatedByEmail,
			&a.passwordHash, &a.totpSecret, &a.totpLastStep)
	if err != nil {
		return Session{}, Admin{}, err
	}
	a.Role = Role(role)

	now := time.Now()
	switch {
	case sess.RevokedAt != nil,
		now.After(sess.ExpiresAt),
		idle > 0 && now.Sub(sess.LastSeenAt) > idle,
		a.DisabledAt != nil,
		!a.Enrolled:
		return Session{}, Admin{}, pgx.ErrNoRows
	}
	return sess, a, nil
}

// TouchSession refreshes the idle window.
func (s *Store) TouchSession(ctx context.Context, id uuid.UUID) error {
	_, err := s.pool.Exec(ctx, `update platform_sessions set last_seen_at = now() where id = $1`, id)
	return err
}

// RevokeSession deletes one session row, so the JWT is dead before its exp.
func (s *Store) RevokeSession(ctx context.Context, id uuid.UUID) error {
	_, err := s.pool.Exec(ctx, `delete from platform_sessions where id = $1`, id)
	return err
}

// ---------------------------------------------------------------------------
// Organizations — everything cross-tenant comes from the two reviewed views
// ---------------------------------------------------------------------------

const orgColumns = `
    id, name, slug::text, logo_url, plan, status, provider,
    suspended_at, suspended_reason, deleted_at, purge_after,
    member_count, product_count, category_count, created_at, last_activity_at`

func scanOrg(row pgx.Row) (OrgRow, error) {
	var o OrgRow
	err := row.Scan(&o.ID, &o.Name, &o.Slug, &o.LogoURL, &o.Plan, &o.Status, &o.Provider,
		&o.SuspendedAt, &o.SuspendedReason, &o.DeletedAt, &o.PurgeAfter,
		&o.MemberCount, &o.ProductCount, &o.CategoryCount, &o.CreatedAt, &o.LastActivityAt)
	return o, err
}

// ListOrgs pages platform_org_overview.
//
// ?q= is resolved through platform_org_search, a SECURITY DEFINER function that
// returns ORGANIZATION IDS ONLY. That is what makes "search by member email"
// (SU-10) safe: even a compromised handler cannot render an address it never
// received.
func (s *Store) ListOrgs(ctx context.Context, f OrgFilter) ([]OrgRow, int, error) {
	where := []string{"deleted_at is null"}
	args := []any{}
	add := func(clause string, v any) {
		args = append(args, v)
		where = append(where, fmt.Sprintf(clause, len(args)))
	}
	if q := strings.TrimSpace(f.Query); q != "" {
		add("id in (select * from platform_org_search($%d))", q)
	}
	if f.Plan != "" {
		add("plan = $%d", f.Plan)
	}
	if f.Status != "" {
		add("status = $%d", f.Status)
	}
	if f.Suspended != nil {
		if *f.Suspended {
			where = append(where, "suspended_at is not null")
		} else {
			where = append(where, "suspended_at is null")
		}
	}
	cond := strings.Join(where, " and ")

	var total int
	if err := s.pool.QueryRow(ctx,
		`select count(*) from platform_org_overview where `+cond, args...).Scan(&total); err != nil {
		return nil, 0, err
	}

	args = append(args, f.Limit, (f.Page-1)*f.Limit)
	rows, err := s.pool.Query(ctx, `select `+orgColumns+`
		  from platform_org_overview where `+cond+`
		 order by created_at desc, id
		 limit $`+itoa(len(args)-1)+` offset $`+itoa(len(args)), args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	out := []OrgRow{}
	for rows.Next() {
		o, err := scanOrg(rows)
		if err != nil {
			return nil, 0, err
		}
		out = append(out, o)
	}
	return out, total, rows.Err()
}

// OrgOverview is one row of the aggregate view. An organization past its purge
// date is reported as absent, with the same 404 an unknown id gets.
func (s *Store) OrgOverview(ctx context.Context, id uuid.UUID) (OrgRow, error) {
	return scanOrg(s.pool.QueryRow(ctx, `select `+orgColumns+`
		  from platform_org_overview
		 where id = $1 and (purge_after is null or purge_after > now())`, id))
}

// Totals reads the single-row aggregate behind GET /admin/overview.
func (s *Store) Totals(ctx context.Context) (Totals, error) {
	var t Totals
	var byPlan map[string]int
	err := s.pool.QueryRow(ctx, `
		select organizations_total, organizations_active, organizations_suspended,
		       organizations_deleted, by_plan, products_total, categories_total,
		       members_total, signups_last_30d, impersonations_last_30d
		  from platform_totals`).
		Scan(&t.Organizations.Total, &t.Organizations.Active, &t.Organizations.Suspended,
			&t.Organizations.Deleted, &byPlan, &t.Totals.Products, &t.Totals.Categories,
			&t.Totals.Members, &t.SignupsLast30d, &t.ImpersonationsLast30d)
	if byPlan == nil {
		byPlan = map[string]int{}
	}
	t.ByPlan = byPlan
	return t, err
}

// SetLifecycle suspends, unsuspends or soft-deletes an organization, and writes
// the audit entry in the SAME transaction.
//
// The write goes through platform_set_org_lifecycle, a SECURITY DEFINER function
// granted to app_platform ALONE. app_rw cannot call it and — since 0009's
// column-level UPDATE re-grant — cannot write those columns directly either. So
// no tenant request, and no impersonated request, can lift its own suspension.
func (s *Store) SetLifecycle(ctx context.Context, a Actor, id uuid.UUID, lc Lifecycle,
	action, reason string) (OrgRow, error) {

	return withTx(ctx, s.pool, func(tx pgx.Tx) (OrgRow, error) {
		before, err := scanOrg(tx.QueryRow(ctx,
			`select `+orgColumns+` from platform_org_overview where id = $1`, id))
		if err != nil {
			return OrgRow{}, err
		}
		if _, err := tx.Exec(ctx,
			`select platform_set_org_lifecycle($1, $2, $3, $4, $5)`,
			id, lc.SuspendedAt, lc.SuspendedReason, lc.DeletedAt, lc.PurgeAfter); err != nil {
			return OrgRow{}, err
		}
		after, err := scanOrg(tx.QueryRow(ctx,
			`select `+orgColumns+` from platform_org_overview where id = $1`, id))
		if err != nil {
			return OrgRow{}, err
		}
		if err := insertAudit(ctx, tx, AuditEntry{
			AdminID: &a.AdminID, Email: a.Email, Action: action,
			TargetTyp: "organization", TargetID: &id, OrgID: &id,
			Reason: reason, IP: a.IP,
			Before: lifecycleOf(before),
			After:  lifecycleOf(after),
		}); err != nil {
			return OrgRow{}, err
		}
		return after, nil
	})
}

// lifecycleOf projects the audit before/after from a TYPED struct, never from
// the request body (AUD-T06).
func lifecycleOf(o OrgRow) map[string]any {
	return map[string]any{
		"suspended_at": o.SuspendedAt,
		"deleted_at":   o.DeletedAt,
		"purge_after":  o.PurgeAfter,
	}
}

// ---------------------------------------------------------------------------
// Impersonation
// ---------------------------------------------------------------------------

const impColumns = `
    i.id, i.platform_admin_id, a.email::text, i.organization_id,
    i.reason, i.writable, i.started_at, i.expires_at, i.ended_at,
    i.escalated_at, i.escalation_reason`

func scanImp(row pgx.Row) (Impersonation, error) {
	var i Impersonation
	err := row.Scan(&i.ID, &i.AdminID, &i.AdminEmail, &i.OrgID, &i.Reason, &i.Writable,
		&i.StartedAt, &i.ExpiresAt, &i.EndedAt, &i.EscalatedAt, &i.Escalation)
	i.Organization = OrgRef{ID: i.OrgID}
	return i, err
}

// StartImpersonation opens a READ-ONLY session. `writable` is not a parameter:
// escalation is a separate, Owner-only, separately audited call (SU-41a).
//
// One live session per admin is a DATABASE invariant (idx_imp_one_active), so
// the 409 is a unique-violation rather than a racy SELECT-then-INSERT.
func (s *Store) StartImpersonation(ctx context.Context, a Actor, orgID uuid.UUID,
	reason string, ttl time.Duration) (Impersonation, error) {

	return withTx(ctx, s.pool, func(tx pgx.Tx) (Impersonation, error) {
		var id uuid.UUID
		err := tx.QueryRow(ctx, `
			insert into impersonation_sessions
			    (platform_admin_id, organization_id, reason, writable, expires_at)
			values ($1, $2, $3, false, now() + $4::interval)
			returning id`,
			a.AdminID, orgID, reason, ttl.String()).Scan(&id)
		if err != nil {
			if db.IsUniqueViolation(err, "idx_imp_one_active") {
				return Impersonation{}, ErrImpersonationActive
			}
			return Impersonation{}, err
		}
		imp, err := scanImp(tx.QueryRow(ctx, `select `+impColumns+`
			from impersonation_sessions i join platform_admins a on a.id = i.platform_admin_id
			where i.id = $1`, id))
		if err != nil {
			return Impersonation{}, err
		}
		if err := insertAudit(ctx, tx, AuditEntry{
			AdminID: &a.AdminID, Email: a.Email, Action: ActionImpersonateStart,
			TargetTyp: "organization", TargetID: &orgID, OrgID: &orgID,
			Reason: reason, IP: a.IP,
			After: map[string]any{"impersonation_id": id, "writable": false,
				"expires_at": imp.ExpiresAt},
		}); err != nil {
			return Impersonation{}, err
		}
		return imp, nil
	})
}

// EscalateImpersonation flips a live session to writable. Its own reason, its
// own columns and its own audit action (IMP-T08).
func (s *Store) EscalateImpersonation(ctx context.Context, a Actor, reason string) (Impersonation, error) {
	return withTx(ctx, s.pool, func(tx pgx.Tx) (Impersonation, error) {
		before, err := scanImp(tx.QueryRow(ctx, `select `+impColumns+`
			from impersonation_sessions i join platform_admins a on a.id = i.platform_admin_id
			where i.platform_admin_id = $1 and i.ended_at is null and i.expires_at > now()
			for update of i`, a.AdminID))
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return Impersonation{}, ErrNoImpersonation
			}
			return Impersonation{}, err
		}
		if before.Writable {
			return Impersonation{}, ErrAlreadyWritable
		}
		if _, err := tx.Exec(ctx, `
			update impersonation_sessions
			   set writable = true, escalated_at = now(), escalation_reason = $2
			 where id = $1`, before.ID, reason); err != nil {
			return Impersonation{}, err
		}
		after, err := scanImp(tx.QueryRow(ctx, `select `+impColumns+`
			from impersonation_sessions i join platform_admins a on a.id = i.platform_admin_id
			where i.id = $1`, before.ID))
		if err != nil {
			return Impersonation{}, err
		}
		if err := insertAudit(ctx, tx, AuditEntry{
			AdminID: &a.AdminID, Email: a.Email, Action: ActionImpersonateEsc,
			TargetTyp: "organization", TargetID: &before.OrgID, OrgID: &before.OrgID,
			Reason: reason, IP: a.IP,
			Before: map[string]any{"writable": false},
			After:  map[string]any{"writable": true, "impersonation_id": before.ID},
		}); err != nil {
			return Impersonation{}, err
		}
		return after, nil
	})
}

// EndImpersonation closes the caller's live session. Tenant access stops on the
// very next request, because the resolver looks the row up per request.
func (s *Store) EndImpersonation(ctx context.Context, a Actor) error {
	_, err := withTx(ctx, s.pool, func(tx pgx.Tx) (struct{}, error) {
		var id, orgID uuid.UUID
		err := tx.QueryRow(ctx, `
			update impersonation_sessions set ended_at = now()
			 where platform_admin_id = $1 and ended_at is null
			returning id, organization_id`, a.AdminID).Scan(&id, &orgID)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return struct{}{}, ErrNoImpersonation
			}
			return struct{}{}, err
		}
		return struct{}{}, insertAudit(ctx, tx, AuditEntry{
			AdminID: &a.AdminID, Email: a.Email, Action: ActionImpersonateEnd,
			TargetTyp: "organization", TargetID: &orgID, OrgID: &orgID, IP: a.IP,
			After: map[string]any{"impersonation_id": id},
		})
	})
	return err
}

// LiveImpersonation resolves the caller's live session, joined to the
// organization's name so the banner has something to render.
//
// The predicate is `ended_at is null AND expires_at > now()`, evaluated PER
// REQUEST against the database, never read out of the JWT. That is what makes an
// ended or expired session stop authorizing immediately (IMP-T04, IMP-T09).
func (s *Store) LiveImpersonation(ctx context.Context, adminID uuid.UUID) (Impersonation, error) {
	imp, err := scanImp(s.pool.QueryRow(ctx, `select `+impColumns+`
		from impersonation_sessions i join platform_admins a on a.id = i.platform_admin_id
		where i.platform_admin_id = $1 and i.ended_at is null and i.expires_at > now()`, adminID))
	if err != nil {
		return Impersonation{}, err
	}
	// The org name comes from the aggregate view, which is the only cross-tenant
	// read this feature has.
	_ = s.pool.QueryRow(ctx, `select name from platform_org_overview where id = $1`, imp.OrgID).
		Scan(&imp.OrgName)
	imp.Organization = OrgRef{ID: imp.OrgID, Name: imp.OrgName}
	return imp, nil
}

// ListImpersonations pages one organization's history.
func (s *Store) ListImpersonations(ctx context.Context, orgID uuid.UUID, page, limit int) ([]Impersonation, int, error) {
	var total int
	if err := s.pool.QueryRow(ctx,
		`select count(*) from impersonation_sessions where organization_id = $1`, orgID).
		Scan(&total); err != nil {
		return nil, 0, err
	}
	rows, err := s.pool.Query(ctx, `select `+impColumns+`
		from impersonation_sessions i join platform_admins a on a.id = i.platform_admin_id
		where i.organization_id = $1
		order by i.started_at desc
		limit $2 offset $3`, orgID, limit, (page-1)*limit)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	out := []Impersonation{}
	for rows.Next() {
		i, err := scanImp(rows)
		if err != nil {
			return nil, 0, err
		}
		out = append(out, i)
	}
	return out, total, rows.Err()
}

// ---------------------------------------------------------------------------
// helpers
// ---------------------------------------------------------------------------

// withTx is db.WithTx over the PLATFORM pool. It is not db.WithTenantTx: these
// tables have no organization_id and no RLS, and setting a tenant variable here
// would be theatre.
func withTx[T any](ctx context.Context, pool *pgxpool.Pool, fn func(pgx.Tx) (T, error)) (T, error) {
	return db.WithTx(ctx, pool, fn)
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

func itoa(n int) string { return fmt.Sprintf("%d", n) }

// validEnum is the closed-set check the query-string filters use.
func validEnum(v string, allowed []string) bool {
	for _, a := range allowed {
		if v == a {
			return true
		}
	}
	return false
}

// subscriptionStatuses is the closed set a ?status= filter may name. It mirrors
// the Postgres subscription_status enum.
var subscriptionStatuses = []string{"active", "past_due", "canceled", "trialing"}
