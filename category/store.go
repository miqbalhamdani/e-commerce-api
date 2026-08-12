package category

import (
	"context"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/escape/e-commerce-api/activity"
	"github.com/escape/e-commerce-api/dashboard"
	"github.com/escape/e-commerce-api/db"
	"github.com/escape/e-commerce-api/plan"
	"github.com/escape/e-commerce-api/web"
)

// invalidateCounts drops the dashboard's cached catalog counts for this
// request's organization.
//
// ALWAYS after db.WithTenantTx has RETURNED, and only when it returned no
// error. Deleting the key inside the transaction would let a concurrent reader
// repopulate the pre-commit value and pin it for a full TTL. Best effort — a
// Redis failure never fails a mutation that already committed.
//
// Only Create and Delete change totals.categories. Update, Reorder and the link
// operations move no count, so they do not call this.
func invalidateCounts(ctx context.Context) {
	org, ok := db.OrgFrom(ctx)
	if !ok {
		return
	}
	_ = dashboard.InvalidateCounts(ctx, org)
}

// Store is the SQL layer. It holds a pool and nothing else — there is no second
// implementation, so there is no interface.
//
// Every exported method body is a single db.WithTenantTx, which is the only way
// a store gets a pgx.Tx. Nested calls are not supported, so a method that needs
// two things atomically does both inside one callback.
type Store struct{ pool *pgxpool.Pool }

// NewStore returns a Store over pool.
func NewStore(pool *pgxpool.Pool) *Store { return &Store{pool: pool} }

const categoryCols = `id, parent_id, name, slug, description, image_url,
	                  depth, sort_order, status, created_at, updated_at`

func scanCategory(row pgx.Row) (Category, error) {
	var (
		c      Category
		status string
	)
	err := row.Scan(&c.ID, &c.ParentID, &c.Name, &c.Slug, &c.Description, &c.ImageURL,
		&c.Depth, &c.SortOrder, &status, &c.CreatedAt, &c.UpdatedAt)
	c.Status = Status(status)
	return c, err
}

// ---------------------------------------------------------------------------
// Reads
// ---------------------------------------------------------------------------

// ListResult carries whichever view the caller asked for.
type ListResult struct {
	Tree []*Node
	Flat []FlatItem
	Meta web.Meta
}

// List returns the whole tenant tree, filtered and shaped per opts.
//
// Both count fields are computed from product_categories at read time. There is
// no derived counter to drift and no cache to invalidate, which is what makes
// CAT-T07 (counts correct after a bulk category assignment) true by
// construction rather than by remembering to invalidate.
func (s *Store) List(ctx context.Context, opts ListOptions) (*ListResult, error) {
	type payload struct {
		rows  []Category
		links []Link
	}

	data, err := db.WithTenantTx(ctx, s.pool, func(tx pgx.Tx) (payload, error) {
		rows, err := loadCategories(ctx, tx)
		if err != nil {
			return payload{}, err
		}
		links, err := loadLinks(ctx, tx)
		if err != nil {
			return payload{}, err
		}
		return payload{rows: rows, links: links}, nil
	})
	if err != nil {
		return nil, err
	}

	// Counts are rolled up over the UNFILTERED tree: a badge must show the real
	// number of products under a node, not the number that survived a filter.
	roots := BuildTree(data.rows, data.links)
	roots = FilterSearch(roots, opts.Search)
	roots = FilterStatus(roots, opts.Status)

	if opts.View != viewFlat {
		return &ListResult{Tree: roots}, nil
	}

	all := Flatten(roots)
	total := len(all)
	start := opts.Page.Offset()
	if start > total {
		start = total
	}
	end := start + opts.Page.Limit
	if end > total {
		end = total
	}
	page := all[start:end]
	if page == nil {
		page = []FlatItem{}
	}
	return &ListResult{Flat: page, Meta: web.NewMeta(opts.Page, total)}, nil
}

// Get returns one node with its breadcrumb, both counts and its child count.
// A row outside the tenant is indistinguishable from a row that does not
// exist — RLS returns zero either way, and so does this.
func (s *Store) Get(ctx context.Context, id uuid.UUID) (*Detail, error) {
	res, err := s.List(ctx, ListOptions{View: viewTree})
	if err != nil {
		return nil, err
	}
	node, path, ok := find(res.Tree, id)
	if !ok {
		return nil, ErrNotFound
	}
	return &Detail{Category: node.Category, Path: path, ChildCount: len(node.Children)}, nil
}

