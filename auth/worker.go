package auth

import (
	"context"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/escape/e-commerce-api/db"
	"github.com/escape/e-commerce-api/web"
)

// ---------------------------------------------------------------------------
// Worker tenant context
//
// A background task carries its tenant in its own payload, not in an HTTP
// request. These two helpers are the generic path every worker task uses —
// thumbnails, CSV import, CSV export, scheduled jobs — so that task code runs
// RLS-correct SQL with the same guarantees as a handler.
// ---------------------------------------------------------------------------

// TenantRef is the tenant slice of a task payload. Embed it in any asynq task
// struct that touches tenant-owned tables:
//
//	type ThumbnailTask struct {
//	    auth.TenantRef
//	    ImageID uuid.UUID `json:"image_id"`
//	}
type TenantRef struct {
	OrganizationID uuid.UUID `json:"organization_id"`
	UserID         uuid.UUID `json:"user_id"`
	Role           web.Role  `json:"role,omitempty"`
}

// ContextWithOrg rebuilds full tenant context from a task payload. The returned
// context satisfies everything shared code expects: db.OrgFrom / db.UserFrom
// (so db.WithTenantTx works and activity.Record attributes the action) and
// web.Ident / web.MustIdent (so shared helpers that read the identity work
// unchanged). Role may be empty when the task acts as the system.
func ContextWithOrg(ctx context.Context, orgID, userID uuid.UUID, role web.Role) context.Context {
	ctx = db.WithOrg(ctx, orgID, userID)
	return web.WithIdentity(ctx, web.Identity{
		UserID: userID,
		OrgID:  orgID,
		Role:   role,
	})
}

// ContextFromRef is ContextWithOrg for an unmarshalled payload.
func ContextFromRef(ctx context.Context, ref TenantRef) context.Context {
	return ContextWithOrg(ctx, ref.OrganizationID, ref.UserID, ref.Role)
}

// RunAsTenant runs fn inside a tenant transaction for the organization named by
// ref, with app.current_org and app.current_user set transaction-locally. This
// is the only supported way for a worker task to write tenant-owned rows.
//
//	out, err := auth.RunAsTenant(ctx, pool, task.TenantRef,
//	    func(ctx context.Context, tx pgx.Tx) (Result, error) { ... })
//
// The callback receives the tenant-aware context, so it can call
// activity.Record and plan.CheckLimit without extra plumbing.
func RunAsTenant[T any](ctx context.Context, pool *pgxpool.Pool, ref TenantRef,
	fn func(ctx context.Context, tx pgx.Tx) (T, error)) (T, error) {

	tctx := ContextFromRef(ctx, ref)
	return db.WithTenantTxAs(tctx, pool, ref.OrganizationID, ref.UserID,
		func(tx pgx.Tx) (T, error) { return fn(tctx, tx) })
}
