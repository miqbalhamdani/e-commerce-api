package feature

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/escape/e-commerce-api/db"
)

// State is one row of GET /admin/orgs/:id/features. It is NEVER serialised into
// a tenant response: the only flag data a tenant session receives is the four
// booleans of feature.Set inside GET /auth/me.
type State struct {
	Key     Key  `json:"key"`
	Enabled bool `json:"enabled"`
	Default bool `json:"default"`
	// IsDefault is true when NO explicit row exists for this organization, i.e.
	// Enabled came from the shipped default. It flips to false the first time an
	// admin sets a value — even a value equal to the default.
	IsDefault bool `json:"is_default"`
	// CanDisable is false when a BlocksDisable counter is non-zero. It is
	// meaningless for a key that is already off, and is reported as computed
	// rather than forced, so the console can render the same row either way.
	CanDisable bool `json:"can_disable"`
	// Usage is Label -> count for every counter registered against this key.
	// Never nil; empty for a key whose module has not shipped yet.
	Usage map[string]int `json:"usage"`
	// DisableBlockedReason is the human sentence to show beside a disabled
	// toggle. Non-nil exactly when CanDisable is false.
	DisableBlockedReason *string `json:"disable_blocked_reason,omitempty"`
}

// Change is the before/after pair the platform-admin console needs to fill
// platform_audit_logs.before and .after. Before is the state as it was read at
// the top of the same transaction that performed the write, so the pair is
// always internally consistent — there is no window in which another writer
// could slip between the read and the write.
type Change struct {
	Key    Key   `json:"key"`
	Before State `json:"before"`
	After  State `json:"after"`
}

// InUseError carries what the 409 needs. The platform-admin handler maps it to
//
//	web.Conflict(e.Reason, map[string]any{"feature": e.Key, "product_count": e.Count})
//
// with code FEATURE_IN_USE.
type InUseError struct {
	Key    Key
	Count  int
	Reason string
}

func (e *InUseError) Error() string {
	return fmt.Sprintf("feature: %s is in use by %d records: %s", e.Key, e.Count, e.Reason)
}

// ---------------------------------------------------------------------------
// Read
// ---------------------------------------------------------------------------

