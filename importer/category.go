package importer

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/escape/e-commerce-api/category"
	"github.com/escape/e-commerce-api/db"
	"github.com/escape/e-commerce-api/plan"
	"github.com/escape/e-commerce-api/web"
)

// Category resolution, and the shipped constraint that shapes it.
//
// `categories` carries UNIQUE (organization_id, name): names are unique across
// the WHOLE organization, not per parent. So "Apparel > Men" and "Shoes > Men"
// cannot both exist. That is per docs/02 §3.3 and CAT-T01 and it is shipped, so
// this feature works around it rather than migrating it.
//
// The workaround: resolve by NAME, case-insensitively, org-wide, and use the
// path only to VERIFY. A leaf that exists under a different ancestry is
// reported as category_path_mismatch; an intermediate segment that exists under
// a different parent is category_name_conflict. Both are row errors with the
// two paths in the message, so the user can see exactly what the catalogue
// already believes — which is a far better outcome than failing opaquely, and
// it is recorded as an open product question.
//
// MaxCategoryDepth is 3 levels (depth 0..2), backed by the categories_depth_ck
// CHECK. We never let the insert fail on it: a path that is too long is a row
// error before any SQL runs.
const MaxCategoryDepth = 3

// resolution is one memoised answer.
type resolution struct {
	id    uuid.UUID
	issue string
	msg   string
}

// Resolver resolves category paths for one job and memoises the answers.
//
// Keyed by the normalised lowercased path, so a 50 000-row import of a
// 20-category catalogue does 20 lookups, not 50 000. The cache is bounded by
// the number of DISTINCT paths in the file, itself bounded by the org's
// category count plus whatever the file asks to create — a few hundred KB at
// worst.
//
// It is per-job, held by the worker, and never shared between jobs: a cache
// that outlived a transaction could hand out an id whose row was rolled back.
type Resolver struct {
	cache      map[string]resolution
	createMiss bool
	// dryRun makes the resolver report what WOULD be created instead of
	// creating it. The preview endpoint must never write a category.
	dryRun bool
}

// NewResolver builds a per-job resolver.
func NewResolver(createMissing, dryRun bool) *Resolver {
	return &Resolver{cache: map[string]resolution{}, createMiss: createMissing, dryRun: dryRun}
}

