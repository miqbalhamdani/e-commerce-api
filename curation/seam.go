package curation

import (
	"context"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/escape/e-commerce-api/db"
)

// MaxFeatured is the fixed ceiling on the featured list, per organization.
//
// It is NOT a plan limit and never appears in plans.json. No plan raises it, so
// exceeding it is 422 LIMIT_EXCEEDED and must never render the upgrade modal.
// The database enforces it independently: CHECK (position BETWEEN 0 AND 49)
// plus UNIQUE (organization_id, position) is exactly 50 slots.
const MaxFeatured = 50

// ---------------------------------------------------------------------------
// THE LOCK ORDER — read this before writing any statement in any package
// ---------------------------------------------------------------------------
//
// THERE IS ONE GLOBAL LOCK ORDER IN THIS SYSTEM:
//
//	    THE CURATION ADVISORY LOCK IS ACQUIRED BEFORE ANY `products` ROW LOCK,
//	    IN EVERY WRITE PATH, WITHOUT EXCEPTION.
//
// This is a correctness constraint, not a style preference, and it is the single
// most breakable thing in this feature.
//
// Why it exists. PUT /featured reads product status to enforce "only active
// products may be featured". A concurrent archive could otherwise commit between
// that read and the PUT's COMMIT, leaving a non-active product featured. The fix
// is SELECT ... FOR SHARE on the product rows — and that fix, on its own, creates
// a lock cycle: PUT holds the curation lock and wants product rows, while an
// archive path that took its product row lock first holds product rows and wants
// the curation lock. Textbook deadlock. It appears only under concurrency and
// passes every single-threaded test in the suite.
//
// The three write paths, and where each takes the lock:
//
//	1. PUT /featured (curation/store.go Replace)
//	   advisory lock -> SELECT ... FOR SHARE on products -> delete/upsert.
//
//	2. product.Store.Update (single status edit)
//	   curation.RemoveUnlessActive MUST be the FIRST statement inside
//	   db.WithTenantTx, BEFORE loadForUpdate's SELECT ... FOR UPDATE.
//
//	3. product.Store.Bulk (BulkSetStatus)
//	   curation.RemoveUnlessActive MUST run in the OUTER transaction BEFORE the
//	   per-item loop — not inside bulkOne, whose savepoint can roll back
//	   independently, and so that the advisory lock is taken exactly once.
//
// Two other packages take `products` row locks and must not invert this order:
// variants' ReplaceVariants (SELECT ... FOR UPDATE) and the product-side update
// path. If either takes product-then-curation while this package takes
// curation-then-product, that is the deadlock above.
//
// With the order fixed there is no cycle, and the archive/PUT race closes in both
// interleavings. Archive first: it removes nothing (the row does not exist yet),
// archives, commits; the PUT then reads status = 'archived' and answers
// 409 not_active. PUT first: it features the product and commits; the archive then
// acquires the lock and removes the row. Either way the invariant holds.

// lockKeySQL derives the advisory-lock key from the RLS SESSION VARIABLE, never
// from the request: one tenant cannot lock another's list, and because the org id
// is IN the key rather than a constant it cannot lock a shared one either. The
// worst a tenant can do is serialise its own writes, and waits are bounded by
// statement_timeout.
const lockKeySQL = `SELECT hashtextextended('curation:' || app_current_org()::text, 0)`

// lockCuration takes the transaction-scoped, per-organization advisory lock.
//
// Transaction-scoped means released on COMMIT *and* on ROLLBACK: no leak path and
// no unlock call to forget. It covers the empty-list case, which a
// SELECT ... FOR UPDATE over existing rows cannot — two PUTs against an empty
// list have no rows to lock and would both insert position 0.
//
// The key is resolved in a separate statement rather than inlined into
// pg_advisory_xact_lock because that function is STRICT: with no tenant set,
// app_current_org() is NULL, the whole expression is NULL, and the function is
// never called — it would take NO LOCK AT ALL and report success. Neither
// statement takes a row lock, so this does not weaken the lock order above.
func lockCuration(ctx context.Context, tx pgx.Tx) error {
	var key *int64
	if err := tx.QueryRow(ctx, lockKeySQL).Scan(&key); err != nil {
		return fmt.Errorf("curation: resolve lock key: %w", err)
	}
	if key == nil {
		return db.ErrNoTenant
	}
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, *key); err != nil {
		return fmt.Errorf("curation: advisory lock: %w", err)
	}
	return nil
}

// ---------------------------------------------------------------------------
// RemoveUnlessActive — the archive hook (CUR-05, CUR-T06)
// ---------------------------------------------------------------------------

