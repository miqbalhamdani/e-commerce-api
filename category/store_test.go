package category

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/escape/e-commerce-api/db"
	"github.com/escape/e-commerce-api/internal/testutil"
	"github.com/escape/e-commerce-api/web"
)

// store_test.go covers CAT-T01..CAT-T08 against a real Postgres started by
// testcontainers, exercised through the app_rw role so every statement runs
// under real RLS.

// ---------------------------------------------------------------------------
// Fixture
// ---------------------------------------------------------------------------

type env struct {
	d     *testutil.DB
	seed  testutil.Seed
	store *Store
	ctxA  context.Context
	ctxB  context.Context
}

func newEnv(t *testing.T) *env {
	t.Helper()
	d := testutil.NewDB(t)
	seed := testutil.SeedTwoOrgs(t, d)
	ctx := context.Background()

	// The shared fixture seeds one category per org so the ISO-T06 probe is not
	// vacuous. These tests assert on exact counts, so start from empty.
	if _, err := d.AdminPool.Exec(ctx, `delete from categories`); err != nil {
		t.Fatalf("clear categories: %v", err)
	}
	ensureProductCategories(t, d)

	return &env{
		d:     d,
		seed:  seed,
		store: NewStore(d.Pool),
		ctxA:  db.WithOrg(ctx, seed.A.ID, seed.A.Admin.ID),
		ctxB:  db.WithOrg(ctx, seed.B.ID, seed.B.Admin.ID),
	}
}

// ensureProductCategories creates a minimal stand-in for the join table that
// migration 0003 will own.
//
// The store's tree/count queries probe with to_regclass and tolerate the
// table's absence, so they are correct before 0003 lands. But "correct because
// the table is missing" is a vacuous test for the count and delete-guard paths,
// so the tests create the table themselves, with the shape and the RLS policy
// docs/02 §3.5 specifies. When 0003 ships, this helper becomes a no-op:
// CREATE TABLE IF NOT EXISTS sees the real table and does nothing.
func ensureProductCategories(t *testing.T, d *testutil.DB) {
	t.Helper()
	if _, err := d.AdminPool.Exec(context.Background(), `
		SET ROLE app_owner;

		CREATE TABLE IF NOT EXISTS product_categories (
		    product_id      uuid NOT NULL,
		    category_id     uuid NOT NULL REFERENCES categories(id) ON DELETE CASCADE,
		    organization_id uuid NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
		    PRIMARY KEY (product_id, category_id)
		);
		CREATE INDEX IF NOT EXISTS idx_pc_category ON product_categories (category_id);

		ALTER TABLE product_categories ENABLE ROW LEVEL SECURITY;
		ALTER TABLE product_categories FORCE  ROW LEVEL SECURITY;
		DROP POLICY IF EXISTS tenant_isolation ON product_categories;
		CREATE POLICY tenant_isolation ON product_categories
		    FOR ALL TO app_rw
		    USING      (organization_id = (SELECT app_current_org()))
		    WITH CHECK (organization_id = (SELECT app_current_org()));

		GRANT SELECT, INSERT, UPDATE, DELETE ON product_categories TO app_rw;
		RESET ROLE;`); err != nil {
		t.Fatalf("create product_categories stand-in: %v", err)
	}
}

func (e *env) mustCreate(t *testing.T, ctx context.Context, name string, parent *uuid.UUID) *Category {
	t.Helper()
	c, err := e.store.Create(ctx, CreateInput{Name: name, ParentID: parent})
	if err != nil {
		t.Fatalf("create %q: %v", name, err)
	}
	return c
}

// link writes a product_categories row for org, bypassing RLS.
//
// Before migration 0003 the join table was the stand-in above and product_id
// referenced nothing, so callers passed a bare uuid.New(). 0003 makes
// product_id a real FK to products(id) — and adds a composite FK on
// (organization_id, product_id) — so the product row has to exist and has to
// belong to org. The helper materialises it, keeping every call site
// unchanged: the tests still say "link some product to this category".
func (e *env) link(t *testing.T, org uuid.UUID, category, product uuid.UUID) {
	t.Helper()
	ctx := context.Background()
	if hasProducts(t, e.d) {
		if _, err := e.d.AdminPool.Exec(ctx, `
			insert into products (id, organization_id, name, sku)
			values ($1, $2, $3, $4) on conflict (id) do nothing`,
			product, org, "Fixture "+product.String()[:8], "SKU-"+product.String()); err != nil {
			t.Fatalf("seed product for link: %v", err)
		}
	}
	if _, err := e.d.AdminPool.Exec(ctx, `
		insert into product_categories (product_id, category_id, organization_id)
		values ($1, $2, $3) on conflict do nothing`, product, category, org); err != nil {
		t.Fatalf("link product: %v", err)
	}
}