// ParseCategoryPath splits "Apparel > Men > T-Shirts" into its segments,
// trimming each and dropping empties, so "A >> B" and "A > B" are the same
// path.
func ParseCategoryPath(raw string) []string {
	parts := strings.Split(raw, ">")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// canonicalPath renders segments in the one spacing the report and the cache
// key use.
func canonicalPath(segments []string) string { return strings.Join(segments, " > ") }

func cacheKey(segments []string) string { return strings.ToLower(canonicalPath(segments)) }

// Resolve returns the category id for a path, or the row issue explaining why
// it could not.
//
// It runs inside the caller's batch transaction, so a category created for row
// 12 is visible to row 900 and is rolled back with the batch if the batch fails.
func (r *Resolver) Resolve(ctx context.Context, tx pgx.Tx, raw string) (uuid.UUID, string, string) {
	segments := ParseCategoryPath(raw)
	if len(segments) == 0 {
		return uuid.Nil, IssueUnsupportedValue, "The category cell is empty."
	}
	key := cacheKey(segments)
	if got, ok := r.cache[key]; ok {
		return got.id, got.issue, got.msg
	}
	id, issue, msg := r.resolve(ctx, tx, segments)
	// A transient database error is NOT memoised: caching it would turn one
	// blip into a whole-job failure for that path.
	if issue != IssueInternal {
		r.cache[key] = resolution{id: id, issue: issue, msg: msg}
	}
	return id, issue, msg
}

// existing is what the by-name lookup returns.
type existing struct {
	id       uuid.UUID
	parentID *uuid.UUID
	depth    int
	path     string
}

// lookupSQL resolves a category by name, org-wide and case-insensitively, and
// renders its full ancestry in the same pass.
//
// Two LEFT JOINs rather than a recursive CTE: categories are depth-capped at 2
// by a CHECK constraint, so three levels IS the whole tree, and concat_ws skips
// NULL segments so a root renders as just its own name.
const lookupSQL = `
select c.id, c.parent_id, c.depth,
       concat_ws(' > ', g.name, pa.name, c.name)
  from categories c
  left join categories pa on pa.id = c.parent_id
  left join categories g  on g.id  = pa.parent_id
 where lower(c.name) = lower($1)
 limit 1`

func lookupByName(ctx context.Context, tx pgx.Tx, name string) (existing, bool, error) {
	var e existing
	err := tx.QueryRow(ctx, lookupSQL, name).Scan(&e.id, &e.parentID, &e.depth, &e.path)
	if errors.Is(err, pgx.ErrNoRows) {
		return existing{}, false, nil
	}
	if err != nil {
		return existing{}, false, fmt.Errorf("importer: lookup category %q: %w", name, err)
	}
	return e, true, nil
}

func (r *Resolver) resolve(ctx context.Context, tx pgx.Tx, segments []string) (uuid.UUID, string, string) {
	if len(segments) > MaxCategoryDepth {
		return uuid.Nil, IssueCategoryDepth,
			fmt.Sprintf("Category paths may be at most %d levels deep.", MaxCategoryDepth)
	}

	leaf := segments[len(segments)-1]
	found, ok, err := lookupByName(ctx, tx, leaf)
	if err != nil {
		return uuid.Nil, IssueInternal, "The category could not be resolved."
	}

	if ok {
		// Verify the ancestry the caller asserted. Comparison is
		// case-insensitive because the constraint that forced this design is
		// itself case-insensitive in spirit and a spreadsheet round trip
		// routinely re-cases a name.
		if strings.EqualFold(found.path, canonicalPath(segments)) {
			return found.id, "", ""
		}
		return uuid.Nil, IssueCategoryPathMismatch, fmt.Sprintf(
			"A category named %q already exists at %q, not at %q. "+
				"Category names must be unique across the whole catalogue.",
			leaf, found.path, canonicalPath(segments))
	}

	if !r.createMiss {
		return uuid.Nil, IssueCategoryNotFound, fmt.Sprintf(
			"No category matches %q. Enable \"create missing categories\" to add it.",
			canonicalPath(segments))
	}
	if r.dryRun {
		return uuid.Nil, IssueCategoryWouldCreate, fmt.Sprintf(
			"%q will be created.", canonicalPath(segments))
	}
	return r.create(ctx, tx, segments)
}

// create walks the path top-down, reusing existing segments and creating the
// missing ones.
func (r *Resolver) create(ctx context.Context, tx pgx.Tx, segments []string) (uuid.UUID, string, string) {
	var parent *uuid.UUID
	var id uuid.UUID

	for depth, name := range segments {
		found, ok, err := lookupByName(ctx, tx, name)
		if err != nil {
			return uuid.Nil, IssueInternal, "The category could not be resolved."
		}
		if ok {
			// The segment exists. It is only usable if it sits exactly where
			// this path says it does.
			if !sameParent(found.parentID, parent) || found.depth != depth {
				return uuid.Nil, IssueCategoryNameConflict, fmt.Sprintf(
					"A category named %q already exists at %q, which conflicts with %q.",
					name, found.path, canonicalPath(segments))
			}
			id = found.id
			parent = &id
			continue
		}

		// Quota is checked per created node, not per path: a three-level path
		// costs three categories.
		if err := plan.CheckLimit(ctx, tx, plan.ResourceCategories); err != nil {
			var apiErr *web.APIError
			if errors.As(err, &apiErr) {
				// A category quota is NOT a reason to abandon 40 000 good
				// product rows. The row fails; the job continues.
				return uuid.Nil, IssueCategoryPlanLimit,
					"Your plan's category limit has been reached, so this category was not created."
			}
			return uuid.Nil, IssueInternal, "The category could not be created."
		}

		newID, err := insertCategory(ctx, tx, name, parent, depth)
		if err != nil {
			return uuid.Nil, IssueInternal, "The category could not be created."
		}
		id = newID
		parent = &id
	}
	return id, "", ""
}

func sameParent(a, b *uuid.UUID) bool {
	switch {
	case a == nil && b == nil:
		return true
	case a == nil || b == nil:
		return false
	default:
		return *a == *b
	}
}

const sortOrderSQL = `
select coalesce(max(sort_order), -1) + 1 from categories
 where parent_id is not distinct from $1`

const insertCategorySQL = `
insert into categories (organization_id, parent_id, name, slug, depth, sort_order, status)
values ((select app_current_org()), $1, $2, $3, $4, $5, 'active')
returning id`

// insertCategory creates one node.
//
// The slug comes from category.Slugify — the SAME function the categories
// feature uses. A second slug rule would mean a category created by an import
// and one created through the UI could disagree on their URL, which is a data
// bug nobody would find for months. This is a second, narrow, one-directional
// feature dependency (importer -> category, one pure function) and it is
// flagged as such.
//
// Slug collisions are resolved with a numeric suffix inside a SAVEPOINT, so a
// lost race on UNIQUE (organization_id, slug) costs one retry rather than the
// whole batch.
func insertCategory(ctx context.Context, tx pgx.Tx, name string, parent *uuid.UUID, depth int) (uuid.UUID, error) {
	var sortOrder int
	if err := tx.QueryRow(ctx, sortOrderSQL, parent).Scan(&sortOrder); err != nil {
		return uuid.Nil, fmt.Errorf("importer: sibling sort order: %w", err)
	}

	base := category.Slugify(name)
	if base == "" {
		base = "category"
	}

	for attempt := 0; attempt < 25; attempt++ {
		slug := base
		if attempt > 0 {
			slug = fmt.Sprintf("%s-%d", base, attempt+1)
		}

		sp, err := tx.Begin(ctx) // nested tx == SAVEPOINT
		if err != nil {
			return uuid.Nil, err
		}
		var id uuid.UUID
		err = sp.QueryRow(ctx, insertCategorySQL, parent, name, slug, depth, sortOrder).Scan(&id)
		if err == nil {
			if err := sp.Commit(ctx); err != nil {
				return uuid.Nil, err
			}
			return id, nil
		}
		_ = sp.Rollback(ctx)
		if db.IsUniqueViolation(err, "slug") {
			continue
		}
		return uuid.Nil, fmt.Errorf("importer: create category %q: %w", name, err)
	}
	return uuid.Nil, fmt.Errorf("importer: could not find a free slug for %q", name)
}
