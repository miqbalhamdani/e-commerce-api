package product

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/escape/e-commerce-api/curation"
)

// SearchResult is everything the seam is allowed to return: identity and
// order, plus the total. Never rows.
type SearchResult struct {
	IDs   []uuid.UUID // ordered, exactly one page
	Total int
	// Cursor is the sort key of the LAST row of this page, so the next page
	// can be fetched by keyset. Empty when the page is empty.
	Cursor *pageCursor
}

// Searcher is the swappable seam. One method, one implementation today.
//
// Three properties make a future Meilisearch swap safe:
//
//  1. It returns IDs, not rows. Response shape, hydration SQL, JSON marshalling
//     and the category/image joins are all downstream of it and never change.
//  2. Hydration stays in Postgres under RLS. If an external index ever leaks a
//     cross-tenant id, the hydrate query runs inside WithTenantTx and RLS drops
//     it silently: the leak degrades to a missing row, never to a cross-tenant
//     disclosure. That is precisely why the seam is at identity and not at rows.
//  3. ListQuery is the contract, not SQL.
//
// The tx parameter stays in the signature even though a Meili implementation
// would ignore it: it keeps the call site identical and the tenant transaction
// intact for hydration.
type Searcher interface {
	Search(ctx context.Context, tx pgx.Tx, q ListQuery, from *pageCursor) (SearchResult, error)
}

// pgSearcher resolves identity and order with websearch_to_tsquery, pg_trgm
// and the composed filter predicate.
type pgSearcher struct{}

// filterSQL is every predicate except the text match and the keyset, written
// against the given table alias.
//
// Each filter is `($n IS NULL OR ...)`, so ONE prepared statement serves every
// combination of filters: no dynamic SQL assembly, no plan-cache explosion, and
// nothing for an attacker to inject into. The only dynamic text in the whole
// query is the ORDER BY fragment, and it comes from the closed map in query.go.
//
// The tenant predicate is deliberately absent: RLS adds
// `organization_id = app_current_org()` to both products and
// product_categories automatically. Writing it by hand would work, but it would
// train the codebase to rely on hand-written tenant predicates, and the one
// place someone forgets is the breach.
const filterSQLTemplate = `
      ($1 = '' OR %[1]s.search_vector @@ (SELECT tsq FROM q)
               OR %[1]s.name      ILIKE '%%' || $1 || '%%'
               OR %[1]s.sku::text ILIKE '%%' || $1 || '%%')
  AND ($2::product_status IS NULL OR %[1]s.status = $2)
  AND ($3::numeric        IS NULL OR %[1]s.price >= $3)
  AND ($4::numeric        IS NULL OR %[1]s.price <= $4)
  AND ($5::text[]         IS NULL OR %[1]s.tags && $5)
  AND ($6::uuid           IS NULL OR EXISTS (
        SELECT 1 FROM product_categories pc
         WHERE pc.product_id = %[1]s.id AND pc.category_id = $6))
  AND ($7::uuid           IS NULL     OR %[1]s.brand_id = $7)
  AND ($8::boolean        IS NOT TRUE OR %[1]s.brand_id IS NULL)
  AND ($9::boolean        IS NULL     OR %[1]s.has_variants = $9)`

// filterBinds is the count of parameters filterSQL consumes, and the ONLY number
// any other placeholder in this package may be written in terms of.
//
// THE WHOLE POINT: search.go used to hard-code $7 for the page size, $8/$9 for
// the keyset and `args[:6]` for the standalone count query, so five sites shifted
// on every new filter. Three modules each renumbering in one run would conflict,
// and `args[:6]` is the site a green suite misses — every filter is
// `($n IS NULL OR …)`, so a misnumbered parameter reads as "filter absent":
// correct rows, wrong meta.total. Everything after the filter block is now
// derived, and TestFilterBindsMatchesSQL asserts the highest $n in the assembled
// predicate equals this constant.
//
// $1..$6 products (0003) · $7/$8 brands (0010) · $9 variants (0011) ·
// $10 featured (0012, contributed by curation.FilterSQL).
const filterBinds = 10

// filterSQL is the whole predicate against one table alias.
//
// The `featured` clause comes from curation.FilterSQL rather than a copy of its
// text: no other package writes SQL against product_curations
// (featured-curation-contract.md §6). It takes TWO arguments — the caller owns the
// positional index — which is a divergence from the design scaffolding's assumed
// one-argument form (variants-contract.md §11.1) and is correct: the parameter's
// index is only known here.
func filterSQL(alias string) string {
	return fmt.Sprintf(filterSQLTemplate, alias) + curation.FilterSQL(alias, filterBinds)
}

// filterArgs returns filterSQL's binds in filterSQL's order, and is the SINGLE
// source of that order: search.go, seam.go and the empty-page count query all call
// it, so no caller can slice the wrong prefix.
func filterArgs(q ListQuery) []any {
	return []any{
		q.Q,                   // $1
		nullStatus(q.Status),  // $2
		q.PriceMin,            // $3
		q.PriceMax,            // $4
		nullTags(q.Tags),      // $5
		q.CategoryID,          // $6
		q.BrandID,             // $7
		nullTrue(q.BrandNone), // $8
		q.HasVariants,         // $9
		q.Featured,            // $10
	}
}

