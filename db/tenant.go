package db

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type ctxKey int

const (
	ctxKeyOrg ctxKey = iota
	ctxKeyUser
)

// ErrNoTenant is returned by WithTenantTx when the context carries no
// organization. web.ErrorFrom maps it to 401 UNAUTHENTICATED.
var ErrNoTenant = errors.New("db: no tenant in context")

// WithOrg returns a context carrying the tenant identity. It is called by the
// web.Tenant middleware for HTTP requests and by worker tasks that rebuild
// tenant context from a task payload. Stores never call it.
func WithOrg(ctx context.Context, orgID, userID uuid.UUID) context.Context {
	ctx = context.WithValue(ctx, ctxKeyOrg, orgID)
	return context.WithValue(ctx, ctxKeyUser, userID)
}

// OrgFrom returns the organization id in the context, if any.
func OrgFrom(ctx context.Context) (uuid.UUID, bool) {
	v, ok := ctx.Value(ctxKeyOrg).(uuid.UUID)
	return v, ok && v != uuid.Nil
}

// UserFrom returns the acting user id in the context, if any.
func UserFrom(ctx context.Context) (uuid.UUID, bool) {
	v, ok := ctx.Value(ctxKeyUser).(uuid.UUID)
	return v, ok && v != uuid.Nil
}

const setTenantSQL = `select set_config('app.current_org', $1, true),
                             set_config('app.current_user', $2, true)`

// WithTenantTx runs fn inside a transaction with app.current_org and
// app.current_user set transaction-locally from the context. Returns
// ErrNoTenant when the context has no organization, so a store can never
// accidentally run untenanted.
//
// Nested calls are not supported: one handler -> one store call -> one tx.
func WithTenantTx[T any](ctx context.Context, pool *pgxpool.Pool, fn func(pgx.Tx) (T, error)) (T, error) {
	var zero T
	orgID, ok := OrgFrom(ctx)
	if !ok {
		return zero, ErrNoTenant
	}
	userID, _ := UserFrom(ctx)
	return WithTenantTxAs(ctx, pool, orgID, userID, fn)
}

// WithTenantTxAs is WithTenantTx with an explicit organization. Used by signup
// and invite-accept (where the org is created inside the transaction and is not
// yet in the context) and by background worker tasks that rebuild tenant
// context from a task payload.
func WithTenantTxAs[T any](ctx context.Context, pool *pgxpool.Pool, orgID, userID uuid.UUID, fn func(pgx.Tx) (T, error)) (T, error) {
	var zero T
	if orgID == uuid.Nil {
		return zero, ErrNoTenant
	}
	userArg := ""
	if userID != uuid.Nil {
		userArg = userID.String()
	}
	return runTx(ctx, pool, func(tx pgx.Tx) (T, error) {
		if _, err := tx.Exec(ctx, setTenantSQL, orgID.String(), userArg); err != nil {
			var z T
			return z, fmt.Errorf("db: set tenant: %w", err)
		}
		return fn(tx)
	})
}

// WithTx runs fn in a transaction with no tenant variable set. ONLY for the
// non-RLS auth tables: users, refresh_tokens, one_time_tokens.
func WithTx[T any](ctx context.Context, pool *pgxpool.Pool, fn func(pgx.Tx) (T, error)) (T, error) {
	return runTx(ctx, pool, fn)
}

func runTx[T any](ctx context.Context, pool *pgxpool.Pool, fn func(pgx.Tx) (T, error)) (result T, err error) {
	var zero T
	tx, err := pool.Begin(ctx)
	if err != nil {
		return zero, fmt.Errorf("db: begin: %w", err)
	}

	committed := false
	defer func() {
		if p := recover(); p != nil {
			_ = tx.Rollback(context.WithoutCancel(ctx))
			panic(p)
		}
		if !committed {
			_ = tx.Rollback(context.WithoutCancel(ctx))
		}
	}()

	out, err := fn(tx)
	if err != nil {
		return zero, err
	}
	if err := tx.Commit(ctx); err != nil {
		return zero, fmt.Errorf("db: commit: %w", err)
	}
	committed = true
	return out, nil
}
