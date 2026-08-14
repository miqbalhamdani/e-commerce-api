package brand

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/escape/e-commerce-api/activity"
	"github.com/escape/e-commerce-api/dashboard"
	"github.com/escape/e-commerce-api/db"
	"github.com/escape/e-commerce-api/web"
)

// ---------------------------------------------------------------------------
// Sort whitelist
// ---------------------------------------------------------------------------

// sortable is a closed map. Every value here is a compile-time constant; not one
// byte of it is derived from a request.
//
// ORDER BY cannot be parameterised, which makes `sort` the ONLY dynamic text in
// this module. This map plus the two direction constants below are the entire
// defence, and they are sufficient because the assembled fragment can only ever
// be built from values that appear literally in this file.
var sortable = map[string]string{
	"name":          "b.name",
	"product_count": "coalesce(c.n, 0)",
}

// The only two direction values that can ever reach SQL — constants selected by
// a boolean, never a string taken from input.
const (
	dirASC  = "ASC"
	dirDESC = "DESC"
)

// defaultSort is what an absent ?sort means: name ascending.
const defaultSort = "name"

// SortKeys returns the whitelist keys, for the contract doc and for the test that
// asserts the closed set has not silently grown.
func SortKeys() []string {
	out := make([]string, 0, len(sortable))
	for k := range sortable {
		out = append(out, k)
	}
	return out
}

// parseSort maps a raw ?sort value onto the whitelist. A leading "-" means
// descending. An unknown key is a 400 — never a silent default, because a silent
// default is what makes an injection attempt look successful.
//
// docs/03 §4.2 names `name` and `-product_count`; both directions of both keys
// are accepted.
func parseSort(raw string) (key string, desc bool, err error) {
	if raw == "" {
		return defaultSort, false, nil
	}
	key = raw
	if key[0] == '-' {
		desc = true
		key = key[1:]
	}
	if _, ok := sortable[key]; !ok {
		return "", false, web.Validation("Unknown sort key.",
			web.FieldIssue{Field: "sort", Issue: "unsupported_value"})
	}
	return key, desc, nil
}

// orderBy assembles the ORDER BY fragment from literals only. b.id is appended as
// a tiebreaker in the same direction, so the order is total and stable.
func orderBy(key string, desc bool) string {
	expr, ok := sortable[key]
	if !ok {
		// Unreachable through the handler: parseSort rejects an unknown key with a
		// 400. Falling back to the default keeps a future second caller safe
		// rather than assembling an empty fragment.
		expr = sortable[defaultSort]
	}
	dir := dirASC
	if desc {
		dir = dirDESC
	}
	return fmt.Sprintf(" order by %s %s, b.id %s", expr, dir, dir)
}

// ---------------------------------------------------------------------------
// Cache invalidation
// ---------------------------------------------------------------------------

// invalidateCounts drops the dashboard's cached catalog counts for this request's
// organization.
//
// ALWAYS after db.WithTenantTx has RETURNED, and only when it returned no error.
// Deleting the key inside the transaction would let a concurrent reader
// repopulate the pre-commit value and pin it for a full 60 s TTL. Best effort —
// a Redis failure never fails a mutation that already committed.
//
// Called from Create and Delete only. An Update moves no product, category or
// membership count. A Delete with ?detach=true mutates products rows, and this
// would otherwise be the only mutating path touching products without it.
func invalidateCounts(ctx context.Context) {
	org, ok := db.OrgFrom(ctx)
	if !ok {
		return
	}
	_ = dashboard.InvalidateCounts(ctx, org)
}

// ---------------------------------------------------------------------------
// Store
// ---------------------------------------------------------------------------

// Store is the SQL layer. It holds a pool and nothing else — there is no second
// implementation, so there is no interface.
//
// Every exported method body is a single db.WithTenantTx, which is the only way a
// store gets a pgx.Tx. Nested calls are not supported, so a method that needs two
// things atomically does both inside one callback.
//
// Every statement also carries `organization_id = (select app_current_org())` as
// defence in depth despite RLS; uniqueSlug's probe is the one deliberate
// exception (see slug.go).
type Store struct{ pool *pgxpool.Pool }

// NewStore returns a Store over pool. dashboard.InvalidateCounts reaches its
// Redis client through the process-wide seam dashboard.New installs, so there is
// nothing else to inject.
func NewStore(pool *pgxpool.Pool) *Store { return &Store{pool: pool} }