// Search runs one statement and returns one page of ids plus the exact total.
//
// The total is an uncorrelated scalar subquery over the same filter rather than
// count(*) OVER (): the window form only counts the rows the query actually
// returns, which is wrong the moment a keyset predicate narrows the scan. The
// scalar form is evaluated once and is exact on both the warm and the cold
// path, so meta.total can never disagree with the filter it describes.
func (pgSearcher) Search(ctx context.Context, tx pgx.Tx, q ListQuery, from *pageCursor) (SearchResult, error) {
	col := q.sortCol()

	// $1..$filterBinds are the filters; the limit is always filterBinds+1 and the
	// keyset/offset filterBinds+2 onward. Nothing below is written as a literal.
	args := append(filterArgs(q), q.Limit)
	limitPlaceholder := fmt.Sprintf("$%d", filterBinds+1)

	keyset := ""
	offset := "0"
	if from != nil {
		// Warm path. Row comparison against (sortcol, id) is an index-ordered
		// forward scan of exactly `limit` rows, whatever the page number.
		//
		// The cursor value is cast back to the column's real type from the
		// closed whitelist; comparing as text would order "100" before "20".
		cmp := ">"
		if q.Desc {
			cmp = "<"
		}
		args = append(args, from.SortValue, from.ID)
		keyset = fmt.Sprintf("  AND (%s, p.id) %s ($%d::%s, $%d::uuid)",
			col.expr, cmp, filterBinds+2, col.pgType, filterBinds+3)
	} else {
		// Cold path: deep jump, expired cursor or a direct link. Bounded by
		// design — limit <= 100 and the performance target is a 10k-product
		// tenant, so the worst case is 10k index rows. sort=featured always lands
		// here; see ListQuery.usesKeyset.
		args = append(args, (q.Page-1)*q.Limit)
		offset = fmt.Sprintf("$%d", filterBinds+2)
	}

	join := ""
	if q.needsCurationJoin() {
		join = curation.SortJoin("p")
	}

	sql := fmt.Sprintf(`
WITH q AS (
    SELECT websearch_to_tsquery('simple', $1) || websearch_to_tsquery('english', $1) AS tsq
)
SELECT p.id,
       (%[1]s)::text AS sort_value,
       (SELECT count(*) FROM products p2 WHERE %[2]s) AS total
  FROM products p
  %[7]s
 WHERE %[3]s
%[4]s
 ORDER BY %[5]s
 LIMIT %[8]s OFFSET %[6]s`,
		col.expr,
		filterSQL("p2"),
		filterSQL("p"),
		keyset,
		q.orderBy(),
		offset,
		join,
		limitPlaceholder,
	)

	rows, err := tx.Query(ctx, sql, args...)
	if err != nil {
		return SearchResult{}, fmt.Errorf("product: search: %w", err)
	}
	defer rows.Close()

	out := SearchResult{IDs: make([]uuid.UUID, 0, q.Limit)}
	var lastSort string
	var lastID uuid.UUID
	for rows.Next() {
		var id uuid.UUID
		// NULLABLE. sort=featured's expression is c_feat.position, which is NULL for
		// every uncurated product — the majority — so a plain string destination
		// fails the scan on the first uncurated row and the whole list 500s. That is
		// also why the cursor cannot be used for this sort at all; see
		// ListQuery.usesKeyset.
		var sortValue *string
		var total int
		if err := rows.Scan(&id, &sortValue, &total); err != nil {
			return SearchResult{}, err
		}
		out.IDs = append(out.IDs, id)
		out.Total = total
		lastSort, lastID = derefStr(sortValue), id
	}
	if err := rows.Err(); err != nil {
		return SearchResult{}, err
	}

	if len(out.IDs) == 0 {
		// A page past the end still needs the real total so meta is correct
		// (PRD-T07: empty data, accurate meta, never a 404).
		//
		// filterArgs(q) — NOT args[:n]. A slice literal here is the one line a
		// green suite will not catch: it makes meta.total ignore whichever filters
		// fell outside the prefix while `data` honours them. TestMetaTotalHonours*
		// is what stands between this line and production.
		if err := tx.QueryRow(ctx, fmt.Sprintf(`
WITH q AS (
    SELECT websearch_to_tsquery('simple', $1) || websearch_to_tsquery('english', $1) AS tsq
)
SELECT count(*) FROM products p2 WHERE %s`, filterSQL("p2")),
			filterArgs(q)...).Scan(&out.Total); err != nil {
			return SearchResult{}, err
		}
		return out, nil
	}

	// No cursor for a sort whose key is not usable as one: handing back a boundary
	// nothing may resume from would let a later change quietly start using it.
	if !q.usesKeyset() {
		return out, nil
	}
	out.Cursor = &pageCursor{SortValue: lastSort, ID: lastID}
	return out, nil
}

// nullStatus and nullTags turn Go zero values into SQL NULL, which is what the
// ($n IS NULL OR ...) filter form keys on.
func nullStatus(s *Status) any {
	if s == nil {
		return nil
	}
	return string(*s)
}

func nullTags(tags []string) any {
	if len(tags) == 0 {
		return nil
	}
	return tags
}

// nullTrue is the `IS NOT TRUE` filter form's companion: nil for false so the
// predicate reads as "filter absent", true otherwise.
func nullTrue(b bool) any {
	if !b {
		return nil
	}
	return true
}