// loadCategories reads the tenant's whole tree. ?status and ?search are applied
// in Go rather than in SQL: both filters have to keep non-matching ancestors so
// the tree stays connected, so the query must read every row regardless.
func loadCategories(ctx context.Context, tx pgx.Tx) ([]Category, error) {
	// RLS scopes this to the tenant; organization_id is still written for
	// defence in depth and so idx_categories_org_parent is usable.
	rows, err := tx.Query(ctx, `
		select `+categoryCols+`
		  from categories
		 where organization_id = (select app_current_org())
		 order by depth, sort_order, name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Category
	for rows.Next() {
		c, err := scanCategory(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// loadLinks reads (category_id, product_id) pairs from product_categories.
//
// That table is owned by the products feature and created by migration 0003, so
// it does not exist yet when 0002 is the newest migration. The to_regclass
// probe makes this read tolerate its absence: before 0003, every count is zero,
// which is the truth.
func loadLinks(ctx context.Context, tx pgx.Tx) ([]Link, error) {
	present, err := hasProductCategories(ctx, tx)
	if err != nil || !present {
		return nil, err
	}
	rows, err := tx.Query(ctx, `
		select category_id, product_id
		  from product_categories
		 where organization_id = (select app_current_org())`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Link
	for rows.Next() {
		var l Link
		if err := rows.Scan(&l.CategoryID, &l.ProductID); err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

func hasProductCategories(ctx context.Context, tx pgx.Tx) (bool, error) {
	var present bool
	err := tx.QueryRow(ctx, `select to_regclass('product_categories') is not null`).Scan(&present)
	return present, err
}

// ---------------------------------------------------------------------------
// Create
// ---------------------------------------------------------------------------

// Create inserts a category. depth and sort_order are store-maintained and slug
// is server-generated; none of the three is accepted from the client.
func (s *Store) Create(ctx context.Context, in CreateInput) (*Category, error) {
	created, err := db.WithTenantTx(ctx, s.pool, func(tx pgx.Tx) (*Category, error) {
		// Inside the insert transaction, before the INSERT.
		if err := plan.CheckLimit(ctx, tx, plan.ResourceCategories); err != nil {
			return nil, err
		}

		depth, err := resolveParent(ctx, tx, in.ParentID)
		if err != nil {
			return nil, err
		}

		slug, err := uniqueSlug(ctx, tx, in.Name)
		if err != nil {
			return nil, err
		}

		var sortOrder int
		if err := tx.QueryRow(ctx, `
			select coalesce(max(sort_order) + 1, 0)
			  from categories
			 where organization_id = (select app_current_org())
			   and parent_id is not distinct from $1::uuid`, in.ParentID).Scan(&sortOrder); err != nil {
			return nil, err
		}

		row := tx.QueryRow(ctx, `
			insert into categories
				(organization_id, parent_id, name, slug, description, image_url, depth, sort_order)
			values ((select app_current_org()), $1, $2, $3, $4, $5, $6, $7)
			returning `+categoryCols,
			in.ParentID, in.Name, slug, in.Description, in.ImageURL, depth, sortOrder)

		c, err := scanCategory(row)
		if err != nil {
			return nil, mapWriteError(err)
		}
		if err := activity.Record(ctx, tx, activity.EntityCategory, c.ID, activity.ActionCreated, nil); err != nil {
			return nil, err
		}
		return &c, nil
	})
	if err != nil {
		return nil, err
	}
	invalidateCounts(ctx)
	return created, nil
}

// resolveParent is the most security-relevant routine in the feature, which is
// why Create and Update both call this one function instead of carrying two
// similar blocks.
//
//  1. no parent          → depth 0.
//  2. RLS-scoped SELECT  → another tenant's node returns zero rows, which is a
//     400 not_found. FOR SHARE stops the parent being deleted between the check
//     and the insert.
//  3. parent already at MaxDepth → 400 max_depth_exceeded.
func resolveParent(ctx context.Context, tx pgx.Tx, parentID *uuid.UUID) (int, error) {
	if parentID == nil {
		return 0, nil
	}
	var parentDepth int
	err := tx.QueryRow(ctx, `
		select depth from categories
		 where id = $1 and organization_id = (select app_current_org())
		 for share`, *parentID).Scan(&parentDepth)
	switch {
	case db.IsNoRows(err):
		return 0, ErrParentNotFound
	case err != nil:
		return 0, err
	case parentDepth >= MaxDepth:
		return 0, ErrMaxDepth
	}
	return parentDepth + 1, nil
}

// mapWriteError turns a unique violation into the right domain error. The
// constraint is the arbiter, not a pre-flight SELECT: a pre-check is a race.
func mapWriteError(err error) error {
	switch {
	case db.IsUniqueViolation(err, "categories_org_name_key"):
		return ErrDuplicateName
	case db.IsUniqueViolation(err, "categories_org_slug_key"):
		// Only reachable when two requests race on names that fold to the same
		// slug. Reported against `name`, the field the user actually typed.
		return ErrDuplicateName
	case db.IsForeignKeyViolation(err) &&
		db.ConstraintName(err) == "categories_parent_same_org_fkey":
		// The database refusing a cross-tenant parent. The store's RLS-scoped
		// lookup should already have caught it; this is layer two.
		return ErrParentNotFound
	case db.IsCheckViolation(err) && db.ConstraintName(err) == "categories_depth_ck":
		return ErrMaxDepth
	}
	return err
}

// ---------------------------------------------------------------------------
// Update
// ---------------------------------------------------------------------------

// Update applies any subset of the mutable fields. An absent key leaves the
// field unchanged; an explicit null clears it.
func (s *Store) Update(ctx context.Context, id uuid.UUID, in UpdateInput) (*Category, error) {
	return db.WithTenantTx(ctx, s.pool, func(tx pgx.Tx) (*Category, error) {
		before, err := scanCategory(tx.QueryRow(ctx, `
			select `+categoryCols+`
			  from categories
			 where id = $1 and organization_id = (select app_current_org())
			 for update`, id))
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
		if in.Description.Set {
			next.Description = in.Description.Value
		}
		if in.ImageURL.Set {
			next.ImageURL = in.ImageURL.Value
		}
		if in.Status.Set && in.Status.Value != nil && *in.Status.Value != before.Status {
			next.Status = *in.Status.Value
			diff["status"] = activity.Change{Old: string(before.Status), New: string(next.Status)}
		}

		reparented := in.ParentID.Set && !sameParent(before.ParentID, in.ParentID.Value)
		if reparented {
			newDepth, newSort, err := planReparent(ctx, tx, before, in.ParentID.Value)
			if err != nil {
				return nil, err
			}
			next.ParentID = in.ParentID.Value
			next.Depth = newDepth
			next.SortOrder = newSort
			diff["parent_id"] = activity.Change{
				Old: uuidPtrString(before.ParentID), New: uuidPtrString(next.ParentID)}
		}

		after, err := scanCategory(tx.QueryRow(ctx, `
			update categories
			   set name = $2, description = $3, image_url = $4, status = $5::category_status,
			       parent_id = $6, depth = $7, sort_order = $8
			 where id = $1 and organization_id = (select app_current_org())
			returning `+categoryCols,
			id, next.Name, next.Description, next.ImageURL, string(next.Status),
			next.ParentID, next.Depth, next.SortOrder))
		if err != nil {
			return nil, mapWriteError(err)
		}

		if reparented {
			// Rewrite depth for the whole subtree in one statement. This is the
			// one place recursion is warranted: the subtree shape is not known
			// up front. categories_depth_ck fires if the arithmetic is wrong.
			if _, err := tx.Exec(ctx, `
				with recursive sub as (
					select id, $2::smallint as new_depth
					  from categories
					 where id = $1 and organization_id = (select app_current_org())
					union all
					select c.id, (sub.new_depth + 1)::smallint
					  from categories c
					  join sub on c.parent_id = sub.id
				)
				update categories c
				   set depth = sub.new_depth
				  from sub
				 where c.id = sub.id and c.depth is distinct from sub.new_depth`,
				id, after.Depth); err != nil {
				return nil, mapWriteError(err)
			}
		}

		if err := activity.Record(ctx, tx, activity.EntityCategory, id, activity.ActionUpdated, diff); err != nil {
			return nil, err
		}
		return &after, nil
	})
}

// planReparent validates a move and returns the node's new depth and its
// position at the end of the new sibling list.
//
// subtree_height is what makes this correct: moving a node that has children
// can be legal for the node and illegal for its grandchildren.
func planReparent(ctx context.Context, tx pgx.Tx, node Category, newParent *uuid.UUID) (depth, sortOrder int, err error) {
	if newParent != nil {
		if *newParent == node.ID {
			return 0, 0, ErrSelfParent
		}
		descendants, height, err := subtree(ctx, tx, node)
		if err != nil {
			return 0, 0, err
		}
		if _, isDescendant := descendants[*newParent]; isDescendant {
			return 0, 0, ErrCycle
		}
		newDepth, err := resolveParent(ctx, tx, newParent)
		if err != nil {
			return 0, 0, err
		}
		if newDepth+height > MaxDepth {
			return 0, 0, ErrMaxDepth
		}
		depth = newDepth
	}

	if err := tx.QueryRow(ctx, `
		select coalesce(max(sort_order) + 1, 0)
		  from categories
		 where organization_id = (select app_current_org())
		   and parent_id is not distinct from $1::uuid`, newParent).Scan(&sortOrder); err != nil {
		return 0, 0, err
	}
	return depth, sortOrder, nil
}

// subtree returns every descendant of node (including node itself) and the
// height of the subtree, i.e. how many ranks it occupies below node.
func subtree(ctx context.Context, tx pgx.Tx, node Category) (map[uuid.UUID]struct{}, int, error) {
	rows, err := tx.Query(ctx, `
		with recursive sub as (
			select id, depth
			  from categories
			 where id = $1 and organization_id = (select app_current_org())
			union all
			select c.id, c.depth
			  from categories c
			  join sub on c.parent_id = sub.id
		)
		select id, depth from sub`, node.ID)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()

	set := make(map[uuid.UUID]struct{})
	maxDepth := node.Depth
	for rows.Next() {
		var (
			id uuid.UUID
			d  int
		)
		if err := rows.Scan(&id, &d); err != nil {
			return nil, 0, err
		}
		set[id] = struct{}{}
		if d > maxDepth {
			maxDepth = d
		}
	}
	return set, maxDepth - node.Depth, rows.Err()
}

func sameParent(a, b *uuid.UUID) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func uuidPtrString(id *uuid.UUID) any {
	if id == nil {
		return nil
	}
	return id.String()
}

// ---------------------------------------------------------------------------
// Delete
// ---------------------------------------------------------------------------

// Delete removes a category once nothing depends on it.
//
// product_categories.category_id is ON DELETE CASCADE (migration 0003), so a
// raw delete would silently drop every product link. The product-count guard
// below is the only thing standing between a manager and unannounced data loss,
// which is why the whole flow runs in ONE transaction with the category row
// locked FOR UPDATE: no product can be linked between the count and the delete,
// so the number reported in the 409 is the number acted upon.
func (s *Store) Delete(ctx context.Context, id uuid.UUID, strategy DeleteStrategy) error {
	_, err := db.WithTenantTx(ctx, s.pool, func(tx pgx.Tx) (struct{}, error) {
		var name string
		err := tx.QueryRow(ctx, `
			select name from categories
			 where id = $1 and organization_id = (select app_current_org())
			 for update`, id).Scan(&name)
		if db.IsNoRows(err) {
			return struct{}{}, ErrNotFound
		}
		if err != nil {
			return struct{}{}, err
		}

		// Children first: "move your subcategories" is the more fundamental
		// blocker, and no query parameter resolves it.
		var childCount int
		if err := tx.QueryRow(ctx, `
			select count(*) from categories
			 where parent_id = $1 and organization_id = (select app_current_org())`, id).
			Scan(&childCount); err != nil {
			return struct{}{}, err
		}
		if childCount > 0 {
			return struct{}{}, ErrHasChildren(childCount)
		}

		productCount, err := directProductCount(ctx, tx, id)
		if err != nil {
			return struct{}{}, err
		}

		strategyName := "none"
		if productCount > 0 {
			switch {
			case strategy.ReassignTo != nil:
				strategyName = "reassign"
				if err := reassignLinks(ctx, tx, id, *strategy.ReassignTo); err != nil {
					return struct{}{}, err
				}
			case strategy.Detach:
				strategyName = "detach"
				if _, err := tx.Exec(ctx, `
					delete from product_categories
					 where category_id = $1 and organization_id = (select app_current_org())`, id); err != nil {
					return struct{}{}, err
				}
			default:
				return struct{}{}, ErrHasProducts(productCount)
			}
		}

		tag, err := tx.Exec(ctx, `
			delete from categories
			 where id = $1 and organization_id = (select app_current_org())`, id)
		if err != nil {
			return struct{}{}, mapWriteError(err)
		}
		if tag.RowsAffected() != 1 {
			return struct{}{}, ErrNotFound
		}

		return struct{}{}, activity.Record(ctx, tx, activity.EntityCategory, id, activity.ActionDeleted,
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

func directProductCount(ctx context.Context, tx pgx.Tx, id uuid.UUID) (int, error) {
	present, err := hasProductCategories(ctx, tx)
	if err != nil || !present {
		return 0, err
	}
	var n int
	err = tx.QueryRow(ctx, `
		select count(*) from product_categories
		 where category_id = $1 and organization_id = (select app_current_org())`, id).Scan(&n)
	return n, err
}

// reassignLinks moves every product link from src to dst.
//
// The target is resolved by the same RLS-scoped lookup as everything else, so
// another tenant's id is simply not found — it can never be used to push this
// tenant's product links into another tenant's tree (threat T2).
//
// INSERT … SELECT … ON CONFLICT DO NOTHING then DELETE: products already in the
// target are neither duplicated nor lost.
func reassignLinks(ctx context.Context, tx pgx.Tx, src, dst uuid.UUID) error {
	if src == dst {
		return ErrInvalidReassignTarget
	}
	var status string
	err := tx.QueryRow(ctx, `
		select status from categories
		 where id = $1 and organization_id = (select app_current_org())
		 for share`, dst).Scan(&status)
	if db.IsNoRows(err) {
		return ErrInvalidReassignTarget
	}
	if err != nil {
		return err
	}
	if Status(status) != StatusActive {
		return ErrInvalidReassignTarget
	}

	if _, err := tx.Exec(ctx, `
		insert into product_categories (product_id, category_id, organization_id)
		select product_id, $2, organization_id
		  from product_categories
		 where category_id = $1 and organization_id = (select app_current_org())
		 on conflict do nothing`, src, dst); err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `
		delete from product_categories
		 where category_id = $1 and organization_id = (select app_current_org())`, src)
	return err
}

// ---------------------------------------------------------------------------
// Reorder
// ---------------------------------------------------------------------------

// Reorder rewrites sort_order across one complete sibling set, and nothing
// else — never parent_id, never depth.
//
// Without the completeness and membership checks, reorder becomes an
// undocumented reparenting endpoint (threat T3).
func (s *Store) Reorder(ctx context.Context, in ReorderInput) (int, error) {
	return db.WithTenantTx(ctx, s.pool, func(tx pgx.Tx) (int, error) {
		// Lock the sibling set in a deterministic order (id), so two concurrent
		// reorders of the same parent serialise instead of deadlocking. The
		// lock is also what makes the completeness check race-free: siblings
		// cannot be added or removed between validation and update.
		rows, err := tx.Query(ctx, `
			select id from categories
			 where organization_id = (select app_current_org())
			   and parent_id is not distinct from $1::uuid
			 order by id
			 for update`, in.ParentID)
		if err != nil {
			return 0, err
		}
		siblings := make(map[uuid.UUID]struct{})
		for rows.Next() {
			var id uuid.UUID
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return 0, err
			}
			siblings[id] = struct{}{}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return 0, err
		}

		// A parent_id that is not visible in this tenant has no siblings at all.
		if len(siblings) == 0 {
			return 0, ErrNotSiblings
		}
		for _, id := range in.OrderedIDs {
			if _, ok := siblings[id]; !ok {
				return 0, ErrNotSiblings
			}
		}
		if len(siblings) != len(in.OrderedIDs) {
			return 0, ErrIncompleteSet
		}

		// unnest … WITH ORDINALITY turns the client's array order into
		// sort_order in a single statement. The parent_id predicate is a second
		// line of defence: even with validation bypassed, a foreign node cannot
		// be touched.
		tag, err := tx.Exec(ctx, `
			update categories c
			   set sort_order = v.ord - 1
			  from (select * from unnest($2::uuid[]) with ordinality as t(id, ord)) v
			 where c.id = v.id
			   and c.organization_id = (select app_current_org())
			   and c.parent_id is not distinct from $1::uuid`, in.ParentID, in.OrderedIDs)
		if err != nil {
			return 0, err
		}
		// Comparing the count IS the check. Skipping it turns a partial write
		// into a silently-reordered tree; returning an error here rolls the
		// whole transaction back.
		if int(tag.RowsAffected()) != len(in.OrderedIDs) {
			return 0, ErrNotSiblings
		}

		entity := uuid.Nil
		if in.ParentID != nil {
			entity = *in.ParentID
		}
		if err := activity.Record(ctx, tx, activity.EntityCategory, entity, activity.ActionUpdated,
			activity.Diff{"reordered": {Old: nil, New: len(in.OrderedIDs)}}); err != nil {
			return 0, err
		}
		return len(in.OrderedIDs), nil
	})
}