// RemoveUnlessActive drops the curation rows of the given products when the
// status they are moving to is not "active", then recompacts the remaining
// positions. It is a no-op when newStatus == "active" or ids is empty.
//
// Returns the number of curation rows removed, for the caller's response
// (product.BulkResult.Unfeatured, and the single-edit toast).
//
// # MUST BE THE FIRST STATEMENT OF THE STATUS-CHANGE TRANSACTION
//
// Before any FOR UPDATE on products. It acquires the curation advisory lock, and
// the order "curation lock, then product rows" is what keeps this path and
// PUT /featured deadlock-free. See the lock-order block at the top of this file.
//
// It takes a plain string, not product.Status, so curation never imports product.
// Pass string(newStatus).
//
// Ids that are not in the caller's tenant, or not curated, are silently skipped:
// the DELETE is RLS-scoped and matches nothing. That is not an error.
//
// The wider rule — removal on ANY transition away from "active", not only
// archiving — is deliberate. CUR-06 says only active products may be featured, so
// active -> draft (unpublishing) would otherwise leave a non-active product in a
// curated list, contradicting the invariant the picker and the 409 not_active both
// enforce. Design open question 1, resolved: keep the wider rule.
func RemoveUnlessActive(ctx context.Context, tx pgx.Tx, newStatus string, ids ...uuid.UUID) (int, error) {
	if newStatus == "active" || len(ids) == 0 {
		return 0, nil
	}
	if err := lockCuration(ctx, tx); err != nil {
		return 0, err
	}
	// Deferred because the recompaction below transiently duplicates positions.
	if _, err := tx.Exec(ctx, setConstraintsSQL); err != nil {
		return 0, fmt.Errorf("curation: defer position constraint: %w", err)
	}
	tag, err := tx.Exec(ctx,
		`DELETE FROM product_curations WHERE product_id = ANY($1::uuid[])`, ids)
	if err != nil {
		return 0, fmt.Errorf("curation: remove: %w", err)
	}
	removed := int(tag.RowsAffected())
	if removed == 0 {
		return 0, nil
	}
	if err := recompact(ctx, tx); err != nil {
		return 0, err
	}
	return removed, nil
}

// recompact renumbers the remaining rows to 0 … n-1.
//
// A separate statement, not a CTE: a data-modifying CTE would see the
// pre-DELETE snapshot and renumber the rows that were just removed back in.
func recompact(ctx context.Context, tx pgx.Tx) error {
	_, err := tx.Exec(ctx, `
		UPDATE product_curations c
		   SET position = r.ord
		  FROM (SELECT product_id,
		               (row_number() OVER (ORDER BY position) - 1)::smallint AS ord
		          FROM product_curations) r
		 WHERE c.product_id = r.product_id AND c.position <> r.ord`)
	if err != nil {
		return fmt.Errorf("curation: recompact: %w", err)
	}
	return nil
}

// ---------------------------------------------------------------------------
// Positions — product-payload hydration
// ---------------------------------------------------------------------------

// Positions returns product_id -> DENSE rank for every curated product in the
// caller's organization. Bounded at MaxFeatured rows by construction.
//
// ONE call per response, not one per product: a whole-list scan of at most 50 rows
// is cheaper than 100 per-product lookups, and the dense rank needs the full
// ordering anyway.
//
// Callers must skip this entirely when the featured module is off: the `featured`
// field is ABSENT, not null, for a disabled module (docs/03 §297).
func Positions(ctx context.Context, tx pgx.Tx) (map[uuid.UUID]int, error) {
	rows, err := tx.Query(ctx, `
		SELECT product_id, (row_number() OVER (ORDER BY position) - 1)::int AS position
		  FROM product_curations`)
	if err != nil {
		return nil, fmt.Errorf("curation: positions: %w", err)
	}
	defer rows.Close()

	out := make(map[uuid.UUID]int, MaxFeatured)
	for rows.Next() {
		var id uuid.UUID
		var pos int
		if err := rows.Scan(&id, &pos); err != nil {
			return nil, fmt.Errorf("curation: positions scan: %w", err)
		}
		out[id] = pos
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("curation: positions: %w", err)
	}
	return out, nil
}

// ---------------------------------------------------------------------------
// Strip — the dashboard read
// ---------------------------------------------------------------------------

// StripItem is the dashboard shape (docs/03 §9). Narrower than the featured
// screen's Entry: no sku, no price, no status.
type StripItem struct {
	Position int       `json:"position"`
	ID       uuid.UUID `json:"id"`
	Name     string    `json:"name"`
	ThumbURL *string   `json:"thumb_url"`
}

