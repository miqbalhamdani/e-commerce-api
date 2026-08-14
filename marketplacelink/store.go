package marketplacelink

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Every function here takes the CALLER'S transaction and none opens one.
//
// A link replacement must commit or roll back with the product write that
// triggered it, and db.WithTenantTx does not nest (CHEATSHEET-backend.md). That
// is also why this file imports pgx but not pgxpool and not db: there is no pool
// here to open a transaction with, by construction.
//
// organization_id is ALWAYS written from app_current_org(), never from a
// payload — there is no wire field that could set it — and every statement is
// RLS-scoped, so a replace can only ever touch rows in the caller's own
// organization.

// replaceInsertSQL is a compile-time constant. The only caller-derived things
// that reach SQL in this whole feature's write path are the four binds.
//
// Positions come from WITH ORDINALITY, so ARRAY ORDER IS THE ONLY ORDERING
// INPUT and the stored result is always contiguous from 0. One DELETE plus one
// INSERT per product write, regardless of link count — there is no per-item
// round trip to amplify.
const replaceInsertSQL = `
	INSERT INTO product_marketplace_links
	       (organization_id, product_id, marketplace, label, url, position)
	SELECT (SELECT app_current_org()), $1, m.marketplace::marketplace,
	       m.label, m.url, (m.ord - 1)::smallint
	  FROM unnest($2::text[], $3::text[], $4::text[])
	       WITH ORDINALITY AS m(marketplace, label, url, ord)`

// Replace makes the stored set equal to in, in the given order.
//
// Called only when the caller saw the `marketplace_links` key: an ABSENT key
// leaves links untouched and must not reach this function. Present-with-`[]` and
// present-with-`null` both arrive here as an empty or nil slice and CLEAR the
// set.
//
// in must already have been through Validate.
func Replace(ctx context.Context, tx pgx.Tx, productID uuid.UUID, in []Input) error {
	// A NIL slice and an EMPTY slice are the same request but not the same bind:
	// pgx sends nil as SQL NULL. curation shipped this bug — `x <> ALL(NULL)` is
	// NULL for every row, so its clear-the-set DELETE matched nothing and returned
	// 200. The DELETE below keys on equality rather than `<> ALL`, so this shape is
	// not vulnerable to that exact failure, but the arrays below would still be
	// bound as NULL. Normalise once, here, so no statement in this file can ever
	// see a NULL array.
	if in == nil {
		in = []Input{}
	}

	// RLS-scoped: this can only ever remove rows in the caller's organization.
	if _, err := tx.Exec(ctx,
		`DELETE FROM product_marketplace_links WHERE product_id = $1`, productID); err != nil {
		return fmt.Errorf("marketplacelink: delete: %w", err)
	}
	if len(in) == 0 {
		return nil
	}

	markets := make([]string, len(in))
	labels := make([]*string, len(in))
	urls := make([]string, len(in))
	for i, item := range in {
		markets[i] = string(item.Marketplace)
		labels[i] = item.Label
		urls[i] = item.URL
	}
	if _, err := tx.Exec(ctx, replaceInsertSQL, productID, markets, labels, urls); err != nil {
		return fmt.Errorf("marketplacelink: insert: %w", err)
	}
	return nil
}

// LoadFor loads the links of MANY products in ONE round trip.
//
// Callers hydrate a whole page's ids at once — never one query per product. A
// 100-row page with 8 links each is 800 rows served from idx_mkt_product, the
// same order of magnitude as the images the page already carries, which is why
// links are in the LIST response and not only in the detail response.
//
// Products with no links are simply absent from the map; the caller decides
// whether that renders as `[]` (module on) or as an absent key (module off).
func LoadFor(ctx context.Context, tx pgx.Tx, productIDs []uuid.UUID) (map[uuid.UUID][]Link, error) {
	out := map[uuid.UUID][]Link{}
	if len(productIDs) == 0 {
		return out, nil
	}

	rows, err := tx.Query(ctx, `
		SELECT id, product_id, marketplace::text, label, url, position
		  FROM product_marketplace_links
		 WHERE product_id = ANY($1::uuid[])
		 ORDER BY product_id, position`, productIDs)
	if err != nil {
		return nil, fmt.Errorf("marketplacelink: load: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var link Link
		var productID uuid.UUID
		var market string
		if err := rows.Scan(&link.ID, &productID, &market, &link.Label,
			&link.URL, &link.Position); err != nil {
			return nil, fmt.Errorf("marketplacelink: scan: %w", err)
		}
		link.Marketplace = Marketplace(market)
		out[productID] = append(out[productID], link)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("marketplacelink: load: %w", err)
	}
	return out, nil
}

// CopyTo copies src's links onto dst, for POST /products/{id}/duplicate.
//
// Positions are already contiguous, so they carry over unchanged and no
// renumbering is needed. Both products are in the caller's organization by RLS,
// so organization_id is copied straight across — and the composite same-org FK
// would refuse the row anyway if it were not.
func CopyTo(ctx context.Context, tx pgx.Tx, src, dst uuid.UUID) error {
	if _, err := tx.Exec(ctx, `
		INSERT INTO product_marketplace_links
		       (organization_id, product_id, marketplace, label, url, position)
		SELECT organization_id, $2, marketplace, label, url, position
		  FROM product_marketplace_links
		 WHERE product_id = $1`, src, dst); err != nil {
		return fmt.Errorf("marketplacelink: copy: %w", err)
	}
	return nil
}
