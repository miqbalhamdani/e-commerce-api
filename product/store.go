package product

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"

	"github.com/escape/e-commerce-api/activity"
	"github.com/escape/e-commerce-api/curation"
	"github.com/escape/e-commerce-api/dashboard"
	"github.com/escape/e-commerce-api/db"
	"github.com/escape/e-commerce-api/feature"
	"github.com/escape/e-commerce-api/marketplacelink"
	"github.com/escape/e-commerce-api/plan"
	"github.com/escape/e-commerce-api/web"
)

// invalidateCounts drops the dashboard's cached catalog counts for this
// request's organization.
//
// ALWAYS after db.WithTenantTx has RETURNED, and only when it returned no
// error. Deleting the key inside the transaction would let a concurrent reader
// repopulate the pre-commit value and pin it for a full TTL; deleting it on a
// path that then rolled back would just be a wasted round trip. Best effort —
// a Redis failure never fails a mutation that already committed.
func invalidateCounts(ctx context.Context) {
	org, ok := db.OrgFrom(ctx)
	if !ok {
		return
	}
	_ = dashboard.InvalidateCounts(ctx, org)
}

// Store is the data layer. Every exported method opens exactly one
// db.WithTenantTx; handlers hold a *Store and never see pgx.
type Store struct {
	pool   *pgxpool.Pool
	search Searcher
	cursor *cursorStore
}

// NewStore wires the store. rdb may be nil: the cursor map is a pure
// optimisation and the store degrades to bounded OFFSET without it.
func NewStore(pool *pgxpool.Pool, rdb *redis.Client) *Store {
	return &Store{pool: pool, search: pgSearcher{}, cursor: &cursorStore{rdb: rdb}}
}

// productColumns is the shared projection. Money is cast to text in SQL so it
// never touches a float on the way out.
// option_names and has_variants carry no to_regclass probe, for the same reason
// brand_id carries none: 0011 adds both columns in one transaction, so a schema
// with one and not the other is impossible.
const productColumns = `
    p.id, p.name, p.sku::text, p.description,
    p.price::text, p.compare_at_price::text, p.cost::text,
    p.status::text, p.tags, p.option_names, p.has_variants,
    to_char(p.created_at at time zone 'utc', 'YYYY-MM-DD"T"HH24:MI:SS"Z"'),
    to_char(p.updated_at at time zone 'utc', 'YYYY-MM-DD"T"HH24:MI:SS"Z"')`

// ---------------------------------------------------------------------------
// List
// ---------------------------------------------------------------------------

// List resolves identity and order through the Searcher seam, then hydrates
// from Postgres under RLS.
func (s *Store) List(ctx context.Context, q ListQuery) ([]Product, web.Meta, error) {
	org, _ := db.OrgFrom(ctx)

	type result struct {
		items  []Product
		meta   web.Meta
		cursor *pageCursor
	}

	// Read the cursor BEFORE the transaction opens. Redis is not part of the
	// tenant transaction and must never be able to hold one open.
	//
	// A miss is not an error: the searcher falls back to the bounded OFFSET
	// path, which returns the same page and the same boundary, so the entry
	// self-heals into the warm path on the next request.
	//
	// sort=featured FORCES THE COLD PATH: its cursor column is NULL for the
	// majority of rows and (NULL, id) > (NULL, id) is not a usable comparison
	// (featured-curation-contract.md §7.2). Bounded by design — limit <= 100.
	var from *pageCursor
	if q.usesKeyset() {
		from = s.cursor.get(ctx, org, q)
	}

	out, err := db.WithTenantTx(ctx, s.pool, func(tx pgx.Tx) (result, error) {
		// A runaway search must fail fast rather than queue behind itself.
		if _, err := tx.Exec(ctx, `SET LOCAL statement_timeout = '5s'`); err != nil {
			return result{}, err
		}

		found, err := s.search.Search(ctx, tx, q, from)
		if err != nil {
			return result{}, err
		}
		items, err := hydrate(ctx, tx, found.IDs)
		if err != nil {
			return result{}, err
		}
		return result{
			items:  items,
			meta:   web.NewMeta(web.PageParams{Page: q.Page, Limit: q.Limit}, found.Total),
			cursor: found.Cursor,
		}, nil
	})
	if err != nil {
		return nil, web.Meta{}, err
	}

	// Record where this page ended so page+1 is warm, whichever path served it.
	// Best effort, after commit, outside the transaction.
	if q.usesKeyset() {
		s.cursor.put(ctx, org, q, out.cursor)
	}
	return out.items, out.meta, nil
}

// ---------------------------------------------------------------------------
// Get
// ---------------------------------------------------------------------------

// Get returns one product. A product in another organization is invisible under
// RLS and surfaces as pgx.ErrNoRows, which the handler maps to 404 — never 403,
// because a 403 would confirm the id exists somewhere.
func (s *Store) Get(ctx context.Context, id uuid.UUID) (Product, error) {
	return db.WithTenantTx(ctx, s.pool, func(tx pgx.Tx) (Product, error) {
		items, err := hydrate(ctx, tx, []uuid.UUID{id})
		if err != nil {
			return Product{}, err
		}
		if len(items) == 0 {
			return Product{}, pgx.ErrNoRows
		}
		return items[0], nil
	})
}

// ---------------------------------------------------------------------------
// Create
// ---------------------------------------------------------------------------