// brandSelect is the read shape for both List and Get.
//
// The product count comes from ONE pre-aggregated LEFT JOIN subquery:
//
//   - Aggregated BEFORE the join, so it runs once and yields at most one row per
//     brand. A correlated `(select count(*) …)` in the select list is the N+1
//     docs/01 §4.2b forbids, and a Go rollup over raw pairs would ship every
//     (brand_id, product_id) pair over the wire.
//   - LEFT JOIN + coalesce(c.n, 0): a brand with no products appears with
//     product_count 0, never dropped.
//   - idx_products_org_brand (migration 0010) covers the subquery.
//   - count(*) counts EVERY product regardless of status, archived included —
//     the same measure the delete guard uses, so the 409's number always equals
//     the badge's.
//
// No to_regclass probe: products exists from 0003 and 0010 adds brand_id itself,
// so a schema with the column but not the table is impossible.
// (category/store.go probes only because 0002 predates 0003.)
//
// b.name::text / b.slug::text scan citext as text so pgx maps them to string.
const brandSelect = `
	select b.id, b.name::text, b.slug::text, b.description, b.website_url,
	       coalesce(c.n, 0) as product_count,
	       b.created_at, b.updated_at
	  from brands b
	  left join (
	        select brand_id, count(*) as n
	          from products
	         where organization_id = (select app_current_org())
	           and brand_id is not null
	         group by brand_id
	       ) c on c.brand_id = b.id
	 where b.organization_id = (select app_current_org())`

// writeCols is the RETURNING list on an insert or update. product_count is not
// in it — the caller supplies the number it already knows or re-reads.
const writeCols = `id, name::text, slug::text, description, website_url, created_at, updated_at`

func scanBrand(row pgx.Row) (Brand, error) {
	var b Brand
	err := row.Scan(&b.ID, &b.Name, &b.Slug, &b.Description, &b.WebsiteURL,
		&b.ProductCount, &b.CreatedAt, &b.UpdatedAt)
	return b, err
}

func scanWritten(row pgx.Row) (Brand, error) {
	var b Brand
	err := row.Scan(&b.ID, &b.Name, &b.Slug, &b.Description, &b.WebsiteURL,
		&b.CreatedAt, &b.UpdatedAt)
	return b, err
}

// ---------------------------------------------------------------------------
// Reads
// ---------------------------------------------------------------------------

// List returns every brand in the tenant, filtered and sorted in SQL.
//
// Filtering and sorting happen in SQL, not in Go: categories filter in Go only
// because a tree must keep non-matching ancestors reachable, and a flat list has
// no such constraint.
//
// search is an unanchored ILIKE on citext, bound as a parameter — % and _ are
// pattern metacharacters to ILIKE but the value can never escape the string, and
// a broad pattern over at most 1,000 rows costs nothing. No trigram index at this
// size.
func (s *Store) List(ctx context.Context, opts ListOptions) ([]Brand, error) {
	sql := brandSelect + `
	   and ($1::text = '' or b.name ilike '%' || $1::text || '%')` +
		orderBy(opts.Sort, opts.Desc)

	return db.WithTenantTx(ctx, s.pool, func(tx pgx.Tx) ([]Brand, error) {
		rows, err := tx.Query(ctx, sql, opts.Search)
		if err != nil {
			return nil, err
		}
		defer rows.Close()

		var out []Brand
		for rows.Next() {
			b, err := scanBrand(rows)
			if err != nil {
				return nil, err
			}
			out = append(out, b)
		}
		return out, rows.Err()
	})
}

// Get returns one brand with its real product count.
//
// The same query as List with an id predicate — NOT List() plus an in-memory
// find, which would read the whole tenant catalogue to answer a point lookup. A
// row outside the tenant is indistinguishable from a row that does not exist:
// RLS returns zero either way, and so does this.
func (s *Store) Get(ctx context.Context, id uuid.UUID) (*Detail, error) {
	return db.WithTenantTx(ctx, s.pool, func(tx pgx.Tx) (*Detail, error) {
		b, err := scanBrand(tx.QueryRow(ctx, brandSelect+`
		   and b.id = $1`, id))
		if db.IsNoRows(err) {
			return nil, ErrNotFound
		}
		if err != nil {
			return nil, err
		}
		return &Detail{Brand: b}, nil
	})
}

// ---------------------------------------------------------------------------
// Create
// ---------------------------------------------------------------------------

