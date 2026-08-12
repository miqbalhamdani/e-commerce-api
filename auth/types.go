package auth

import (
	"time"

	"github.com/google/uuid"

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
}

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