// Create inserts a product, links its categories and images and writes the
// activity entry, all or nothing inside one transaction.
func (s *Store) Create(ctx context.Context, in CreateInput) (Product, error) {
	p, err := db.WithTenantTx(ctx, s.pool, func(tx pgx.Tx) (Product, error) {
		// Inside the insert transaction, before the INSERT.
		if err := plan.CheckLimit(ctx, tx, plan.ResourceProducts); err != nil {
			return Product{}, err
		}

		id, err := insertProduct(ctx, tx, in)
		if err != nil {
			return Product{}, err
		}
		if err := linkCategories(ctx, tx, id, in.CategoryIDs); err != nil {
			return Product{}, err
		}
		if err := linkImages(ctx, tx, id, in.ImageIDs); err != nil {
			return Product{}, err
		}
		// Inside the same transaction and BEFORE the activity record, so a link
		// failure rolls the whole product write back. Only when the key was present:
		// an absent key means no links, and Replace is never called speculatively.
		// The handler already answered 403 if the module is off, so reaching here
		// with Set means the module is on.
		if in.MarketplaceLinks.Set {
			if err := marketplacelink.Replace(ctx, tx, id, in.MarketplaceLinks.Value); err != nil {
				return Product{}, err
			}
		}
		if err := activity.Record(ctx, tx, activity.EntityProduct, id, activity.ActionCreated, nil); err != nil {
			return Product{}, err
		}
		return hydrateOne(ctx, tx, id)
	})
	if err != nil {
		return Product{}, err
	}
	invalidateCounts(ctx)
	return p, nil
}

func insertProduct(ctx context.Context, tx pgx.Tx, in CreateInput) (uuid.UUID, error) {
	tags := in.Tags
	if tags == nil {
		tags = []string{}
	}

	// Resolve the conflicting id BEFORE attempting the insert. A 23505 aborts
	// the transaction, so the id cannot be looked up afterwards, and PRD-T01
	// wants the create form to link straight to the product that already owns
	// the SKU. The unique index is still the real guard: this probe only
	// produces a nicer error, and the constraint below closes the race.
	// VAR-04. The SKU namespace spans products AND product_variants, and no single
	// constraint can express that. This claim is the other half of the advisory
	// lock ReplaceVariants takes: without it, a create and a variant save can both
	// pass their checks and both commit the same identifier. Taken BEFORE the
	// insert and before the probe below, so the probe reads a state nobody else can
	// change until this transaction ends.
	if err := lockSKUNamespace(ctx, tx, []string{in.SKU}); err != nil {
		return uuid.Nil, err
	}
	if err := variantSKUOwner(ctx, tx, in.SKU); err != nil {
		return uuid.Nil, err
	}
	if existing, ok, err := skuOwner(ctx, tx, in.SKU); err != nil {
		return uuid.Nil, err
	} else if ok {
		return uuid.Nil, &ErrSKUConflict{SKU: in.SKU, ExistingID: existing}
	}

	var id uuid.UUID
	err := tx.QueryRow(ctx, `
		INSERT INTO products
		    (organization_id, name, sku, description, price, compare_at_price,
		     cost, status, tags, brand_id, created_by)
		VALUES ((SELECT app_current_org()), $1, $2, $3, $4::numeric, $5::numeric,
		        $6::numeric, $7::product_status, $8, $9::uuid,
		        (SELECT app_current_user()))
		RETURNING id`,
		in.Name, in.SKU, in.Description, in.Price, in.CompareAtPrice,
		in.Cost, string(in.Status), tags, in.BrandID).Scan(&id)
	if err != nil {
		if db.IsUniqueViolation(err, "products_org_sku_key") {
			return uuid.Nil, &ErrSKUConflict{SKU: in.SKU}
		}
		// Do NOT pre-check that the brand exists. The composite FK is the arbiter:
		// a nonexistent id and another tenant's id both raise 23503, and both must
		// map to the SAME error or the endpoint becomes a membership oracle.
		if db.IsForeignKeyViolation(err) &&
			db.ConstraintName(err) == "products_brand_same_org_fkey" {
			return uuid.Nil, brandNotFound()
		}
		return uuid.Nil, err
	}
	return id, nil
}

// variantSKUOwner reports a collision between a new PRODUCT sku and an existing
// VARIANT sku. The reverse direction lives in checkSKUNamespace; both halves are
// needed because the namespace is shared and the tables are two.
//
// Probed with to_regclass so a create still works before 0011.
func variantSKUOwner(ctx context.Context, tx pgx.Tx, sku string) error {
	present, err := hasProductVariants(ctx, tx)
	if err != nil || !present {
		return err
	}
	var taken bool
	if err := tx.QueryRow(ctx,
		`SELECT exists(SELECT 1 FROM product_variants WHERE sku = $1::citext)`, sku).Scan(&taken); err != nil {
		return err
	}
	if taken {
		// No ExistingID: the holder is a variant, which has no page and no stable
		// id, so ErrVariantSKU rather than ErrSKUConflict.
		return &ErrVariantSKU{SKU: sku}
	}
	return nil
}

// skuOwner finds the product that already holds a SKU in this tenant. The
// lookup is RLS-scoped, so it can never report a product in another
// organization.
func skuOwner(ctx context.Context, tx pgx.Tx, sku string) (uuid.UUID, bool, error) {
	var id uuid.UUID
	err := tx.QueryRow(ctx, `SELECT id FROM products WHERE sku = $1`, sku).Scan(&id)
	if err != nil {
		if db.IsNoRows(err) || errors.Is(err, pgx.ErrNoRows) {
			return uuid.Nil, false, nil
		}
		return uuid.Nil, false, err
	}
	return id, true, nil
}

// ---------------------------------------------------------------------------
// Update
// ---------------------------------------------------------------------------

