package curation

import (
	"context"
	"fmt"
	"sort"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/escape/e-commerce-api/activity"
	"github.com/escape/e-commerce-api/db"
)

// setConstraintsSQL is a constant string naming a constant identifier. It is
// transaction-local and reverts at COMMIT, so it cannot weaken any other
// transaction, and uq_curations_position is still checked ONCE at COMMIT — a
// permutation that would leave two products at the same position fails there and
// the whole write rolls back.
const setConstraintsSQL = `SET CONSTRAINTS uq_curations_position DEFERRED`

// Store owns every statement against product_curations.
type Store struct{ pool *pgxpool.Pool }

// NewStore returns a Store over pool.
func NewStore(pool *pgxpool.Pool) *Store { return &Store{pool: pool} }

// ---------------------------------------------------------------------------
// The canonical read
// ---------------------------------------------------------------------------

// listSQL is the one read statement, with one limit parameter and two callers:
// GET /featured passes MaxFeatured and the dashboard strip passes 8.
//
// idx_curations_org (organization_id, position) serves the ORDER BY directly —
// RLS supplies the organization_id predicate, so this is an ordered range scan
// with no sort node.
//
// The join to products is RLS-scoped on both sides. There is no hand-written
// tenant predicate anywhere in this file.
//
// `position` on the wire is the DENSE rank, not the stored column: a product
// deletion cascades its curation row away with no application code running, which
// leaves a gap in the stored values. row_number() makes the gap invisible, so
// "#3 in Featured" copy stays true with no compaction pass.
func listSQL(imagesPresent bool) string {
	thumb := `NULL::text`
	if imagesPresent {
		// LIMIT 1 over (product_id, sort_order), which uq_images_product_sort
		// already indexes.
		thumb = `(SELECT i.thumb_url FROM product_images i
		           WHERE i.product_id = p.id
		           ORDER BY i.sort_order, i.id LIMIT 1)`
	}
	return fmt.Sprintf(`
		SELECT (row_number() OVER (ORDER BY c.position) - 1)::int AS position,
		       p.id, p.name, p.sku::text, p.price::text, p.status::text,
		       %s AS thumb_url
		  FROM product_curations c
		  JOIN products p ON p.id = c.product_id
		 ORDER BY c.position
		 LIMIT $1`, thumb)
}

// hasProductImages tolerates a database on which 0004 has not been applied, the
// same way product/seam.go does. 0004 precedes 0012 so the ordering constraint
// makes this true today, but the probe costs one catalogue lookup and the
// alternative failure mode is every featured read answering 500.
func hasProductImages(ctx context.Context, tx pgx.Tx) (bool, error) {
	var present bool
	err := tx.QueryRow(ctx, `SELECT to_regclass('product_images') IS NOT NULL`).Scan(&present)
	return present, err
}