// Create inserts a brand. slug is server-generated and never accepted from the
// client.
func (s *Store) Create(ctx context.Context, in CreateInput) (*Brand, error) {
	created, err := db.WithTenantTx(ctx, s.pool, func(tx pgx.Tx) (*Brand, error) {
		// The 1,000-brand ceiling (BRA-08), inside the insert transaction and
		// before the INSERT.
		//
		// THIS CHECK IS RACY UNDER READ COMMITTED AND THAT IS DELIBERATE. Two
		// concurrent creates at 999 can both commit, landing 1,001 rows.
		// docs/02 §3.6a is explicit that no correctness depends on the number, and
		// the overshoot costs one extra row. Closing it would need SERIALIZABLE, an
		// org advisory lock, or a constraint trigger — each of which puts a
		// serialisation point on EVERY brand insert, including a CSV import's
		// per-row inserts, turning a 50,000-row upload into a quadratic write.
		//
		// DO NOT "FIX" THIS WITH A CONSTRAINT TRIGGER. If a hard bound is ever
		// genuinely wanted, the cheapest correct form is a SERIALIZABLE retry on
		// this path only — and that is a decision, not a cleanup.
		//
		// It is also not a plan quota: plans.json has no maxBrands, so there is no
		// plan.CheckLimit call and no plan.RegisterCount for brands anywhere.
		var n int
		if err := tx.QueryRow(ctx, `
			select count(*) from brands
			 where organization_id = (select app_current_org())`).Scan(&n); err != nil {
			return nil, err
		}
		if n >= MaxBrandsPerOrg {
			return nil, ErrBrandLimit(MaxBrandsPerOrg)
		}

		slug, err := uniqueSlug(ctx, tx, in.Name)
		if err != nil {
			return nil, err
		}

		b, err := scanWritten(tx.QueryRow(ctx, `
			insert into brands (organization_id, name, slug, description, website_url)
			values ((select app_current_org()), $1, $2, $3, $4)
			returning `+writeCols,
			in.Name, slug, in.Description, in.WebsiteURL))
		if err != nil {
			return nil, mapWriteError(err)
		}
		// A brand-new brand has no products by construction.
		b.ProductCount = 0

		if err := activity.Record(ctx, tx, activity.EntityBrand, b.ID, activity.ActionCreated, nil); err != nil {
			return nil, err
		}
		return &b, nil
	})
	if err != nil {
		return nil, err
	}
	invalidateCounts(ctx)
	return created, nil
}

// mapWriteError turns a unique violation into the right domain error. The
// constraint is the arbiter, never a pre-flight SELECT: a pre-check is both a
// TOCTOU race and a cheaper enumeration oracle than the insert — no write, no
// rate-limit pressure, no activity row.
func mapWriteError(err error) error {
	switch {
	case db.IsUniqueViolation(err, "brands_org_name_key"):
		return ErrDuplicateName
	case db.IsUniqueViolation(err, "brands_org_slug_key"):
		// Only reachable when two names fold to the same slug. Reported against
		// `name`, the field the user typed — slug is server-generated, so naming
		// it would name a field the caller never sent and cannot fix.
		return ErrDuplicateName
	}
	return err
}

// ---------------------------------------------------------------------------
// Update
// ---------------------------------------------------------------------------