// Update applies a partial change set and records a field-level diff.
//
// The row is locked FOR UPDATE inside the transaction so the diff describes
// exactly the transition that is written. An empty diff writes no activity row,
// which keeps "updated" noise out of the log on a no-op save.
func (s *Store) Update(ctx context.Context, id uuid.UUID, in UpdateInput) (Product, error) {
	after, err := db.WithTenantTx(ctx, s.pool, func(tx pgx.Tx) (Product, error) {
		// THE FIRST STATEMENT IN THE TRANSACTION, BEFORE loadForUpdate's
		// SELECT … FOR UPDATE. This is the one global lock order: the curation
		// advisory lock is acquired BEFORE any products row lock, in every write
		// path (curation/seam.go, featured-curation-contract.md §1). Inverting it
		// deadlocks against PUT /featured under concurrency and passes every
		// single-threaded test in the suite — curation's
		// TestInvertedLockOrderDeadlocks drives the forbidden order into a real
		// SQLSTATE 40P01 to prove it.
		//
		// RemoveUnlessActive is a no-op, and takes NO lock, when the new status is
		// "active" or there are no ids, so the ordinary rename/price edit pays
		// nothing.
		if in.Status.Set {
			if _, err := curation.RemoveUnlessActive(ctx, tx, string(in.Status.Value), id); err != nil {
				return Product{}, err
			}
		}

		// Then the SKU namespace claim, still BEFORE the row lock, so this package
		// has ONE order everywhere: curation lock -> sku keys -> products rows.
		if in.SKU.Set {
			if err := lockSKUNamespace(ctx, tx, []string{in.SKU.Value}); err != nil {
				return Product{}, err
			}
			if err := variantSKUOwner(ctx, tx, in.SKU.Value); err != nil {
				return Product{}, err
			}
		}

		before, err := loadForUpdate(ctx, tx, id)
		if err != nil {
			return Product{}, err
		}

		// `price` IS READ-ONLY once variants exist. Checked here — AFTER
		// loadForUpdate, i.e. INSIDE the row lock — so a PATCH cannot slip an
		// authored price in between a concurrent ReplaceVariants' validation and
		// its recompute. Silently ignoring the field would let a form believe a
		// write landed; accepting it would put an authored value in a column the
		// next variant save overwrites. compare_at_price and cost stay authored and
		// writable: only price is derived.
		//
		// has_variants is read from the ROW, not from before.HasVariants: the
		// hydrated payload blanks that field when the variants module is off, and
		// the derived-column invariant has to hold regardless of a flag — for the
		// same reason Duplicate is not gated. A flag must not make a column
		// authored again behind the tenant's back.
		if in.Price.Set {
			var derived bool
			if err := tx.QueryRow(ctx,
				`SELECT has_variants FROM products WHERE id = $1`, id).Scan(&derived); err != nil {
				return Product{}, err
			}
			if derived {
				return Product{}, priceDerivedError()
			}
		}

		sets, args := buildUpdate(in)
		if len(sets) > 0 {
			args = append(args, id)
			sql := fmt.Sprintf(
				`UPDATE products SET %s, updated_at = now() WHERE id = $%d`,
				strings.Join(sets, ", "), len(args))
			if _, err := tx.Exec(ctx, sql, args...); err != nil {
				if db.IsUniqueViolation(err, "products_org_sku_key") {
					return Product{}, &ErrSKUConflict{SKU: in.SKU.Value}
				}
				if db.IsForeignKeyViolation(err) &&
					db.ConstraintName(err) == "products_brand_same_org_fkey" {
					return Product{}, brandNotFound()
				}
				return Product{}, err
			}
		}

		// category_ids and image_ids, when present, REPLACE the set: the form
		// always submits the complete selection. When absent, links are
		// untouched.
		if in.CategoryIDs.Set {
			if _, err := tx.Exec(ctx, `DELETE FROM product_categories WHERE product_id = $1`, id); err != nil {
				return Product{}, err
			}
			if err := linkCategories(ctx, tx, id, in.CategoryIDs.Value); err != nil {
				return Product{}, err
			}
		}
		if in.ImageIDs.Set {
			if err := replaceImages(ctx, tx, id, in.ImageIDs.Value); err != nil {
				return Product{}, err
			}
		}
		// marketplace_links is the same replace-set shape: present replaces the whole
		// set (`[]` and `null` both clear it), absent leaves it untouched. No lock of
		// its own — this path is already inside the products row lock, and the global
		// lock order is unaffected because links take nothing.
		if in.MarketplaceLinks.Set {
			if err := marketplacelink.Replace(ctx, tx, id, in.MarketplaceLinks.Value); err != nil {
				return Product{}, err
			}
		}

		after, err := hydrateOne(ctx, tx, id)
		if err != nil {
			return Product{}, err
		}
		if diff := diffProducts(before, after); len(diff) > 0 {
			if err := activity.Record(ctx, tx, activity.EntityProduct, id, activity.ActionUpdated, diff); err != nil {
				return Product{}, err
			}
		}
		return after, nil
	})
	if err != nil {
		return Product{}, err
	}
	// Only a status change moves a number on the dashboard: the totals count
	// every row regardless, and products_by_status is the only block a rename
	// or a price edit cannot affect. Invalidating on every PATCH would be
	// correct but would churn the key for edits that change nothing.
	if in.Status.Set {
		invalidateCounts(ctx)
	}
	return after, nil
}

// buildUpdate turns the optional fields into SET fragments. Every column name
// is a literal in this function; only values are bound.
func buildUpdate(in UpdateInput) ([]string, []any) {
	var sets []string
	var args []any
	add := func(fragment string, value any) {
		args = append(args, value)
		sets = append(sets, fmt.Sprintf(fragment, len(args)))
	}

	if in.Name.Set {
		add("name = $%d", in.Name.Value)
	}
	if in.SKU.Set {
		add("sku = $%d", in.SKU.Value)
	}
	if in.Description.Set {
		add("description = $%d", in.Description.Value)
	}
	if in.Price.Set {
		add("price = $%d::numeric", in.Price.Value)
	}
	if in.CompareAtPrice.Set {
		add("compare_at_price = $%d::numeric", in.CompareAtPrice.Value)
	}
	if in.Cost.Set {
		add("cost = $%d::numeric", in.Cost.Value)
	}
	if in.Status.Set {
		add("status = $%d::product_status", string(in.Status.Value))
	}
	if in.Tags.Set {
		tags := in.Tags.Value
		if tags == nil {
			tags = []string{}
		}
		add("tags = $%d", tags)
	}
	if in.BrandID.Set {
		// The Optional form is what makes "brand_id": null clear it while an
		// omitted key leaves it. Bound directly; the FK is the arbiter.
		add("brand_id = $%d::uuid", in.BrandID.Value)
	}
	return sets, args
}

// loadForUpdate locks the row inside the transaction, so the diff describes
// exactly the transition that gets written even under a concurrent PATCH.
func loadForUpdate(ctx context.Context, tx pgx.Tx, id uuid.UUID) (Product, error) {
	var found uuid.UUID
	if err := tx.QueryRow(ctx,
		`SELECT id FROM products WHERE id = $1 FOR UPDATE`, id).Scan(&found); err != nil {
		return Product{}, err
	}
	return hydrateOne(ctx, tx, id)
}

