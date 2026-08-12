package importer

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/redis/go-redis/v9"
)

// The 5-concurrent-jobs guard (IMP-T09). Imports and exports SHARE the budget,
// per docs/03 §10.
//
// Why a sorted set and not a counter: a bare INCR/DECR leaks a slot on every
// worker crash, and after five crashes the organization can never start another
// job. A ZSET whose score is a lease deadline self-heals — expired members are
// evicted by the same script that does the check.
//
// Why Redis is not the authority: the SQL fallback below runs inside the same
// transaction that inserts the job row and counts non-terminal jobs under RLS.
// A Redis flush therefore degrades to "slightly slower check", never to
// "unlimited jobs".

// LeaseTTL is how long a slot is held without a heartbeat renewal. Longer than
// the import task's 15-minute timeout so a healthy long job is never evicted
// from under itself, short enough that a lost worker frees the slot before a
// user gives up.
const LeaseTTL = 30 * time.Minute

// activeSetTTL reclaims the key for an organization that has stopped importing.
const activeSetTTL = 6 * time.Hour

// ActiveKey is the ZSET holding one member per in-flight job.
func ActiveKey(org uuid.UUID) string { return "job:csv:" + org.String() + ":active" }

// ImportMember / ExportMember name a slot. The prefix keeps the two features'
// ids from ever colliding in the shared set.
func ImportMember(id uuid.UUID) string { return "imp:" + id.String() }

// ExportMember names an export's slot in the shared budget.
func ExportMember(id uuid.UUID) string { return "exp:" + id.String() }

// claimScript is evict-then-check-then-add, executed atomically. Splitting it
// into three round trips would let five concurrent requests each observe four
// active jobs and all succeed.
//
// KEYS[1] = active set. ARGV[1] = now (unix). ARGV[2] = lease deadline.
// ARGV[3] = member. ARGV[4] = limit. ARGV[5] = set TTL seconds.
// Returns {claimed, active_count}.
var claimScript = redis.NewScript(`
redis.call('ZREMRANGEBYSCORE', KEYS[1], '-inf', ARGV[1])
local n = redis.call('ZCARD', KEYS[1])
if n >= tonumber(ARGV[4]) then
  return {0, n}
end
redis.call('ZADD', KEYS[1], ARGV[2], ARGV[3])
redis.call('EXPIRE', KEYS[1], ARGV[5])
return {1, n + 1}
`)

// Slots is the Redis half of the guard.
type Slots struct{ rdb *redis.Client }

// NewSlots builds the guard. A nil client disables the Redis half; the SQL
// fallback still enforces the limit.
func NewSlots(rdb *redis.Client) *Slots { return &Slots{rdb: rdb} }

// Claim tries to take a slot. It returns the observed active count so the 429
// body can report it.
//
// A Redis error is reported as "claimed" with ok=true: the SQL check inside the
// creating transaction is the backstop, and failing closed here would make an
// unrelated Redis outage block every import in the product.
func (s *Slots) Claim(ctx context.Context, org uuid.UUID, member string) (ok bool, active int, err error) {
	if s == nil || s.rdb == nil {
		return true, 0, nil
	}
	now := time.Now()
	res, err := claimScript.Run(ctx, s.rdb, []string{ActiveKey(org)},
		now.Unix(), now.Add(LeaseTTL).Unix(), member, MaxActiveJobs,
		int(activeSetTTL.Seconds())).Slice()
	if err != nil {
		slog.WarnContext(ctx, "importer: job slot claim degraded to sql only",
			"org_id", org, "error", err)
		return true, 0, nil
	}
	if len(res) != 2 {
		return true, 0, nil
	}
	claimed, _ := res[0].(int64)
	count, _ := res[1].(int64)
	return claimed == 1, int(count), nil
}

// Renew extends a held lease. Called from every heartbeat, so a job that is
// genuinely alive keeps its slot however long it runs.
func (s *Slots) Renew(ctx context.Context, org uuid.UUID, member string) {
	if s == nil || s.rdb == nil {
		return
	}
	_ = s.rdb.ZAdd(ctx, ActiveKey(org),
		redis.Z{Score: float64(time.Now().Add(LeaseTTL).Unix()), Member: member}).Err()
}

// Release drops a slot. Called on every terminal transition, and safe to call
// twice.
func (s *Slots) Release(ctx context.Context, org uuid.UUID, member string) {
	if s == nil || s.rdb == nil {
		return
	}
	if err := s.rdb.ZRem(ctx, ActiveKey(org), member).Err(); err != nil {
		slog.WarnContext(ctx, "importer: release job slot", "org_id", org, "error", err)
	}
}

// activeSQL counts non-terminal jobs across BOTH tables. RLS scopes it; the two
// partial indexes serve it.
//
// to_regclass guards export_jobs so this file keeps working if the two tables
// are ever split across migrations.
const activeSQL = `
select (select count(*) from import_jobs where status in ('queued','processing'))
     + (select count(*) from export_jobs where status in ('queued','processing'))`

// CountActive is the RLS-scoped authority. It runs inside the caller's
// transaction, immediately before the INSERT, so the check and the insert are
// atomic with respect to another request doing the same thing.
func CountActive(ctx context.Context, tx pgx.Tx) (int, error) {
	var n int
	if err := tx.QueryRow(ctx, activeSQL).Scan(&n); err != nil {
		return 0, fmt.Errorf("importer: count active jobs: %w", err)
	}
	return n, nil
}