// List returns every key in catalogue order with its resolved state and usage.
// It runs inside a transaction the caller opened for the TARGET organization
// with db.WithTenantTxAs — RLS is what scopes it, so there is no organization
// argument and none may be added.
func List(ctx context.Context, tx pgx.Tx) ([]State, error) {
	explicit, err := scanOverrides(ctx, tx)
	if err != nil {
		return nil, err
	}
	out := make([]State, 0, len(order))
	for _, k := range order {
		s, err := stateOf(ctx, tx, k, explicit)
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, nil
}

// ListForOrg is List with the transaction opened for the caller. Use it when
// nothing else needs to happen in the same transaction.
func ListForOrg(ctx context.Context, pool *pgxpool.Pool, orgID uuid.UUID) ([]State, error) {
	return db.WithTenantTxAs(ctx, pool, orgID, uuid.Nil, func(tx pgx.Tx) ([]State, error) {
		return List(ctx, tx)
	})
}

// StateOf returns the single row for k. Same transaction rules as List.
func StateOf(ctx context.Context, tx pgx.Tx, k Key) (State, error) {
	if !k.Valid() {
		return State{}, fmt.Errorf("%w: %q", ErrUnknownKey, string(k))
	}
	explicit, err := scanOverrides(ctx, tx)
	if err != nil {
		return State{}, err
	}
	return stateOf(ctx, tx, k, explicit)
}

func stateOf(ctx context.Context, tx pgx.Tx, k Key, explicit map[string]bool) (State, error) {
	enabled, isExplicit := explicit[string(k)]
	if !isExplicit {
		enabled = Default(k)
	}
	u, err := UsageFor(ctx, tx, k)
	if err != nil {
		return State{}, err
	}
	return State{
		Key:                  k,
		Enabled:              enabled,
		Default:              Default(k),
		IsDefault:            !isExplicit,
		CanDisable:           u.BlockingCount == 0,
		Usage:                u.Counts,
		DisableBlockedReason: u.BlockedReason,
	}, nil
}

// ---------------------------------------------------------------------------
// Write
// ---------------------------------------------------------------------------

const setSQL = `
insert into organization_features (organization_id, feature, enabled, updated_by)
values ($1::uuid, $2::feature_key, $3, $4)
    on conflict (organization_id, feature)
    do update set enabled = excluded.enabled,
                  updated_by = excluded.updated_by
returning enabled`

// SetForOrg records an explicit choice for orgID and returns the before/after
// pair the console writes into platform_audit_logs.before / .after.
//
// (The name is SetForOrg, not Set: Set is the resolved flag-map TYPE in this
// package. The explicit orgID is not decoration — see the tenant check below.)
//
// It runs inside a transaction the caller opened with
// db.WithTenantTxAs(ctx, pool, orgID, uuid.Nil, ...) — the target organization
// is one the platform session already proved it may act on. orgID is passed
// again here and CHECKED against the transaction's tenant variable, so a caller
// that opened the transaction as the wrong tenant fails loudly instead of
// writing a correct-looking row for the wrong organization.
//
// adminID is a platform_admins id and is stored in updated_by WITHOUT a foreign
// key (that table ships in 0009). Never pass a tenant users.id.
//
// Returns *InUseError when enabled == false and a BlocksDisable counter is
// non-zero. ENABLING IS NEVER BLOCKED. Setting a value equal to the current
// resolved value still WRITES a row — an explicit choice is recorded even when
// it matches the default, so is_default flips to false (FEAT-T02).
//
// The usage check and the write happen in ONE transaction, so a variant inserted
// concurrently cannot slip past the block; two concurrent admin toggles
// serialise on the primary key with no advisory lock.
//
// There is deliberately no force parameter, and no variadic option that could
// grow into one (FEAT-T05). Adding one would be a visible signature change.
func SetForOrg(ctx context.Context, tx pgx.Tx, orgID uuid.UUID, k Key, enabled bool, adminID uuid.UUID) (Change, error) {
	if !k.Valid() {
		return Change{}, fmt.Errorf("%w: %q", ErrUnknownKey, string(k))
	}
	if err := assertTenant(ctx, tx, orgID); err != nil {
		return Change{}, err
	}

	explicit, err := scanOverrides(ctx, tx)
	if err != nil {
		return Change{}, err
	}
	before, err := stateOf(ctx, tx, k, explicit)
	if err != nil {
		return Change{}, err
	}

	if !enabled {
		u, err := UsageFor(ctx, tx, k)
		if err != nil {
			return Change{}, err
		}
		if u.BlockingCount > 0 {
			reason := defaultBlockedReason(k, u.BlockingCount)
			if u.BlockedReason != nil {
				reason = *u.BlockedReason
			}
			return Change{}, &InUseError{Key: k, Count: u.BlockingCount, Reason: reason}
		}
	}

	var updaterID any
	if adminID != uuid.Nil {
		updaterID = adminID
	}
	var written bool
	if err := tx.QueryRow(ctx, setSQL, orgID, string(k), enabled, updaterID).Scan(&written); err != nil {
		return Change{}, fmt.Errorf("feature: set %s: %w", k, err)
	}

	after := before
	after.Enabled = written
	after.IsDefault = false
	// Usage is unchanged by a flag write — nothing in this package touches module
	// data — so the counters read at the top of this transaction still hold.
	return Change{Key: k, Before: before, After: after}, nil
}

// There is deliberately NO pool-taking convenience form of SetForOrg. The
// platform-admin console must write its audit row (activity.Record, and
// platform_audit_logs in 0009) in the SAME transaction as the flag change, so a
// helper that opens and closes its own transaction could only be used wrongly.
// Open it yourself:
//
//	db.WithTenantTxAs(ctx, pool, targetOrgID, uuid.Nil, func(tx pgx.Tx) (any, error) {
//	    ch, err := feature.SetForOrg(ctx, tx, targetOrgID, k, enabled, adminID)
//	    if err != nil { return nil, err }
//	    return nil, activity.Record(ctx, tx, "feature", ..., "updated", diff(ch))
//	})

// assertTenant refuses to write when the transaction's tenant variable is not
// orgID. RLS WITH CHECK would already reject a cross-tenant INSERT, but this
// turns a confusing constraint error into a precise one and covers the case
// where the caller opened the transaction for the WRONG organization and the
// write would therefore have succeeded — against the wrong tenant.
func assertTenant(ctx context.Context, tx pgx.Tx, orgID uuid.UUID) error {
	var current *uuid.UUID
	if err := tx.QueryRow(ctx, `select app_current_org()`).Scan(&current); err != nil {
		return fmt.Errorf("feature: read tenant: %w", err)
	}
	if current == nil {
		return db.ErrNoTenant
	}
	if *current != orgID {
		return fmt.Errorf("feature: transaction tenant %s does not match target organization %s",
			*current, orgID)
	}
	return nil
}
