package dashboard

import (
	"context"
	"encoding/json"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

// countsTTL is a CEILING, not the freshness mechanism. Freshness comes from
// InvalidateCounts firing after every mutating commit; DASH-T01 requires stats
// to be correct after CRUD and bulk operations, and 60 seconds is not correct.
// The TTL exists to bound the one race invalidation cannot close (a reader
// landing between commit and DEL) and to reclaim keys for idle orgs.
const countsTTL = 60 * time.Second

// countsVersion is the blob schema version. Bumping it makes every existing
// entry a miss rather than requiring a flush.
const countsVersion = 1

// countsKey is the reserved namespace from auth-tenancy-contract §10:
// cache:dash:{org_id}:counts.
//
// The org id ALWAYS comes from the verified identity. A cache key derived from
// request input is a cross-tenant read, and it is the single most common way an
// otherwise RLS-correct system leaks anyway.
func countsKey(orgID uuid.UUID) string {
	return "cache:dash:" + orgID.String() + ":counts"
}

// cachedCounts is the stored blob. Counts ONLY — no plan code, no limits, no
// role, no user data. That is what makes it safely shared by every member of
// the org, and it is why a plan change is reflected instantly: limits are
// resolved live from plans.json and are never cached.
type cachedCounts struct {
	V          int `json:"v"`
	Products   int `json:"products"`
	Categories int `json:"categories"`
	Draft      int `json:"draft"`
	Active     int `json:"active"`
	Archived   int `json:"archived"`
	Users      int `json:"users"`
}

func (b cachedCounts) counts() Counts {
	return Counts{
		Products:   b.Products,
		Categories: b.Categories,
		Users:      b.Users,
		ByStatus: map[string]int{
			"draft":    b.Draft,
			"active":   b.Active,
			"archived": b.Archived,
		},
	}
}

func blobOf(c Counts) cachedCounts {
	return cachedCounts{
		V:          countsVersion,
		Products:   c.Products,
		Categories: c.Categories,
		Draft:      c.ByStatus["draft"],
		Active:     c.ByStatus["active"],
		Archived:   c.ByStatus["archived"],
		Users:      c.Users,
	}
}

// countsCache is the fail-open wrapper around Redis.
//
// EVERY failure mode — miss, timeout, wrong shape, Redis down, no client at all
// — falls through to the live query and serves a correct response. A cache
// outage must never surface as a 500 or a 503 on this endpoint. That is why get
// returns (Counts, bool) and set returns nothing: there is no error for a
// caller to handle, because there is no error a caller should act on.
type countsCache struct{ rdb *redis.Client }

// get returns the cached counts and whether they were usable.
func (c *countsCache) get(ctx context.Context, orgID uuid.UUID) (Counts, bool) {
	if c == nil || c.rdb == nil {
		return Counts{}, false
	}
	raw, err := c.rdb.Get(ctx, countsKey(orgID)).Bytes()
	if err != nil {
		// redis.Nil is the ordinary miss; anything else is an outage. Both are
		// handled identically and neither is worth an error log on a read path
		// that is already correct without the cache.
		return Counts{}, false
	}
	var b cachedCounts
	if err := json.Unmarshal(raw, &b); err != nil || b.V != countsVersion {
		return Counts{}, false
	}
	return b.counts(), true
}

// set stores the counts. Best effort, and called only AFTER the transaction has
// returned — never inside it, so Redis can never hold a Postgres transaction
// open.
func (c *countsCache) set(ctx context.Context, orgID uuid.UUID, counts Counts) {
	if c == nil || c.rdb == nil {
		return
	}
	raw, err := json.Marshal(blobOf(counts))
	if err != nil {
		slog.Warn("dashboard: encode counts blob", "org_id", orgID, "error", err)
		return
	}
	if err := c.rdb.Set(ctx, countsKey(orgID), raw, countsTTL).Err(); err != nil {
		slog.Warn("dashboard: cache counts", "org_id", orgID, "error", err)
	}
}