// ---------------------------------------------------------------------------
// Delete
// ---------------------------------------------------------------------------

// Delete hard-deletes a product; product_categories and product_images cascade.
//
// The activity entry is written BEFORE the delete, inside the same transaction,
// and records {name, sku} so the log stays readable once the row is gone.
// activity_logs has no FK to products, so the entry survives the delete.
func (s *Store) Delete(ctx context.Context, id uuid.UUID) error {
	_, err := db.WithTenantTx(ctx, s.pool, func(tx pgx.Tx) (struct{}, error) {
		before, err := hydrateOne(ctx, tx, id)
		if err != nil {
			return struct{}{}, err
		}
		if err := recordDeleted(ctx, tx, before); err != nil {
			return struct{}{}, err
		}
		tag, err := tx.Exec(ctx, `DELETE FROM products WHERE id = $1`, id)
		if err != nil {
			return struct{}{}, err
		}
		if tag.RowsAffected() == 0 {
			return struct{}{}, pgx.ErrNoRows
		}
		return struct{}{}, nil
	})
	if err != nil {
		return err
	}
	invalidateCounts(ctx)
	return nil
}

func recordDeleted(ctx context.Context, tx pgx.Tx, p Product) error {
	return activity.Record(ctx, tx, activity.EntityProduct, p.ID, activity.ActionDeleted, activity.Diff{
		"name": {Old: p.Name, New: nil},
		"sku":  {Old: p.SKU, New: nil},
	})
}

// ---------------------------------------------------------------------------
// Duplicate
// ---------------------------------------------------------------------------

// Duplicate copies a product as a draft with a de-duplicated SKU.
//
// Category links and image REFERENCES are copied: the new product_images rows
// point at the same storage_key/url, so this is a reference copy, not an S3
// copy. Deleting the original's images must therefore not delete the
// underlying object — that lifecycle rule belongs to the media feature.
func (s *Store) Duplicate(ctx context.Context, id uuid.UUID) (Product, error) {
	copied, err := db.WithTenantTx(ctx, s.pool, func(tx pgx.Tx) (Product, error) {
		// A duplicate is a create.
		if err := plan.CheckLimit(ctx, tx, plan.ResourceProducts); err != nil {
			return Product{}, err
		}

		src, err := hydrateOne(ctx, tx, id)
		if err != nil {
			return Product{}, err
		}

		var newID uuid.UUID
		// Bounded retry closes the read-then-write race between two concurrent
		// duplicates of the same product.
		var lastErr error
		for attempt := 0; attempt < 5; attempt++ {
			sku, err := dedupeSKU(ctx, tx, src.SKU, attempt)
			if err != nil {
				return Product{}, err
			}
			savepoint, err := tx.Begin(ctx)
			if err != nil {
				return Product{}, err
			}
			err = savepoint.QueryRow(ctx, `
				INSERT INTO products
				    (organization_id, name, sku, description, price, compare_at_price,
				     cost, status, tags, brand_id, option_names, created_by)
				SELECT organization_id, $2, $3, description, price, compare_at_price,
				       cost, 'draft'::product_status, tags, brand_id, option_names,
				       (SELECT app_current_user())
				  FROM products WHERE id = $1
				RETURNING id`,
				id, truncate(src.Name+" (copy)", MaxNameChars), sku).Scan(&newID)
			if err == nil {
				lastErr = nil
				if err := savepoint.Commit(ctx); err != nil {
					return Product{}, err
				}
				break
			}
			_ = savepoint.Rollback(ctx)
			if !db.IsUniqueViolation(err, "products_org_sku_key") {
				return Product{}, err
			}
			lastErr = err
		}
		if lastErr != nil {
			return Product{}, lastErr
		}

		if _, err := tx.Exec(ctx, `
			INSERT INTO product_categories (product_id, category_id, organization_id)
			SELECT $2, pc.category_id, (SELECT app_current_org())
			  FROM product_categories pc
			 WHERE pc.product_id = $1
			ON CONFLICT DO NOTHING`, id, newID); err != nil {
			return Product{}, err
		}
		if err := copyImages(ctx, tx, id, newID); err != nil {
			return Product{}, err
		}
		// AFTER copyImages: copyVariants remaps image_id onto the copy's own new
		// image rows by sort_order, so the images must already exist.
		if err := copyVariants(ctx, tx, id, newID); err != nil {
			return Product{}, err
		}
		// Marketplace links ARE gated here, unlike variants (variants-contract.md
		// §13.4). The two cases differ: a variant set is structural — a duplicate that
		// dropped it would produce a product whose price column means something else —
		// while links are an additive presentation field that a tenant with the module
		// off is not currently being served at all. Copying them would write rows the
		// caller cannot see, read or remove through any endpoint. The rows on the
		// ORIGINAL are untouched either way, so nothing is lost by a flag.
		if ident, _ := web.Ident(ctx); ident.Features.Enabled(feature.MarketplaceLinks) {
			if err := marketplacelink.CopyTo(ctx, tx, id, newID); err != nil {
				return Product{}, err
			}
		}
		// The FROM-PRICE needs no recompute — copied prices produce the copied
		// minimum — but variant_index does, and it feeds the GENERATED
		// search_vector, so the copy would otherwise be unfindable by variant SKU
		// or option value.
		if err := recomputeFromPrice(ctx, tx, []uuid.UUID{newID}); err != nil {
			return Product{}, err
		}
		if err := activity.Record(ctx, tx, activity.EntityProduct, newID, activity.ActionCreated, nil); err != nil {
			return Product{}, err
		}
		return hydrateOne(ctx, tx, newID)
	})
	if err != nil {
		return Product{}, err
	}
	invalidateCounts(ctx)
	return copied, nil
}

