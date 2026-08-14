package dashboard

import (
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"

	"github.com/escape/e-commerce-api/curation"
	"github.com/escape/e-commerce-api/db"
	"github.com/escape/e-commerce-api/feature"
	"github.com/escape/e-commerce-api/web"
)

// Handler is the HTTP layer.
type Handler struct {
	pool  *pgxpool.Pool
	cache *countsCache
}

// New wires the handler and registers rdb as the process-wide invalidation
// client, so products, categories, csv-import and team-settings can call
// InvalidateCounts without holding a Redis handle of their own.
//
// rdb may be nil: the cache then misses on every request and every response is
// still correct.
func New(pool *pgxpool.Pool, rdb *redis.Client) *Handler {
	UseRedis(rdb)
	return &Handler{pool: pool, cache: &countsCache{rdb: rdb}}
}

// Mount registers the single route.
//
// Mounted WITHOUT ReadOnlyGuard: a past_due organization must still be able to
// look at its own dashboard. viewer+ is a flat allowlist with no hierarchy, per
// the RBAC matrix.
func (h *Handler) Mount(r chi.Router) {
	r.With(web.RequireRole(web.RoleAdmin, web.RoleManager, web.RoleViewer)).
		Get("/dashboard/stats", h.Stats)
}

// Stats serves GET /dashboard/stats.
//
// No query parameters, nothing to validate, so this endpoint can never return
// 400. Unknown query strings are ignored.
//
// Flow: read the cache, then open ONE transaction (nested WithTenantTx is
// unsupported) that computes whatever the cache did not supply. The counts are
// cached; the feed never is. A 60s-stale feed is visible in the worst possible
// way — the user edits a product, comes back, and their own action is missing —
// and it would buy nothing: the feed is a 20-row index scan plus at most 60
// primary-key lookups, cheaper than the round trip it would replace.
func (h *Handler) Stats(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	ident := web.MustIdent(ctx)

	// Read Redis BEFORE the transaction opens. Redis is not part of the tenant
	// transaction and must never be able to hold one open.
	counts, hit := h.cache.get(ctx, ident.OrgID)

	type result struct {
		counts   Counts
		feed     []ActivityItem
		featured *[]curation.StripItem
	}
	out, err := db.WithTenantTx(ctx, h.pool, func(tx pgx.Tx) (result, error) {
		res := result{counts: counts}
		if !hit {
			c, err := countCatalog(ctx, tx)
			if err != nil {
				return result{}, err
			}
			res.counts = c
		}
		feed, err := recentActivity(ctx, tx)
		if err != nil {
			return result{}, err
		}
		res.feed = feed

		// DASH-02, featured-curation-contract.md §8. Read in-transaction and
		// deliberately UNCACHED, for the same reason the feed is: a manager
		// reorders the list, comes back to the dashboard, and a 60-second-stale
		// strip shows the old order — the worst possible way to be wrong. The
		// counts cache is Counts-shaped and its schema version is untouched.
		//
		// 8 is the DASH-02 constant and lives here, at the call site, not in
		// `curation`.
		if ident.Features.Enabled(feature.Featured) {
			strip, err := curation.Strip(ctx, tx, 8)
			if err != nil {
				return result{}, err
			}
			res.featured = &strip
		}
		return res, nil
	})
	if err != nil {
		web.ErrorFrom(w, r, err)
		return
	}

	// After the transaction returns, never inside it.
	if !hit {
		h.cache.set(ctx, ident.OrgID, out.counts)
	}

	web.JSON(w, http.StatusOK, StatsResponse{
		Totals: Totals{
			Products:   out.counts.Products,
			Categories: out.counts.Categories,
		},
		ProductsByStatus: StatusBreakdown{
			Draft:    out.counts.ByStatus["draft"],
			Active:   out.counts.ByStatus["active"],
			Archived: out.counts.ByStatus["archived"],
		},
		RecentActivity: out.feed,
		Featured:       out.featured,
	})
}