// listEntries runs the canonical read inside the caller's transaction.
//
// limit <= 0 or above MaxFeatured is clamped: nothing above the cap can exist, so
// a larger limit is meaningless rather than an error.
func listEntries(ctx context.Context, tx pgx.Tx, limit int) ([]Entry, error) {
	if limit <= 0 || limit > MaxFeatured {
		limit = MaxFeatured
	}
	imagesPresent, err := hasProductImages(ctx, tx)
	if err != nil {
		return nil, fmt.Errorf("curation: probe product_images: %w", err)
	}

	rows, err := tx.Query(ctx, listSQL(imagesPresent), limit)
	if err != nil {
		return nil, fmt.Errorf("curation: list: %w", err)
	}
	defer rows.Close()

	// Never nil: the response `data` must always serialise as an array.
	out := make([]Entry, 0, limit)
	for rows.Next() {
		var e Entry
		var thumb *string
		if err := rows.Scan(&e.Position, &e.Product.ID, &e.Product.Name,
			&e.Product.SKU, &e.Product.Price, &e.Product.Status, &thumb); err != nil {
			return nil, fmt.Errorf("curation: list scan: %w", err)
		}
		if thumb != nil && *thumb != "" {
			e.Product.Image = &ImageRef{ThumbURL: *thumb}
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("curation: list: %w", err)
	}
	return out, nil
}

// List reads the featured list. Never a 404: an empty list is an empty array.
func (s *Store) List(ctx context.Context) ([]Entry, error) {
	return db.WithTenantTx(ctx, s.pool, func(tx pgx.Tx) ([]Entry, error) {
		return listEntries(ctx, tx, MaxFeatured)
	})
}

// ---------------------------------------------------------------------------
// The replace transaction
// ---------------------------------------------------------------------------

// replaceSQL is the permutation, in one statement.
//
//   - WITH ORDINALITY takes the position FROM THE ARRAY ITSELF. A caller cannot
//     send a position at all, so there is no index to trust or to validate.
//   - ON CONFLICT ... DO UPDATE rather than delete-all-then-insert, so created_at
//     and created_by survive a reorder: "featured since" stays meaningful and a
//     reorder does not rewrite authorship.
//   - organization_id comes from app_current_org(), never from the request.
//
// The statement text is a compile-time constant. The only caller-derived thing
// that reaches SQL in this whole feature's write path is a single $1::uuid[] bind.
const replaceSQL = `
	INSERT INTO product_curations (organization_id, product_id, position, created_by)
	SELECT (SELECT app_current_org()), v.id, (v.ord - 1)::smallint, $2
	  FROM unnest($1::uuid[]) WITH ORDINALITY AS v(id, ord)
	    ON CONFLICT (organization_id, product_id)
	    DO UPDATE SET position = EXCLUDED.position`

// Replace applies the complete list, in the given order, as one transaction.
//
// Statement order, and every line of it is load-bearing:
//
//  1. advisory lock                      -- serialises concurrent PUTs, and fixes
//     the global lock order (see seam.go)
//  2. read the stored order              -- "before", for the activity diff
//  3. SELECT ... FOR SHARE on products   -- tenant scope, THEN activity status
//  4. SET CONSTRAINTS ... DEFERRED       -- lets step 6 be one statement
//  5. DELETE ... <> ALL($1)              -- drop everything not in the new list
//  6. INSERT ... unnest WITH ORDINALITY  -- the permutation
//  7. re-read for the response
//  8. activity.Record
//
// ids must already be de-duplicated and length-checked by the handler.
//
// An EMPTY ids clears the list: step 5's `product_id <> ALL($1::uuid[])` is TRUE
// for every row against an empty array, which is exactly the semantics wanted
// with no special case in Go.
func (s *Store) Replace(ctx context.Context, ids []uuid.UUID) ([]Entry, error) {
	// A NIL slice and an EMPTY slice are the same request but not the same bind:
	// pgx sends nil as SQL NULL, and `product_id <> ALL(NULL)` is NULL for every
	// row — so the clear-the-list DELETE in step 5 would match nothing and the PUT
	// would silently succeed having changed nothing. Normalise here, once.
	if ids == nil {
		ids = []uuid.UUID{}
	}
	return db.WithTenantTx(ctx, s.pool, func(tx pgx.Tx) ([]Entry, error) {
		// 1. THE ADVISORY LOCK IS THE FIRST STATEMENT, BEFORE THE FOR SHARE IN
		//    STEP 3. See the lock-order block at the top of seam.go — inverting
		//    these two deadlocks against the archive paths.
		if err := lockCuration(ctx, tx); err != nil {
			return nil, err
		}

		// 2. The "before" list, in stored order, for the activity diff.
		before, err := storedOrder(ctx, tx)
		if err != nil {
			return nil, err
		}

		// 3. Tenant scope FIRST, activity status SECOND. Reversing these turns the
		//    409 into a cross-tenant existence oracle: only a row that EXISTS can
		//    be non-active, so answering "not_active" for an Org B id would confirm
		//    that row's existence in another tenant. Answering 404 first makes a
		//    cross-tenant id byte-identical to a random uuid — same status, same
		//    code, same null details, same message.
		if err := resolveActive(ctx, tx, ids); err != nil {
			return nil, err
		}

		// 4. Swapping positions 0 and 1 transiently duplicates a position
		//    mid-statement; deferral re-checks once at COMMIT.
		if _, err := tx.Exec(ctx, setConstraintsSQL); err != nil {
			return nil, fmt.Errorf("curation: defer position constraint: %w", err)
		}

		// 5.
		if _, err := tx.Exec(ctx,
			`DELETE FROM product_curations WHERE product_id <> ALL($1::uuid[])`, ids); err != nil {
			return nil, fmt.Errorf("curation: delete removed: %w", err)
		}

		// 6.
		if len(ids) > 0 {
			var createdBy any
			if uid, ok := db.UserFrom(ctx); ok {
				createdBy = uid
			}
			if _, err := tx.Exec(ctx, replaceSQL, ids, createdBy); err != nil {
				return nil, fmt.Errorf("curation: upsert: %w", err)
			}
		}

		// 7.
		out, err := listEntries(ctx, tx, MaxFeatured)
		if err != nil {
			return nil, err
		}

		// 8. One entry per request, not one per product: a 50-item permutation is
		//    one user action and must read as one. No entry when before == after, so
		//    a no-op PUT (the client re-sending the same order after a failed
		//    optimistic move) cannot fill the feed.
		after := make([]string, 0, len(out))
		for _, e := range out {
			after = append(after, e.Product.ID.String())
		}
		if !sameOrder(before, after) {
			orgID, _ := db.OrgFrom(ctx)
			// EntityOrganization, not a new activity_entity enum member: adding a
			// value would be an ALTER TYPE on a type migration 0001 owns, and the
			// feed already renders organization rows as non-linked text.
			if err := activity.Record(ctx, tx, activity.EntityOrganization, orgID,
				activity.ActionUpdated, activity.Diff{
					"featured": activity.Change{Old: before, New: after},
				}); err != nil {
				return nil, err
			}
		}
		return out, nil
	})
}

// storedOrder returns the currently curated product ids in stored order.
func storedOrder(ctx context.Context, tx pgx.Tx) ([]string, error) {
	rows, err := tx.Query(ctx,
		`SELECT product_id FROM product_curations ORDER BY position`)
	if err != nil {
		return nil, fmt.Errorf("curation: read stored order: %w", err)
	}
	defer rows.Close()

	out := make([]string, 0, MaxFeatured)
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("curation: read stored order: %w", err)
		}
		out = append(out, id.String())
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("curation: read stored order: %w", err)
	}
	return out, nil
}