// Strip returns the top n curated products in curated order, for the dashboard.
//
// Read UNCACHED, inside the caller's transaction, for the same reason the
// activity feed is: a manager reorders the list, returns to the dashboard, and a
// 60-second-stale strip shows the old order — the worst possible way to be wrong.
// Do NOT put this in the counts cache and do not bump its schema version; nothing
// about the cached payload changes.
//
// n <= 0 or n > MaxFeatured is clamped to MaxFeatured.
func Strip(ctx context.Context, tx pgx.Tx, n int) ([]StripItem, error) {
	entries, err := listEntries(ctx, tx, n)
	if err != nil {
		return nil, err
	}
	out := make([]StripItem, 0, len(entries))
	for _, e := range entries {
		item := StripItem{Position: e.Position, ID: e.Product.ID, Name: e.Product.Name}
		if e.Product.Image != nil {
			thumb := e.Product.Image.ThumbURL
			item.ThumbURL = &thumb
		}
		out = append(out, item)
	}
	return out, nil
}

// ---------------------------------------------------------------------------
// The product-list SQL fragments
// ---------------------------------------------------------------------------

// FilterSQL is the `featured` list-filter predicate (?featured=true|false),
// formatted against a table alias and a positional parameter number.
//
// DIVERGENCE from the design, which wrote FilterSQL(alias string) string: the
// predicate binds a parameter, and the parameter's index is only known to the
// caller (it lands wherever it lands after the brand and variant filters). A
// one-argument signature cannot carry it, so it is not implementable. Everything
// else about the fragment is unchanged.
//
// The caller binds a *bool: nil when the parameter is absent.
//
//		// product/search.go and product/seam.go — $7 here is illustrative
//		sql += curation.FilterSQL("p", 7)
//		args = append(args, q.Featured)   // *bool
//
//	  - `$n IS NULL` = filter absent, matching the existing ($n IS NULL OR …) style
//	    so one prepared statement still serves every filter combination.
//	  - `$n = EXISTS(…)` handles both directions: true keeps curated products,
//	    false keeps uncurated ones. No second predicate, no branch.
//	  - No tenant predicate: RLS scopes product_curations automatically, exactly as
//	    it does product_categories in the existing $6 clause.
//	  - The subquery hits idx_curations_product.
//
// Parsing, in ParseListQuery: accept exactly "true" and "false". Anything else —
// including "1", "yes" and "" — is 400 {"field":"featured","issue":"must_be_boolean"}.
func FilterSQL(alias string, param int) string {
	return fmt.Sprintf(`
  AND ($%[2]d::boolean IS NULL OR
       ($%[2]d = EXISTS (SELECT 1 FROM product_curations c
                          WHERE c.product_id = %[1]s.id)))`, alias, param)
}

// SortAlias is the join alias SortJoin introduces and SortExpr references. It is
// exported so the product package's closed `sortable` map is built from these
// constants rather than a second copy of the string.
const SortAlias = "c_feat"

// SortExpr and SortPgType are the sortColumn entry for `sort=featured`:
//
//	"featured": {expr: curation.SortExpr, pgType: curation.SortPgType},
//
// NOTE FOR THE PRODUCT AGENT: the keyset cursor CANNOT be used for this sort. The
// cursor column is NULL for the majority of rows and (NULL, id) > (NULL, id) is
// not a usable comparison. Force the cold path (OFFSET) whenever
// SortKey == "featured" — set from = nil in the handler for this key. Bounded by
// design: limit <= 100 against a 10k-product target of p95 < 400ms.
const (
	SortExpr   = SortAlias + ".position"
	SortPgType = "smallint"
)

// SortJoin is the join `sort=featured` needs, against the products alias.
//
// BOTH product/search.go and product/seam.go (the CSV export path) need it, or an
// export sorted by featured silently falls back to the default order.
func SortJoin(alias string) string {
	return "LEFT JOIN product_curations " + SortAlias +
		" ON " + SortAlias + ".product_id = " + alias + ".id"
}

// SortOrderBy is the ORDER BY body for `sort=featured`, including the documented
// secondary key (docs/02 §934). dir is the direction applied to the FINAL tie
// breaker; anything other than "DESC" (case-insensitive) is treated as ASC.
//
// It assumes the products alias is `p`, as both existing statement builders use.
//
//	ORDER BY c_feat.position NULLS LAST, p.updated_at DESC, p.id ASC|DESC
//
// NULLS LAST puts uncurated products after the curated block in BOTH directions.
// sort=-featured therefore means "curated last, still in curated order"; it is
// accepted rather than special-cased, because rejecting one direction of one sort
// key is a surprise the closed whitelist cannot express (design open question 5).
func SortOrderBy(dir string) string {
	tail := "ASC"
	if strings.EqualFold(strings.TrimSpace(dir), "DESC") {
		tail = "DESC"
	}
	return SortExpr + " NULLS LAST, p.updated_at DESC, p.id " + tail
}