// dedupeSKU picks the first free SKU of the form <base>-copy, <base>-copy-2,
// <base>-copy-3, ...
//
// citext makes the LIKE probe case-insensitive and lets it use the unique
// index. attempt shifts the starting point so the bounded retry above does not
// re-pick the SKU that just collided.
func dedupeSKU(ctx context.Context, tx pgx.Tx, base string, attempt int) (string, error) {
	// Reserve room for the longest suffix we may add, truncating the BASE and
	// never the suffix — a truncated suffix would stop being unique.
	const suffix = "-copy"
	maxBase := MaxSKUChars - len(suffix) - 4
	if len(base) > maxBase {
		base = base[:maxBase]
	}

	rows, err := tx.Query(ctx,
		`SELECT sku::text FROM products WHERE sku ILIKE $1 || '-copy%'`, base)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	taken := map[string]struct{}{}
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return "", err
		}
		taken[strings.ToLower(s)] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		return "", err
	}

	skipped := 0
	for n := 1; n < 10000; n++ {
		candidate := base + suffix
		if n > 1 {
			candidate = fmt.Sprintf("%s%s-%d", base, suffix, n)
		}
		if _, used := taken[strings.ToLower(candidate)]; used {
			continue
		}
		if skipped < attempt {
			skipped++
			continue
		}
		return candidate, nil
	}
	return "", errors.New("product: exhausted duplicate SKU space")
}

func truncate(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max]
}

// ---------------------------------------------------------------------------
// Bulk
// ---------------------------------------------------------------------------

// Bulk applies one action to up to 500 products with accurate per-item partial
// failures.
//
// One transaction for the request; each id runs inside its own SAVEPOINT
// (tx.Begin on a pgx tx nests as one). A failing item rolls back to its
// savepoint and appends to errors[]; the outer transaction keeps going. Without
// savepoints the first error aborts the whole transaction and every subsequent
// statement fails with 25P02 — which is exactly how partial failures get
// silently swallowed.
//
// An id belonging to another organization is invisible under RLS and reports as
// NOT_FOUND, byte-identical to a genuinely absent id. A bulk endpoint that
// distinguished the two would be a tenant-membership oracle at 500 ids per
// request.
func (s *Store) Bulk(ctx context.Context, in BulkInput) (BulkResult, error) {
	out, err := db.WithTenantTx(ctx, s.pool, func(tx pgx.Tx) (BulkResult, error) {
		out := BulkResult{Errors: []BulkItemError{}}

		// THE OUTER TRANSACTION, BEFORE THE PER-ITEM LOOP — not inside bulkOne.
		// Two reasons, both load-bearing: each bulkOne runs in a savepoint that can
		// roll back independently, and a curation removal must not be undone by an
		// unrelated per-item failure; and the advisory lock must be taken exactly
		// once. It is also the first products-touching statement of the
		// transaction, which is the one global lock order — curation lock before
		// any products row lock (curation/seam.go).
		//
		// BulkDelete needs no call: the FK cascade removes the row (CUR-T05) and
		// the dense-rank read makes the gap invisible.
		if in.Action == BulkSetStatus && in.Params.Status != nil {
			n, err := curation.RemoveUnlessActive(ctx, tx, string(*in.Params.Status), in.IDs...)
			if err != nil {
				return out, err
			}
			out.Unfeatured = n
		}

		// assign/remove_category resolve the target ONCE, through the same
		// RLS-scoped chokepoint every other path uses. A category outside the
		// tenant fails the whole request rather than 500 identical per-item
		// errors.
		if in.Action == BulkAssignCategory || in.Action == BulkRemoveCategory {
			var exists bool
			if err := tx.QueryRow(ctx,
				`SELECT exists(SELECT 1 FROM categories WHERE id = $1)`, *in.Params.CategoryID).Scan(&exists); err != nil {
				return out, err
			}
			if !exists {
				return out, invalidCategoryFor(*in.Params.CategoryID)
			}
		}

		for _, id := range in.IDs {
			if err := s.bulkOne(ctx, tx, in, id); err != nil {
				out.Failed++
				out.Errors = append(out.Errors, bulkErrorFor(id, err))
				continue
			}
			out.Succeeded++
		}
		return out, nil
	})
	if err != nil {
		return BulkResult{}, err
	}
	// Once, for the whole batch, not per item — and unconditionally, because
	// set_status and delete both move counts and a partial success still moved
	// them.
	if out.Succeeded > 0 {
		invalidateCounts(ctx)
	}
	return out, nil
}

func (s *Store) bulkOne(ctx context.Context, tx pgx.Tx, in BulkInput, id uuid.UUID) error {
	sp, err := tx.Begin(ctx)
	if err != nil {
		return err
	}
	if err := applyBulk(ctx, sp, in, id); err != nil {
		_ = sp.Rollback(ctx)
		return err
	}
	return sp.Commit(ctx)
}

func applyBulk(ctx context.Context, tx pgx.Tx, in BulkInput, id uuid.UUID) error {
	switch in.Action {
	case BulkSetStatus:
		tag, err := tx.Exec(ctx,
			`UPDATE products SET status = $2::product_status, updated_at = now() WHERE id = $1`,
			id, string(*in.Params.Status))
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return pgx.ErrNoRows
		}
		action := activity.ActionUpdated
		if *in.Params.Status == StatusArchived {
			action = activity.ActionArchived
		}
		return activity.Record(ctx, tx, activity.EntityProduct, id, action, activity.Diff{
			"status": {Old: nil, New: string(*in.Params.Status)},
		})

	case BulkAssignCategory:
		if err := requireVisible(ctx, tx, id); err != nil {
			return err
		}
		// Same chokepoint as every other linking path.
		if err := linkCategories(ctx, tx, id, []uuid.UUID{*in.Params.CategoryID}); err != nil {
			return err
		}
		return activity.Record(ctx, tx, activity.EntityProduct, id, activity.ActionUpdated, activity.Diff{
			"categories": {Old: nil, New: in.Params.CategoryID.String()},
		})

	case BulkRemoveCategory:
		if err := requireVisible(ctx, tx, id); err != nil {
			return err
		}
		// RLS scopes the join table directly here, so no extra guard is needed:
		// a DELETE can only ever remove rows this tenant can see.
		if _, err := tx.Exec(ctx,
			`DELETE FROM product_categories WHERE product_id = $1 AND category_id = $2`,
			id, *in.Params.CategoryID); err != nil {
			return err
		}
		return activity.Record(ctx, tx, activity.EntityProduct, id, activity.ActionUpdated, activity.Diff{
			"categories": {Old: in.Params.CategoryID.String(), New: nil},
		})

	case BulkDelete:
		p, err := hydrateOne(ctx, tx, id)
		if err != nil {
			return err
		}
		if err := recordDeleted(ctx, tx, p); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `DELETE FROM products WHERE id = $1`, id)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return pgx.ErrNoRows
		}
		return nil
	}
	return fmt.Errorf("product: unknown bulk action %q", in.Action)
}

