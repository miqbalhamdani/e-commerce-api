package product

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/redis/go-redis/v9"

	"github.com/escape/e-commerce-api/db"
	"github.com/escape/e-commerce-api/internal/testutil"
	"github.com/escape/e-commerce-api/web"
)

// store_test.go covers PRD-T01..PRD-T12 and ISO-T04 against a real Postgres
// started by testcontainers, exercised through the app_rw role so every
// statement runs under real RLS. Nothing here mocks the database: the whole
// point of most of these cases is what Postgres does.

// ---------------------------------------------------------------------------
// Fixture
// ---------------------------------------------------------------------------

type env struct {
	d     *testutil.DB
	rdb   *redis.Client
	seed  testutil.Seed
	store *Store
	ctxA  context.Context
	ctxB  context.Context
	catA  uuid.UUID // a category owned by org A
	catA2 uuid.UUID // a second category owned by org A
	catB  uuid.UUID // a category owned by org B — the ISO-T04 weapon
}

func newEnv(t *testing.T) *env { return newEnvOpt(t, false) }

func newEnvRedis(t *testing.T) *env { return newEnvOpt(t, true) }

func newEnvOpt(t *testing.T, withRedis bool) *env {
	t.Helper()
	d := testutil.NewDB(t)
	seed := testutil.SeedTwoOrgs(t, d)
	ctx := context.Background()

	// The shared fixture seeds one product per org so the ISO-T06 probe is not
	// vacuous. These tests assert on exact counts and totals, so start clean.
	if _, err := d.AdminPool.Exec(ctx, `delete from products`); err != nil {
		t.Fatalf("clear products: %v", err)
	}
	if _, err := d.AdminPool.Exec(ctx, `delete from activity_logs where entity_type = 'product'`); err != nil {
		t.Fatalf("clear product activity: %v", err)
	}

	var rdb *redis.Client
	if withRedis {
		rdb = testutil.NewRedis(t)
	}

	e := &env{
		d:     d,
		rdb:   rdb,
		seed:  seed,
		store: NewStore(d.Pool, rdb),
		ctxA:  db.WithOrg(ctx, seed.A.ID, seed.A.Admin.ID),
		ctxB:  db.WithOrg(ctx, seed.B.ID, seed.B.Admin.ID),
	}
	e.catA = e.seedCategory(t, seed.A.ID, "Apparel", "apparel")
	e.catA2 = e.seedCategory(t, seed.A.ID, "Footwear", "footwear")
	e.catB = e.seedCategory(t, seed.B.ID, "Foreign", "foreign")
	return e
}

// seedCategory writes a category with the admin pool, bypassing RLS: org B's
// category has to exist for the cross-tenant cases and org A can never create
// it.
func (e *env) seedCategory(t *testing.T, org uuid.UUID, name, slug string) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	if err := e.d.AdminPool.QueryRow(context.Background(), `
		insert into categories (organization_id, name, slug, depth, sort_order)
		values ($1, $2, $3, 0, 0) returning id`, org, name, slug).Scan(&id); err != nil {
		t.Fatalf("seed category %s: %v", name, err)
	}
	return id
}

func (e *env) mustCreate(t *testing.T, ctx context.Context, in CreateInput) Product {
	t.Helper()
	if in.Price == "" {
		in.Price = "0"
	}
	if in.Status == "" {
		in.Status = StatusDraft
	}
	p, err := e.store.Create(ctx, in)
	if err != nil {
		t.Fatalf("create %q: %v", in.SKU, err)
	}
	return p
}

// countLinks reads product_categories with the admin pool, so a zero result is
// a real absence and not RLS hiding a row that was actually written.
func (e *env) countLinks(t *testing.T, productID uuid.UUID) int {
	t.Helper()
	var n int
	if err := e.d.AdminPool.QueryRow(context.Background(),
		`select count(*) from product_categories where product_id = $1`, productID).Scan(&n); err != nil {
		t.Fatalf("count links: %v", err)
	}
	return n
}

func (e *env) countProducts(t *testing.T, org uuid.UUID) int {
	t.Helper()
	var n int
	if err := e.d.AdminPool.QueryRow(context.Background(),
		`select count(*) from products where organization_id = $1`, org).Scan(&n); err != nil {
		t.Fatalf("count products: %v", err)
	}
	return n
}

// listQuery builds a ListQuery through the real parser so tests can never
// construct a query shape the HTTP surface could not produce.
func listQuery(t *testing.T, rawQuery string) ListQuery {
	t.Helper()
	q, err := ParseListQuery(httptest.NewRequest(http.MethodGet, "/v1/products?"+rawQuery, nil))
	if err != nil {
		t.Fatalf("parse %q: %v", rawQuery, err)
	}
	return q
}

func skusOf(items []Product) []string {
	out := make([]string, 0, len(items))
	for _, p := range items {
		out = append(out, p.SKU)
	}
	return out
}

func wantNoRows(t *testing.T, err error, what string) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s: succeeded across tenants", what)
	}
	if !errors.Is(err, pgx.ErrNoRows) && !db.IsNoRows(err) {
		t.Fatalf("%s: err = %v, want pgx.ErrNoRows (which the handler maps to 404, never 403)", what, err)
	}
}

// ---------------------------------------------------------------------------
// PRD-T01, PRD-T02, PRD-T12 — create, SKU uniqueness, persisted sanitisation
// ---------------------------------------------------------------------------