// Update applies any subset of the mutable fields. An absent key leaves the field
// unchanged; an explicit null clears description or website_url. slug is never in
// the SET list: renaming does not re-slug.
//
// A no-op PATCH still writes and returns 200, but records no activity entry.
func (s *Store) Update(ctx context.Context, id uuid.UUID, in UpdateInput) (*Brand, error) {
	return db.WithTenantTx(ctx, s.pool, func(tx pgx.Tx) (*Brand, error) {
		var before Brand
		err := tx.QueryRow(ctx, `
			select name::text, slug::text, description, website_url
			  from brands
			 where id = $1 and organization_id = (select app_current_org())
			 for update`, id).
			Scan(&before.Name, &before.Slug, &before.Description, &before.WebsiteURL)
		if db.IsNoRows(err) {
			return nil, ErrNotFound
		}
		if err != nil {
			return nil, err
		}

		diff := activity.Diff{}
		next := before

		if in.Name.Set && in.Name.Value != nil && *in.Name.Value != before.Name {
			next.Name = *in.Name.Value
			diff["name"] = activity.Change{Old: before.Name, New: next.Name}
		}
		if in.Description.Set && !sameStr(before.Description, in.Description.Value) {
			next.Description = in.Description.Value
			diff["description"] = activity.Change{
				Old: strOrNil(before.Description), New: strOrNil(next.Description)}
		}
		if in.WebsiteURL.Set && !sameStr(before.WebsiteURL, in.WebsiteURL.Value) {
			next.WebsiteURL = in.WebsiteURL.Value
			diff["website_url"] = activity.Change{
				Old: strOrNil(before.WebsiteURL), New: strOrNil(next.WebsiteURL)}
		}

		after, err := scanWritten(tx.QueryRow(ctx, `
			update brands
			   set name = $2, description = $3, website_url = $4
			 where id = $1 and organization_id = (select app_current_org())
			returning `+writeCols,
			id, next.Name, next.Description, next.WebsiteURL))
		if err != nil {
			return nil, mapWriteError(err)
		}

		// Re-read the count in the SAME transaction: the response must carry a
		// real number, not 0.
		if err := tx.QueryRow(ctx, `
			select count(*) from products
			 where brand_id = $1 and organization_id = (select app_current_org())`, id).
			Scan(&after.ProductCount); err != nil {
			return nil, err
		}

		if len(diff) > 0 {
			if err := activity.Record(ctx, tx, activity.EntityBrand, id, activity.ActionUpdated, diff); err != nil {
				return nil, err
			}
		}
		return &after, nil
	})
}

func sameStr(a, b *string) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func strOrNil(s *string) any {
	if s == nil {
		return nil
	}
	return *s
}

// ---------------------------------------------------------------------------
// Delete
// ---------------------------------------------------------------------------

// Delete removes a brand, detaching its products first when asked.
//
// The whole flow runs in ONE transaction with the brand row locked FOR UPDATE, so
// no product can be attached between the count and the delete: the number
// reported in the 409 is the number acted upon. The lock is also the third
// tenancy control on the detach path — a caller who does not own the brand gets
// ErrNotFound before any products statement is composed.
//
// The explicit UPDATE … SET brand_id = null is the friendly path; the FK's
// ON DELETE SET NULL (brand_id) is the backstop for every other route into the
// table, including direct SQL (BRA-T07). Neither replaces the other.
func (s *Store) Delete(ctx context.Context, id uuid.UUID, strategy DeleteStrategy) error {
	_, err := db.WithTenantTx(ctx, s.pool, func(tx pgx.Tx) (struct{}, error) {
		var name string
		err := tx.QueryRow(ctx, `
			select name::text from brands
			 where id = $1 and organization_id = (select app_current_org())
			 for update`, id).Scan(&name)
		if db.IsNoRows(err) {
			return struct{}{}, ErrNotFound
		}
		if err != nil {
			return struct{}{}, err
		}

		var productCount int
		if err := tx.QueryRow(ctx, `
			select count(*) from products
			 where brand_id = $1 and organization_id = (select app_current_org())`, id).
			Scan(&productCount); err != nil {
			return struct{}{}, err
		}

		strategyName := "none"
		if productCount > 0 {
			if !strategy.Detach {
				return struct{}{}, ErrHasProducts(productCount)
			}
			strategyName = "detach"
			// The redundant organization_id predicate is deliberate: it keeps the
			// statement safe if it is ever copied into a context whose tenant
			// variable is unset — the failure mode that produced the CSV reaper
			// bug, silently zero rows with no error.
			if _, err := tx.Exec(ctx, `
				update products set brand_id = null
				 where brand_id = $1 and organization_id = (select app_current_org())`, id); err != nil {
				return struct{}{}, err
			}
		}

		tag, err := tx.Exec(ctx, `
			delete from brands
			 where id = $1 and organization_id = (select app_current_org())`, id)
		if err != nil {
			return struct{}{}, err
		}
		if tag.RowsAffected() != 1 {
			return struct{}{}, ErrNotFound
		}

		// The diff carries the name, the strategy and the count — never a request
		// body, never a secret. Attribution comes from context, so no request
		// field can hide who detached 128 products.
		return struct{}{}, activity.Record(ctx, tx, activity.EntityBrand, id, activity.ActionDeleted,
			activity.Diff{
				"name":          {Old: name, New: nil},
				"strategy":      {Old: nil, New: strategyName},
				"product_count": {Old: productCount, New: 0},
			})
	})
	if err != nil {
		return err
	}
	invalidateCounts(ctx)
	return nil
}