func requireVisible(ctx context.Context, tx pgx.Tx, id uuid.UUID) error {
	var exists bool
	if err := tx.QueryRow(ctx, `SELECT exists(SELECT 1 FROM products WHERE id = $1)`, id).Scan(&exists); err != nil {
		return err
	}
	if !exists {
		return pgx.ErrNoRows
	}
	return nil
}

// bulkErrorFor maps a per-item failure to its wire form. Cross-tenant and
// absent both land on NOT_FOUND with identical wording.
func bulkErrorFor(id uuid.UUID, err error) BulkItemError {
	switch {
	case db.IsNoRows(err) || errors.Is(err, pgx.ErrNoRows):
		return BulkItemError{ID: id, Code: string(web.CodeNotFound), Message: "Product not found."}
	}
	var invalid *ErrInvalidCategory
	if errors.As(err, &invalid) {
		return BulkItemError{ID: id, Code: string(CodeInvalidCategory), Message: "Category not found."}
	}
	var conflict *ErrSKUConflict
	if errors.As(err, &conflict) {
		return BulkItemError{ID: id, Code: string(web.CodeConflict), Message: "A product with this SKU already exists."}
	}
	var apiErr *web.APIError
	if errors.As(err, &apiErr) {
		return BulkItemError{ID: id, Code: string(apiErr.Code), Message: apiErr.Message}
	}
	return BulkItemError{ID: id, Code: string(web.CodeInternal), Message: "Something went wrong."}
}

// ---------------------------------------------------------------------------
// Activity
// ---------------------------------------------------------------------------

// Activity reads activity_logs for one product, joined to users for
// attribution.
//
// Visibility of the product itself is checked FIRST: without it, activity for a
// cross-tenant id would be probeable even though RLS empties the result.
func (s *Store) Activity(ctx context.Context, id uuid.UUID, page web.PageParams) ([]ActivityEntry, web.Meta, error) {
	type result struct {
		items []ActivityEntry
		total int
	}
	out, err := db.WithTenantTx(ctx, s.pool, func(tx pgx.Tx) (result, error) {
		if err := requireVisible(ctx, tx, id); err != nil {
			return result{}, err
		}

		var total int
		if err := tx.QueryRow(ctx, `
			SELECT count(*) FROM activity_logs
			 WHERE entity_type = 'product' AND entity_id = $1`, id).Scan(&total); err != nil {
			return result{}, err
		}

		rows, err := tx.Query(ctx, `
			SELECT a.id, a.action::text, a.diff, u.id, u.full_name,
			       to_char(a.created_at at time zone 'utc', 'YYYY-MM-DD"T"HH24:MI:SS"Z"')
			  FROM activity_logs a
			  LEFT JOIN users u ON u.id = a.user_id
			 WHERE a.entity_type = 'product' AND a.entity_id = $1
			 ORDER BY a.created_at DESC, a.id DESC
			 LIMIT $2 OFFSET $3`, id, page.Limit, page.Offset())
		if err != nil {
			return result{}, err
		}
		defer rows.Close()

		items := []ActivityEntry{}
		for rows.Next() {
			var e ActivityEntry
			var diff map[string]FieldChange
			var userID *uuid.UUID
			var fullName *string
			if err := rows.Scan(&e.ID, &e.Action, &diff, &userID, &fullName, &e.CreatedAt); err != nil {
				return result{}, err
			}
			e.Diff = diff
			if userID != nil {
				name := ""
				if fullName != nil {
					name = *fullName
				}
				e.User = &ActivityActor{ID: *userID, FullName: name}
			}
			items = append(items, e)
		}
		return result{items: items, total: total}, rows.Err()
	})
	if err != nil {
		return nil, web.Meta{}, err
	}
	return out.items, web.NewMeta(page, out.total), nil
}

// ---------------------------------------------------------------------------
// The ISO-T04 chokepoint
// ---------------------------------------------------------------------------

// linkCategories is the ONLY place a category link is ever written.
//
// THE ATTACK: a manager in Org A posts category_ids containing a uuid that
// belongs to Org B. RLS on product_categories does not stop this on its own —
// the inserted row's organization_id is Org A (written server-side from
// app_current_org), so WITH CHECK passes, and the FK category_id -> categories
// is validated by the system, which BYPASSES RLS on the referenced table. A
// naive INSERT ... VALUES creates the row and links an Org A product to an Org
// B category. ISO-T04 exists precisely because that passes a naive
// implementation.
//
// THE FIX: never insert a client-supplied category_id directly. Insert
// INSERT ... SELECT through the RLS-protected categories table, so the SELECT
// itself is filtered to the caller's tenant, then compare the returned count
// against the requested count. A mismatch means at least one id was not visible
// here, which rolls the whole transaction back — no partial linking.
//
// Create, Update, Duplicate and bulk assign_category all funnel through this
// one function, so there is exactly one place the check can be forgotten.
func linkCategories(ctx context.Context, tx pgx.Tx, productID uuid.UUID, ids []uuid.UUID) error {
	if len(ids) == 0 {
		return nil
	}
	want := make([]uuid.UUID, 0, len(ids))
	seen := map[uuid.UUID]struct{}{}
	for _, id := range ids {
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		want = append(want, id)
	}

	// organization_id is written from app_current_org(), never from the request
	// and never from the category row, so a compromised categories row cannot
	// pivot the join into another tenant.
	rows, err := tx.Query(ctx, `
		INSERT INTO product_categories (product_id, category_id, organization_id)
		SELECT $1, c.id, (SELECT app_current_org())
		  FROM categories c
		 WHERE c.id = ANY($2::uuid[])
		ON CONFLICT (product_id, category_id) DO UPDATE SET category_id = EXCLUDED.category_id
		RETURNING category_id`, productID, want)
	if err != nil {
		return err
	}
	defer rows.Close()

	linked := map[uuid.UUID]struct{}{}
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			return err
		}
		linked[id] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		return err
	}

	if len(linked) != len(want) {
		missing := make([]uuid.UUID, 0, len(want)-len(linked))
		for _, id := range want {
			if _, ok := linked[id]; !ok {
				missing = append(missing, id)
			}
		}
		return &ErrInvalidCategory{IDs: missing}
	}
	return nil
}

