package dashboard

import (
	"context"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// FeedLimit is the fixed size of the recent-activity feed. It is not a query
// parameter and never will be: the dashboard shows a bounded glance, and
// per-entity history lives on GET /products/{id}/activity.
const FeedLimit = 20

// countsSQL is one aggregate over one tenant's product slice.
//
// idx_products_org_status (organization_id, status) covers every column
// referenced, so this is an index-only scan over one org's rows. FILTER gives
// all four numbers from that single scan: no GROUP BY plus a separate total,
// and no aggregation in Go.
//
// The explicit organization_id predicate is written even though RLS already
// applies it. Defence in depth, and it is what makes the composite index
// usable — an unqualified count would have to scan every tenant's rows and let
// the policy filter them afterwards.
const countsSQL = `
select count(*)                                     as products_total,
       count(*) filter (where status = 'draft')     as draft,
       count(*) filter (where status = 'active')    as active,
       count(*) filter (where status = 'archived')  as archived
  from products
 where organization_id = (select app_current_org())`

// categoryCountSQL is served by the leading column of idx_categories_org_parent
// (organization_id, parent_id, sort_order), and by idx_categories_org.
const categoryCountSQL = `
select count(*) from categories
 where organization_id = (select app_current_org())`

// memberCountSQL is the users measure. It is NOT on the wire — docs/03 §9 asks
// for catalog statistics and a member count is not one. It lives here because
// billing needs it, counted from the same place at the same moment.
const memberCountSQL = `
select count(*) from memberships
 where organization_id = (select app_current_org())`

// countCatalog runs the three aggregates inside the caller's transaction.
func countCatalog(ctx context.Context, tx pgx.Tx) (Counts, error) {
	var c Counts
	var draft, active, archived int

	if err := tx.QueryRow(ctx, countsSQL).
		Scan(&c.Products, &draft, &active, &archived); err != nil {
		return Counts{}, err
	}
	if err := tx.QueryRow(ctx, categoryCountSQL).Scan(&c.Categories); err != nil {
		return Counts{}, err
	}
	if err := tx.QueryRow(ctx, memberCountSQL).Scan(&c.Users); err != nil {
		return Counts{}, err
	}

	// Always all three keys, so a caller never has to distinguish "zero" from
	// "absent".
	c.ByStatus = map[string]int{
		"draft":    draft,
		"active":   active,
		"archived": archived,
	}
	return c, nil
}

// feedSQL fences the top 20 rows before joining anything.
//
// `as materialized` is load-bearing. Without the optimisation fence Postgres
// may inline the CTE and pick a hash join against the whole products table.
// With it, the joins can only be nested loops over 20 rows, each a primary-key
// lookup: three bounded lookups x 20 rows is the entire join cost.
//
// idx_activity_org_created (organization_id, created_at DESC) supplies the top
// 20 by a backward index scan, so there is no sort node. `id desc` is the
// tiebreaker on identical created_at — a RecordBatch from a bulk action writes
// many rows in the same instant — which makes the order total and the outer
// ORDER BY stable.
//
// The name is resolved for `product` and `category` ONLY. That is the
// disclosure control, not an oversight: a viewer can already list every product
// and category (GET /products, GET /categories), so those names are not new
// information, whereas resolving a member or organization name here would hand
// a viewer data GET /members denies them. Entries of other types are returned
// with a null name rather than filtered — hiding half an audit trail is worse
// than an unnamed row.
//
// The diff fallback is inside the same CASE for the same reason: an
// `organization` `updated` entry may well carry diff.name.old, and surfacing it
// would leak through the back door what the join deliberately does not resolve.
//
// `diff` is read only for that fallback and never returned; per-entity diffs
// stay on GET /products/{id}/activity.
//
// users is not RLS-protected (auth contract §8), so it is the one unfiltered
// table touched here. It is safe because l.user_id comes from an already
// tenant-filtered activity_logs row — the only reachable users are those who
// acted in this org — and the projection is narrowed to id and full_name. Do
// not widen it.
const feedSQL = `
with recent as materialized (
    select id, user_id, entity_type, entity_id, action, diff, created_at
      from activity_logs
     where organization_id = (select app_current_org())
     order by created_at desc, id desc
     limit $1
)
select l.id,
       l.entity_type::text,
       l.entity_id,
       l.action::text,
       to_char(l.created_at at time zone 'utc', 'YYYY-MM-DD"T"HH24:MI:SS"Z"'),
       u.id,
       u.full_name,
       case when l.entity_type in ('product', 'category')
            then coalesce(p.name, c.name, l.diff -> 'name' ->> 'old')
       end                                                     as entity_name,
       (l.entity_type = 'product'  and p.id is null)
        or (l.entity_type = 'category' and c.id is null)        as entity_deleted
  from recent l
  left join users      u on u.id = l.user_id
  left join products   p on l.entity_type = 'product'  and p.id = l.entity_id
  left join categories c on l.entity_type = 'category' and c.id = l.entity_id
 order by l.created_at desc, l.id desc`

// recentActivity reads the org-wide feed inside the caller's transaction.
//
// If an entity_id ever pointed at another org's row, RLS makes the join miss
// and the item renders as deleted rather than leaking a foreign name. Fail-safe
// by construction.
func recentActivity(ctx context.Context, tx pgx.Tx) ([]ActivityItem, error) {
	rows, err := tx.Query(ctx, feedSQL, FeedLimit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	// Never nil: the wire contract says recent_activity is an array, and an
	// empty feed is [] rather than null.
	items := make([]ActivityItem, 0, FeedLimit)
	for rows.Next() {
		var (
			it       ActivityItem
			userID   *uuid.UUID
			fullName *string
		)
		if err := rows.Scan(&it.ID, &it.EntityType, &it.EntityID, &it.Action,
			&it.CreatedAt, &userID, &fullName, &it.EntityName, &it.EntityDeleted); err != nil {
			return nil, err
		}
		// user is null for a system/worker action, and also when the actor's
		// user row was removed — activity_logs.user_id is ON DELETE SET NULL.
		if userID != nil {
			name := ""
			if fullName != nil {
				name = *fullName
			}
			it.User = &ActivityUser{ID: *userID, FullName: name}
		}
		items = append(items, it)
	}
	return items, rows.Err()
}
