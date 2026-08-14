package brand

import (
	"context"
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

// store_test.go covers BRA-T01, BRA-T04, BRA-T05, BRA-T06 and BRA-T08 against a
// real Postgres started by testcontainers, exercised through the app_rw role so
// every statement runs under real RLS.
//
// Cross-tenant assertions are verified AS SUPERUSER (d.AdminPool), so RLS can
// never be credited for a check the store never made: a store method that
// silently touched nothing would otherwise be indistinguishable from one that
// refused.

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

	// The shared fixture seeds one brand per org (wave-3 obligation) so the
	// ISO-T06 probe is not vacuous. These tests assert on exact counts, so start
	// from empty — and the seeded PRODUCT stays, unbranded, which is exactly the
	// state a fresh 0010 leaves every pre-existing row in.
	if _, err := d.AdminPool.Exec(ctx, `delete from brands`); err != nil {
		t.Fatalf("clear brands: %v", err)
	}

	return &env{
		d:     d,
		seed:  seed,
		store: NewStore(d.Pool),
		ctxA:  db.WithOrg(ctx, seed.A.ID, seed.A.Admin.ID),
		ctxB:  db.WithOrg(ctx, seed.B.ID, seed.B.Admin.ID),
	}
}

func (e *env) mustCreate(t *testing.T, ctx context.Context, name string) *Brand {
	t.Helper()
	b, err := e.store.Create(ctx, CreateInput{Name: name})
	if err != nil {
		t.Fatalf("create %q: %v", name, err)
	}
	return b
}

// attach creates n products in org carrying brandID, bypassing RLS. status is
// explicit because product_count must include archived rows.
func (e *env) attach(t *testing.T, org uuid.UUID, brandID uuid.UUID, status string, n int) []uuid.UUID {
	t.Helper()
	out := make([]uuid.UUID, 0, n)
	for i := 0; i < n; i++ {
		var id uuid.UUID
		sku := fmt.Sprintf("SKU-%s-%d", uuid.NewString()[:8], i)
		if err := e.d.AdminPool.QueryRow(context.Background(), `
			insert into products (organization_id, name, sku, price, status, brand_id)
			values ($1, $2, $3, 9.99, $4::product_status, $5) returning id`,
			org, "Fixture "+sku, sku, status, brandID).Scan(&id); err != nil {
			t.Fatalf("attach product: %v", err)
		}
		out = append(out, id)
	}
	return out
}

// brandExists asks AS SUPERUSER whether the row is still there, so a cross-tenant
// refusal is proved rather than assumed.
func (e *env) brandExists(t *testing.T, id uuid.UUID) bool {
	t.Helper()
	var n int
	if err := e.d.AdminPool.QueryRow(context.Background(),
		`select count(*) from brands where id = $1`, id).Scan(&n); err != nil {
		t.Fatalf("probe brand: %v", err)
	}
	return n == 1
}

func (e *env) nameOf(t *testing.T, id uuid.UUID) string {
	t.Helper()
	var name string
	if err := e.d.AdminPool.QueryRow(context.Background(),
		`select name::text from brands where id = $1`, id).Scan(&name); err != nil {
		t.Fatalf("read name: %v", err)
	}
	return name
}