func TestProductStore_CRUD(t *testing.T) {
	e := newEnv(t)

	t.Run("create returns the full object with money as strings", func(t *testing.T) {
		p := e.mustCreate(t, e.ctxA, CreateInput{
			Name: "Blue Cotton T-Shirt", SKU: "TSHIRT-BLU-M",
			Price: "19.99", CompareAtPrice: ptr("24.99"), Cost: ptr("7.50"),
			Status: StatusActive, Tags: []string{"summer", "cotton"},
			CategoryIDs: []uuid.UUID{e.catA},
		})
		if p.Price != "19.99" || p.CompareAtPrice == nil || *p.CompareAtPrice != "24.99" ||
			p.Cost == nil || *p.Cost != "7.50" {
			t.Errorf("money = %q / %v / %v, want strings 19.99 / 24.99 / 7.50", p.Price, p.CompareAtPrice, p.Cost)
		}
		if p.Status != StatusActive {
			t.Errorf("status = %q", p.Status)
		}
		if len(p.Tags) != 2 || len(p.Categories) != 1 || p.Categories[0].ID != e.catA {
			t.Errorf("tags/categories = %v / %v", p.Tags, p.Categories)
		}
		// Never null on the wire.
		if p.Images == nil {
			t.Error("images serialised as nil; it must be an empty array")
		}
		if !strings.HasSuffix(p.CreatedAt, "Z") || !strings.HasSuffix(p.UpdatedAt, "Z") {
			t.Errorf("timestamps are not UTC ISO-8601: %q / %q", p.CreatedAt, p.UpdatedAt)
		}
	})

	t.Run("status defaults to draft", func(t *testing.T) {
		p := e.mustCreate(t, e.ctxA, CreateInput{Name: "Draft", SKU: "DRAFT-1"})
		if p.Status != StatusDraft {
			t.Errorf("status = %q, want draft", p.Status)
		}
	})

	// PRD-T01
	t.Run("a duplicate SKU is a conflict carrying the existing product id", func(t *testing.T) {
		_, err := e.store.Create(e.ctxA, CreateInput{Name: "Clash", SKU: "TSHIRT-BLU-M", Price: "1", Status: StatusDraft})
		var conflict *ErrSKUConflict
		if !errors.As(err, &conflict) {
			t.Fatalf("err = %v, want *ErrSKUConflict", err)
		}
		if conflict.ExistingID == uuid.Nil {
			t.Fatal("ExistingID is nil; the create form cannot link to the offending product")
		}
		api := conflict.APIError()
		if api.Status != http.StatusConflict || api.Code != web.CodeConflict {
			t.Fatalf("status/code = %d/%s, want 409/CONFLICT", api.Status, api.Code)
		}
		details, ok := api.Details.(map[string]any)
		if !ok || details["existing_product_id"] != conflict.ExistingID {
			t.Fatalf("details = %#v, want existing_product_id", api.Details)
		}
	})

	// PRD-T01 — citext makes the uniqueness case-insensitive.
	t.Run("SKU uniqueness is case-insensitive", func(t *testing.T) {
		_, err := e.store.Create(e.ctxA, CreateInput{Name: "Clash", SKU: "tshirt-blu-m", Price: "1", Status: StatusDraft})
		var conflict *ErrSKUConflict
		if !errors.As(err, &conflict) {
			t.Fatalf("err = %v, want *ErrSKUConflict for a case variant", err)
		}
	})

	// Uniqueness is per tenant, not global.
	t.Run("the same SKU is free in another organization", func(t *testing.T) {
		p, err := e.store.Create(e.ctxB, CreateInput{Name: "Same SKU", SKU: "TSHIRT-BLU-M", Price: "5", Status: StatusDraft})
		if err != nil {
			t.Fatalf("org B could not reuse the SKU: %v", err)
		}
		if p.ID == uuid.Nil {
			t.Fatal("no product returned")
		}
	})

	// PRD-T02 — the STORED value is the clean one. Sanitising on read would
	// leave live payloads in the database for the next consumer to leak.
	t.Run("the stored description is the sanitized one", func(t *testing.T) {
		clean, ok := SanitizeDescription(`<p>Soft tee</p><script>alert(1)</script><img src=x onerror=alert(1)>`)
		if !ok {
			t.Fatal("fixture rejected")
		}
		p := e.mustCreate(t, e.ctxA, CreateInput{
			Name: "Sanitized", SKU: "SAN-1", Price: "1", Description: clean,
		})

		var stored *string
		if err := e.d.AdminPool.QueryRow(context.Background(),
			`select description from products where id = $1`, p.ID).Scan(&stored); err != nil {
			t.Fatalf("read back: %v", err)
		}
		if stored == nil {
			t.Fatal("description was dropped entirely")
		}
		lower := strings.ToLower(*stored)
		for _, banned := range []string{"<script", "onerror", "<img"} {
			if strings.Contains(lower, banned) {
				t.Fatalf("the database holds live markup %q: %q", banned, *stored)
			}
		}
		if !strings.Contains(*stored, "Soft tee") {
			t.Errorf("safe content was lost: %q", *stored)
		}
	})

	t.Run("get returns the product", func(t *testing.T) {
		created := e.mustCreate(t, e.ctxA, CreateInput{Name: "Gettable", SKU: "GET-1", Price: "3.00"})
		got, err := e.store.Get(e.ctxA, created.ID)
		if err != nil {
			t.Fatalf("get: %v", err)
		}
		if got.ID != created.ID || got.SKU != "GET-1" {
			t.Errorf("got %+v", got)
		}
	})

	t.Run("update applies only the fields that are present", func(t *testing.T) {
		p := e.mustCreate(t, e.ctxA, CreateInput{
			Name: "Before", SKU: "UPD-1", Price: "10.00", CompareAtPrice: ptr("15.00"),
		})
		after, err := e.store.Update(e.ctxA, p.ID, UpdateInput{
			Name:  Optional[string]{Set: true, Value: "After"},
			Price: Optional[string]{Set: true, Value: "12.50"},
		})
		if err != nil {
			t.Fatalf("update: %v", err)
		}
		if after.Name != "After" || after.Price != "12.50" {
			t.Errorf("update = %+v", after)
		}
		// compare_at_price was omitted, so it must survive untouched.
		if after.CompareAtPrice == nil || *after.CompareAtPrice != "15.00" {
			t.Errorf("an omitted field was wiped: compare_at_price = %v", after.CompareAtPrice)
		}
	})

	t.Run("an explicit null clears a nullable field", func(t *testing.T) {
		p := e.mustCreate(t, e.ctxA, CreateInput{
			Name: "Clearable", SKU: "UPD-2", Price: "10.00", CompareAtPrice: ptr("15.00"),
		})
		after, err := e.store.Update(e.ctxA, p.ID, UpdateInput{
			CompareAtPrice: Optional[*string]{Set: true, Value: nil},
		})
		if err != nil {
			t.Fatalf("update: %v", err)
		}
		if after.CompareAtPrice != nil {
			t.Errorf("compare_at_price = %v, want nil", after.CompareAtPrice)
		}
	})

	t.Run("updating to a taken SKU is a conflict", func(t *testing.T) {
		p := e.mustCreate(t, e.ctxA, CreateInput{Name: "Mover", SKU: "UPD-3", Price: "1"})
		_, err := e.store.Update(e.ctxA, p.ID, UpdateInput{
			SKU: Optional[string]{Set: true, Value: "TSHIRT-BLU-M"},
		})
		var conflict *ErrSKUConflict
		if !errors.As(err, &conflict) {
			t.Fatalf("err = %v, want *ErrSKUConflict", err)
		}
	})

	t.Run("delete is a hard delete", func(t *testing.T) {
		p := e.mustCreate(t, e.ctxA, CreateInput{
			Name: "Doomed", SKU: "DEL-1", Price: "1", CategoryIDs: []uuid.UUID{e.catA},
		})
		if err := e.store.Delete(e.ctxA, p.ID); err != nil {
			t.Fatalf("delete: %v", err)
		}
		if _, err := e.store.Get(e.ctxA, p.ID); !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("get after delete: err = %v, want ErrNoRows", err)
		}
		// The join rows cascade.
		if n := e.countLinks(t, p.ID); n != 0 {
			t.Errorf("%d product_categories rows survived the delete", n)
		}
	})

	// PRD-T12 — the three states are reachable and archived is not a delete.
	t.Run("status lifecycle draft to active to archived", func(t *testing.T) {
		p := e.mustCreate(t, e.ctxA, CreateInput{Name: "Lifecycle", SKU: "LIFE-1", Price: "1"})
		for _, want := range []Status{StatusActive, StatusArchived, StatusDraft} {
			got, err := e.store.Update(e.ctxA, p.ID, UpdateInput{
				Status: Optional[Status]{Set: true, Value: want},
			})
			if err != nil {
				t.Fatalf("set %s: %v", want, err)
			}
			if got.Status != want {
				t.Fatalf("status = %q, want %q", got.Status, want)
			}
		}
		// Archiving never removes the row.
		if _, err := e.store.Update(e.ctxA, p.ID, UpdateInput{
			Status: Optional[Status]{Set: true, Value: StatusArchived},
		}); err != nil {
			t.Fatalf("archive: %v", err)
		}
		if _, err := e.store.Get(e.ctxA, p.ID); err != nil {
			t.Fatalf("an archived product is not readable: %v", err)
		}
	})

	// Every cross-tenant id must be indistinguishable from an absent one.
	t.Run("another tenant's product is invisible on every single-id path", func(t *testing.T) {
		foreign := e.mustCreate(t, e.ctxB, CreateInput{Name: "B only", SKU: "B-ONLY", Price: "1"})

		_, err := e.store.Get(e.ctxA, foreign.ID)
		wantNoRows(t, err, "Get")

		_, err = e.store.Update(e.ctxA, foreign.ID, UpdateInput{
			Name: Optional[string]{Set: true, Value: "hijacked"},
		})
		wantNoRows(t, err, "Update")

		wantNoRows(t, e.store.Delete(e.ctxA, foreign.ID), "Delete")

		_, err = e.store.Duplicate(e.ctxA, foreign.ID)
		wantNoRows(t, err, "Duplicate")

		_, _, err = e.store.Activity(e.ctxA, foreign.ID, web.PageParams{Page: 1, Limit: 25})
		wantNoRows(t, err, "Activity")

		// And an id that exists nowhere behaves identically.
		_, err = e.store.Get(e.ctxA, uuid.New())
		wantNoRows(t, err, "Get(absent)")

		// Org B's row is untouched by all of the above.
		var name string
		if err := e.d.AdminPool.QueryRow(context.Background(),
			`select name from products where id = $1`, foreign.ID).Scan(&name); err != nil {
			t.Fatalf("verify: %v", err)
		}
		if name != "B only" {
			t.Fatalf("org B's product was modified: name = %q", name)
		}
	})
}

// ---------------------------------------------------------------------------
// PRD-T03 and ISO-T04 — category linking and the chokepoint
// ---------------------------------------------------------------------------