// hasProducts reports whether migration 0003 has run.
func hasProducts(t *testing.T, d *testutil.DB) bool {
	t.Helper()
	var present bool
	if err := d.AdminPool.QueryRow(context.Background(),
		`select to_regclass('products') is not null`).Scan(&present); err != nil {
		t.Fatalf("probe products: %v", err)
	}
	return present
}

func (e *env) countLinks(t *testing.T, category uuid.UUID) int {
	t.Helper()
	var n int
	if err := e.d.AdminPool.QueryRow(context.Background(),
		`select count(*) from product_categories where category_id = $1`, category).Scan(&n); err != nil {
		t.Fatalf("count links: %v", err)
	}
	return n
}

// ---------------------------------------------------------------------------
// Error assertions
// ---------------------------------------------------------------------------

func apiErr(t *testing.T, err error) *web.APIError {
	t.Helper()
	var e *web.APIError
	if !errors.As(err, &e) {
		t.Fatalf("err = %v (%T), want *web.APIError", err, err)
	}
	return e
}

// detailsJSON renders the error's details so assertions do not depend on the
// concrete Go type behind the envelope.
func detailsJSON(t *testing.T, e *web.APIError) string {
	t.Helper()
	raw, err := json.Marshal(e.Details)
	if err != nil {
		t.Fatalf("marshal details: %v", err)
	}
	return string(raw)
}

func wantValidation(t *testing.T, err error, field, issue string) {
	t.Helper()
	e := apiErr(t, err)
	if e.Status != http.StatusBadRequest || e.Code != web.CodeValidation {
		t.Fatalf("status/code = %d/%s, want 400/VALIDATION_ERROR (%v)", e.Status, e.Code, err)
	}
	got := detailsJSON(t, e)
	if !strings.Contains(got, `"field":"`+field+`"`) || !strings.Contains(got, `"issue":"`+issue+`"`) {
		t.Fatalf("details = %s, want field=%s issue=%s", got, field, issue)
	}
}

func wantStatus(t *testing.T, err error, status int, code web.ErrorCode) *web.APIError {
	t.Helper()
	e := apiErr(t, err)
	if e.Status != status || e.Code != code {
		t.Fatalf("status/code = %d/%s, want %d/%s (%v)", e.Status, e.Code, status, code, err)
	}
	return e
}

// ---------------------------------------------------------------------------
// CAT-T01 — CRUD, slug generation, per-org uniqueness
// ---------------------------------------------------------------------------

