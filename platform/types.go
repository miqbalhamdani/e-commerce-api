// Package platform is the platform-admin console: a SEPARATE identity store, a
// separate cookie set, a separate JWT audience and a separate database role from
// the tenant application.
//
// Three invariants hold everything else up, and none of them is enforced by
// convention:
//
//  1. The audience claim is the boundary, not the path prefix. A tenant token on
//     any /admin route is a 401 (web.TokenCodec.ParseAccess), and the two codecs
//     use different secrets, so two independent checks must fail.
//  2. There is no admin path through tenant tables. app_platform holds no grant
//     on any of them; impersonation reaches tenant data as app_rw with
//     app.current_org set — the same db.WithTenantTx path a tenant uses.
//  3. platform_audit_logs is append-only by GRANT. No application role holds
//     UPDATE or DELETE on it, including an Owner's.
//
// Layer rule: no *handler* file executes SQL, and store.go / audit.go never
// touch an http.ResponseWriter. The feature is split across more files than two
// purely by size.
package platform

import (
	"encoding/json"
	"net/netip"
	"time"

	"github.com/google/uuid"
)

// Role is a platform role. Like web.Role it is a flat allowlist with no
// hierarchy: an Owner-only route names owner, and Support is refused with
// {required_roles:["owner"]}.
type Role string

const (
	RoleOwner   Role = "owner"
	RoleSupport Role = "support"
)

// Valid reports whether r is one of the two known roles.
func (r Role) Valid() bool { return r == RoleOwner || r == RoleSupport }

// Admin is one platform_admins row. The credential columns are unexported and
// never serialised: totp_secret, password_hash, the enrolment hash and the
// session hash are not audit fields and not response fields (AUD-T06).
type Admin struct {
	ID       uuid.UUID `json:"id"`
	Email    string    `json:"email"`
	FullName string    `json:"full_name"`
	Role     Role      `json:"role"`
	// Enrolled is totp_confirmed_at IS NOT NULL. An admin who has not enrolled
	// cannot log in, and gets the same one message every other failure gets.
	Enrolled       bool       `json:"enrolled"`
	DisabledAt     *time.Time `json:"disabled_at"`
	LastLoginAt    *time.Time `json:"last_login_at"`
	CreatedAt      time.Time  `json:"created_at"`
	CreatedByEmail *string    `json:"created_by_email"`

	passwordHash string
	totpSecret   []byte // still encrypted; decrypted only inside a verify call
	totpLastStep *int64
}

// Active reports whether the admin may hold a session at all.
func (a Admin) Active() bool { return a.DisabledAt == nil && a.Enrolled }

// NewAdmin is the POST /admin/admins input, after validation.
type NewAdmin struct {
	Email    string
	FullName string
	Role     Role
}

// Enrolment is returned EXACTLY ONCE, to the creating Owner, and never again.
// Nothing here is logged, stored in plaintext, or written to a fixture.
type Enrolment struct {
	Token      string    `json:"token"`
	ExpiresAt  time.Time `json:"expires_at"`
	OtpauthURI string    `json:"otpauth_uri"`
	// TOTPSecret is set ONLY by the development seeder, for an authenticator that
	// will not accept a URI. `json:"-"` is load-bearing: this struct is the
	// enrolment-reissue response body, and the bare secret must never be a field
	// an HTTP client can read.
	TOTPSecret string `json:"-"`
}

// Session is one platform_sessions row. There is no refresh token: an 8h
// absolute / 30min idle session simply ends and the admin signs in again.
type Session struct {
	ID         uuid.UUID
	AdminID    uuid.UUID
	ExpiresAt  time.Time
	LastSeenAt time.Time
	RevokedAt  *time.Time
}

// Impersonation is one impersonation_sessions row.
type Impersonation struct {
	ID           uuid.UUID  `json:"id"`
	AdminID      uuid.UUID  `json:"-"`
	AdminEmail   string     `json:"admin_email,omitempty"`
	OrgID        uuid.UUID  `json:"-"`
	OrgName      string     `json:"-"`
	Reason       string     `json:"reason"`
	Writable     bool       `json:"writable"`
	StartedAt    time.Time  `json:"started_at"`
	ExpiresAt    time.Time  `json:"expires_at"`
	EndedAt      *time.Time `json:"ended_at"`
	EscalatedAt  *time.Time `json:"escalated_at,omitempty"`
	Escalation   *string    `json:"-"`
	Organization OrgRef     `json:"organization"`
}

// OrgRef is the organization block rendered inside an impersonation payload.
type OrgRef struct {
	ID   uuid.UUID `json:"id"`
	Name string    `json:"name"`
}

// MaxImpersonation is the ceiling Go applies. The DATABASE applies it too
// (imp_max_duration), which is what makes a hand-written INSERT fail (IMP-T03).
const MaxImpersonation = 60 * time.Minute

// Actor is the acting platform admin, resolved from the session on every
// request. Every mutating store call takes one, so an unattributed write does
// not compile.
type Actor struct {
	AdminID uuid.UUID
	Email   string
	Role    Role
	IP      netip.Addr
}

// ---------------------------------------------------------------------------
// Organizations
// ---------------------------------------------------------------------------