func TestProductStore_Categories(t *testing.T) {
	e := newEnv(t)

	// PRD-T03
	t.Run("a product can carry several categories", func(t *testing.T) {
		p := e.mustCreate(t, e.ctxA, CreateInput{
			Name: "Multi", SKU: "MULTI-1", Price: "1",
			CategoryIDs: []uuid.UUID{e.catA, e.catA2},
		})
		if len(p.Categories) != 2 {
			t.Fatalf("categories = %v, want 2", p.Categories)
		}
		// Ordered by name, so the UI renders a stable list.
		if p.Categories[0].Name != "Apparel" || p.Categories[1].Name != "Footwear" {
			t.Errorf("categories are not name-ordered: %v", p.Categories)
		}
	})

	t.Run("category_ids on PATCH replaces the whole set", func(t *testing.T) {
		p := e.mustCreate(t, e.ctxA, CreateInput{
			Name: "Replace", SKU: "REPL-1", Price: "1",
			CategoryIDs: []uuid.UUID{e.catA, e.catA2},
		})
		after, err := e.store.Update(e.ctxA, p.ID, UpdateInput{
			CategoryIDs: Optional[[]uuid.UUID]{Set: true, Value: []uuid.UUID{e.catA2}},
		})
		if err != nil {
			t.Fatalf("update: %v", err)
		}
		if len(after.Categories) != 1 || after.Categories[0].ID != e.catA2 {
			t.Fatalf("categories = %v, want only Footwear", after.Categories)
		}
	})

	t.Run("omitting category_ids leaves the links alone", func(t *testing.T) {
		p := e.mustCreate(t, e.ctxA, CreateInput{
			Name: "Keep", SKU: "KEEP-1", Price: "1", CategoryIDs: []uuid.UUID{e.catA},
		})
		after, err := e.store.Update(e.ctxA, p.ID, UpdateInput{
			Name: Optional[string]{Set: true, Value: "Keep renamed"},
		})
		if err != nil {
			t.Fatalf("update: %v", err)
		}
		if len(after.Categories) != 1 {
			t.Fatalf("categories = %v, want the original link preserved", after.Categories)
		}
	})

	// PRD-T03 — unlinking is not deleting.
	t.Run("removing every category leaves the product alive", func(t *testing.T) {
		p := e.mustCreate(t, e.ctxA, CreateInput{
			Name: "Unlink", SKU: "UNLINK-1", Price: "1", CategoryIDs: []uuid.UUID{e.catA},
		})
		after, err := e.store.Update(e.ctxA, p.ID, UpdateInput{
			CategoryIDs: Optional[[]uuid.UUID]{Set: true, Value: []uuid.UUID{}},
		})
		if err != nil {
			t.Fatalf("update: %v", err)
		}
		if len(after.Categories) != 0 {
			t.Fatalf("categories = %v, want none", after.Categories)
		}
		if _, err := e.store.Get(e.ctxA, p.ID); err != nil {
			t.Fatalf("the product was deleted along with its links: %v", err)
		}
	})

	t.Run("deleting a category unlinks but never deletes the product", func(t *testing.T) {
		cat := e.seedCategory(t, e.seed.A.ID, "Doomed Cat", "doomed-cat")
		p := e.mustCreate(t, e.ctxA, CreateInput{
			Name: "Survivor", SKU: "SURV-1", Price: "1", CategoryIDs: []uuid.UUID{cat},
		})
		if _, err := e.d.AdminPool.Exec(context.Background(),
			`delete from categories where id = $1`, cat); err != nil {
			t.Fatalf("delete category: %v", err)
		}
		got, err := e.store.Get(e.ctxA, p.ID)
		if err != nil {
			t.Fatalf("the product died with its category: %v", err)
		}
		if len(got.Categories) != 0 {
			t.Errorf("categories = %v, want the link cascaded away", got.Categories)
		}
	})

	t.Run("a category id that exists nowhere is rejected", func(t *testing.T) {
		ghost := uuid.New()
		_, err := e.store.Create(e.ctxA, CreateInput{
			Name: "Ghost", SKU: "GHOST-1", Price: "1", Status: StatusDraft,
			CategoryIDs: []uuid.UUID{ghost},
		})
		var invalid *ErrInvalidCategory
		if !errors.As(err, &invalid) {
			t.Fatalf("err = %v, want *ErrInvalidCategory", err)
		}
		if len(invalid.IDs) != 1 || invalid.IDs[0] != ghost {
			t.Errorf("IDs = %v, want [%s]", invalid.IDs, ghost)
		}
	})

	// -----------------------------------------------------------------------
	// ISO-T04 — the attack this whole chokepoint exists for.
	//
	// FK validation BYPASSES RLS on the referenced table, so
	// `category_id REFERENCES categories(id)` alone happily accepts another
	// tenant's uuid. A naive INSERT ... VALUES passes. These cases fail it.
	// -----------------------------------------------------------------------

	t.Run("ISO-T04 a foreign category cannot be linked on create", func(t *testing.T) {
		before := e.countProducts(t, e.seed.A.ID)

		_, err := e.store.Create(e.ctxA, CreateInput{
			Name: "Smuggler", SKU: "SMUG-1", Price: "1", Status: StatusDraft,
			CategoryIDs: []uuid.UUID{e.catB},
		})
		var invalid *ErrInvalidCategory
		if !errors.As(err, &invalid) {
			t.Fatalf("a cross-tenant category link succeeded; err = %v", err)
		}

		api := invalid.APIError()
		if api.Status != http.StatusUnprocessableEntity || api.Code != CodeInvalidCategory {
			t.Fatalf("status/code = %d/%s, want 422/INVALID_CATEGORY", api.Status, api.Code)
		}

		// Not one row of the join table may exist, checked as the superuser so
		// RLS cannot be credited with hiding one.
		var links int
		if err := e.d.AdminPool.QueryRow(context.Background(),
			`select count(*) from product_categories where category_id = $1`, e.catB).Scan(&links); err != nil {
			t.Fatalf("count: %v", err)
		}
		if links != 0 {
			t.Fatalf("%d rows link a product to org B's category", links)
		}
		// The whole transaction rolled back: no orphan product either.
		if after := e.countProducts(t, e.seed.A.ID); after != before {
			t.Fatalf("products went %d -> %d; the failed link left a partial write", before, after)
		}
	})

	t.Run("ISO-T04 the wording does not distinguish foreign from absent", func(t *testing.T) {
		_, foreignErr := e.store.Create(e.ctxA, CreateInput{
			Name: "F", SKU: "ORACLE-1", Price: "1", Status: StatusDraft,
			CategoryIDs: []uuid.UUID{e.catB},
		})
		_, absentErr := e.store.Create(e.ctxA, CreateInput{
			Name: "A", SKU: "ORACLE-2", Price: "1", Status: StatusDraft,
			CategoryIDs: []uuid.UUID{uuid.New()},
		})
		var f, a *ErrInvalidCategory
		if !errors.As(foreignErr, &f) || !errors.As(absentErr, &a) {
			t.Fatalf("errors = %v / %v", foreignErr, absentErr)
		}
		if f.APIError().Message != a.APIError().Message || f.APIError().Code != a.APIError().Code {
			t.Fatal("the endpoint distinguishes 'belongs to another org' from 'does not exist'; that is a membership oracle")
		}
	})

	t.Run("ISO-T04 a foreign category cannot be linked on update", func(t *testing.T) {
		p := e.mustCreate(t, e.ctxA, CreateInput{
			Name: "Patchable", SKU: "SMUG-2", Price: "1", CategoryIDs: []uuid.UUID{e.catA},
		})
		_, err := e.store.Update(e.ctxA, p.ID, UpdateInput{
			CategoryIDs: Optional[[]uuid.UUID]{Set: true, Value: []uuid.UUID{e.catB}},
		})
		var invalid *ErrInvalidCategory
		if !errors.As(err, &invalid) {
			t.Fatalf("a cross-tenant reparent through PATCH succeeded; err = %v", err)
		}
		// The rollback must also restore the original link, which the update had
		// already DELETEd before re-linking.
		got, err := e.store.Get(e.ctxA, p.ID)
		if err != nil {
			t.Fatalf("get: %v", err)
		}
		if len(got.Categories) != 1 || got.Categories[0].ID != e.catA {
			t.Fatalf("categories = %v; the failed PATCH lost the original link", got.Categories)
		}
	})

	t.Run("ISO-T04 a partial list rolls the whole thing back", func(t *testing.T) {
		before := e.countProducts(t, e.seed.A.ID)
		_, err := e.store.Create(e.ctxA, CreateInput{
			Name: "Half", SKU: "SMUG-3", Price: "1", Status: StatusDraft,
			CategoryIDs: []uuid.UUID{e.catA, e.catB}, // one valid, one foreign
		})
		var invalid *ErrInvalidCategory
		if !errors.As(err, &invalid) {
			t.Fatalf("err = %v, want *ErrInvalidCategory", err)
		}
		if len(invalid.IDs) != 1 || invalid.IDs[0] != e.catB {
			t.Errorf("IDs = %v, want only the foreign id", invalid.IDs)
		}
		if after := e.countProducts(t, e.seed.A.ID); after != before {
			t.Fatal("no partial linking is allowed; the product was created anyway")
		}
	})

	// Defence in depth: even with the application chokepoint bypassed entirely
	// and RLS out of the picture, the composite FK must make the row
	// unrepresentable. Run as the SUPERUSER so RLS cannot be credited.
	t.Run("ISO-T04 the composite FK rejects it even as superuser", func(t *testing.T) {
		p := e.mustCreate(t, e.ctxA, CreateInput{Name: "FK", SKU: "FK-1", Price: "1"})

		_, err := e.d.AdminPool.Exec(context.Background(), `
			insert into product_categories (product_id, category_id, organization_id)
			values ($1, $2, $3)`, p.ID, e.catB, e.seed.A.ID)
		if err == nil {
			t.Fatal("a superuser linked an org A product to an org B category; product_categories_category_same_org_fkey is missing")
		}
		if pgErr, ok := db.PgError(err); !ok || pgErr.Code != "23503" {
			t.Fatalf("want a foreign-key violation (23503), got %v", err)
		}

		// The mirror case: claiming org B while pointing at an org A product.
		_, err = e.d.AdminPool.Exec(context.Background(), `
			insert into product_categories (product_id, category_id, organization_id)
			values ($1, $2, $3)`, p.ID, e.catB, e.seed.B.ID)
		if err == nil {
			t.Fatal("a superuser linked an org A product under org B; product_categories_product_same_org_fkey is missing")
		}
		if pgErr, ok := db.PgError(err); !ok || pgErr.Code != "23503" {
			t.Fatalf("want 23503, got %v", err)
		}
	})
}

// ---------------------------------------------------------------------------
// PRD-T04..T07 — search, filters, sort, pagination
// ---------------------------------------------------------------------------

// searchFixture seeds a small, hand-designed catalogue whose every row exists
// to make one predicate observable.
func (e *env) searchFixture(t *testing.T) map[string]Product {
	t.Helper()
	rows := []CreateInput{
		{Name: "Blue Cotton T-Shirt", SKU: "TSHIRT-BLU-M", Price: "19.99", Status: StatusActive,
			Tags: []string{"summer", "cotton"}, CategoryIDs: []uuid.UUID{e.catA},
			Description: ptr("<p>Soft breathable cotton for warm mornings.</p>")},
		{Name: "Red Cotton T-Shirt", SKU: "TSHIRT-RED-L", Price: "21.50", Status: StatusActive,
			Tags: []string{"summer"}, CategoryIDs: []uuid.UUID{e.catA}},
		{Name: "Leather Boots", SKU: "BOOT-BRN-42", Price: "129.00", Status: StatusDraft,
			Tags: []string{"winter"}, CategoryIDs: []uuid.UUID{e.catA2},
			Description: ptr("<p>Hand stitched leather, waterproofed.</p>")},
		{Name: "Wool Scarf", SKU: "SCARF-GRY", Price: "35.00", Status: StatusArchived,
			Tags: []string{"winter", "wool"}},
		{Name: "Canvas Tote", SKU: "TOTE-NAT", Price: "9.99", Status: StatusActive,
			Tags: []string{"cotton"}},
	}
	out := map[string]Product{}
	for _, in := range rows {
		p := e.mustCreate(t, e.ctxA, in)
		out[p.SKU] = p
	}
	return out
}