// resolveActive proves every id is in the caller's tenant, then that every one is
// active. FOR SHARE holds the rows against a concurrent archive committing between
// this read and our COMMIT.
//
// Returns a ready-made *web.APIError: 404 (details null) when an id is absent or
// foreign, 409 not_active (ids echoed) when one is draft or archived.
func resolveActive(ctx context.Context, tx pgx.Tx, ids []uuid.UUID) error {
	if len(ids) == 0 {
		return nil
	}
	rows, err := tx.Query(ctx,
		`SELECT id, status::text FROM products WHERE id = ANY($1::uuid[]) FOR SHARE`, ids)
	if err != nil {
		return fmt.Errorf("curation: resolve products: %w", err)
	}
	defer rows.Close()

	seen := make(map[uuid.UUID]string, len(ids))
	for rows.Next() {
		var id uuid.UUID
		var status string
		if err := rows.Scan(&id, &status); err != nil {
			return fmt.Errorf("curation: resolve products: %w", err)
		}
		seen[id] = status
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("curation: resolve products: %w", err)
	}

	// Tenant scope first. ids is already de-duplicated, so a short count means at
	// least one id is absent or outside the tenant — indistinguishable, by design.
	if len(seen) != len(ids) {
		return errUnknownProducts()
	}

	inactive := make([]string, 0, len(ids))
	for id, status := range seen {
		if status != "active" {
			inactive = append(inactive, id.String())
		}
	}
	if len(inactive) > 0 {
		sort.Strings(inactive)
		return errNotActive(inactive)
	}
	return nil
}

func sameOrder(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
