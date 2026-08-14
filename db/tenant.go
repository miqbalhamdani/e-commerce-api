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
	ctxKeyGuards
	ctxKeyImpersonation
)

// ErrOrgSuspended and ErrImpersonationReadOnly are the two reasons a tenant
// transaction can be forced read-only. web.ErrorFrom maps them to
// 403 ORG_SUSPENDED and 403 IMPERSONATION_READ_ONLY.
var (
	ErrOrgSuspended          = errors.New("db: organization is suspended")
	ErrImpersonationReadOnly = errors.New("db: impersonation session is read-only")
)

// Guards are transaction-level restrictions carried on the request context.
//
// The chokepoint is here, at BEGIN, and not in a middleware or a handler: when
// ReadOnly is set, WithTenantTxAs issues SET TRANSACTION READ ONLY and POSTGRES
// refuses every INSERT/UPDATE/DELETE with SQLSTATE 25006 — including one written
// by a handler that has never heard of suspension. A handler that forgets the
// rule cannot exist.
//
// set_config(..., true) is not a write and works fine in a read-only
// transaction. activity.Record IS a write and therefore correctly fails too: a
// blocked mutation leaves no log entry.
type Guards struct {
	ReadOnly bool
	// Cause is the sentinel a 25006 is translated back into, so the caller gets
	// "your organization is suspended" rather than a raw SQLSTATE.
	Cause error
	// Impersonation is attribution only. Nothing authorizes on it.
	Impersonation *ImpersonationRef
}

// ImpersonationRef is the attribution activity.Record stamps onto every row a
// platform admin writes inside a tenant. It is read from the CONTEXT, never
// from a parameter or a request field, so there is no API by which a caller can
// suppress it.
type ImpersonationRef struct {
	AdminID uuid.UUID
	Email   string
}

// WithGuards returns a context carrying g.
func WithGuards(ctx context.Context, g Guards) context.Context {
	ctx = context.WithValue(ctx, ctxKeyGuards, g)
	if g.Impersonation != nil {
		ctx = context.WithValue(ctx, ctxKeyImpersonation, *g.Impersonation)
	}
	return ctx
}

// GuardsFrom returns the transaction guards in the context, if any.
func GuardsFrom(ctx context.Context) (Guards, bool) {
	v, ok := ctx.Value(ctxKeyGuards).(Guards)
	return v, ok
}

// ImpersonationFrom returns the impersonation attribution in the context.
func ImpersonationFrom(ctx context.Context) (ImpersonationRef, bool) {
	v, ok := ctx.Value(ctxKeyImpersonation).(ImpersonationRef)
	return v, ok && v.AdminID != uuid.Nil
}

// readOnlySQLState is Postgres' read_only_sql_transaction.
const readOnlySQLState = "25006"

// IsReadOnlyViolation reports whether err is a write attempted in a read-only
// transaction.
func IsReadOnlyViolation(err error) bool {
	pgErr, ok := PgError(err)
	return ok && pgErr.Code == readOnlySQLState
}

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
	guards, _ := GuardsFrom(ctx)
	out, err := runTx(ctx, pool, func(tx pgx.Tx) (T, error) {
		// SET TRANSACTION READ ONLY must be the first statement of the
		// transaction, before set_config. Postgres then refuses every write for
		// the rest of it, which is the whole point: the guarantee does not
		// depend on any handler remembering.
		if guards.ReadOnly {
			if _, err := tx.Exec(ctx, `set transaction read only`); err != nil {
				var z T
				return z, fmt.Errorf("db: set read only: %w", err)
			}
		}
		if _, err := tx.Exec(ctx, setTenantSQL, orgID.String(), userArg); err != nil {
			var z T
			return z, fmt.Errorf("db: set tenant: %w", err)
		}
		return fn(tx)
	})
	if err != nil && guards.Cause != nil && IsReadOnlyViolation(err) {
		// Translate the SQLSTATE back into the guard that caused it, so the
		// caller renders "your organization is suspended" rather than a 500.
		return zero, guards.Cause
	}
	return out, err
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