func TestProductStore_Search(t *testing.T) {
	e := newEnv(t)
	e.searchFixture(t)
	// Org B gets its own catalogue so every assertion below also proves the
	// result set is tenant-scoped.
	e.mustCreate(t, e.ctxB, CreateInput{Name: "Blue Cotton T-Shirt", SKU: "TSHIRT-BLU-M", Price: "19.99", Status: StatusActive})

	tests := []struct {
		name  string
		query string
		want  []string // expected SKUs, unordered unless the case is a sort case
		total int
	}{
		// PRD-T04
		{"an empty query returns everything in the tenant", "", []string{
			"TSHIRT-BLU-M", "TSHIRT-RED-L", "BOOT-BRN-42", "SCARF-GRY", "TOTE-NAT"}, 5},
		{"a name term", "q=boots", []string{"BOOT-BRN-42"}, 1},
		// Tags are deliberately NOT part of the text index: "Canvas Tote" carries
		// the cotton TAG but does not match the cotton QUERY.
		{"a name term matches several", "q=cotton", []string{"TSHIRT-BLU-M", "TSHIRT-RED-L"}, 2},
		{"a description term is stemmed", "q=waterproof", []string{"BOOT-BRN-42"}, 1},
		{"a description term in the plural finds the singular", "q=mornings", []string{"TSHIRT-BLU-M"}, 1},
		{"an exact SKU", "q=SCARF-GRY", []string{"SCARF-GRY"}, 1},
		{"a SKU partial", "q=TSHI", []string{"TSHIRT-BLU-M", "TSHIRT-RED-L"}, 2},
		{"a SKU partial is case insensitive", "q=tshi", []string{"TSHIRT-BLU-M", "TSHIRT-RED-L"}, 2},
		{"a query that matches nothing", "q=zzzznothing", nil, 0},

		// PRD-T05
		{"status filter", "status=active", []string{"TSHIRT-BLU-M", "TSHIRT-RED-L", "TOTE-NAT"}, 3},
		{"archived is included by default", "", []string{
			"TSHIRT-BLU-M", "TSHIRT-RED-L", "BOOT-BRN-42", "SCARF-GRY", "TOTE-NAT"}, 5},
		{"archived only", "status=archived", []string{"SCARF-GRY"}, 1},
		{"price floor", "price_min=30", []string{"BOOT-BRN-42", "SCARF-GRY"}, 2},
		{"price ceiling", "price_max=20", []string{"TSHIRT-BLU-M", "TOTE-NAT"}, 2},
		{"price band", "price_min=10&price_max=40", []string{"TSHIRT-BLU-M", "TSHIRT-RED-L", "SCARF-GRY"}, 3},
		{"price bounds are inclusive", "price_min=19.99&price_max=19.99", []string{"TSHIRT-BLU-M"}, 1},
		{"one tag", "tags=winter", []string{"BOOT-BRN-42", "SCARF-GRY"}, 2},
		{"several tags match any, not all", "tags=wool,cotton", []string{
			"TSHIRT-BLU-M", "SCARF-GRY", "TOTE-NAT"}, 3},
		{"a tag nobody has", "tags=neon", nil, 0},

		// combinations
		{"query plus status", "q=cotton&status=active", []string{"TSHIRT-BLU-M", "TSHIRT-RED-L"}, 2},
		{"query plus status that excludes the match", "q=boots&status=active", nil, 0},
		{"status plus price plus tag", "status=active&price_min=15&tags=summer", []string{
			"TSHIRT-BLU-M", "TSHIRT-RED-L"}, 2},
		{"filters that intersect to nothing", "status=archived&price_max=1", nil, 0},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			items, meta, err := e.store.List(e.ctxA, listQuery(t, tt.query))
			if err != nil {
				t.Fatalf("list: %v", err)
			}
			if meta.Total != tt.total {
				t.Errorf("meta.total = %d, want %d (got %v)", meta.Total, tt.total, skusOf(items))
			}
			got := map[string]bool{}
			for _, p := range items {
				got[p.SKU] = true
			}
			if len(items) != len(tt.want) {
				t.Fatalf("items = %v, want %v", skusOf(items), tt.want)
			}
			for _, sku := range tt.want {
				if !got[sku] {
					t.Errorf("missing %s (got %v)", sku, skusOf(items))
				}
			}
		})
	}

	// PRD-T05 — the category filter needs its own case because it crosses the
	// join table, which has its own RLS policy.
	t.Run("category filter", func(t *testing.T) {
		items, meta, err := e.store.List(e.ctxA, listQuery(t, "category_id="+e.catA.String()))
		if err != nil {
			t.Fatalf("list: %v", err)
		}
		if meta.Total != 2 || len(items) != 2 {
			t.Fatalf("items = %v total = %d, want the two t-shirts", skusOf(items), meta.Total)
		}
	})

	t.Run("filtering by another tenant's category returns nothing, not an error", func(t *testing.T) {
		items, meta, err := e.store.List(e.ctxA, listQuery(t, "category_id="+e.catB.String()))
		if err != nil {
			t.Fatalf("list: %v", err)
		}
		if len(items) != 0 || meta.Total != 0 {
			t.Fatalf("a foreign category id leaked %d rows", len(items))
		}
	})

	// PRD-T06
	t.Run("sort", func(t *testing.T) {
		sorts := []struct {
			query string
			want  []string
		}{
			// Blue, Canvas, Leather, Red, Wool.
			{"sort=name", []string{"TSHIRT-BLU-M", "TOTE-NAT", "BOOT-BRN-42", "TSHIRT-RED-L", "SCARF-GRY"}},
			{"sort=-name", []string{"SCARF-GRY", "TSHIRT-RED-L", "BOOT-BRN-42", "TOTE-NAT", "TSHIRT-BLU-M"}},
			{"sort=price", []string{"TOTE-NAT", "TSHIRT-BLU-M", "TSHIRT-RED-L", "SCARF-GRY", "BOOT-BRN-42"}},
			{"sort=-price", []string{"BOOT-BRN-42", "SCARF-GRY", "TSHIRT-RED-L", "TSHIRT-BLU-M", "TOTE-NAT"}},
			// The fixture is created in order, so created_at ascending is
			// insertion order.
			{"sort=created_at", []string{"TSHIRT-BLU-M", "TSHIRT-RED-L", "BOOT-BRN-42", "SCARF-GRY", "TOTE-NAT"}},
			{"sort=-created_at", []string{"TOTE-NAT", "SCARF-GRY", "BOOT-BRN-42", "TSHIRT-RED-L", "TSHIRT-BLU-M"}},
		}
		for _, s := range sorts {
			t.Run(s.query, func(t *testing.T) {
				items, _, err := e.store.List(e.ctxA, listQuery(t, s.query))
				if err != nil {
					t.Fatalf("list: %v", err)
				}
				got := skusOf(items)
				if strings.Join(got, ",") != strings.Join(s.want, ",") {
					t.Fatalf("order = %v, want %v", got, s.want)
				}
			})
		}
	})

	// A sort with no q defaults to -updated_at, so the most recently touched
	// product leads.
	t.Run("the default order is most-recently-updated first", func(t *testing.T) {
		items, _, err := e.store.List(e.ctxA, listQuery(t, ""))
		if err != nil {
			t.Fatalf("list: %v", err)
		}
		for i := 1; i < len(items); i++ {
			if items[i-1].UpdatedAt < items[i].UpdatedAt {
				t.Fatalf("order is not descending by updated_at: %v", skusOf(items))
			}
		}
	})

	// PRD-T04 — a search with no explicit sort ranks by relevance, and an exact
	// name hit must outrank a description-only hit.
	t.Run("a search defaults to relevance order", func(t *testing.T) {
		q := listQuery(t, "q=cotton")
		if q.SortKey != "relevance" {
			t.Fatalf("sort key = %q, want relevance", q.SortKey)
		}
		items, _, err := e.store.List(e.ctxA, q)
		if err != nil {
			t.Fatalf("list: %v", err)
		}
		if len(items) == 0 {
			t.Fatal("no results")
		}
		// name and sku carry weight A, description weight B.
		if !strings.Contains(items[0].Name, "Cotton") {
			t.Errorf("first result %q does not have the term in its name; weighting is not applied", items[0].Name)
		}
	})

	// PRD-T07
	t.Run("pagination", func(t *testing.T) {
		cases := []struct {
			query     string
			wantItems int
			wantMeta  web.Meta
		}{
			{"limit=25", 5, web.Meta{Page: 1, Limit: 25, Total: 5, TotalPages: 1}},
			{"page=1&limit=50", 5, web.Meta{Page: 1, Limit: 50, Total: 5, TotalPages: 1}},
			// A page past the end is an empty array with accurate meta, never a
			// 404 and never a wrong total.
			{"page=4&limit=25", 0, web.Meta{Page: 4, Limit: 25, Total: 5, TotalPages: 1}},
			{"page=99&limit=100", 0, web.Meta{Page: 99, Limit: 100, Total: 5, TotalPages: 1}},
			{"q=zzzznothing", 0, web.Meta{Page: 1, Limit: 25, Total: 0, TotalPages: 1}},
		}
		for _, c := range cases {
			t.Run(c.query, func(t *testing.T) {
				items, meta, err := e.store.List(e.ctxA, listQuery(t, c.query))
				if err != nil {
					t.Fatalf("list: %v", err)
				}
				if len(items) != c.wantItems {
					t.Errorf("items = %d, want %d", len(items), c.wantItems)
				}
				if meta != c.wantMeta {
					t.Errorf("meta = %+v, want %+v", meta, c.wantMeta)
				}
				if items == nil {
					t.Error("data is nil; it must serialise as an empty array")
				}
			})
		}
	})
}