// ---------------------------------------------------------------------------
// Images — owned by the media feature (0004); read and copied here only.
// ---------------------------------------------------------------------------

func hasProductImages(ctx context.Context, tx pgx.Tx) (bool, error) {
	var present bool
	err := tx.QueryRow(ctx, `SELECT to_regclass('product_images') IS NOT NULL`).Scan(&present)
	return present, err
}

func linkImages(ctx context.Context, tx pgx.Tx, productID uuid.UUID, ids []uuid.UUID) error {
	if len(ids) == 0 {
		return nil
	}
	present, err := hasProductImages(ctx, tx)
	if err != nil || !present {
		return err
	}
	_, err = tx.Exec(ctx,
		`UPDATE product_images SET product_id = $1 WHERE id = ANY($2::uuid[])`, productID, ids)
	return err
}

func replaceImages(ctx context.Context, tx pgx.Tx, productID uuid.UUID, ids []uuid.UUID) error {
	present, err := hasProductImages(ctx, tx)
	if err != nil || !present {
		return err
	}
	if _, err := tx.Exec(ctx, `
		UPDATE product_images SET product_id = NULL
		 WHERE product_id = $1 AND NOT (id = ANY($2::uuid[]))`, productID, ids); err != nil {
		return err
	}
	return linkImages(ctx, tx, productID, ids)
}

// copyImages copies image REFERENCES: new rows pointing at the same underlying
// object, never a new upload.
func copyImages(ctx context.Context, tx pgx.Tx, src, dst uuid.UUID) error {
	present, err := hasProductImages(ctx, tx)
	if err != nil || !present {
		return err
	}
	_, err = tx.Exec(ctx, `
		INSERT INTO product_images (organization_id, product_id, storage_key, url, thumb_url, alt_text, sort_order)
		SELECT (SELECT app_current_org()), $2, storage_key, url, thumb_url, alt_text, sort_order
		  FROM product_images WHERE product_id = $1`, src, dst)
	return err
}

// ---------------------------------------------------------------------------
// Hydration — unchanged by any search swap
// ---------------------------------------------------------------------------

