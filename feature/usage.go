package feature

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Counter is one number the admin console quotes back ("88 links will be hidden
// but kept"). Label is the key it appears under in the admin usage object.
type Counter struct {
	Label string // e.g. "products_with_variants"
	Table string // probed with to_regclass; absent table => this counter is 0
	Query string // returns ONE integer, takes NO arguments; RLS scopes it

	// BlocksDisable makes a non-zero count refuse the disable (409 FEATURE_IN_USE).
	// Only variants sets this. Everything else hides freely (FEAT-T06).
	BlocksDisable bool
	// Reason renders the human sentence for a blocked disable, given the count.
	Reason func(n int) string
}

var (
	usageMu  sync.RWMutex
	counters = map[Key][]Counter{}
)

// RegisterUsage attaches counters to a key. Called from an init() in the module
// that OWNS the table, exactly like plan.RegisterCount:
//
//	// brand/model.go — a LATER run
//	func init() {
//	    feature.RegisterUsage(feature.Brands, feature.Counter{
//	        Label: "brands", Table: "brands",
//	        Query: `select count(*) from brands`,
//	    })
//	}
//
// Registration is additive and idempotent per Label: re-registering a Label
// replaces it rather than double-counting, so a package imported twice (or a
// test that re-registers) cannot inflate a count. A key with no registered
// counter reports an EMPTY usage object and can_disable = true.
//
// Panics on an unknown key or an empty Label — a typo must not become a counter
// nobody ever runs.
func RegisterUsage(k Key, cs ...Counter) {
	if !k.Valid() {
		panic("feature: RegisterUsage for unknown key " + string(k))
	}
	usageMu.Lock()
	defer usageMu.Unlock()
	for _, c := range cs {
		if c.Label == "" {
			panic("feature: RegisterUsage with an empty Label for key " + string(k))
		}
		existing := counters[k]
		replaced := false
		for i := range existing {
			if existing[i].Label == c.Label {
				existing[i] = c
				replaced = true
				break
			}
		}
		if !replaced {
			existing = append(existing, c)
		}
		counters[k] = existing
	}
}

// registered returns a snapshot of k's counters in Label order, so the usage
// object and any blocked reason are deterministic regardless of import order.
func registered(k Key) []Counter {
	usageMu.RLock()
	defer usageMu.RUnlock()
	out := append([]Counter(nil), counters[k]...)
	sort.Slice(out, func(i, j int) bool { return out[i].Label < out[j].Label })
	return out
}

// Usage is the result of running every counter registered for one key.
type Usage struct {
	// Counts maps Label -> count. Never nil, may be empty.
	Counts map[string]int
	// BlockingCount is the sum over counters with BlocksDisable set.
	BlockingCount int
	// BlockedReason is nil when BlockingCount == 0.
	BlockedReason *string
}

// UsageFor runs every registered counter for k inside the caller's transaction.
//
// Each counter's Table is probed with to_regclass first, the pattern plan.count
// already uses. An ABSENT table counts as zero — never an error, and never an
// aborted transaction. That is what makes the 409 FEATURE_IN_USE rule correct
// today with product_variants nonexistent: disabling variants on an empty
// schema succeeds, and starts being blocked the moment the variants run lands
// its migration and its init(), with no edit to this package.
func UsageFor(ctx context.Context, tx pgx.Tx, k Key) (Usage, error) {
	out := Usage{Counts: map[string]int{}}
	if !k.Valid() {
		return out, fmt.Errorf("%w: %q", ErrUnknownKey, string(k))
	}

	var reasons []string
	for _, c := range registered(k) {
		n, err := runCounter(ctx, tx, c)
		if err != nil {
			return Usage{Counts: map[string]int{}}, err
		}
		out.Counts[c.Label] = n
		if c.BlocksDisable && n > 0 {
			out.BlockingCount += n
			if c.Reason != nil {
				reasons = append(reasons, c.Reason(n))
			}
		}
	}
	if out.BlockingCount > 0 {
		msg := defaultBlockedReason(k, out.BlockingCount)
		if len(reasons) > 0 {
			msg = joinSentences(reasons)
		}
		out.BlockedReason = &msg
	}
	return out, nil
}

func runCounter(ctx context.Context, tx pgx.Tx, c Counter) (int, error) {
	if c.Table != "" {
		var exists bool
		if err := tx.QueryRow(ctx, `select to_regclass($1) is not null`, c.Table).Scan(&exists); err != nil {
			return 0, fmt.Errorf("feature: probe %s: %w", c.Table, err)
		}
		if !exists {
			return 0, nil
		}
	}
	var n int
	if err := tx.QueryRow(ctx, c.Query).Scan(&n); err != nil {
		return 0, fmt.Errorf("feature: count %s: %w", c.Label, err)
	}
	return n, nil
}

func defaultBlockedReason(k Key, n int) string {
	return fmt.Sprintf("%d records still use this module. They must be removed first.", n)
}

func joinSentences(parts []string) string {
	out := parts[0]
	for _, p := range parts[1:] {
		out += " " + p
	}
	return out
}

// ---------------------------------------------------------------------------
// Boot probe
// ---------------------------------------------------------------------------

// ErrSchemaMissing is returned by EnsureSchema when organization_features is
// absent. It is deliberately fatal at startup.
var ErrSchemaMissing = errors.New("feature: organization_features is missing")

// EnsureSchema refuses to let the process start when migration 0008 has not been
// applied.
//
// Why this exists. web.Tenant resolves the flag map in the query it already runs
// on EVERY authenticated request. If organization_features is absent, that query
// errors and every authenticated request answers 500 — not just the gated ones.
// There is no runtime migrator (migrations apply only through the docker-compose
// initdb mount, i.e. on a fresh volume, ADR 0023 q11), so an out-of-date volume
// is a realistic and total outage rather than a theoretical one.
//
// Failing here converts that into a refused deploy with an actionable message.
// The alternative — a second, tolerant SQL variant inside web.Tenant — would
// mean shipping a code path in which every module silently reads as its default
// on a half-migrated database, which is exactly the kind of quiet wrong answer
// the fail-closed design everywhere else in this feature avoids.
//
// Call it from cmd/api and cmd/worker after db.Open and before serving.
func EnsureSchema(ctx context.Context, pool *pgxpool.Pool) error {
	var exists bool
	if err := pool.QueryRow(ctx,
		`select to_regclass('organization_features') is not null`).Scan(&exists); err != nil {
		return fmt.Errorf("feature: probe organization_features: %w", err)
	}
	if !exists {
		return fmt.Errorf("%w: migration 0008_organization_features.sql has not been applied. "+
			"Every authenticated request resolves module flags from this table, so the API "+
			"cannot serve without it. Apply the migration set — see docs/02 §7.1 for the "+
			"runbook; there is no runtime migrator, so a stale database volume must be "+
			"re-initialised or the file applied by hand", ErrSchemaMissing)
	}
	return nil
}