// PRD-T07 — the keyset/Redis path and the OFFSET path must produce byte-for-byte
// the same pages. If they disagree, a user clicking Next silently skips rows.
func TestProductStore_PagingIsConsistentWarmAndCold(t *testing.T) {
	e := newEnvRedis(t)
	ctx := context.Background()

	// 60 products with deliberately COLLIDING sort values: three price bands and
	// one shared name prefix. A keyset with no id tiebreaker skips and repeats
	// rows exactly here.
	const n = 60
	for i := 0; i < n; i++ {
		e.mustCreate(t, e.ctxA, CreateInput{
			Name:   fmt.Sprintf("Item %02d", i%5), // five distinct names, 12 rows each
			SKU:    fmt.Sprintf("PAGE-%03d", i),
			Price:  fmt.Sprintf("%d.00", 10+(i%3)), // three distinct prices
			Status: StatusActive,
		})
	}

	orders := []string{"sort=name", "sort=-name", "sort=price", "sort=-price", "sort=-updated_at"}

	for _, order := range orders {
		t.Run(order, func(t *testing.T) {
			// Cold: wipe Redis so every page takes the bounded OFFSET path.
			if err := e.rdb.FlushAll(ctx).Err(); err != nil {
				t.Fatalf("flush: %v", err)
			}
			cold := map[int][]string{}
			for page := 1; page <= 3; page++ {
				q := listQuery(t, fmt.Sprintf("%s&page=%d&limit=25", order, page))
				items, meta, err := e.store.List(e.ctxA, q)
				if err != nil {
					t.Fatalf("cold page %d: %v", page, err)
				}
				if meta.Total != n {
					t.Fatalf("cold page %d: total = %d, want %d", page, meta.Total, n)
				}
				cold[page] = skusOf(items)
			}

			// Warm: the sequential walk above left a cursor for every page, so
			// this second walk takes the keyset path.
			warm := map[int][]string{}
			for page := 1; page <= 3; page++ {
				q := listQuery(t, fmt.Sprintf("%s&page=%d&limit=25", order, page))
				items, meta, err := e.store.List(e.ctxA, q)
				if err != nil {
					t.Fatalf("warm page %d: %v", page, err)
				}
				if meta.Total != n {
					t.Fatalf("warm page %d: total = %d, want %d", page, meta.Total, n)
				}
				warm[page] = skusOf(items)
			}

			for page := 1; page <= 3; page++ {
				if strings.Join(cold[page], ",") != strings.Join(warm[page], ",") {
					t.Fatalf("page %d differs between the OFFSET and keyset paths:\ncold %v\nwarm %v",
						page, cold[page], warm[page])
				}
			}

			// Across all three pages every product appears exactly once.
			seen := map[string]int{}
			for page := 1; page <= 3; page++ {
				for _, sku := range warm[page] {
					seen[sku]++
				}
			}
			if len(seen) != n {
				t.Fatalf("paging covered %d distinct products, want %d", len(seen), n)
			}
			for sku, count := range seen {
				if count != 1 {
					t.Errorf("%s appeared %d times across pages", sku, count)
				}
			}
		})
	}

	t.Run("a cursor was actually written under the tenant-scoped key", func(t *testing.T) {
		keys, err := e.rdb.Keys(ctx, "prod:cur:"+e.seed.A.ID.String()+":*").Result()
		if err != nil {
			t.Fatalf("keys: %v", err)
		}
		if len(keys) == 0 {
			t.Fatal("no cursor keys; the warm path was never exercised")
		}
		// And nothing was ever written under org B's prefix.
		foreign, err := e.rdb.Keys(ctx, "prod:cur:"+e.seed.B.ID.String()+":*").Result()
		if err != nil {
			t.Fatalf("keys: %v", err)
		}
		if len(foreign) != 0 {
			t.Fatalf("org A's paging wrote %d keys under org B's prefix", len(foreign))
		}

		ttl, err := e.rdb.TTL(ctx, keys[0]).Result()
		if err != nil {
			t.Fatalf("ttl: %v", err)
		}
		if ttl <= 0 || ttl > cursorTTL {
			t.Errorf("ttl = %v, want (0, %v]", ttl, cursorTTL)
		}
	})

	// A stale or corrupt cursor must cost latency, never correctness.
	t.Run("a corrupt cursor falls back to the cold path", func(t *testing.T) {
		q := listQuery(t, "sort=name&page=2&limit=25")
		want, _, err := e.store.List(e.ctxA, q)
		if err != nil {
			t.Fatalf("baseline: %v", err)
		}

		key := "prod:cur:" + e.seed.A.ID.String() + ":" + filterKey(e.seed.A.ID, q)
		if err := e.rdb.HSet(ctx, key, "2", "garbage-with-no-separator").Err(); err != nil {
			t.Fatalf("poison: %v", err)
		}
		got, meta, err := e.store.List(e.ctxA, q)
		if err != nil {
			t.Fatalf("list with a poisoned cursor: %v", err)
		}
		if meta.Total != n {
			t.Errorf("total = %d, want %d", meta.Total, n)
		}
		if strings.Join(skusOf(got), ",") != strings.Join(skusOf(want), ",") {
			t.Fatalf("a corrupt cursor changed the result:\nwant %v\ngot  %v", skusOf(want), skusOf(got))
		}
	})

	// Redis being down must not fail a list request.
	t.Run("the store works with no Redis at all", func(t *testing.T) {
		bare := NewStore(e.d.Pool, nil)
		items, meta, err := bare.List(e.ctxA, listQuery(t, "sort=name&page=2&limit=25"))
		if err != nil {
			t.Fatalf("list without redis: %v", err)
		}
		if len(items) != 25 || meta.Total != n {
			t.Fatalf("items = %d total = %d", len(items), meta.Total)
		}
	})
}

// ---------------------------------------------------------------------------
// PRD-T08 — duplicate
// ---------------------------------------------------------------------------

func TestProductStore_Duplicate(t *testing.T) {
	e := newEnv(t)

	src := e.mustCreate(t, e.ctxA, CreateInput{
		Name: "Blue Cotton T-Shirt", SKU: "TSHIRT-BLU-M",
		Price: "19.99", CompareAtPrice: ptr("24.99"), Cost: ptr("7.50"),
		Status: StatusActive, Tags: []string{"summer", "cotton"},
		Description: ptr("<p>Soft tee</p>"),
		CategoryIDs: []uuid.UUID{e.catA, e.catA2},
	})

	var first, second Product

	t.Run("the copy is a draft with a -copy SKU and a (copy) name", func(t *testing.T) {
		var err error
		first, err = e.store.Duplicate(e.ctxA, src.ID)
		if err != nil {
			t.Fatalf("duplicate: %v", err)
		}
		if first.ID == src.ID {
			t.Fatal("duplicate returned the original")
		}
		if first.Status != StatusDraft {
			t.Errorf("status = %q, want draft — a copy is never live", first.Status)
		}
		if first.SKU != "TSHIRT-BLU-M-copy" {
			t.Errorf("sku = %q, want TSHIRT-BLU-M-copy", first.SKU)
		}
		if first.Name != "Blue Cotton T-Shirt (copy)" {
			t.Errorf("name = %q", first.Name)
		}
	})

	t.Run("every other field is copied", func(t *testing.T) {
		if first.Price != src.Price || first.Cost == nil || *first.Cost != *src.Cost {
			t.Errorf("money not copied: %+v", first)
		}
		if first.CompareAtPrice == nil || *first.CompareAtPrice != *src.CompareAtPrice {
			t.Errorf("compare_at_price not copied: %v", first.CompareAtPrice)
		}
		if first.Description == nil || *first.Description != *src.Description {
			t.Errorf("description not copied: %v", first.Description)
		}
		if len(first.Tags) != 2 {
			t.Errorf("tags = %v", first.Tags)
		}
	})

	t.Run("category links are copied", func(t *testing.T) {
		if len(first.Categories) != 2 {
			t.Fatalf("categories = %v, want both", first.Categories)
		}
		if n := e.countLinks(t, first.ID); n != 2 {
			t.Errorf("%d join rows, want 2", n)
		}
	})

	t.Run("a second duplicate does not collide", func(t *testing.T) {
		var err error
		second, err = e.store.Duplicate(e.ctxA, src.ID)
		if err != nil {
			t.Fatalf("duplicate: %v", err)
		}
		if second.SKU != "TSHIRT-BLU-M-copy-2" {
			t.Errorf("sku = %q, want TSHIRT-BLU-M-copy-2", second.SKU)
		}
	})

	t.Run("duplicating a duplicate keeps working", func(t *testing.T) {
		third, err := e.store.Duplicate(e.ctxA, first.ID)
		if err != nil {
			t.Fatalf("duplicate: %v", err)
		}
		if third.SKU == first.SKU || third.SKU == second.SKU || third.SKU == src.SKU {
			t.Errorf("sku %q collides", third.SKU)
		}
		if third.Status != StatusDraft {
			t.Errorf("status = %q", third.Status)
		}
	})

	t.Run("the copy is independent of the original", func(t *testing.T) {
		if _, err := e.store.Update(e.ctxA, src.ID, UpdateInput{
			Name: Optional[string]{Set: true, Value: "Renamed original"},
		}); err != nil {
			t.Fatalf("update: %v", err)
		}
		got, err := e.store.Get(e.ctxA, first.ID)
		if err != nil {
			t.Fatalf("get copy: %v", err)
		}
		if got.Name == "Renamed original" {
			t.Fatal("the copy tracked the original")
		}
	})

	t.Run("a long SKU truncates the base, never the suffix", func(t *testing.T) {
		long := strings.Repeat("A", MaxSKUChars)
		p := e.mustCreate(t, e.ctxA, CreateInput{Name: "Long", SKU: long, Price: "1"})
		copied, err := e.store.Duplicate(e.ctxA, p.ID)
		if err != nil {
			t.Fatalf("duplicate: %v", err)
		}
		if len(copied.SKU) > MaxSKUChars {
			t.Fatalf("sku is %d chars, over the %d limit: %q", len(copied.SKU), MaxSKUChars, copied.SKU)
		}
		if !strings.HasSuffix(copied.SKU, "-copy") {
			t.Fatalf("the suffix was truncated: %q", copied.SKU)
		}
	})

	t.Run("a long name truncates rather than violating the length check", func(t *testing.T) {
		p := e.mustCreate(t, e.ctxA, CreateInput{
			Name: strings.Repeat("N", MaxNameChars), SKU: "LONGNAME-1", Price: "1",
		})
		copied, err := e.store.Duplicate(e.ctxA, p.ID)
		if err != nil {
			t.Fatalf("duplicate: %v", err)
		}
		if len(copied.Name) > MaxNameChars {
			t.Fatalf("name is %d chars, over %d", len(copied.Name), MaxNameChars)
		}
	})

	t.Run("the copy gets its own created activity entry", func(t *testing.T) {
		entries, _, err := e.store.Activity(e.ctxA, first.ID, web.PageParams{Page: 1, Limit: 25})
		if err != nil {
			t.Fatalf("activity: %v", err)
		}
		if len(entries) == 0 || entries[len(entries)-1].Action != "created" {
			t.Fatalf("entries = %+v, want a created entry", entries)
		}
	})
}