// hydrate loads full products for an ordered id list.
//
// WITH ORDINALITY preserves the order the searcher chose. That is load-bearing:
// relevance order cannot be re-derived after the fact and would otherwise be
// lost. The two LATERALs kill the N+1 on categories and images in one statement.
//
// Because this runs under RLS, an id the searcher should never have produced
// simply yields no row.
func hydrate(ctx context.Context, tx pgx.Tx, ids []uuid.UUID) ([]Product, error) {
	if len(ids) == 0 {
		return []Product{}, nil
	}
	imagesPresent, err := hasProductImages(ctx, tx)
	if err != nil {
		return nil, err
	}
	imageLateral := `LEFT JOIN LATERAL (SELECT NULL::json) img(images) ON true`
	if imagesPresent {
		imageLateral = `
		LEFT JOIN LATERAL (
		    SELECT json_agg(json_build_object(
		               'id', i.id, 'url', i.url, 'thumb_url', i.thumb_url,
		               'alt_text', i.alt_text, 'sort_order', i.sort_order)
		           ORDER BY i.sort_order)
		      FROM product_images i WHERE i.product_id = p.id) img(images) ON true`
	}

	sql := fmt.Sprintf(`
SELECT %s, cat.categories, brd.brand, img.images
  FROM products p
  JOIN unnest($1::uuid[]) WITH ORDINALITY AS o(id, ord) ON o.id = p.id
  LEFT JOIN LATERAL (
      SELECT json_agg(json_build_object('id', c.id, 'name', c.name) ORDER BY c.name)
        FROM product_categories pc
        JOIN categories c ON c.id = pc.category_id
       WHERE pc.product_id = p.id) cat(categories) ON true
  LEFT JOIN LATERAL (
      SELECT json_build_object('id', b.id, 'name', b.name)
        FROM brands b WHERE b.id = p.brand_id) brd(brand) ON true
  %s
 ORDER BY o.ord`, productColumns, imageLateral)

	rows, err := tx.Query(ctx, sql, ids)
	if err != nil {
		return nil, fmt.Errorf("product: hydrate: %w", err)
	}
	defer rows.Close()

	out := make([]Product, 0, len(ids))
	for rows.Next() {
		var p Product
		var status string
		var cats []CategoryRef
		var brand *BrandRef
		var imgs []Image
		var hasVariants bool
		if err := rows.Scan(
			&p.ID, &p.Name, &p.SKU, &p.Description,
			&p.Price, &p.CompareAtPrice, &p.Cost,
			&status, &p.Tags, &p.OptionNames, &hasVariants,
			&p.CreatedAt, &p.UpdatedAt,
			&cats, &brand, &imgs,
		); err != nil {
			return nil, err
		}
		p.Status = Status(status)
		p.Categories = cats
		p.Brand = brand
		p.Images = imgs
		if p.Categories == nil {
			p.Categories = []CategoryRef{}
		}
		if p.Images == nil {
			p.Images = []Image{}
		}
		if p.Tags == nil {
			p.Tags = []string{}
		}
		if p.OptionNames == nil {
			p.OptionNames = []string{}
		}
		hv := hasVariants
		p.HasVariants, p.PriceIsFrom = &hv, &hv
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := decorateFeatures(ctx, tx, out); err != nil {
		return nil, err
	}
	return out, nil
}

// decorateFeatures applies the per-module presence rules to a hydrated page.
//
// It reads the caller's resolved module flags off the CONTEXT (web.Ident), not off
// a parameter: the flag map is on the identity the Tenant middleware already
// resolved, and threading it through every store signature would buy nothing.
// web.Ident fails closed — a worker context or a missing Tenant middleware has a
// nil Set, so every module reads as OFF and the payload degrades to v2. The
// failure mode of a plumbing bug is "fields missing", never "fields ungated".
//
// Three rules:
//
//   - brands off  -> Brand is nil. A pointer with omitempty, so the key is absent
//     (BRA-T10). The store cannot do this in hydrate's SQL: it has no identity
//     there and the check belongs where the identity is.
//   - variants off -> option_names, has_variants and price_is_from are ALL blanked,
//     so a disabled tenant's product payload is byte-identical to v2 (VAR-T20).
//   - featured off -> the `featured` key is ABSENT. When on it is present and
//     either null or {position}. curation.Positions is skipped ENTIRELY when off,
//     which is what makes "absent" cheap as well as correct.
func decorateFeatures(ctx context.Context, tx pgx.Tx, ps []Product) error {
	ident, _ := web.Ident(ctx)

	if !ident.Features.Enabled(feature.Brands) {
		for i := range ps {
			ps[i].Brand = nil
		}
	}
	if !ident.Features.Enabled(feature.Variants) {
		for i := range ps {
			ps[i].OptionNames = nil
			ps[i].HasVariants = nil
			ps[i].PriceIsFrom = nil
		}
	}
	// marketplace_links off -> the field stays nil, so the key is ABSENT, and NO
	// QUERY IS ISSUED (MKT-T08). The decision is made here, before the read, not
	// after it: there is deliberately no path where link rows are loaded and then
	// filtered out of a response, because that is the shape that leaks through
	// logs, ETags and timing.
	//
	// ONE call for the whole page, never one per product.
	if ident.Features.Enabled(feature.MarketplaceLinks) && len(ps) > 0 {
		ids := make([]uuid.UUID, 0, len(ps))
		for i := range ps {
			ids = append(ids, ps[i].ID)
		}
		byProduct, err := marketplacelink.LoadFor(ctx, tx, ids)
		if err != nil {
			return err
		}
		for i := range ps {
			// A product with no links gets &[]Link{} — an empty ARRAY, never null and
			// never an absent key.
			links := byProduct[ps[i].ID]
			if links == nil {
				links = []marketplacelink.Link{}
			}
			ps[i].MarketplaceLinks = &links
		}
	}

	if !ident.Features.Enabled(feature.Featured) || len(ps) == 0 {
		return nil
	}
	// ONE call per response, not one per product.
	pos, err := curation.Positions(ctx, tx)
	if err != nil {
		return err
	}
	for i := range ps {
		field := &FeaturedField{}
		if n, ok := pos[ps[i].ID]; ok {
			field.Ref = &FeaturedRef{Position: n}
		}
		ps[i].Featured = field
	}
	return nil
}

func hydrateOne(ctx context.Context, tx pgx.Tx, id uuid.UUID) (Product, error) {
	items, err := hydrate(ctx, tx, []uuid.UUID{id})
	if err != nil {
		return Product{}, err
	}
	if len(items) == 0 {
		return Product{}, pgx.ErrNoRows
	}
	return items[0], nil
}

// ---------------------------------------------------------------------------
// Diff
// ---------------------------------------------------------------------------

// diffProducts records only fields that actually changed, with values encoded
// exactly as the API encodes them (money as decimal strings).
//
// description diffs record the SANITIZED value — the only value that was ever
// stored — so the activity log can never become a second XSS store.
func diffProducts(before, after Product) activity.Diff {
	diff := activity.Diff{}
	cmp := func(field string, old, new any) {
		if fmt.Sprint(old) != fmt.Sprint(new) {
			diff[field] = activity.Change{Old: old, New: new}
		}
	}
	cmp("name", before.Name, after.Name)
	cmp("sku", before.SKU, after.SKU)
	cmp("description", strOrNil(before.Description), strOrNil(after.Description))
	cmp("price", before.Price, after.Price)
	cmp("compare_at_price", strOrNil(before.CompareAtPrice), strOrNil(after.CompareAtPrice))
	cmp("cost", strOrNil(before.Cost), strOrNil(after.Cost))
	cmp("status", string(before.Status), string(after.Status))
	cmp("tags", strings.Join(before.Tags, ","), strings.Join(after.Tags, ","))
	cmp("categories", categoryNames(before), categoryNames(after))
	cmp("brand", brandName(before), brandName(after))
	// marketplace_links is diffed as COUNTS ONLY — {"before": 2, "after": 3} —
	// never the URLs or the labels. Eight 2 KB URLs on every product save would
	// make activity_logs the largest table in the schema, and the log is not a
	// second copy of the catalogue. The diff exists so "someone changed the links"
	// is visible; the links themselves are one GET away.
	//
	// Both pointers are nil when the module is off, in which case there is nothing
	// to diff — and a flag must not be able to synthesise a "links were removed"
	// entry.
	if before.MarketplaceLinks != nil && after.MarketplaceLinks != nil {
		cmp("marketplace_links", len(*before.MarketplaceLinks), len(*after.MarketplaceLinks))
	}
	// option_names, variant_count and the from-price are diffed by
	// ReplaceVariants, not here: this function compares two hydrated payloads and
	// a PATCH cannot move any of them.
	return diff
}

func brandName(p Product) any {
	if p.Brand == nil {
		return nil
	}
	return p.Brand.Name
}

func categoryNames(p Product) string {
	names := make([]string, 0, len(p.Categories))
	for _, c := range p.Categories {
		names = append(names, c.Name)
	}
	return strings.Join(names, ",")
}

func strOrNil(s *string) any {
	if s == nil {
		return nil
	}
	return *s
}