func TestCAT_T01_CRUDAndSlugAndUniqueness(t *testing.T) {
	e := newEnv(t)

	t.Run("create generates a slug and sane defaults", func(t *testing.T) {
		c := e.mustCreate(t, e.ctxA, "Men's Apparel", nil)
		if c.Slug != "men-s-apparel" {
			t.Errorf("slug = %q, want %q", c.Slug, "men-s-apparel")
		}
		if c.Depth != 0 || c.SortOrder != 0 || c.Status != StatusActive || c.ParentID != nil {
			t.Errorf("defaults wrong: %+v", c)
		}
		if c.ProductCount != 0 || c.TotalProductCount != 0 {
			t.Errorf("new category should have zero counts: %+v", c)
		}
	})

	t.Run("slug collisions get a numeric suffix", func(t *testing.T) {
		// Different names, same slug base.
		a := e.mustCreate(t, e.ctxA, "Spring Summer", nil)
		b := e.mustCreate(t, e.ctxA, "Spring  Summer", nil) // two spaces: a different name
		if a.Slug != "spring-summer" {
			t.Fatalf("first slug = %q", a.Slug)
		}
		if b.Slug != "spring-summer-2" {
			t.Errorf("second slug = %q, want spring-summer-2", b.Slug)
		}
	})

	t.Run("names that slugify to nothing get a stable fallback", func(t *testing.T) {
		c := e.mustCreate(t, e.ctxA, "🎉🎉", nil)
		if !strings.HasPrefix(c.Slug, "category-") {
			t.Errorf("slug = %q, want a category-<id> fallback", c.Slug)
		}
	})

	t.Run("duplicate name in the same org is 409", func(t *testing.T) {
		_, err := e.store.Create(e.ctxA, CreateInput{Name: "Men's Apparel"})
		ae := wantStatus(t, err, http.StatusConflict, web.CodeConflict)
		if got := detailsJSON(t, ae); !strings.Contains(got, `"issue":"already_exists"`) {
			t.Errorf("details = %s", got)
		}
	})

	t.Run("the same name in another org is fine", func(t *testing.T) {
		c, err := e.store.Create(e.ctxB, CreateInput{Name: "Men's Apparel"})
		if err != nil {
			t.Fatalf("org B create: %v", err)
		}
		if c.Slug != "men-s-apparel" {
			t.Errorf("org B slug = %q; slugs are unique per org, not globally", c.Slug)
		}
	})

	t.Run("read back through Get", func(t *testing.T) {
		parent := e.mustCreate(t, e.ctxA, "Footwear", nil)
		child := e.mustCreate(t, e.ctxA, "Boots", &parent.ID)

		got, err := e.store.Get(e.ctxA, child.ID)
		if err != nil {
			t.Fatalf("get: %v", err)
		}
		if len(got.Path) != 2 || got.Path[0] != "Footwear" || got.Path[1] != "Boots" {
			t.Errorf("path = %v, want [Footwear Boots]", got.Path)
		}
		if got.ChildCount != 0 {
			t.Errorf("child_count = %d, want 0", got.ChildCount)
		}

		parentDetail, err := e.store.Get(e.ctxA, parent.ID)
		if err != nil {
			t.Fatalf("get parent: %v", err)
		}
		if parentDetail.ChildCount != 1 {
			t.Errorf("parent child_count = %d, want 1", parentDetail.ChildCount)
		}
	})

	t.Run("update renames without re-slugging", func(t *testing.T) {
		c := e.mustCreate(t, e.ctxA, "Outerwear", nil)
		newName := "Coats & Jackets"
		got, err := e.store.Update(e.ctxA, c.ID, UpdateInput{
			Name: Optional[string]{Set: true, Value: &newName},
		})
		if err != nil {
			t.Fatalf("update: %v", err)
		}
		if got.Name != newName {
			t.Errorf("name = %q", got.Name)
		}
		if got.Slug != "outerwear" {
			t.Errorf("slug = %q, want it unchanged at %q", got.Slug, "outerwear")
		}
	})

	t.Run("explicit null clears, absent leaves unchanged", func(t *testing.T) {
		desc := "A description"
		c, err := e.store.Create(e.ctxA, CreateInput{Name: "Accessories", Description: &desc})
		if err != nil {
			t.Fatalf("create: %v", err)
		}
		if c.Description == nil || *c.Description != desc {
			t.Fatalf("description = %v", c.Description)
		}

		// Absent key: unchanged.
		archived := StatusArchived
		got, err := e.store.Update(e.ctxA, c.ID, UpdateInput{
			Status: Optional[Status]{Set: true, Value: &archived},
		})
		if err != nil {
			t.Fatalf("update status: %v", err)
		}
		if got.Description == nil {
			t.Error("description was cleared by an absent key")
		}
		if got.Status != StatusArchived {
			t.Errorf("status = %q", got.Status)
		}

		// Explicit null: cleared.
		got, err = e.store.Update(e.ctxA, c.ID, UpdateInput{
			Description: Optional[string]{Set: true, Value: nil},
		})
		if err != nil {
			t.Fatalf("clear description: %v", err)
		}
		if got.Description != nil {
			t.Errorf("description = %v, want nil", *got.Description)
		}
	})

	t.Run("unknown id is 404, and so is another tenant's id", func(t *testing.T) {
		orgBCat := e.mustCreate(t, e.ctxB, "Org B Only", nil)
		for _, id := range []uuid.UUID{uuid.New(), orgBCat.ID} {
			if _, err := e.store.Get(e.ctxA, id); !errors.Is(err, ErrNotFound) {
				t.Errorf("get %s: err = %v, want ErrNotFound", id, err)
			}
		}
	})
}

// ---------------------------------------------------------------------------
// CAT-T02 — depth
// ---------------------------------------------------------------------------

