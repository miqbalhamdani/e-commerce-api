package web

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/escape/e-commerce-api/feature"
)

// Role is a membership role. There is no hierarchy: every route names the roles
// it allows explicitly.
type Role string

const (
	RoleAdmin   Role = "admin"
	RoleManager Role = "manager"
	RoleViewer  Role = "viewer"
)

// Valid reports whether r is one of the three known roles.
func (r Role) Valid() bool {
	switch r {
	case RoleAdmin, RoleManager, RoleViewer:
		return true
	}
	return false
}

// Identity is the resolved caller. Populated by Authenticate + Tenant.
type Identity struct {
	UserID uuid.UUID
	OrgID  uuid.UUID
	Role   Role
	// Features is the resolved module flag map: all catalogue keys present,
	// never nil after Tenant. It is deliberately a feature.Set (map[Key]bool)
	// and not a richer struct — booleans only, so no usage, default, is_default
	// or can_disable can reach a tenant response (FEAT-T13).
	//
	// A zero Identity (a worker context rebuilt by auth.ContextWithOrg, say) has
	// a nil Set, and Set.Enabled fails closed on nil, so a caller that forgets to
	// resolve sees everything off rather than everything on.
	Features  feature.Set
	SessionID uuid.UUID // refresh family_id
	Email     string
	Epoch     int
	ReadOnly  bool // organization is past_due beyond its grace window
}

// Impersonation is a live platform-admin session acting inside ONE tenant.
//
// It is not a privilege of its own: it names the single organization the
// ordinary tenant path will be scoped to, and whether writes are permitted. The
// data access itself runs as app_rw with app.current_org set — byte for byte the
// path a tenant's own request takes.
type Impersonation struct {
	ID        uuid.UUID
	AdminID   uuid.UUID
	Email     string
	OrgID     uuid.UUID
	OrgName   string
	Writable  bool
	StartedAt time.Time
	ExpiresAt time.Time
}

type impersonationKey struct{}

// WithImpersonation returns a context carrying imp. Set by AuthenticateWith at
// the moment the identity is established.
func WithImpersonation(ctx context.Context, imp Impersonation) context.Context {
	return context.WithValue(ctx, impersonationKey{}, imp)
}

// ImpersonationFrom returns the live impersonation, if this request is one.
func ImpersonationFrom(ctx context.Context) (Impersonation, bool) {
	v, ok := ctx.Value(impersonationKey{}).(Impersonation)
	return v, ok
}

type identityKey struct{}

// WithIdentity returns a context carrying ident. Middleware calls this;
// background worker tasks may call it to rebuild caller context.
func WithIdentity(ctx context.Context, ident Identity) context.Context {
	return context.WithValue(ctx, identityKey{}, ident)
}

// Ident returns the caller identity, if the request passed Authenticate.
func Ident(ctx context.Context) (Identity, bool) {
	v, ok := ctx.Value(identityKey{}).(Identity)
	return v, ok
}

// MustIdent returns the caller identity or panics. Only valid on routes mounted
// behind Authenticate + Tenant.
func MustIdent(ctx context.Context) Identity {
	v, ok := Ident(ctx)
	if !ok {
		panic("web: MustIdent called outside an authenticated route")
	}
	return v
}

// WithClaims returns a context carrying verified access-token claims. The tenant
// Authenticate sets it inline; the platform handler needs it exported because
// web.CSRF picks its cookie from the claims AUDIENCE.
func WithClaims(ctx context.Context, c *Claims) context.Context {
	return context.WithValue(ctx, claimsKey{}, c)
}