// ---------------------------------------------------------------------------
// PRD-T09 — bulk
// ---------------------------------------------------------------------------

func TestProductStore_Bulk(t *testing.T) {
	e := newEnv(t)

	mk := func(t *testing.T, n int, prefix string) []uuid.UUID {
		t.Helper()
		out := make([]uuid.UUID, 0, n)
		for i := 0; i < n; i++ {
			p := e.mustCreate(t, e.ctxA, CreateInput{
				Name: fmt.Sprintf("%s %d", prefix, i), SKU: fmt.Sprintf("%s-%03d", prefix, i),
				Price: "5.00", Status: StatusActive,
			})
			out = append(out, p.ID)
		}
		return out
	}

	t.Run("set_status archives every id", func(t *testing.T) {
		ids := mk(t, 5, "BSTAT")
		archived := StatusArchived
		res, err := e.store.Bulk(e.ctxA, BulkInput{
			IDs: ids, Action: BulkSetStatus, Params: BulkParams{Status: &archived},
		})
		if err != nil {
			t.Fatalf("bulk: %v", err)
		}
		if res.Succeeded != 5 || res.Failed != 0 || len(res.Errors) != 0 {
			t.Fatalf("result = %+v, want 5/0", res)
		}
		for _, id := range ids {
			got, err := e.store.Get(e.ctxA, id)
			if err != nil {
				t.Fatalf("get: %v", err)
			}
			if got.Status != StatusArchived {
				t.Errorf("%s status = %q", id, got.Status)
			}
		}
	})

	t.Run("errors is an empty array, never null", func(t *testing.T) {
		ids := mk(t, 1, "BEMPTY")
		active := StatusActive
		res, err := e.store.Bulk(e.ctxA, BulkInput{
			IDs: ids, Action: BulkSetStatus, Params: BulkParams{Status: &active},
		})
		if err != nil {
			t.Fatalf("bulk: %v", err)
		}
		if res.Errors == nil {
			t.Fatal("errors is nil; it must serialise as []")
		}
	})

	t.Run("assign_category and remove_category", func(t *testing.T) {
		ids := mk(t, 3, "BCAT")
		res, err := e.store.Bulk(e.ctxA, BulkInput{
			IDs: ids, Action: BulkAssignCategory, Params: BulkParams{CategoryID: &e.catA},
		})
		if err != nil {
			t.Fatalf("assign: %v", err)
		}
		if res.Succeeded != 3 {
			t.Fatalf("assign result = %+v", res)
		}
		for _, id := range ids {
			if n := e.countLinks(t, id); n != 1 {
				t.Errorf("%s has %d links after assign", id, n)
			}
		}

		// Assigning the same category twice is idempotent, not an error.
		if res, err = e.store.Bulk(e.ctxA, BulkInput{
			IDs: ids, Action: BulkAssignCategory, Params: BulkParams{CategoryID: &e.catA},
		}); err != nil || res.Failed != 0 {
			t.Fatalf("re-assign: err %v result %+v", err, res)
		}

		res, err = e.store.Bulk(e.ctxA, BulkInput{
			IDs: ids, Action: BulkRemoveCategory, Params: BulkParams{CategoryID: &e.catA},
		})
		if err != nil {
			t.Fatalf("remove: %v", err)
		}
		if res.Succeeded != 3 {
			t.Fatalf("remove result = %+v", res)
		}
		for _, id := range ids {
			if n := e.countLinks(t, id); n != 0 {
				t.Errorf("%s has %d links after remove", id, n)
			}
			// PRD-T03 — removing a category is not deleting the product.
			if _, err := e.store.Get(e.ctxA, id); err != nil {
				t.Errorf("remove_category deleted the product: %v", err)
			}
		}
	})

	t.Run("delete removes every id", func(t *testing.T) {
		ids := mk(t, 4, "BDEL")
		res, err := e.store.Bulk(e.ctxA, BulkInput{IDs: ids, Action: BulkDelete})
		if err != nil {
			t.Fatalf("bulk: %v", err)
		}
		if res.Succeeded != 4 || res.Failed != 0 {
			t.Fatalf("result = %+v", res)
		}
		for _, id := range ids {
			if _, err := e.store.Get(e.ctxA, id); !errors.Is(err, pgx.ErrNoRows) {
				t.Errorf("%s survived: %v", id, err)
			}
		}
	})

	// The savepoint mechanic. Without it the first failure aborts the whole
	// transaction and every subsequent statement fails with 25P02 — which is
	// exactly how partial failures get silently swallowed.
	t.Run("a mid-batch failure does not poison the rest", func(t *testing.T) {
		good := mk(t, 4, "BMIX")
		foreign := e.mustCreate(t, e.ctxB, CreateInput{Name: "B", SKU: "BMIX-B", Price: "1"})
		absent := uuid.New()

		// Interleave so the failures are not all at the end.
		ids := []uuid.UUID{good[0], absent, good[1], foreign.ID, good[2], good[3]}
		archived := StatusArchived
		res, err := e.store.Bulk(e.ctxA, BulkInput{
			IDs: ids, Action: BulkSetStatus, Params: BulkParams{Status: &archived},
		})
		if err != nil {
			t.Fatalf("bulk returned a whole-request error instead of partial failures: %v", err)
		}
		if res.Succeeded != 4 || res.Failed != 2 {
			t.Fatalf("result = %+v, want 4 succeeded / 2 failed", res)
		}
		if len(res.Errors) != 2 {
			t.Fatalf("errors = %+v, want 2 entries", res.Errors)
		}

		// The cross-tenant id and the absent id must be byte-identical. At 500
		// ids per request, any difference is a tenant-membership oracle.
		byID := map[uuid.UUID]BulkItemError{}
		for _, e := range res.Errors {
			byID[e.ID] = e
		}
		fErr, okF := byID[foreign.ID]
		aErr, okA := byID[absent]
		if !okF || !okA {
			t.Fatalf("errors = %+v, want entries for both the foreign and the absent id", res.Errors)
		}
		if fErr.Code != string(web.CodeNotFound) || aErr.Code != string(web.CodeNotFound) {
			t.Fatalf("codes = %q / %q, want NOT_FOUND for both", fErr.Code, aErr.Code)
		}
		if fErr.Message != aErr.Message {
			t.Fatalf("messages differ (%q vs %q); bulk is a membership oracle", fErr.Message, aErr.Message)
		}

		// The four good ones really committed.
		for _, id := range good {
			got, err := e.store.Get(e.ctxA, id)
			if err != nil {
				t.Fatalf("get %s: %v", id, err)
			}
			if got.Status != StatusArchived {
				t.Errorf("%s status = %q; the savepoint isolation failed", id, got.Status)
			}
		}
		// And org B's product was not touched.
		gotB, err := e.store.Get(e.ctxB, foreign.ID)
		if err != nil {
			t.Fatalf("get B: %v", err)
		}
		if gotB.Status == StatusArchived {
			t.Fatal("a bulk request reached across tenants")
		}
	})

	t.Run("bulk delete reports cross-tenant ids as not found and deletes nothing", func(t *testing.T) {
		foreign := e.mustCreate(t, e.ctxB, CreateInput{Name: "B2", SKU: "BDEL-B", Price: "1"})
		res, err := e.store.Bulk(e.ctxA, BulkInput{IDs: []uuid.UUID{foreign.ID}, Action: BulkDelete})
		if err != nil {
			t.Fatalf("bulk: %v", err)
		}
		if res.Succeeded != 0 || res.Failed != 1 || res.Errors[0].Code != string(web.CodeNotFound) {
			t.Fatalf("result = %+v", res)
		}
		if _, err := e.store.Get(e.ctxB, foreign.ID); err != nil {
			t.Fatalf("org B's product was deleted: %v", err)
		}
	})

	// The category is resolved ONCE through the same RLS-scoped chokepoint, so a
	// foreign category fails the whole request rather than producing 500
	// identical per-item errors.
	t.Run("assign_category with another tenant's category fails the whole request", func(t *testing.T) {
		ids := mk(t, 3, "BFOR")
		_, err := e.store.Bulk(e.ctxA, BulkInput{
			IDs: ids, Action: BulkAssignCategory, Params: BulkParams{CategoryID: &e.catB},
		})
		if err == nil {
			t.Fatal("a cross-tenant bulk category assignment succeeded")
		}
		var api *web.APIError
		if !errors.As(err, &api) || api.Status != http.StatusUnprocessableEntity || api.Code != CodeInvalidCategory {
			t.Fatalf("err = %v, want 422 INVALID_CATEGORY", err)
		}
		for _, id := range ids {
			if n := e.countLinks(t, id); n != 0 {
				t.Errorf("%s was linked anyway", id)
			}
		}
	})

	t.Run("a bulk of exactly 500 ids runs", func(t *testing.T) {
		ids := make([]uuid.UUID, 0, MaxBulkIDs)
		// 20 real products; the rest are absent ids, which is enough to prove
		// the loop handles the full width without a whole-request abort.
		ids = append(ids, mk(t, 20, "B500")...)
		for len(ids) < MaxBulkIDs {
			ids = append(ids, uuid.New())
		}
		archived := StatusArchived
		res, err := e.store.Bulk(e.ctxA, BulkInput{
			IDs: ids, Action: BulkSetStatus, Params: BulkParams{Status: &archived},
		})
		if err != nil {
			t.Fatalf("bulk of 500: %v", err)
		}
		if res.Succeeded != 20 || res.Failed != MaxBulkIDs-20 {
			t.Fatalf("result = %d/%d, want 20/%d", res.Succeeded, res.Failed, MaxBulkIDs-20)
		}
		if len(res.Errors) != MaxBulkIDs-20 {
			t.Fatalf("errors = %d entries, want %d — every failure is reported per item",
				len(res.Errors), MaxBulkIDs-20)
		}
	})
}