func (e *env) activityRows(t *testing.T, org, entity uuid.UUID) []string {
	t.Helper()
	rows, err := e.d.AdminPool.Query(context.Background(), `
		select action::text from activity_logs
		 where organization_id = $1 and entity_type = 'brand' and entity_id = $2
		 order by created_at, action`, org, entity)
	if err != nil {
		t.Fatalf("read activity: %v", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var a string
		if err := rows.Scan(&a); err != nil {
			t.Fatalf("scan activity: %v", err)
		}
		out = append(out, a)
	}
	return out
}

func apiErr(t *testing.T, err error) *web.APIError {
	t.Helper()
	var e *web.APIError
	if !errors.As(err, &e) {
		t.Fatalf("want *web.APIError, got %v", err)
	}
	return e
}

// ---------------------------------------------------------------------------
// BRA-T01 — CRUD, slugs, per-tenant case-insensitive name uniqueness
// ---------------------------------------------------------------------------

func TestBRA_T01_CRUDHappyPath(t *testing.T) {
	e := newEnv(t)
	site := "https://acme.test/about"

	created, err := e.store.Create(e.ctxA, CreateInput{Name: "Acme Apparel", WebsiteURL: &site})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if created.Slug != "acme-apparel" {
		t.Fatalf("slug = %q, want acme-apparel", created.Slug)
	}
	if created.ProductCount != 0 {
		t.Fatalf("product_count on create = %d, want 0", created.ProductCount)
	}

	got, err := e.store.Get(e.ctxA, created.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Name != "Acme Apparel" || got.WebsiteURL == nil || *got.WebsiteURL != site {
		t.Fatalf("get returned %+v", got.Brand)
	}

	list, err := e.store.List(e.ctxA, ListOptions{Sort: defaultSort})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(list) != 1 || list[0].ID != created.ID {
		t.Fatalf("list = %+v, want exactly the created brand", list)
	}

	// Renaming does NOT re-slug.
	newName := "Acme Group"
	updated, err := e.store.Update(e.ctxA, created.ID, UpdateInput{
		Name: Optional[string]{Set: true, Value: &newName}})
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	if updated.Name != newName {
		t.Fatalf("name = %q, want %q", updated.Name, newName)
	}
	if updated.Slug != created.Slug {
		t.Fatalf("slug changed on rename: %q -> %q", created.Slug, updated.Slug)
	}

	if actions := e.activityRows(t, e.seed.A.ID, created.ID); len(actions) != 2 {
		t.Fatalf("activity = %v, want created + updated", actions)
	}
}

func TestBRA_T01_NameUniquenessIsCaseInsensitiveWithinTheTenant(t *testing.T) {
	e := newEnv(t)
	e.mustCreate(t, e.ctxA, "Nike")

	_, err := e.store.Create(e.ctxA, CreateInput{Name: "nike"})
	if !errors.Is(err, ErrDuplicateName) {
		t.Fatalf("create nike: %v, want ErrDuplicateName", err)
	}
	got := apiErr(t, err)
	if got.Status != http.StatusConflict {
		t.Fatalf("status = %d, want 409", got.Status)
	}
	// details is an ARRAY of field issues for a uniqueness 409, and it names the
	// field the user typed.
	issues, ok := got.Details.([]web.FieldIssue)
	if !ok || len(issues) != 1 || issues[0].Field != "name" || issues[0].Issue != "already_exists" {
		t.Fatalf("details = %#v, want [{name already_exists}]", got.Details)
	}

	// A rename onto an existing name is the same 409.
	other := e.mustCreate(t, e.ctxA, "Adidas")
	clash := "NIKE"
	if _, err := e.store.Update(e.ctxA, other.ID, UpdateInput{
		Name: Optional[string]{Set: true, Value: &clash}}); !errors.Is(err, ErrDuplicateName) {
		t.Fatalf("rename onto NIKE: %v, want ErrDuplicateName", err)
	}
}

// Two different names that fold to the same slug must both succeed: the loop
// suffixes, the constraint arbitrates.
func TestSlugCollisionGetsASuffix(t *testing.T) {
	e := newEnv(t)
	first := e.mustCreate(t, e.ctxA, "Men's")
	second := e.mustCreate(t, e.ctxA, "Men s")
	if first.Slug != "men-s" {
		t.Fatalf("first slug = %q, want men-s", first.Slug)
	}
	if second.Slug != "men-s-2" {
		t.Fatalf("second slug = %q, want men-s-2", second.Slug)
	}
}

func TestEmptyFoldGetsABrandPrefixedSlug(t *testing.T) {
	e := newEnv(t)
	b := e.mustCreate(t, e.ctxA, "🎧🎧")
	if !strings.HasPrefix(b.Slug, "brand-") || len(b.Slug) != len("brand-")+8 {
		t.Fatalf("slug = %q, want brand-<8 hex>", b.Slug)
	}
}

// ---------------------------------------------------------------------------
// BRA-T04 — product counts
// ---------------------------------------------------------------------------

func TestBRA_T04_ProductCountsAreAccurate(t *testing.T) {
	e := newEnv(t)
	acme := e.mustCreate(t, e.ctxA, "Acme")
	empty := e.mustCreate(t, e.ctxA, "Zenith")

	// Two active, one archived: count(*) includes every status, so the badge and
	// the delete guard can never disagree.
	ids := e.attach(t, e.seed.A.ID, acme.ID, "active", 2)
	e.attach(t, e.seed.A.ID, acme.ID, "archived", 1)

	list, err := e.store.List(e.ctxA, ListOptions{Sort: defaultSort})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	counts := map[uuid.UUID]int{}
	for _, b := range list {
		counts[b.ID] = b.ProductCount
	}
	if counts[acme.ID] != 3 {
		t.Fatalf("acme count = %d, want 3 (archived included)", counts[acme.ID])
	}
	// A brand with no products must appear with 0, not be dropped by the join.
	if _, present := counts[empty.ID]; !present || counts[empty.ID] != 0 {
		t.Fatalf("brand with no products = %v, want present with 0", counts[empty.ID])
	}

	// A bulk change is reflected without any invalidation step: the count is read,
	// never stored.
	if _, err := e.d.AdminPool.Exec(context.Background(),
		`update products set brand_id = null where id = any($1)`, ids); err != nil {
		t.Fatalf("bulk detach: %v", err)
	}
	got, err := e.store.Get(e.ctxA, acme.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.ProductCount != 1 {
		t.Fatalf("count after bulk change = %d, want 1", got.ProductCount)
	}

	// An UPDATE must return the real count, never 0.
	desc := "Now with a description"
	updated, err := e.store.Update(e.ctxA, acme.ID, UpdateInput{
		Description: Optional[string]{Set: true, Value: &desc}})
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	if updated.ProductCount != 1 {
		t.Fatalf("count on update response = %d, want 1", updated.ProductCount)
	}

	// Another tenant's products never count toward this tenant's brand.
	e.attach(t, e.seed.B.ID, mustSeedBrand(t, e, e.seed.B.ID, "Acme B"), "active", 4)
	got, err = e.store.Get(e.ctxA, acme.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.ProductCount != 1 {
		t.Fatalf("count after org B activity = %d, want 1", got.ProductCount)
	}
}

// mustSeedBrand inserts a brand for org directly, bypassing RLS.
func mustSeedBrand(t *testing.T, e *env, org uuid.UUID, name string) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	if err := e.d.AdminPool.QueryRow(context.Background(), `
		insert into brands (organization_id, name, slug) values ($1, $2, $3) returning id`,
		org, name, Slugify(name)).Scan(&id); err != nil {
		t.Fatalf("seed brand %q: %v", name, err)
	}
	return id
}

// ---------------------------------------------------------------------------
// BRA-T05 / BRA-T06 — delete
// ---------------------------------------------------------------------------

func TestBRA_T05_DeleteUnusedBrand(t *testing.T) {
	e := newEnv(t)
	b := e.mustCreate(t, e.ctxA, "Unused")

	if err := e.store.Delete(e.ctxA, b.ID, DeleteStrategy{}); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if e.brandExists(t, b.ID) {
		t.Fatal("brand row still present after delete")
	}
	if actions := e.activityRows(t, e.seed.A.ID, b.ID); len(actions) != 2 {
		t.Fatalf("activity = %v, want created + deleted", actions)
	}
	// A second delete is a 404, not a 500.
	if err := e.store.Delete(e.ctxA, b.ID, DeleteStrategy{}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second delete: %v, want ErrNotFound", err)
	}
}

func TestBRA_T06_DeleteInUseConflictsThenDetaches(t *testing.T) {
	e := newEnv(t)
	b := e.mustCreate(t, e.ctxA, "Acme")
	ids := e.attach(t, e.seed.A.ID, b.ID, "active", 3)

	err := e.store.Delete(e.ctxA, b.ID, DeleteStrategy{})
	got := apiErr(t, err)
	if got.Status != http.StatusConflict {
		t.Fatalf("status = %d, want 409", got.Status)
	}
	// details is an OBJECT here, and it carries the count and the single option.
	details, ok := got.Details.(HasProductsDetails)
	if !ok {
		t.Fatalf("details = %#v, want HasProductsDetails", got.Details)
	}
	if details.Issue != "in_use" || details.ProductCount != 3 ||
		len(details.Options) != 1 || details.Options[0] != "detach" {
		t.Fatalf("details = %+v, want {in_use 3 [detach]}", details)
	}
	if !e.brandExists(t, b.ID) {
		t.Fatal("a refused delete must leave the brand in place")
	}

	// Snapshot every other field so the detach can be proved surgical.
	type snap struct {
		name, sku, price, status string
	}
	before := map[uuid.UUID]snap{}
	for _, id := range ids {
		var s snap
		if err := e.d.AdminPool.QueryRow(context.Background(),
			`select name, sku, price::text, status::text from products where id = $1`, id).
			Scan(&s.name, &s.sku, &s.price, &s.status); err != nil {
			t.Fatalf("snapshot: %v", err)
		}
		before[id] = s
	}

	if err := e.store.Delete(e.ctxA, b.ID, DeleteStrategy{Detach: true}); err != nil {
		t.Fatalf("detach delete: %v", err)
	}
	if e.brandExists(t, b.ID) {
		t.Fatal("brand row still present after detach delete")
	}
	for _, id := range ids {
		var (
			brandID *uuid.UUID
			org     uuid.UUID
			s       snap
		)
		if err := e.d.AdminPool.QueryRow(context.Background(), `
			select brand_id, organization_id, name, sku, price::text, status::text
			  from products where id = $1`, id).
			Scan(&brandID, &org, &s.name, &s.sku, &s.price, &s.status); err != nil {
			t.Fatalf("read product: %v", err)
		}
		if brandID != nil {
			t.Fatalf("product %s still carries brand_id %s", id, *brandID)
		}
		if org != e.seed.A.ID {
			t.Fatalf("organization_id changed to %s", org)
		}
		if s != before[id] {
			t.Fatalf("detach altered another field: %+v -> %+v", before[id], s)
		}
	}
}

// ---------------------------------------------------------------------------
// BRA-T08 — the 1,000-brand ceiling
// ---------------------------------------------------------------------------

func TestBRA_T08_CeilingIs422NotAPlanLimit(t *testing.T) {
	e := newEnv(t)

	// Fill to the ceiling directly: the store check counts rows, not creates.
	if _, err := e.d.AdminPool.Exec(context.Background(), `
		insert into brands (organization_id, name, slug)
		select $1, 'Brand ' || g, 'brand-' || g from generate_series(1, $2) g`,
		e.seed.A.ID, MaxBrandsPerOrg); err != nil {
		t.Fatalf("fill to ceiling: %v", err)
	}

	_, err := e.store.Create(e.ctxA, CreateInput{Name: "One Too Many"})
	got := apiErr(t, err)
	if got.Status != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422", got.Status)
	}
	if got.Code != CodeLimitExceeded {
		t.Fatalf("code = %q, want LIMIT_EXCEEDED", got.Code)
	}
	if got.Code == web.CodePlanLimit || got.Status == http.StatusPaymentRequired {
		t.Fatal("the ceiling must never present as a plan limit")
	}
	details, ok := got.Details.(LimitDetails)
	if !ok || details.Resource != "brands" || details.Limit != MaxBrandsPerOrg {
		t.Fatalf("details = %#v, want {brands 1000}", got.Details)
	}
	// Nothing was written.
	var n int
	if err := e.d.AdminPool.QueryRow(context.Background(),
		`select count(*) from brands where organization_id = $1`, e.seed.A.ID).Scan(&n); err != nil {
		t.Fatalf("count: %v", err)
	}
	if n != MaxBrandsPerOrg {
		t.Fatalf("brand count = %d, want %d", n, MaxBrandsPerOrg)
	}

	// The ceiling is PER TENANT: org B is unaffected by org A being full.
	if _, err := e.store.Create(e.ctxB, CreateInput{Name: "One Too Many"}); err != nil {
		t.Fatalf("org B create: %v", err)
	}
}

// ---------------------------------------------------------------------------
// List: search and sort happen in SQL
// ---------------------------------------------------------------------------

func TestListSearchAndSort(t *testing.T) {
	e := newEnv(t)
	acme := e.mustCreate(t, e.ctxA, "Acme")
	beta := e.mustCreate(t, e.ctxA, "Beta Works")
	e.mustCreate(t, e.ctxA, "Zenith")
	e.attach(t, e.seed.A.ID, beta.ID, "active", 2)
	e.attach(t, e.seed.A.ID, acme.ID, "active", 1)

	t.Run("unanchored case-insensitive search", func(t *testing.T) {
		got, err := e.store.List(e.ctxA, ListOptions{Search: "et", Sort: defaultSort})
		if err != nil {
			t.Fatalf("list: %v", err)
		}
		if len(got) != 1 || got[0].ID != beta.ID {
			t.Fatalf("search 'et' = %+v, want just Beta Works", names(got))
		}
	})

	t.Run("a search metacharacter is a literal, not a wildcard escape", func(t *testing.T) {
		got, err := e.store.List(e.ctxA, ListOptions{Search: "%", Sort: defaultSort})
		if err != nil {
			t.Fatalf("list: %v", err)
		}
		// '%' is a pattern metacharacter to ILIKE, so it matches everything; the
		// point is that it cannot escape the bound string or error.
		if len(got) != 3 {
			t.Fatalf("search '%%' = %v, want all three", names(got))
		}
	})

	t.Run("default sort is name ascending", func(t *testing.T) {
		got, err := e.store.List(e.ctxA, ListOptions{Sort: defaultSort})
		if err != nil {
			t.Fatalf("list: %v", err)
		}
		if strings.Join(names(got), ",") != "Acme,Beta Works,Zenith" {
			t.Fatalf("order = %v", names(got))
		}
	})

	t.Run("product_count descending", func(t *testing.T) {
		got, err := e.store.List(e.ctxA, ListOptions{Sort: "product_count", Desc: true})
		if err != nil {
			t.Fatalf("list: %v", err)
		}
		if strings.Join(names(got), ",") != "Beta Works,Acme,Zenith" {
			t.Fatalf("order = %v, want Beta Works,Acme,Zenith", names(got))
		}
	})

	t.Run("name descending", func(t *testing.T) {
		got, err := e.store.List(e.ctxA, ListOptions{Sort: "name", Desc: true})
		if err != nil {
			t.Fatalf("list: %v", err)
		}
		if strings.Join(names(got), ",") != "Zenith,Beta Works,Acme" {
			t.Fatalf("order = %v", names(got))
		}
	})
}

func names(bs []Brand) []string {
	out := make([]string, 0, len(bs))
	for _, b := range bs {
		out = append(out, b.Name)
	}
	return out
}

// ---------------------------------------------------------------------------
// Update semantics
// ---------------------------------------------------------------------------

func TestUpdateAbsentVersusNull(t *testing.T) {
	e := newEnv(t)
	desc, site := "Original", "https://acme.test"
	b, err := e.store.Create(e.ctxA, CreateInput{Name: "Acme", Description: &desc, WebsiteURL: &site})
	if err != nil {
		t.Fatalf("create: %v", err)
	}

	// An absent key leaves the field alone.
	newName := "Acme Group"
	got, err := e.store.Update(e.ctxA, b.ID, UpdateInput{Name: Optional[string]{Set: true, Value: &newName}})
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	if got.Description == nil || *got.Description != desc || got.WebsiteURL == nil {
		t.Fatalf("absent keys were not left alone: %+v", got)
	}

	// An explicit null clears.
	got, err = e.store.Update(e.ctxA, b.ID, UpdateInput{
		Description: Optional[string]{Set: true},
		WebsiteURL:  Optional[string]{Set: true},
	})
	if err != nil {
		t.Fatalf("clear: %v", err)
	}
	if got.Description != nil || got.WebsiteURL != nil {
		t.Fatalf("explicit null did not clear: %+v", got)
	}

	// A no-op PATCH still returns 200 and records no activity entry.
	sameName := got.Name
	if _, err := e.store.Update(e.ctxA, b.ID, UpdateInput{
		Name: Optional[string]{Set: true, Value: &sameName}}); err != nil {
		t.Fatalf("no-op update: %v", err)
	}
	actions := e.activityRows(t, e.seed.A.ID, b.ID)
	// created + the two real updates, and nothing for the no-op.
	if len(actions) != 3 {
		t.Fatalf("activity = %v, want created + 2 updates", actions)
	}
}

// ---------------------------------------------------------------------------
// Tenant isolation at the store layer — release-blocking, no cap
// ---------------------------------------------------------------------------

func TestTenantIsolationOfEveryStoreMethod(t *testing.T) {
	e := newEnv(t)
	a := e.mustCreate(t, e.ctxA, "Org A Brand")
	e.attach(t, e.seed.A.ID, a.ID, "active", 2)
	bBrand := e.mustCreate(t, e.ctxB, "Org B Brand")

	t.Run("List is scoped", func(t *testing.T) {
		got, err := e.store.List(e.ctxB, ListOptions{Sort: defaultSort})
		if err != nil {
			t.Fatalf("list: %v", err)
		}
		if len(got) != 1 || got[0].ID != bBrand.ID {
			t.Fatalf("org B sees %v, want only its own brand", names(got))
		}
	})

	t.Run("Get across tenants is 404, never 403", func(t *testing.T) {
		_, err := e.store.Get(e.ctxB, a.ID)
		if !errors.Is(err, ErrNotFound) {
			t.Fatalf("get: %v, want ErrNotFound", err)
		}
		if got := apiErr(t, err); got.Status != http.StatusNotFound || got.Details != nil {
			t.Fatalf("status = %d details = %#v, want 404 with no details", got.Status, got.Details)
		}
	})

	t.Run("Update across tenants changes nothing", func(t *testing.T) {
		evil := "Owned"
		_, err := e.store.Update(e.ctxB, a.ID, UpdateInput{Name: Optional[string]{Set: true, Value: &evil}})
		if !errors.Is(err, ErrNotFound) {
			t.Fatalf("update: %v, want ErrNotFound", err)
		}
		// Proved as superuser: the row is untouched, so the refusal is the store's
		// and not an artefact of a filtered read.
		if name := e.nameOf(t, a.ID); name != "Org A Brand" {
			t.Fatalf("org A brand renamed to %q by org B", name)
		}
	})

	t.Run("Delete across tenants deletes nothing", func(t *testing.T) {
		if err := e.store.Delete(e.ctxB, a.ID, DeleteStrategy{Detach: true}); !errors.Is(err, ErrNotFound) {
			t.Fatalf("delete: %v, want ErrNotFound", err)
		}
		if !e.brandExists(t, a.ID) {
			t.Fatal("org B deleted org A's brand")
		}
		// The detach must not have run either: org A's products keep their brand.
		var n int
		if err := e.d.AdminPool.QueryRow(context.Background(),
			`select count(*) from products where brand_id = $1`, a.ID).Scan(&n); err != nil {
			t.Fatalf("count products: %v", err)
		}
		if n != 2 {
			t.Fatalf("org A products carrying the brand = %d, want 2", n)
		}
	})

	t.Run("the same name is free in both tenants", func(t *testing.T) {
		if _, err := e.store.Create(e.ctxB, CreateInput{Name: "Org A Brand"}); err != nil {
			t.Fatalf("org B create of org A's name: %v", err)
		}
	})
}
