package auth

import (
	"time"

	"github.com/google/uuid"

	"github.com/escape/e-commerce-api/feature"
	"github.com/escape/e-commerce-api/web"
)

// UserDTO is the user block of every auth response.
type UserDTO struct {
	ID            uuid.UUID `json:"id"`
	Email         string    `json:"email"`
	FullName      string    `json:"full_name"`
	EmailVerified bool      `json:"email_verified"`
	AvatarURL     *string   `json:"avatar_url"`
}

// OrgDTO is the organization block.
type OrgDTO struct {
	ID      uuid.UUID `json:"id"`
	Name    string    `json:"name"`
	Slug    string    `json:"slug"`
	LogoURL *string   `json:"logo_url"`
}

// SubscriptionDTO is the subscription block.
//
// GraceEndsAt is past_due_since + PastDueGrace, and null unless status is
// past_due. It lives on the SESSION rather than on GET /billing because the
// past-due banner renders for EVERY role on EVERY page while /billing is
// admin-only: a viewer must see the banner, and a viewer must never call
// /billing. Without it the banner cannot tell "3 days left" from "already
// read-only", and those need different copy — the second is a statement of
// fact, the first a warning.
type SubscriptionDTO struct {
	Plan             string     `json:"plan"`
	Status           string     `json:"status"`
	CurrentPeriodEnd *time.Time `json:"current_period_end"`
	GraceEndsAt      *time.Time `json:"grace_ends_at"`
	// Purchasable is TRUE when the configured billing adapter can actually sell
	// something. It rides on the session for exactly the reason GraceEndsAt
	// does: the shared 402 upgrade modal renders for every role on every page,
	// while /billing is admin-only, so a viewer must never have to call
	// /billing to find out whether a purchase path exists.
	//
	// It is a property of the DEPLOYMENT, not of the row — deployment-wide,
	// boolean, no tenant information. It is deliberately NOT added to the 402
	// `details` object; that wire format is unchanged.
	Purchasable bool `json:"purchasable"`
}

// Purchasable mirrors billing.Purchasable(provider.Capabilities()) and is set
// once from the constructed provider by server.New, so the session and
// GET /billing can never disagree. Default false: a deployment that has not
// wired it sells nothing, which is the safe answer.
var Purchasable bool

// PastDueGrace is how long a past_due organization keeps write access. It
// mirrors web.TenantConfig.PastDueGrace and is set once from configuration by
// server.New, so the countdown the banner renders can never disagree with the
// moment web.ReadOnlyGuard actually starts refusing writes.
var PastDueGrace = 7 * 24 * time.Hour

// OrgSummary is one entry of the org switcher list.
type OrgSummary struct {
	ID   uuid.UUID `json:"id"`
	Name string    `json:"name"`
	Role web.Role  `json:"role"`
}

// MeResponse is the shape of GET /auth/me and the 200 body of POST /auth/login.
type MeResponse struct {
	User          UserDTO         `json:"user"`
	Organization  *OrgDTO         `json:"organization"`
	Role          web.Role        `json:"role"`
	Subscription  SubscriptionDTO `json:"subscription"`
	Organizations []OrgSummary    `json:"organizations"`
	// Features is the resolved module map: every catalogue key present,
	// BOOLEANS ONLY. The type is feature.Set (map[feature.Key]bool), which is
	// what makes "no usage, no default, no is_default, no can_disable, no
	// disable_blocked_reason" a property of the type rather than of review
	// discipline (FEAT-T13). Do NOT replace it with a richer DTO.
	Features feature.Set `json:"features"`
	// Impersonation is non-null ONLY while a platform admin is acting inside
	// this organization, so the tenant shell can render the support banner
	// (PRD SU-43). It is populated by Handler.Me from
	// web.ImpersonationFrom(r.Context()); an ordinary session leaves it nil.
	Impersonation *ImpersonationState `json:"impersonation"`
}

// ImpersonationState is the `impersonation` object on GET /auth/me. It restates
// what the X-Impersonation-Session header already carries, in the payload the
// shell already fetches, because a banner that depends on reading a response
// header is a banner that will eventually not render.
type ImpersonationState struct {
	ID           uuid.UUID `json:"id"`
	Organization OrgRef    `json:"organization"`
	Writable     bool      `json:"writable"`
	StartedAt    time.Time `json:"started_at"`
	ExpiresAt    time.Time `json:"expires_at"`
}

// OrgRef is the {id, name} pair inside ImpersonationState.
type OrgRef struct {
	ID   uuid.UUID `json:"id"`
	Name string    `json:"name"`
}

// SignupInput is the POST /auth/signup body.
type SignupInput struct {
	FullName         string  `json:"full_name" validate:"required,min=1,max=120"`
	Email            string  `json:"email"     validate:"required"`
	Password         string  `json:"password"  validate:"required"`
	OrganizationName string  `json:"organization_name" validate:"omitempty,max=80"`
	InvitationToken  *string `json:"invitation_token"`
}

// SignupResult is the 201 body of POST /auth/signup.
type SignupResult struct {
	User                UserDTO `json:"user"`
	Organization        OrgDTO  `json:"organization"`
	EmailVerification   string  `json:"email_verification"`
	JoinedViaInvitation bool    `json:"joined_via_invitation,omitempty"`
}

// LoginInput is the POST /auth/login body.
type LoginInput struct {
	Email          string     `json:"email"    validate:"required"`
	Password       string     `json:"password" validate:"required"`
	OrganizationID *uuid.UUID `json:"organization_id"`
}

// TokenInput carries a single opaque token. Deliberately NOT `required`: an
// empty token must produce the same indistinguishable invalid_or_expired
// response as a wrong or already-used one.
type TokenInput struct {
	Token string `json:"token"`
}

// EmailInput carries a single address.
type EmailInput struct {
	Email string `json:"email" validate:"required"`
}

// ResetPasswordInput is the POST /auth/reset-password body.
type ResetPasswordInput struct {
	Token    string `json:"token"    validate:"required"`
	Password string `json:"password" validate:"required"`
}

// OrganizationInput is the POST /onboarding/organization body, used by an OAuth
// user who has no organization yet.
type OrganizationInput struct {
	Name string `json:"name" validate:"required,min=1,max=80"`
}

// SessionTokens are the three values written to cookies.
type SessionTokens struct {
	Access  string
	Refresh string
	CSRF    string
}

// RequestMeta is the client fingerprint stored with a refresh token.
type RequestMeta struct {
	UserAgent string
	IP        string
}

// VerifyEmailResult is the 200 body of POST /auth/verify-email.
type VerifyEmailResult struct {
	Verified bool `json:"verified"`
}

// RefreshResult is the 200 body of POST /auth/refresh.
type RefreshResult struct {
	ExpiresIn int `json:"expires_in"`
}

// StatusResult is the generic accepted body.
type StatusResult struct {
	Status string `json:"status"`
}