// ---------------------------------------------------------------------------
// PRD-T10 — the activity log
// ---------------------------------------------------------------------------

func TestProductStore_Activity(t *testing.T) {
	e := newEnv(t)
	page := web.PageParams{Page: 1, Limit: 25}

	t.Run("create writes one attributed entry", func(t *testing.T) {
		p := e.mustCreate(t, e.ctxA, CreateInput{Name: "Logged", SKU: "LOG-1", Price: "10.00"})
		entries, meta, err := e.store.Activity(e.ctxA, p.ID, page)
		if err != nil {
			t.Fatalf("activity: %v", err)
		}
		if meta.Total != 1 || len(entries) != 1 {
			t.Fatalf("entries = %+v meta = %+v", entries, meta)
		}
		if entries[0].Action != "created" {
			t.Errorf("action = %q", entries[0].Action)
		}
		if entries[0].User == nil || entries[0].User.ID != e.seed.A.Admin.ID {
			t.Fatalf("user = %+v, want the acting admin", entries[0].User)
		}
		if entries[0].User.FullName == "" {
			t.Error("full_name is empty; the log is unreadable without attribution")
		}
	})

	t.Run("update records a field-level old to new diff", func(t *testing.T) {
		p := e.mustCreate(t, e.ctxA, CreateInput{
			Name: "Before", SKU: "LOG-2", Price: "17.99", Status: StatusDraft,
		})
		if _, err := e.store.Update(e.ctxA, p.ID, UpdateInput{
			Name:   Optional[string]{Set: true, Value: "After"},
			Price:  Optional[string]{Set: true, Value: "19.99"},
			Status: Optional[Status]{Set: true, Value: StatusActive},
		}); err != nil {
			t.Fatalf("update: %v", err)
		}

		entries, _, err := e.store.Activity(e.ctxA, p.ID, page)
		if err != nil {
			t.Fatalf("activity: %v", err)
		}
		if len(entries) != 2 {
			t.Fatalf("entries = %d, want created + updated", len(entries))
		}
		// Newest first.
		latest := entries[0]
		if latest.Action != "updated" {
			t.Fatalf("action = %q", latest.Action)
		}

		wants := map[string][2]string{
			"name":   {"Before", "After"},
			"price":  {"17.99", "19.99"}, // money stays a decimal STRING in the diff
			"status": {"draft", "active"},
		}
		for field, want := range wants {
			change, ok := latest.Diff[field]
			if !ok {
				t.Fatalf("diff is missing %q: %+v", field, latest.Diff)
			}
			if fmt.Sprint(change.Old) != want[0] || fmt.Sprint(change.New) != want[1] {
				t.Errorf("diff[%s] = %v -> %v, want %s -> %s", field, change.Old, change.New, want[0], want[1])
			}
		}
		// Only changed fields appear.
		if _, ok := latest.Diff["sku"]; ok {
			t.Errorf("an unchanged field appears in the diff: %+v", latest.Diff)
		}
	})

	t.Run("a no-op update writes no entry", func(t *testing.T) {
		p := e.mustCreate(t, e.ctxA, CreateInput{Name: "Static", SKU: "LOG-3", Price: "1.00"})
		if _, err := e.store.Update(e.ctxA, p.ID, UpdateInput{
			Name: Optional[string]{Set: true, Value: "Static"},
		}); err != nil {
			t.Fatalf("update: %v", err)
		}
		_, meta, err := e.store.Activity(e.ctxA, p.ID, page)
		if err != nil {
			t.Fatalf("activity: %v", err)
		}
		if meta.Total != 1 {
			t.Fatalf("total = %d, want only the created entry — a no-op save must not add noise", meta.Total)
		}
	})

	t.Run("the description diff records the sanitized value", func(t *testing.T) {
		p := e.mustCreate(t, e.ctxA, CreateInput{Name: "Desc", SKU: "LOG-4", Price: "1"})
		clean, _ := SanitizeDescription(`<p>ok</p><script>alert(1)</script>`)
		if _, err := e.store.Update(e.ctxA, p.ID, UpdateInput{
			Description: Optional[*string]{Set: true, Value: clean},
		}); err != nil {
			t.Fatalf("update: %v", err)
		}
		entries, _, err := e.store.Activity(e.ctxA, p.ID, page)
		if err != nil {
			t.Fatalf("activity: %v", err)
		}
		change, ok := entries[0].Diff["description"]
		if !ok {
			t.Fatalf("no description diff: %+v", entries[0].Diff)
		}
		if strings.Contains(strings.ToLower(fmt.Sprint(change.New)), "<script") {
			t.Fatalf("the activity log became a second XSS store: %v", change.New)
		}
	})

	t.Run("delete records name and sku so the log survives the row", func(t *testing.T) {
		p := e.mustCreate(t, e.ctxA, CreateInput{Name: "Gone", SKU: "LOG-5", Price: "1"})
		if err := e.store.Delete(e.ctxA, p.ID); err != nil {
			t.Fatalf("delete: %v", err)
		}
		// The product is gone, so Activity's visibility check now refuses — read
		// the surviving rows directly.
		var action string
		var diff map[string]FieldChange
		if err := e.d.AdminPool.QueryRow(context.Background(), `
			select action::text, diff from activity_logs
			 where entity_type = 'product' and entity_id = $1 and action = 'deleted'`,
			p.ID).Scan(&action, &diff); err != nil {
			t.Fatalf("the deleted entry did not survive: %v", err)
		}
		if fmt.Sprint(diff["name"].Old) != "Gone" || fmt.Sprint(diff["sku"].Old) != "LOG-5" {
			t.Errorf("diff = %+v, want the name and sku snapshot", diff)
		}
	})

	t.Run("bulk writes the same entries as the single path", func(t *testing.T) {
		p := e.mustCreate(t, e.ctxA, CreateInput{Name: "Bulked", SKU: "LOG-6", Price: "1"})
		archived := StatusArchived
		if _, err := e.store.Bulk(e.ctxA, BulkInput{
			IDs: []uuid.UUID{p.ID}, Action: BulkSetStatus, Params: BulkParams{Status: &archived},
		}); err != nil {
			t.Fatalf("bulk: %v", err)
		}
		entries, _, err := e.store.Activity(e.ctxA, p.ID, page)
		if err != nil {
			t.Fatalf("activity: %v", err)
		}
		if len(entries) != 2 || entries[0].Action != "archived" {
			t.Fatalf("entries = %+v, want an archived entry on top", entries)
		}
		if entries[0].User == nil || entries[0].User.ID != e.seed.A.Admin.ID {
			t.Errorf("bulk entries lost attribution: %+v", entries[0].User)
		}
	})

	t.Run("activity is paginated", func(t *testing.T) {
		p := e.mustCreate(t, e.ctxA, CreateInput{Name: "Busy", SKU: "LOG-7", Price: "1"})
		for i := 0; i < 30; i++ {
			if _, err := e.store.Update(e.ctxA, p.ID, UpdateInput{
				Name: Optional[string]{Set: true, Value: fmt.Sprintf("Busy %d", i)},
			}); err != nil {
				t.Fatalf("update %d: %v", i, err)
			}
		}
		entries, meta, err := e.store.Activity(e.ctxA, p.ID, web.PageParams{Page: 1, Limit: 25})
		if err != nil {
			t.Fatalf("activity: %v", err)
		}
		if meta.Total != 31 || len(entries) != 25 || meta.TotalPages != 2 {
			t.Fatalf("meta = %+v items = %d", meta, len(entries))
		}
		second, meta2, err := e.store.Activity(e.ctxA, p.ID, web.PageParams{Page: 2, Limit: 25})
		if err != nil {
			t.Fatalf("activity page 2: %v", err)
		}
		if len(second) != 6 || meta2.Total != 31 {
			t.Fatalf("page 2 = %d items meta %+v", len(second), meta2)
		}
	})

	// The visibility check runs FIRST. Without it, activity for a cross-tenant
	// id would be probeable even though RLS empties the result set.
	t.Run("activity for another tenant's product is not found", func(t *testing.T) {
		foreign := e.mustCreate(t, e.ctxB, CreateInput{Name: "B", SKU: "LOG-B", Price: "1"})
		_, _, err := e.store.Activity(e.ctxA, foreign.ID, page)
		wantNoRows(t, err, "Activity")
	})
}

// ---------------------------------------------------------------------------
// PRD-T11 — plan limits
// ---------------------------------------------------------------------------