// OrgRow is one row of platform_org_overview. Everything here is organization
// METADATA or a COUNT — never a catalogue, member or user row.
type OrgRow struct {
	ID              uuid.UUID  `json:"id"`
	Name            string     `json:"name"`
	Slug            string     `json:"slug"`
	LogoURL         *string    `json:"logo_url,omitempty"`
	Plan            string     `json:"plan"`
	Status          string     `json:"status"`
	Provider        string     `json:"provider,omitempty"`
	SuspendedAt     *time.Time `json:"suspended_at"`
	SuspendedReason *string    `json:"suspended_reason,omitempty"`
	DeletedAt       *time.Time `json:"deleted_at,omitempty"`
	PurgeAfter      *time.Time `json:"purge_after,omitempty"`
	MemberCount     int        `json:"member_count"`
	ProductCount    int        `json:"product_count"`
	CategoryCount   int        `json:"category_count"`
	CreatedAt       time.Time  `json:"created_at"`
	LastActivityAt  *time.Time `json:"last_activity_at"`
}

// OrgFilter is the GET /admin/orgs query, already validated.
type OrgFilter struct {
	Query     string
	Plan      string
	Status    string
	Suspended *bool
	Page      int
	Limit     int
}

// MaxSearchQuery caps ?q= so the ILIKE scan cannot be turned into a DoS.
const MaxSearchQuery = 100

// Lifecycle is the state platform_set_org_lifecycle writes.
type Lifecycle struct {
	SuspendedAt     *time.Time
	SuspendedReason *string
	DeletedAt       *time.Time
	PurgeAfter      *time.Time
}

// DeletionRetention is the window between a soft delete and the purge. The purge
// itself is an operator task, not a background job: an automatic irreversible
// delete needs a much stronger story than a cron entry.
const DeletionRetention = 30 * 24 * time.Hour

// Totals is the single row of platform_totals, shaped as GET /admin/overview.
type Totals struct {
	Organizations struct {
		Total     int `json:"total"`
		Active    int `json:"active"`
		Suspended int `json:"suspended"`
		Deleted   int `json:"deleted"`
	} `json:"organizations"`
	ByPlan map[string]int `json:"by_plan"`
	Totals struct {
		Products   int `json:"products"`
		Categories int `json:"categories"`
		Members    int `json:"members"`
	} `json:"totals"`
	SignupsLast30d        int `json:"signups_last_30d"`
	ImpersonationsLast30d int `json:"impersonations_last_30d"`
}

// ---------------------------------------------------------------------------
// Audit
// ---------------------------------------------------------------------------

// The closed set of audit actions. AUD-T01 is enumerated over this list, so a
// new action that forgets to write an entry fails the suite rather than passing
// silently.
const (
	ActionLoginAttempt      = "admin.login.attempt"
	ActionLogin             = "admin.login"
	ActionLoginFailed       = "admin.login.failed"
	ActionLogout            = "admin.logout"
	ActionEnrolled          = "admin.enrolled"
	ActionAdminCreate       = "admin.create"
	ActionAdminRoleChange   = "admin.role_change"
	ActionAdminDisable      = "admin.disable"
	ActionEnrolmentReissued = "admin.enrolment_reissued"
	ActionBootstrap         = "admin.bootstrap"
	ActionOrgView           = "org.view"
	ActionOrgSuspend        = "org.suspend"
	ActionOrgUnsuspend      = "org.unsuspend"
	ActionOrgDelete         = "org.delete"
	ActionPlanAssign        = "plan.assign"
	ActionFeatureToggle     = "feature.toggle"
	ActionFeatureBulk       = "feature.bulk"
	ActionImpersonateStart  = "impersonation.start"
	ActionImpersonateEsc    = "impersonation.escalate"
	ActionImpersonateEnd    = "impersonation.end"
	ActionAuditTrim         = "audit.trim"
)

// MutatingActions is every action that changes state. AUD-T01 walks it.
var MutatingActions = []string{
	ActionOrgSuspend, ActionOrgUnsuspend, ActionOrgDelete,
	ActionPlanAssign, ActionFeatureToggle, ActionFeatureBulk,
	ActionAdminCreate, ActionAdminRoleChange, ActionAdminDisable,
	ActionEnrolmentReissued,
	ActionImpersonateStart, ActionImpersonateEsc, ActionImpersonateEnd,
}

// AuditEntry is one pending platform_audit_logs row.
//
// before/after are built from TYPED STRUCTS, never from the raw request body, so
// a secret cannot arrive here by being present in a payload (AUD-T06).
type AuditEntry struct {
	AdminID   *uuid.UUID
	Email     string
	Action    string
	TargetTyp string
	TargetID  *uuid.UUID
	OrgID     *uuid.UUID
	Reason    string
	Before    any
	After     any
	IP        netip.Addr
}

// AuditRow is one row of GET /admin/audit. `id` is a bigserial and serialises as
// a JSON NUMBER — the one documented exception to "IDs are UUID strings".
// Before and After are raw jsonb passed straight through: round-tripping them
// through a map would reorder keys and reformat numbers for no benefit.
type AuditRow struct {
	ID         int64           `json:"id"`
	AdminEmail string          `json:"admin_email"`
	Action     string          `json:"action"`
	TargetType string          `json:"target_type"`
	TargetID   *uuid.UUID      `json:"target_id"`
	OrgID      *uuid.UUID      `json:"organization_id"`
	Reason     *string         `json:"reason"`
	Before     json.RawMessage `json:"before"`
	After      json.RawMessage `json:"after"`
	IP         *string         `json:"ip"`
	CreatedAt  time.Time       `json:"created_at"`
}

// AuditFilter is the GET /admin/audit query, already validated.
type AuditFilter struct {
	AdminID *uuid.UUID
	OrgID   *uuid.UUID
	Action  string
	From    *time.Time
	To      *time.Time
	Page    int
	Limit   int
}
