package dashboard

import (
	"context"
	"log/slog"
	"sync/atomic"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/redis/go-redis/v9"
)

// Counts is the CATALOG measure. Every field counts every row: an archived
// product is still in the catalog and still shown on the dashboard's by-status
// breakdown, so hiding it from the total would contradict the same response.
//
// This is not the quota measure and must never be used as one.
// plan.Usage(ctx, tx) is the single authority for every quota number: it runs
// in the caller's transaction, uncached, and products has registered
// archived-excluded semantics with plan.RegisterCount. A cached count must
// never gate an enforcement decision — 60s of staleness is invisible on a
// progress bar and is a real defect on a downgrade check.
//
// The relationship between the two is asserted, not assumed:
// TestCatalogCountsMatchPlanUsage in tests/ requires
// ByStatus["draft"]+ByStatus["active"] == plan.Usage()[ResourceProducts].Used.
// If products ever changes its registered query, that test fails loudly rather
// than letting one screen show two different product counts.
type Counts struct {
	Products   int            // all product rows, archived included
	Categories int            // all category rows
	ByStatus   map[string]int // draft / active / archived — always all three keys
	Users      int            // memberships. NOT in the HTTP response.
}

// CountCatalog runs the catalog aggregates inside the caller's tenant
// transaction. Exported for features that already hold a pgx.Tx and want the
// numbers without a second round trip; the HTTP handler uses the same code
// path.
//
// It writes no count(*) that duplicates plan.Usage's quota semantics.
func CountCatalog(ctx context.Context, tx pgx.Tx) (Counts, error) {
	return countCatalog(ctx, tx)
}

// ---------------------------------------------------------------------------
// The cross-feature invalidation seam
// ---------------------------------------------------------------------------

// registered is the process-wide Redis client used by InvalidateCounts.
//
// A package-level registry rather than an injected dependency, deliberately:
// InvalidateCounts is called from four features that have no other reason to
// hold a Redis handle (products, categories, csv-import, team-settings), and
// threading a client through each of their constructors would be four
// signature changes to shipped code for one best-effort DEL. The zero value is
// useful — a nil client makes InvalidateCounts a no-op, which is the correct
// behaviour for a fail-open cache and for any test that never wires Redis.
var registered atomic.Pointer[redis.Client]

// UseRedis registers the client InvalidateCounts deletes through. Called once
// from server.New (via New); safe to call again, last write wins.
func UseRedis(rdb *redis.Client) { registered.Store(rdb) }

// InvalidateCounts drops one org's cached counts.
//
// CALL IT AFTER THE MUTATING TRANSACTION COMMITS, never inside it. Deleting a
// key on a transaction that then rolls back is a harmless extra cache miss,
// whereas deleting before commit lets a concurrent reader repopulate the
// pre-commit value and pin it for a full TTL. The residual race — a reader
// landing between commit and DEL — is bounded by the 60s TTL, which is exactly
// what the TTL is for.
//
// orgID must come from the verified identity (web.MustIdent(ctx).OrgID or the
// worker's auth.TenantRef), never from a path, query or header value. That is
// the only tenant-isolation control the cache layer has.
//
// A failure is logged here and also returned, so the normal call site is
// `_ = dashboard.InvalidateCounts(ctx, orgID)` and still leaves a trace. Never
// fail the mutation on it: the mutation already committed, and the stale entry
// expires within 60s regardless.
func InvalidateCounts(ctx context.Context, orgID uuid.UUID) error {
	rdb := registered.Load()
	if rdb == nil || orgID == uuid.Nil {
		return nil
	}
	if err := rdb.Del(ctx, countsKey(orgID)).Err(); err != nil {
		slog.Warn("dashboard: invalidate counts", "org_id", orgID, "error", err)
		return err
	}
	return nil
}
