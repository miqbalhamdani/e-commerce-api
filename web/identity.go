package web

import (
	"context"

	"github.com/google/uuid"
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
	UserID    uuid.UUID
	OrgID     uuid.UUID
	Role      Role
	SessionID uuid.UUID // refresh family_id
	Email     string
	Epoch     int
	ReadOnly  bool // organization is past_due beyond its grace window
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