func TestCAT_T02_DepthCapIsThreeLevels(t *testing.T) {
	e := newEnv(t)

	l0 := e.mustCreate(t, e.ctxA, "Level 0", nil)
	l1 := e.mustCreate(t, e.ctxA, "Level 1", &l0.ID)
	l2 := e.mustCreate(t, e.ctxA, "Level 2", &l1.ID)

	t.Run("depths 0, 1 and 2 are accepted", func(t *testing.T) {
		for i, c := range []*Category{l0, l1, l2} {
			if c.Depth != i {
				t.Errorf("%s depth = %d, want %d", c.Name, c.Depth, i)
			}
		}
	})

	t.Run("a fourth level is rejected", func(t *testing.T) {
		_, err := e.store.Create(e.ctxA, CreateInput{Name: "Level 3", ParentID: &l2.ID})
		wantValidation(t, err, "parent_id", "max_depth_exceeded")
	})

	t.Run("the rejected row was not written", func(t *testing.T) {
		var n int
		if err := e.d.AdminPool.QueryRow(context.Background(),
			`select count(*) from categories where name = 'Level 3'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != 0 {
			t.Errorf("wrote %d rows for a rejected create", n)
		}
	})

	t.Run("reparenting is rejected when the SUBTREE would overflow", func(t *testing.T) {
		// Root with one child (height 1). Moving it under Level 1 (depth 1)
		// would put the child at depth 3 even though the node itself fits.
		root := e.mustCreate(t, e.ctxA, "Movable", nil)
		e.mustCreate(t, e.ctxA, "Movable Child", &root.ID)

		_, err := e.store.Update(e.ctxA, root.ID, UpdateInput{
			ParentID: Optional[uuid.UUID]{Set: true, Value: &l1.ID},
		})
		wantValidation(t, err, "parent_id", "max_depth_exceeded")
	})

	t.Run("a legal reparent rewrites the whole subtree's depth", func(t *testing.T) {
		root := e.mustCreate(t, e.ctxA, "Movable 2", nil)
		child := e.mustCreate(t, e.ctxA, "Movable 2 Child", &root.ID)

		moved, err := e.store.Update(e.ctxA, root.ID, UpdateInput{
			ParentID: Optional[uuid.UUID]{Set: true, Value: &l0.ID},
		})
		if err != nil {
			t.Fatalf("reparent: %v", err)
		}
		if moved.Depth != 1 {
			t.Errorf("moved node depth = %d, want 1", moved.Depth)
		}
		got, err := e.store.Get(e.ctxA, child.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got.Depth != 2 {
			t.Errorf("child depth = %d, want 2 (subtree rewrite did not run)", got.Depth)
		}
	})

	t.Run("self-parent and cycles are rejected", func(t *testing.T) {
		_, err := e.store.Update(e.ctxA, l0.ID, UpdateInput{
			ParentID: Optional[uuid.UUID]{Set: true, Value: &l0.ID},
		})
		wantValidation(t, err, "parent_id", "self_parent")

		_, err = e.store.Update(e.ctxA, l0.ID, UpdateInput{
			ParentID: Optional[uuid.UUID]{Set: true, Value: &l2.ID},
		})
		wantValidation(t, err, "parent_id", "cycle")
	})

	t.Run("promotion to root is allowed", func(t *testing.T) {
		promoted, err := e.store.Update(e.ctxA, l2.ID, UpdateInput{
			ParentID: Optional[uuid.UUID]{Set: true, Value: nil},
		})
		if err != nil {
			t.Fatalf("promote: %v", err)
		}
		if promoted.Depth != 0 || promoted.ParentID != nil {
			t.Errorf("promoted = depth %d parent %v, want depth 0 / nil", promoted.Depth, promoted.ParentID)
		}
	})

	t.Run("an unknown or foreign parent is not_found, never 404-with-detail", func(t *testing.T) {
		foreign := e.mustCreate(t, e.ctxB, "B Root", nil)
		for _, id := range []uuid.UUID{uuid.New(), foreign.ID} {
			target := id
			_, err := e.store.Create(e.ctxA, CreateInput{Name: "orphan " + id.String(), ParentID: &target})
			wantValidation(t, err, "parent_id", "not_found")
		}
	})
}

// ---------------------------------------------------------------------------
// CAT-T03 — reorder
// ---------------------------------------------------------------------------

func TestCAT_T03_ReorderPersistsAndIsSiblingScoped(t *testing.T) {
	e := newEnv(t)

	a := e.mustCreate(t, e.ctxA, "A", nil)
	b := e.mustCreate(t, e.ctxA, "B", nil)
	c := e.mustCreate(t, e.ctxA, "C", nil)

	t.Run("reorder persists and reports the count", func(t *testing.T) {
		n, err := e.store.Reorder(e.ctxA, ReorderInput{
			ParentID:   nil,
			OrderedIDs: []uuid.UUID{c.ID, a.ID, b.ID},
		})
		if err != nil {
			t.Fatalf("reorder: %v", err)
		}
		if n != 3 {
			t.Fatalf("updated = %d, want 3", n)
		}

		res, err := e.store.List(e.ctxA, ListOptions{View: viewTree})
		if err != nil {
			t.Fatal(err)
		}
		got := names(res.Tree)
		want := []string{"C", "A", "B"}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("order = %v, want %v", got, want)
			}
		}
	})

	t.Run("an incomplete sibling set is rejected", func(t *testing.T) {
		_, err := e.store.Reorder(e.ctxA, ReorderInput{OrderedIDs: []uuid.UUID{a.ID, b.ID}})
		wantValidation(t, err, "ordered_ids", "incomplete_sibling_set")
	})

	t.Run("an id from another parent is rejected", func(t *testing.T) {
		child := e.mustCreate(t, e.ctxA, "A child", &a.ID)
		_, err := e.store.Reorder(e.ctxA, ReorderInput{
			OrderedIDs: []uuid.UUID{c.ID, a.ID, b.ID, child.ID},
		})
		wantValidation(t, err, "ordered_ids", "not_siblings")
	})

	t.Run("another tenant's id is rejected", func(t *testing.T) {
		foreign := e.mustCreate(t, e.ctxB, "B Root", nil)
		_, err := e.store.Reorder(e.ctxA, ReorderInput{
			OrderedIDs: []uuid.UUID{c.ID, a.ID, foreign.ID},
		})
		wantValidation(t, err, "ordered_ids", "not_siblings")
	})

	t.Run("reorder never changes parent_id or depth", func(t *testing.T) {
		before, err := e.store.Get(e.ctxA, a.ID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.store.Reorder(e.ctxA, ReorderInput{
			OrderedIDs: []uuid.UUID{a.ID, b.ID, c.ID},
		}); err != nil {
			t.Fatal(err)
		}
		after, err := e.store.Get(e.ctxA, a.ID)
		if err != nil {
			t.Fatal(err)
		}
		if after.Depth != before.Depth || !sameParent(after.ParentID, before.ParentID) {
			t.Errorf("reorder moved the node: %+v -> %+v", before.Category, after.Category)
		}
	})

	t.Run("caps and duplicates are rejected before any SQL runs", func(t *testing.T) {
		in := ReorderInput{OrderedIDs: []uuid.UUID{a.ID, a.ID}}
		wantValidation(t, in.Normalize(), "ordered_ids", "duplicate_ids")

		empty := ReorderInput{}
		wantValidation(t, empty.Normalize(), "ordered_ids", "invalid_length")

		tooMany := ReorderInput{OrderedIDs: make([]uuid.UUID, MaxReorderIDs+1)}
		wantValidation(t, tooMany.Normalize(), "ordered_ids", "invalid_length")
	})
}

// ---------------------------------------------------------------------------
// CAT-T04 / CAT-T06 — delete: empty and blocked-by-children
// ---------------------------------------------------------------------------

func TestCAT_T04_T06_DeleteEmptyAndBlockedByChildren(t *testing.T) {
	e := newEnv(t)

	t.Run("an empty category deletes", func(t *testing.T) {
		c := e.mustCreate(t, e.ctxA, "Disposable", nil)
		if err := e.store.Delete(e.ctxA, c.ID, DeleteStrategy{}); err != nil {
			t.Fatalf("delete: %v", err)
		}
		if _, err := e.store.Get(e.ctxA, c.ID); !errors.Is(err, ErrNotFound) {
			t.Errorf("category still readable after delete: %v", err)
		}
	})

	t.Run("a category with children is 409 has_children", func(t *testing.T) {
		parent := e.mustCreate(t, e.ctxA, "Parent", nil)
		e.mustCreate(t, e.ctxA, "Child 1", &parent.ID)
		e.mustCreate(t, e.ctxA, "Child 2", &parent.ID)

		err := e.store.Delete(e.ctxA, parent.ID, DeleteStrategy{})
		ae := wantStatus(t, err, http.StatusConflict, web.CodeConflict)
		got := detailsJSON(t, ae)
		if !strings.Contains(got, `"issue":"has_children"`) || !strings.Contains(got, `"child_count":2`) {
			t.Errorf("details = %s, want issue=has_children child_count=2", got)
		}
	})

	t.Run("has_children is not resolvable by a query parameter", func(t *testing.T) {
		parent := e.mustCreate(t, e.ctxA, "Parent 2", nil)
		e.mustCreate(t, e.ctxA, "Child 3", &parent.ID)

		err := e.store.Delete(e.ctxA, parent.ID, DeleteStrategy{Detach: true})
		ae := wantStatus(t, err, http.StatusConflict, web.CodeConflict)
		if got := detailsJSON(t, ae); !strings.Contains(got, `"has_children"`) {
			t.Errorf("details = %s", got)
		}
	})

	t.Run("deleting another tenant's category is 404", func(t *testing.T) {
		foreign := e.mustCreate(t, e.ctxB, "B Disposable", nil)
		if err := e.store.Delete(e.ctxA, foreign.ID, DeleteStrategy{}); !errors.Is(err, ErrNotFound) {
			t.Fatalf("err = %v, want ErrNotFound", err)
		}
		if _, err := e.store.Get(e.ctxB, foreign.ID); err != nil {
			t.Errorf("org B's category was affected: %v", err)
		}
	})
}

// ---------------------------------------------------------------------------
// CAT-T05 — delete with products: 409, then reassign / detach
// ---------------------------------------------------------------------------

func TestCAT_T05_DeleteWithProducts(t *testing.T) {
	e := newEnv(t)

	t.Run("409 reports the direct count and the resolution options", func(t *testing.T) {
		c := e.mustCreate(t, e.ctxA, "Populated", nil)
		for i := 0; i < 3; i++ {
			e.link(t, e.seed.A.ID, c.ID, uuid.New())
		}

		err := e.store.Delete(e.ctxA, c.ID, DeleteStrategy{})
		ae := wantStatus(t, err, http.StatusConflict, web.CodeConflict)
		got := detailsJSON(t, ae)
		for _, want := range []string{`"product_count":3`, `"reassign_to"`, `"detach"`} {
			if !strings.Contains(got, want) {
				t.Errorf("details = %s, missing %s", got, want)
			}
		}
		// The guard must not have deleted anything: product_categories
		// cascades on category_id, so a failed guard is silent data loss.
		if n := e.countLinks(t, c.ID); n != 3 {
			t.Errorf("links after a blocked delete = %d, want 3", n)
		}
	})

	t.Run("reassign_to moves the links and does not duplicate overlaps", func(t *testing.T) {
		src := e.mustCreate(t, e.ctxA, "Source", nil)
		dst := e.mustCreate(t, e.ctxA, "Target", nil)

		shared, onlySrc := uuid.New(), uuid.New()
		e.link(t, e.seed.A.ID, src.ID, shared)
		e.link(t, e.seed.A.ID, src.ID, onlySrc)
		e.link(t, e.seed.A.ID, dst.ID, shared) // already in the target

		if err := e.store.Delete(e.ctxA, src.ID, DeleteStrategy{ReassignTo: &dst.ID}); err != nil {
			t.Fatalf("reassign delete: %v", err)
		}
		if n := e.countLinks(t, dst.ID); n != 2 {
			t.Errorf("target links = %d, want 2 (shared not duplicated, onlySrc not lost)", n)
		}
		if _, err := e.store.Get(e.ctxA, src.ID); !errors.Is(err, ErrNotFound) {
			t.Errorf("source survived: %v", err)
		}
	})

	t.Run("detach removes the links then deletes", func(t *testing.T) {
		c := e.mustCreate(t, e.ctxA, "Detachable", nil)
		e.link(t, e.seed.A.ID, c.ID, uuid.New())

		if err := e.store.Delete(e.ctxA, c.ID, DeleteStrategy{Detach: true}); err != nil {
			t.Fatalf("detach delete: %v", err)
		}
		if n := e.countLinks(t, c.ID); n != 0 {
			t.Errorf("links = %d, want 0", n)
		}
	})

	t.Run("an invalid reassign target is rejected", func(t *testing.T) {
		src := e.mustCreate(t, e.ctxA, "Source 2", nil)
		e.link(t, e.seed.A.ID, src.ID, uuid.New())

		archived := e.mustCreate(t, e.ctxA, "Archived Target", nil)
		archivedStatus := StatusArchived
		if _, err := e.store.Update(e.ctxA, archived.ID, UpdateInput{
			Status: Optional[Status]{Set: true, Value: &archivedStatus}}); err != nil {
			t.Fatal(err)
		}
		foreign := e.mustCreate(t, e.ctxB, "B Target", nil)

		for name, target := range map[string]uuid.UUID{
			"unknown":         uuid.New(),
			"another tenant":  foreign.ID,
			"archived":        archived.ID,
			"the node itself": src.ID,
		} {
			t.Run(name, func(t *testing.T) {
				id := target
				err := e.store.Delete(e.ctxA, src.ID, DeleteStrategy{ReassignTo: &id})
				wantValidation(t, err, "reassign_to", "invalid_reassign_target")
				if _, err := e.store.Get(e.ctxA, src.ID); err != nil {
					t.Errorf("source was deleted despite a bad target: %v", err)
				}
			})
		}
	})
}

// ---------------------------------------------------------------------------
// CAT-T07 — counts stay accurate, including after a bulk assignment
// ---------------------------------------------------------------------------

func TestCAT_T07_CountsAreReadLive(t *testing.T) {
	e := newEnv(t)

	apparel := e.mustCreate(t, e.ctxA, "Apparel", nil)
	men := e.mustCreate(t, e.ctxA, "Men", &apparel.ID)
	women := e.mustCreate(t, e.ctxA, "Women", &apparel.ID)
	tees := e.mustCreate(t, e.ctxA, "T-Shirts", &men.ID)

	unisex := uuid.New() // in Men AND Women: must count once under Apparel
	e.link(t, e.seed.A.ID, men.ID, unisex)
	e.link(t, e.seed.A.ID, women.ID, unisex)
	e.link(t, e.seed.A.ID, tees.ID, uuid.New())
	e.link(t, e.seed.A.ID, apparel.ID, uuid.New())

	lookup := func(t *testing.T) map[string]*Node {
		t.Helper()
		res, err := e.store.List(e.ctxA, ListOptions{View: viewTree})
		if err != nil {
			t.Fatalf("list: %v", err)
		}
		out := map[string]*Node{}
		var walk func([]*Node)
		walk = func(ns []*Node) {
			for _, n := range ns {
				out[n.Name] = n
				walk(n.Children)
			}
		}
		walk(res.Tree)
		return out
	}

	t.Run("direct and rollup counts are both correct", func(t *testing.T) {
		got := lookup(t)
		checks := []struct {
			name                string
			direct, totalWanted int
		}{
			{"T-Shirts", 1, 1},
			{"Men", 1, 2},
			{"Women", 1, 1},
			{"Apparel", 1, 3}, // unisex + tee + apparel's own, each once
		}
		for _, c := range checks {
			n := got[c.name]
			if n == nil {
				t.Fatalf("%s missing", c.name)
			}
			if n.ProductCount != c.direct {
				t.Errorf("%s product_count = %d, want %d", c.name, n.ProductCount, c.direct)
			}
			if n.TotalProductCount != c.totalWanted {
				t.Errorf("%s total_product_count = %d, want %d",
					c.name, n.TotalProductCount, c.totalWanted)
			}
		}
	})

	t.Run("counts are correct immediately after a bulk assignment", func(t *testing.T) {
		// Simulates the products feature bulk-assigning 50 products, with no
		// notification to this feature. Nothing to invalidate: the next read
		// recomputes from product_categories.
		for i := 0; i < 50; i++ {
			e.link(t, e.seed.A.ID, tees.ID, uuid.New())
		}
		got := lookup(t)
		if got["T-Shirts"].ProductCount != 51 {
			t.Errorf("T-Shirts product_count = %d, want 51", got["T-Shirts"].ProductCount)
		}
		if got["Apparel"].TotalProductCount != 53 {
			t.Errorf("Apparel total_product_count = %d, want 53", got["Apparel"].TotalProductCount)
		}
	})

	t.Run("another tenant's links never leak into a count", func(t *testing.T) {
		// Org B gets its own category and its own linked product. Org A's tree
		// must not see any of it.
		//
		// This subtest used to attribute a link row to org B while pointing it
		// at org A's `men` category. Migration 0003 makes that row
		// unrepresentable: product_categories carries a composite FK to
		// categories (organization_id, id), so an org-B row can only reference
		// an org-B category. The scenario is now covered from the other side —
		// as an assertion that the write FAILS — in
		// tests/products_isolation_test.go (ISO-T04), and what is checked here
		// is what this test was always about: a foreign tenant's links do not
		// reach org A's counts.
		bCat := e.mustCreate(t, e.ctxB, "Org B Only", nil)
		e.link(t, e.seed.B.ID, bCat.ID, uuid.New())

		got := lookup(t)
		if got["Men"].ProductCount != 1 {
			t.Errorf("Men product_count = %d, want 1", got["Men"].ProductCount)
		}
		if _, leaked := got["Org B Only"]; leaked {
			t.Error("org B's category appeared in org A's tree")
		}
	})

	t.Run("the flat view carries the same counts plus a path", func(t *testing.T) {
		res, err := e.store.List(e.ctxA, ListOptions{
			View: viewFlat, Page: web.PageParams{Page: 1, Limit: 25}})
		if err != nil {
			t.Fatalf("list flat: %v", err)
		}
		if res.Meta.Total != 4 {
			t.Errorf("meta.total = %d, want 4", res.Meta.Total)
		}
		for _, item := range res.Flat {
			if item.Name == "T-Shirts" {
				if len(item.Path) != 3 {
					t.Errorf("path = %v, want 3 segments", item.Path)
				}
				if item.ProductCount != 51 {
					t.Errorf("flat product_count = %d, want 51", item.ProductCount)
				}
			}
		}
	})
}

// ---------------------------------------------------------------------------
// CAT-T08 — plan limits
// ---------------------------------------------------------------------------

func TestCAT_T08_FreePlanCapsAtTenCategories(t *testing.T) {
	e := newEnv(t)

	if _, err := e.d.AdminPool.Exec(context.Background(),
		`update subscriptions set plan = 'free' where organization_id = $1`, e.seed.A.ID); err != nil {
		t.Fatalf("downgrade org A: %v", err)
	}

	for i := 1; i <= 10; i++ {
		if _, err := e.store.Create(e.ctxA, CreateInput{Name: fmt.Sprintf("Cat %02d", i)}); err != nil {
			t.Fatalf("create #%d: %v", i, err)
		}
	}

	_, err := e.store.Create(e.ctxA, CreateInput{Name: "Cat 11"})
	ae := wantStatus(t, err, http.StatusPaymentRequired, web.CodePlanLimit)
	got := detailsJSON(t, ae)
	for _, want := range []string{`"resource":"categories"`, `"limit":10`, `"plan":"free"`} {
		if !strings.Contains(got, want) {
			t.Errorf("details = %s, missing %s", got, want)
		}
	}

	t.Run("the rejected create rolled back entirely", func(t *testing.T) {
		var n int
		if err := e.d.AdminPool.QueryRow(context.Background(),
			`select count(*) from categories where organization_id = $1`, e.seed.A.ID).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != 10 {
			t.Errorf("org A has %d categories, want 10", n)
		}
	})

	t.Run("a paid org is unaffected", func(t *testing.T) {
		for i := 1; i <= 12; i++ {
			if _, err := e.store.Create(e.ctxB, CreateInput{Name: fmt.Sprintf("B Cat %02d", i)}); err != nil {
				t.Fatalf("org B create #%d: %v", i, err)
			}
		}
	})
}

// ---------------------------------------------------------------------------
// Tenant isolation at the store layer. The four vectors from the design's
// threat model: a foreign id as parent_id, as reassign_to, inside ordered_ids
// and as the path id. All four must fail without revealing that the id exists.
// ---------------------------------------------------------------------------

func TestCategoriesTenantIsolation(t *testing.T) {
	e := newEnv(t)

	aRoot := e.mustCreate(t, e.ctxA, "A Root", nil)
	bRoot := e.mustCreate(t, e.ctxB, "B Root", nil)

	t.Run("a list never contains another tenant's rows", func(t *testing.T) {
		res, err := e.store.List(e.ctxA, ListOptions{View: viewTree})
		if err != nil {
			t.Fatal(err)
		}
		if got := names(res.Tree); len(got) != 1 || got[0] != "A Root" {
			t.Fatalf("org A tree = %v", got)
		}
	})

	t.Run("foreign id as parent_id on create", func(t *testing.T) {
		_, err := e.store.Create(e.ctxA, CreateInput{Name: "Smuggled", ParentID: &bRoot.ID})
		wantValidation(t, err, "parent_id", "not_found")
	})

	t.Run("foreign id as parent_id on update", func(t *testing.T) {
		_, err := e.store.Update(e.ctxA, aRoot.ID, UpdateInput{
			ParentID: Optional[uuid.UUID]{Set: true, Value: &bRoot.ID},
		})
		wantValidation(t, err, "parent_id", "not_found")
	})

	t.Run("foreign id as reassign_to", func(t *testing.T) {
		src := e.mustCreate(t, e.ctxA, "Has Products", nil)
		e.link(t, e.seed.A.ID, src.ID, uuid.New())
		err := e.store.Delete(e.ctxA, src.ID, DeleteStrategy{ReassignTo: &bRoot.ID})
		wantValidation(t, err, "reassign_to", "invalid_reassign_target")
		if n := e.countLinks(t, bRoot.ID); n != 0 {
			t.Errorf("org B's category received %d of org A's product links", n)
		}
	})

	t.Run("foreign id inside ordered_ids", func(t *testing.T) {
		_, err := e.store.Reorder(e.ctxA, ReorderInput{OrderedIDs: []uuid.UUID{bRoot.ID}})
		wantValidation(t, err, "ordered_ids", "not_siblings")
	})

	t.Run("foreign id as the path id", func(t *testing.T) {
		if _, err := e.store.Get(e.ctxA, bRoot.ID); !errors.Is(err, ErrNotFound) {
			t.Errorf("get: %v", err)
		}
		if _, err := e.store.Update(e.ctxA, bRoot.ID, UpdateInput{
			Status: Optional[Status]{Set: true, Value: statusPtr(StatusArchived)},
		}); !errors.Is(err, ErrNotFound) {
			t.Errorf("update: %v", err)
		}
		if err := e.store.Delete(e.ctxA, bRoot.ID, DeleteStrategy{}); !errors.Is(err, ErrNotFound) {
			t.Errorf("delete: %v", err)
		}
	})

	t.Run("org B is completely untouched", func(t *testing.T) {
		res, err := e.store.List(e.ctxB, ListOptions{View: viewTree})
		if err != nil {
			t.Fatal(err)
		}
		if got := names(res.Tree); len(got) != 1 || got[0] != "B Root" {
			t.Fatalf("org B tree = %v", got)
		}
	})
}

func statusPtr(s Status) *Status { return &s }