func TestProductStore_PlanLimits(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()

	// Drop org A onto the Free plan, whose ceiling is 50 products.
	if _, err := e.d.AdminPool.Exec(ctx,
		`update subscriptions set plan = 'free' where organization_id = $1`, e.seed.A.ID); err != nil {
		t.Fatalf("downgrade: %v", err)
	}

	// Fill to exactly the limit with the admin pool; the store's own creates are
	// what we are measuring.
	if _, err := e.d.AdminPool.Exec(ctx, `
		insert into products (organization_id, name, sku, price, status)
		select $1, 'Filler ' || g, 'FILL-' || g, 1.00, 'active'
		  from generate_series(1, 50) g`, e.seed.A.ID); err != nil {
		t.Fatalf("fill: %v", err)
	}

	assert402 := func(t *testing.T, err error) {
		t.Helper()
		var api *web.APIError
		if !errors.As(err, &api) {
			t.Fatalf("err = %v, want a *web.APIError", err)
		}
		if api.Status != http.StatusPaymentRequired || api.Code != web.CodePlanLimit {
			t.Fatalf("status/code = %d/%s, want 402/PLAN_LIMIT_REACHED", api.Status, api.Code)
		}
		details, ok := api.Details.(web.PlanLimitDetails)
		if !ok {
			t.Fatalf("details = %#v, want PlanLimitDetails", api.Details)
		}
		if details.Resource != "products" || details.Plan != "free" ||
			details.Limit == nil || *details.Limit != 50 {
			t.Fatalf("details = %+v", details)
		}
	}

	t.Run("create past the limit is 402", func(t *testing.T) {
		_, err := e.store.Create(e.ctxA, CreateInput{
			Name: "One too many", SKU: "OVER-1", Price: "1", Status: StatusDraft,
		})
		assert402(t, err)
		// Nothing was written.
		if n := e.countProducts(t, e.seed.A.ID); n != 50 {
			t.Fatalf("products = %d, want 50", n)
		}
	})

	t.Run("duplicate is a create and is also 402", func(t *testing.T) {
		var existing uuid.UUID
		if err := e.d.AdminPool.QueryRow(ctx,
			`select id from products where organization_id = $1 limit 1`, e.seed.A.ID).Scan(&existing); err != nil {
			t.Fatalf("pick: %v", err)
		}
		_, err := e.store.Duplicate(e.ctxA, existing)
		assert402(t, err)
	})

	// The reason model.go overrides the usage query. Without it a tenant that
	// archived its way down would still be refused, and the bug only ever shows
	// up on a tenant sitting exactly at their limit.
	t.Run("archived products do not consume the quota", func(t *testing.T) {
		if _, err := e.d.AdminPool.Exec(ctx, `
			update products set status = 'archived'
			 where organization_id = $1 and sku in ('FILL-1','FILL-2','FILL-3')`, e.seed.A.ID); err != nil {
			t.Fatalf("archive: %v", err)
		}
		p, err := e.store.Create(e.ctxA, CreateInput{
			Name: "Room again", SKU: "ROOM-1", Price: "1", Status: StatusDraft,
		})
		if err != nil {
			t.Fatalf("archiving did not free quota: %v", err)
		}
		if p.ID == uuid.Nil {
			t.Fatal("no product returned")
		}
	})

	t.Run("the other tenant is unaffected", func(t *testing.T) {
		if _, err := e.store.Create(e.ctxB, CreateInput{
			Name: "B is fine", SKU: "B-FINE", Price: "1", Status: StatusDraft,
		}); err != nil {
			t.Fatalf("org A's limit blocked org B: %v", err)
		}
	})

	t.Run("update is never blocked by a plan limit", func(t *testing.T) {
		var existing uuid.UUID
		if err := e.d.AdminPool.QueryRow(ctx,
			`select id from products where organization_id = $1 and sku = 'FILL-10'`,
			e.seed.A.ID).Scan(&existing); err != nil {
			t.Fatalf("pick: %v", err)
		}
		if _, err := e.store.Update(e.ctxA, existing, UpdateInput{
			Name: Optional[string]{Set: true, Value: "Renamed at the limit"},
		}); err != nil {
			t.Fatalf("a tenant at their limit cannot edit their data: %v", err)
		}
	})
}

// ---------------------------------------------------------------------------
// Schema invariants the application depends on
// ---------------------------------------------------------------------------

func TestProductSchemaInvariants(t *testing.T) {
	d := testutil.NewDB(t)
	ctx := context.Background()

	t.Run("product_categories has a two-column primary key", func(t *testing.T) {
		var cols []string
		if err := d.AdminPool.QueryRow(ctx, `
			select array_agg(a.attname order by k.ord)
			  from pg_constraint c
			  join lateral unnest(c.conkey) with ordinality as k(attnum, ord) on true
			  join pg_attribute a on a.attrelid = c.conrelid and a.attnum = k.attnum
			 where c.conrelid = 'product_categories'::regclass and c.contype = 'p'`).Scan(&cols); err != nil {
			t.Fatalf("read primary key: %v", err)
		}
		if strings.Join(cols, ",") != "product_id,category_id" {
			t.Fatalf("primary key = %v, want [product_id category_id]", cols)
		}
	})

	t.Run("organization_id is a non-key column with its own RLS policy", func(t *testing.T) {
		var hasPolicy bool
		if err := d.AdminPool.QueryRow(ctx, `
			select exists(select 1 from pg_policies
			               where tablename = 'product_categories'
			                 and policyname = 'tenant_isolation')`).Scan(&hasPolicy); err != nil {
			t.Fatalf("read policies: %v", err)
		}
		if !hasPolicy {
			t.Fatal("product_categories has no tenant_isolation policy; the join table is unprotected")
		}
		var qual, withCheck *string
		if err := d.AdminPool.QueryRow(ctx, `
			select qual, with_check from pg_policies
			 where tablename = 'product_categories' and policyname = 'tenant_isolation'`).
			Scan(&qual, &withCheck); err != nil {
			t.Fatalf("read policy body: %v", err)
		}
		for name, clause := range map[string]*string{"USING": qual, "WITH CHECK": withCheck} {
			if clause == nil || !strings.Contains(*clause, "organization_id") {
				t.Errorf("%s clause does not key on organization_id: %v", name, clause)
			}
		}
	})

	t.Run("both foreign keys cascade on delete", func(t *testing.T) {
		rows, err := d.AdminPool.Query(ctx, `
			select conname, confdeltype from pg_constraint
			 where conrelid = 'product_categories'::regclass and contype = 'f'`)
		if err != nil {
			t.Fatalf("read fks: %v", err)
		}
		defer rows.Close()
		n := 0
		for rows.Next() {
			var name string
			var delType string
			if err := rows.Scan(&name, &delType); err != nil {
				t.Fatalf("scan: %v", err)
			}
			n++
			if delType != "c" {
				t.Errorf("%s is not ON DELETE CASCADE (confdeltype = %q)", name, delType)
			}
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("rows: %v", err)
		}
		// product_id, category_id, organization_id, plus the two composite
		// same-org constraints.
		if n < 4 {
			t.Errorf("found %d foreign keys, want at least 4", n)
		}
	})

	t.Run("the composite FK targets categories in (organization_id, id) order", func(t *testing.T) {
		var cols []string
		if err := d.AdminPool.QueryRow(ctx, `
			select array_agg(a.attname order by k.ord)
			  from pg_constraint c
			  join lateral unnest(c.conkey) with ordinality as k(attnum, ord) on true
			  join pg_attribute a on a.attrelid = c.conrelid and a.attnum = k.attnum
			 where c.conrelid = 'product_categories'::regclass
			   and c.conname = 'product_categories_category_same_org_fkey'`).Scan(&cols); err != nil {
			t.Fatalf("the composite FK is missing: %v", err)
		}
		if strings.Join(cols, ",") != "organization_id,category_id" {
			t.Fatalf("columns = %v, want [organization_id category_id]", cols)
		}

		// And the unique key it points at, in exactly that order.
		var target []string
		if err := d.AdminPool.QueryRow(ctx, `
			select array_agg(a.attname order by k.ord)
			  from pg_constraint c
			  join lateral unnest(c.conkey) with ordinality as k(attnum, ord) on true
			  join pg_attribute a on a.attrelid = c.conrelid and a.attnum = k.attnum
			 where c.conrelid = 'categories'::regclass and c.conname = 'categories_org_id_key'`).
			Scan(&target); err != nil {
			t.Fatalf("categories_org_id_key is missing: %v", err)
		}
		if strings.Join(target, ",") != "organization_id,id" {
			t.Fatalf("categories_org_id_key = %v, want [organization_id id]", target)
		}
	})

	t.Run("products enforces per-tenant case-insensitive SKU uniqueness", func(t *testing.T) {
		var typeName string
		if err := d.AdminPool.QueryRow(ctx, `
			select t.typname from pg_attribute a
			  join pg_type t on t.oid = a.atttypid
			 where a.attrelid = 'products'::regclass and a.attname = 'sku'`).Scan(&typeName); err != nil {
			t.Fatalf("read sku type: %v", err)
		}
		if typeName != "citext" {
			t.Fatalf("sku is %q, want citext — uniqueness would be case-sensitive", typeName)
		}
	})

	t.Run("money columns are numeric, never float", func(t *testing.T) {
		for _, col := range []string{"price", "compare_at_price", "cost"} {
			var typeName string
			var scale int
			if err := d.AdminPool.QueryRow(ctx, `
				select data_type, coalesce(numeric_scale, -1)
				  from information_schema.columns
				 where table_name = 'products' and column_name = $1`, col).Scan(&typeName, &scale); err != nil {
				t.Fatalf("%s: %v", col, err)
			}
			if typeName != "numeric" || scale != 2 {
				t.Errorf("%s is %s(scale %d), want numeric with scale 2", col, typeName, scale)
			}
		}
	})
}
