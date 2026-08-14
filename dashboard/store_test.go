package dashboard

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/redis/go-redis/v9"

	"github.com/escape/e-commerce-api/db"
	"github.com/escape/e-commerce-api/internal/testutil"
)

// unreachableRedis points at a closed port with tight timeouts: the cheapest
// faithful stand-in for "Redis is down".
func unreachableRedis(t *testing.T) *redis.Client {
	t.Helper()
	c := redis.NewClient(&redis.Options{
		Addr:         "127.0.0.1:1",
		DialTimeout:  200 * time.Millisecond,
		ReadTimeout:  200 * time.Millisecond,
		WriteTimeout: 200 * time.Millisecond,
		MaxRetries:   -1,
	})
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// The SeedTwoOrgs fixture already gives each org FIVE active products, one
// category, three memberships and one `organization`/`created` activity row.
// Every expectation below is written relative to that baseline, so a change to
// the fixture fails loudly here rather than silently shifting a number — which
// is exactly what happened when wave 3's featured-curation seed landed.
//
// Why five. The curation fixture needs five products per org to write a
// deliberately NON-SEQUENTIAL featured order (positions 3,0,4,1,2), so the
// original one product became one plus four (internal/testutil/testutil.go).
// All five are `active`, so seedProducts and seedActive moved together.
const (
	seedProducts   = 5
	seedActive     = 5
	seedCategories = 1
	seedMembers    = 3
	seedActivity   = 1
)

func addProduct(t *testing.T, d *testutil.DB, org uuid.UUID, creator uuid.UUID, name, sku, status string) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	if err := d.AdminPool.QueryRow(context.Background(), `
		insert into products (organization_id, name, sku, price, status, tags, created_by)
		values ($1, $2, $3, 9.99, $4::product_status, '{}', $5)
		returning id`, org, name, sku, status, creator).Scan(&id); err != nil {
		t.Fatalf("seed product %s: %v", sku, err)
	}
	return id
}

func addCategory(t *testing.T, d *testutil.DB, org uuid.UUID, name, slug string) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	if err := d.AdminPool.QueryRow(context.Background(), `
		insert into categories (organization_id, name, slug, depth, sort_order)
		values ($1, $2, $3, 0, 0) returning id`, org, name, slug).Scan(&id); err != nil {
		t.Fatalf("seed category %s: %v", slug, err)
	}
	return id
}

// addLog writes one activity row with an explicit timestamp so ordering
// assertions are deterministic. user may be uuid.Nil for a system action.
func addLog(t *testing.T, d *testutil.DB, org uuid.UUID, user uuid.UUID,
	entityType string, entityID uuid.UUID, action string, diff any, at time.Time) uuid.UUID {
	t.Helper()
	var actor *uuid.UUID
	if user != uuid.Nil {
		actor = &user
	}
	var id uuid.UUID
	if err := d.AdminPool.QueryRow(context.Background(), `
		insert into activity_logs
			(organization_id, user_id, entity_type, entity_id, action, diff, created_at)
		values ($1, $2, $3::activity_entity, $4, $5::activity_action, $6, $7)
		returning id`, org, actor, entityType, entityID, action, diff, at).Scan(&id); err != nil {
		t.Fatalf("seed activity %s/%s: %v", entityType, action, err)
	}
	return id
}

func countsOf(t *testing.T, d *testutil.DB, org testutil.Org) Counts {
	t.Helper()
	c, err := db.WithTenantTxAs(context.Background(), d.Pool, org.ID, org.Admin.ID,
		func(tx pgx.Tx) (Counts, error) { return CountCatalog(context.Background(), tx) })
	if err != nil {
		t.Fatalf("CountCatalog: %v", err)
	}
	return c
}

func feedOf(t *testing.T, d *testutil.DB, org testutil.Org, as uuid.UUID) []ActivityItem {
	t.Helper()
	items, err := db.WithTenantTxAs(context.Background(), d.Pool, org.ID, as,
		func(tx pgx.Tx) ([]ActivityItem, error) { return recentActivity(context.Background(), tx) })
	if err != nil {
		t.Fatalf("recentActivity: %v", err)
	}
	return items
}

// ---------------------------------------------------------------------------
// Counts
// ---------------------------------------------------------------------------

func TestCountCatalog(t *testing.T) {
	d := testutil.NewDB(t)
	seed := testutil.SeedTwoOrgs(t, d)

	// Org A: two drafts, three more actives, one archived, two more categories.
	for i := 0; i < 2; i++ {
		addProduct(t, d, seed.A.ID, seed.A.Admin.ID, fmt.Sprintf("Draft %d", i), fmt.Sprintf("A-D-%d", i), "draft")
	}
	for i := 0; i < 3; i++ {
		addProduct(t, d, seed.A.ID, seed.A.Admin.ID, fmt.Sprintf("Active %d", i), fmt.Sprintf("A-A-%d", i), "active")
	}
	addProduct(t, d, seed.A.ID, seed.A.Admin.ID, "Archived", "A-Z-0", "archived")
	addCategory(t, d, seed.A.ID, "Apparel", "apparel")
	addCategory(t, d, seed.A.ID, "Footwear", "footwear")

	// Org B gets rows too, so a passing A assertion proves scoping rather than
	// an empty neighbour.
	addProduct(t, d, seed.B.ID, seed.B.Admin.ID, "B draft", "B-D-0", "draft")
	addProduct(t, d, seed.B.ID, seed.B.Admin.ID, "B archived", "B-Z-0", "archived")
	addCategory(t, d, seed.B.ID, "B cat", "b-cat")

	tests := []struct {
		name string
		org  testutil.Org
		want Counts
	}{
		{
			name: "org A counts only org A",
			org:  seed.A,
			want: Counts{
				Products:   seedProducts + 6,
				Categories: seedCategories + 2,
				Users:      seedMembers,
				ByStatus:   map[string]int{"draft": 2, "active": seedActive + 3, "archived": 1},
			},
		},
		{
			name: "org B counts only org B",
			org:  seed.B,
			want: Counts{
				Products:   seedProducts + 2,
				Categories: seedCategories + 1,
				Users:      seedMembers,
				ByStatus:   map[string]int{"draft": 1, "active": seedActive, "archived": 1},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := countsOf(t, d, tt.org)
			if got.Products != tt.want.Products || got.Categories != tt.want.Categories || got.Users != tt.want.Users {
				t.Errorf("totals = %+v, want %+v", got, tt.want)
			}
			for _, k := range []string{"draft", "active", "archived"} {
				if got.ByStatus[k] != tt.want.ByStatus[k] {
					t.Errorf("ByStatus[%q] = %d, want %d", k, got.ByStatus[k], tt.want.ByStatus[k])
				}
			}
			// The wire contract: all three keys always present.
			if len(got.ByStatus) != 3 {
				t.Errorf("ByStatus = %v, want exactly three keys", got.ByStatus)
			}
			// totals.products is the catalog measure: draft+active+archived
			// must reconstruct it exactly, archived included.
			sum := got.ByStatus["draft"] + got.ByStatus["active"] + got.ByStatus["archived"]
			if sum != got.Products {
				t.Errorf("draft+active+archived = %d, want totals.products = %d", sum, got.Products)
			}
		})
	}
}

// An org with no catalog reports zeroes, not absent keys — a stat card must be
// able to render 0 and never an empty state.
func TestCountCatalogEmptyOrgReportsZeroes(t *testing.T) {
	d := testutil.NewDB(t)
	seed := testutil.SeedTwoOrgs(t, d)
	ctx := context.Background()

	if _, err := d.AdminPool.Exec(ctx, `delete from products where organization_id = $1`, seed.A.ID); err != nil {
		t.Fatalf("clear products: %v", err)
	}
	if _, err := d.AdminPool.Exec(ctx, `delete from categories where organization_id = $1`, seed.A.ID); err != nil {
		t.Fatalf("clear categories: %v", err)
	}

	got := countsOf(t, d, seed.A)
	if got.Products != 0 || got.Categories != 0 {
		t.Errorf("totals = %+v, want zeroes", got)
	}
	for _, k := range []string{"draft", "active", "archived"} {
		if v, ok := got.ByStatus[k]; !ok || v != 0 {
			t.Errorf("ByStatus[%q] = %d present=%v, want 0 present", k, v, ok)
		}
	}
}

// ---------------------------------------------------------------------------
// Feed
// ---------------------------------------------------------------------------

func TestRecentActivityFeed(t *testing.T) {
	d := testutil.NewDB(t)
	seed := testutil.SeedTwoOrgs(t, d)
	// The fixture's own `organization`/`created` row is stamped now(), so every
	// row written here is stamped later. That row is then the OLDEST entry and
	// its presence at the tail proves the feed is org-wide rather than
	// product-only.
	base := time.Now().UTC()

	live := addProduct(t, d, seed.A.ID, seed.A.Admin.ID, "Blue Cotton T-Shirt", "A-LIVE", "active")
	cat := addCategory(t, d, seed.A.ID, "Apparel", "apparel")

	// A product that was hard-deleted after its log entry was written. The
	// products feature records {name, sku} on delete precisely so the line
	// stays readable once the row is gone.
	gone := addProduct(t, d, seed.A.ID, seed.A.Admin.ID, "Discontinued Mug", "A-GONE", "active")

	addLog(t, d, seed.A.ID, seed.A.Manager.ID, "product", live, "updated",
		map[string]any{"price": map[string]any{"old": "17.99", "new": "19.99"}}, base.Add(1*time.Minute))
	addLog(t, d, seed.A.ID, seed.A.Admin.ID, "category", cat, "created", nil, base.Add(2*time.Minute))
	addLog(t, d, seed.A.ID, seed.A.Admin.ID, "product", gone, "deleted",
		map[string]any{"name": map[string]any{"old": "Discontinued Mug", "new": nil},
			"sku": map[string]any{"old": "A-GONE", "new": nil}}, base.Add(3*time.Minute))
	// A product row that never existed and whose log kept no name.
	orphan := uuid.New()
	addLog(t, d, seed.A.ID, seed.A.Admin.ID, "product", orphan, "updated", nil, base.Add(4*time.Minute))
	// A system/worker action: no user.
	addLog(t, d, seed.A.ID, uuid.Nil, "import", uuid.New(), "imported", nil, base.Add(5*time.Minute))
	// An entity type this feature does not resolve, carrying a diff.name.old
	// that must NOT leak through the fallback.
	addLog(t, d, seed.A.ID, seed.A.Admin.ID, "organization", seed.A.ID, "updated",
		map[string]any{"name": map[string]any{"old": "Secret Old Org Name", "new": "Org A"}}, base.Add(6*time.Minute))

	if _, err := d.AdminPool.Exec(context.Background(),
		`delete from products where id = $1`, gone); err != nil {
		t.Fatalf("hard delete: %v", err)
	}

	// Org B writes activity too. None of it may appear.
	addLog(t, d, seed.B.ID, seed.B.Admin.ID, "product", uuid.New(), "created", nil, base.Add(9*time.Minute))

	items := feedOf(t, d, seed.A, seed.A.Viewer.ID)

	t.Run("newest first, org-wide, nothing from org B", func(t *testing.T) {
		wantOrder := []string{"organization", "import", "product", "product", "category", "product", "organization"}
		if len(items) != len(wantOrder) {
			t.Fatalf("items = %d, want %d: %+v", len(items), len(wantOrder), items)
		}
		for i, want := range wantOrder {
			if items[i].EntityType != want {
				t.Errorf("items[%d].entity_type = %q, want %q", i, items[i].EntityType, want)
			}
		}
		// The trailing `organization`/`created` row is the fixture's own seed;
		// its presence proves the feed is org-wide rather than product-only.
	})

	byID := map[uuid.UUID]ActivityItem{}
	for _, it := range items {
		byID[it.EntityID] = it
	}

	t.Run("live product resolves its name and is not deleted", func(t *testing.T) {
		it := byID[live]
		if it.EntityName == nil || *it.EntityName != "Blue Cotton T-Shirt" {
			t.Errorf("entity_name = %v, want the live name", it.EntityName)
		}
		if it.EntityDeleted {
			t.Error("entity_deleted = true for a live product")
		}
		if it.User == nil || it.User.ID != seed.A.Manager.ID {
			t.Errorf("user = %+v, want the manager", it.User)
		}
		if it.User != nil && it.User.FullName != "Org A manager" {
			t.Errorf("user.full_name = %q", it.User.FullName)
		}
	})

	t.Run("live category resolves its name", func(t *testing.T) {
		it := byID[cat]
		if it.EntityName == nil || *it.EntityName != "Apparel" || it.EntityDeleted {
			t.Errorf("category item = %+v (name %v)", it, it.EntityName)
		}
	})

	t.Run("hard-deleted product recovers its name AND is flagged deleted", func(t *testing.T) {
		it := byID[gone]
		if it.EntityName == nil || *it.EntityName != "Discontinued Mug" {
			t.Errorf("entity_name = %v, want the name recovered from diff.name.old", it.EntityName)
		}
		if !it.EntityDeleted {
			t.Error("entity_deleted = false; the row is gone and the UI would render a link that 404s")
		}
	})

	t.Run("unresolvable product is null-named and flagged deleted", func(t *testing.T) {
		it := byID[orphan]
		if it.EntityName != nil {
			t.Errorf("entity_name = %v, want null", *it.EntityName)
		}
		if !it.EntityDeleted {
			t.Error("entity_deleted = false for a product that does not exist")
		}
	})

	t.Run("system action has no user", func(t *testing.T) {
		var found bool
		for _, it := range items {
			if it.EntityType == "import" {
				found = true
				if it.User != nil {
					t.Errorf("user = %+v, want null for a system action", it.User)
				}
			}
		}
		if !found {
			t.Fatal("the import entry was filtered out; other entity types must be returned, not hidden")
		}
	})

	t.Run("non-catalog entity types are unnamed and not flagged deleted", func(t *testing.T) {
		for _, it := range items {
			if it.EntityType != "organization" {
				continue
			}
			if it.EntityName != nil {
				t.Errorf("entity_name = %q for an organization entry; the diff fallback must not "+
					"disclose names for types the join deliberately does not resolve", *it.EntityName)
			}
			if it.EntityDeleted {
				t.Error("entity_deleted = true for a type this feature does not resolve")
			}
		}
	})

	t.Run("email is never on the wire", func(t *testing.T) {
		for _, it := range items {
			if it.User == nil {
				continue
			}
			if strings.Contains(it.User.FullName, "@") {
				t.Errorf("full_name %q looks like an email", it.User.FullName)
			}
		}
	})
}

// The feed is fenced at 20 rows, newest first, with id as the tiebreaker on
// identical timestamps — which is exactly what a RecordBatch from a bulk action
// produces.
func TestRecentActivityIsFencedAtTwenty(t *testing.T) {
	d := testutil.NewDB(t)
	seed := testutil.SeedTwoOrgs(t, d)
	same := time.Now().UTC().Add(time.Minute)

	for i := 0; i < 30; i++ {
		addLog(t, d, seed.A.ID, seed.A.Admin.ID, "product", uuid.New(), "updated", nil, same)
	}

	items := feedOf(t, d, seed.A, seed.A.Admin.ID)
	if len(items) != FeedLimit {
		t.Fatalf("items = %d, want %d", len(items), FeedLimit)
	}
	// A total order: strictly descending id within one timestamp.
	for i := 1; i < len(items); i++ {
		if items[i-1].CreatedAt == items[i].CreatedAt && items[i-1].ID.String() < items[i].ID.String() {
			t.Fatalf("items[%d].id < items[%d].id at equal created_at; the order is not total", i-1, i)
		}
	}
	// Repeating the query must return the same page.
	again := feedOf(t, d, seed.A, seed.A.Admin.ID)
	for i := range items {
		if items[i].ID != again[i].ID {
			t.Fatalf("item %d moved between identical queries: %s -> %s", i, items[i].ID, again[i].ID)
		}
	}
}

// An empty feed is an empty slice, never nil — recent_activity must serialise
// as [] and not null.
func TestRecentActivityNeverNil(t *testing.T) {
	d := testutil.NewDB(t)
	seed := testutil.SeedTwoOrgs(t, d)
	if _, err := d.AdminPool.Exec(context.Background(),
		`delete from activity_logs where organization_id = $1`, seed.A.ID); err != nil {
		t.Fatalf("clear activity: %v", err)
	}
	items := feedOf(t, d, seed.A, seed.A.Admin.ID)
	if items == nil {
		t.Fatal("recentActivity returned nil; the wire contract is []")
	}
	if len(items) != 0 {
		t.Fatalf("items = %d, want 0", len(items))
	}
}

// If an entity_id ever pointed at another org's row, RLS makes the join miss
// and the item renders as deleted rather than leaking a foreign name.
func TestFeedNeverLeaksAnotherTenantsName(t *testing.T) {
	d := testutil.NewDB(t)
	seed := testutil.SeedTwoOrgs(t, d)

	foreign := addProduct(t, d, seed.B.ID, seed.B.Admin.ID, "Org B Secret Widget", "B-SECRET", "active")
	addLog(t, d, seed.A.ID, seed.A.Admin.ID, "product", foreign, "updated", nil,
		time.Now().UTC().Add(time.Minute))

	for _, it := range feedOf(t, d, seed.A, seed.A.Admin.ID) {
		if it.EntityID != foreign {
			continue
		}
		if it.EntityName != nil {
			t.Fatalf("entity_name = %q; a cross-tenant join must miss, not resolve", *it.EntityName)
		}
		if !it.EntityDeleted {
			t.Fatal("entity_deleted = false; an unresolvable product must be fail-safe")
		}
		return
	}
	t.Fatal("the cross-tenant entry was not returned at all")
}

// ---------------------------------------------------------------------------
// Query plans — the design's performance claims, asserted
// ---------------------------------------------------------------------------

func explain(t *testing.T, d *testutil.DB, org testutil.Org, sql string, args ...any) string {
	t.Helper()
	ctx := context.Background()
	plan, err := db.WithTenantTxAs(ctx, d.Pool, org.ID, org.Admin.ID, func(tx pgx.Tx) (string, error) {
		rows, err := tx.Query(ctx, "explain (analyze, costs off) "+sql, args...)
		if err != nil {
			return "", err
		}
		defer rows.Close()
		var b strings.Builder
		for rows.Next() {
			var line string
			if err := rows.Scan(&line); err != nil {
				return "", err
			}
			b.WriteString(line)
			b.WriteString("\n")
		}
		return b.String(), rows.Err()
	})
	if err != nil {
		t.Fatalf("explain: %v", err)
	}
	return plan
}

// The counts aggregate must ride idx_products_org_status, and the feed must
// ride idx_activity_org_created with nested-loop primary-key lookups. Both
// indexes already exist; this feature adds none, and this test is what keeps
// that claim honest.
func TestQueryPlansUseTheExistingIndexes(t *testing.T) {
	d := testutil.NewDB(t)
	seed := testutil.SeedTwoOrgs(t, d)
	ctx := context.Background()

	// Shape the table the way production is shaped: many tenants, each holding
	// a small slice. Two equally sized orgs would make a sequential scan
	// genuinely cheapest for either of them — Postgres would be right to pick
	// one, and the assertion below would be testing the fixture rather than the
	// query. One org at ~1% of the table is what makes the composite index the
	// correct plan, and it is the only shape in which the design's "index-only
	// scan over one tenant's slice" claim means anything.
	if _, err := d.AdminPool.Exec(ctx, `
		insert into products (organization_id, name, sku, price, status, tags, created_by)
		select $1, 'Bulk ' || g, 'BULK-' || g, 9.99,
		       (array['draft','active','archived'])[1 + (g % 3)]::product_status, '{}', $2
		  from generate_series(1, 300) g`, seed.A.ID, seed.A.Admin.ID); err != nil {
		t.Fatalf("bulk products: %v", err)
	}
	if _, err := d.AdminPool.Exec(ctx, `
		insert into products (organization_id, name, sku, price, status, tags, created_by)
		select $1, 'B bulk ' || g, 'BBULK-' || g, 9.99, 'active'::product_status, '{}', $2
		  from generate_series(1, 30000) g`, seed.B.ID, seed.B.Admin.ID); err != nil {
		t.Fatalf("bulk products B: %v", err)
	}
	if _, err := d.AdminPool.Exec(ctx, `
		insert into activity_logs (organization_id, user_id, entity_type, entity_id, action, created_at)
		select $1, $2, 'product', gen_random_uuid(), 'updated', now() - (g || ' seconds')::interval
		  from generate_series(1, 8000) g`, seed.A.ID, seed.A.Admin.ID); err != nil {
		t.Fatalf("bulk activity: %v", err)
	}
	// VACUUM, not just ANALYZE: an index-only scan needs the visibility map,
	// and a freshly bulk-loaded table has none. Without this the planner
	// correctly prefers the narrower idx_products_org and pays a heap fetch.
	if _, err := d.AdminPool.Exec(ctx, `vacuum analyze products`); err != nil {
		t.Fatalf("vacuum products: %v", err)
	}
	if _, err := d.AdminPool.Exec(ctx, `vacuum analyze activity_logs`); err != nil {
		t.Fatalf("vacuum activity_logs: %v", err)
	}
	if _, err := d.AdminPool.Exec(ctx, `vacuum analyze categories`); err != nil {
		t.Fatalf("vacuum categories: %v", err)
	}

	t.Run("counts aggregate uses idx_products_org_status", func(t *testing.T) {
		plan := explain(t, d, seed.A, countsSQL)
		if !strings.Contains(plan, "idx_products_org_status") {
			t.Errorf("plan does not use idx_products_org_status:\n%s", plan)
		}
		if strings.Contains(plan, "Seq Scan on products") {
			t.Errorf("plan sequentially scans products:\n%s", plan)
		}
	})

	t.Run("feed uses idx_activity_org_created with no sort and no hash join", func(t *testing.T) {
		plan := explain(t, d, seed.A, feedSQL, FeedLimit)
		if !strings.Contains(plan, "idx_activity_org_created") {
			t.Errorf("plan does not use idx_activity_org_created:\n%s", plan)
		}
		if strings.Contains(plan, "Seq Scan on activity_logs") {
			t.Errorf("plan sequentially scans activity_logs:\n%s", plan)
		}
		if strings.Contains(plan, "Seq Scan on products") {
			t.Errorf("plan sequentially scans products; `as materialized` is not fencing the CTE:\n%s", plan)
		}
		if strings.Contains(plan, "Hash Join") {
			t.Errorf("plan contains a hash join; the CTE fence should force nested loops:\n%s", plan)
		}
	})
}

// ---------------------------------------------------------------------------
// Cache
// ---------------------------------------------------------------------------

func TestCountsKeyIsOrgScoped(t *testing.T) {
	a, b := uuid.New(), uuid.New()
	if countsKey(a) == countsKey(b) {
		t.Fatal("two orgs share a cache key")
	}
	if want := "cache:dash:" + a.String() + ":counts"; countsKey(a) != want {
		t.Fatalf("countsKey = %q, want %q (the reserved cache:dash namespace)", countsKey(a), want)
	}
}

func TestCountsCacheRoundTrip(t *testing.T) {
	rdb := testutil.NewRedis(t)
	ctx := context.Background()
	c := &countsCache{rdb: rdb}
	org := uuid.New()

	if _, hit := c.get(ctx, org); hit {
		t.Fatal("cold key reported a hit")
	}

	want := Counts{Products: 342, Categories: 18, Users: 3,
		ByStatus: map[string]int{"draft": 20, "active": 300, "archived": 22}}
	c.set(ctx, org, want)

	got, hit := c.get(ctx, org)
	if !hit {
		t.Fatal("warm key reported a miss")
	}
	if got.Products != want.Products || got.Categories != want.Categories || got.Users != want.Users {
		t.Errorf("counts = %+v, want %+v", got, want)
	}
	for k, v := range want.ByStatus {
		if got.ByStatus[k] != v {
			t.Errorf("ByStatus[%q] = %d, want %d", k, got.ByStatus[k], v)
		}
	}

	ttl, err := rdb.TTL(ctx, countsKey(org)).Result()
	if err != nil {
		t.Fatalf("ttl: %v", err)
	}
	if ttl <= 0 || ttl > countsTTL {
		t.Errorf("ttl = %v, want 0 < ttl <= %v", ttl, countsTTL)
	}
}

func TestCountsCacheIsUnusableAcrossOrgs(t *testing.T) {
	rdb := testutil.NewRedis(t)
	ctx := context.Background()
	c := &countsCache{rdb: rdb}
	a, b := uuid.New(), uuid.New()

	c.set(ctx, a, Counts{Products: 999, ByStatus: map[string]int{"draft": 999}})
	if _, hit := c.get(ctx, b); hit {
		t.Fatal("org B read org A's cached counts")
	}
}

func TestCountsCacheRejectsAnOldSchemaVersion(t *testing.T) {
	rdb := testutil.NewRedis(t)
	ctx := context.Background()
	c := &countsCache{rdb: rdb}
	org := uuid.New()

	tests := []struct {
		name string
		blob string
	}{
		{"previous schema version", `{"v":0,"products":1}`},
		{"not json at all", `not-json`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := rdb.Set(ctx, countsKey(org), tt.blob, countsTTL).Err(); err != nil {
				t.Fatalf("seed key: %v", err)
			}
			if _, hit := c.get(ctx, org); hit {
				t.Error("an unusable blob reported a hit; a shape change must be a miss, not a wrong answer")
			}
		})
	}
}

// Fail open: no client at all, or a client pointed at nothing, is a miss and
// never an error. A cache outage must not surface as a 500 or a 503.
func TestCountsCacheFailsOpen(t *testing.T) {
	ctx := context.Background()

	t.Run("nil cache", func(t *testing.T) {
		var c *countsCache
		if _, hit := c.get(ctx, uuid.New()); hit {
			t.Error("nil cache reported a hit")
		}
		c.set(ctx, uuid.New(), Counts{}) // must not panic
	})

	t.Run("nil client", func(t *testing.T) {
		c := &countsCache{}
		if _, hit := c.get(ctx, uuid.New()); hit {
			t.Error("nil client reported a hit")
		}
		c.set(ctx, uuid.New(), Counts{}) // must not panic
	})

	t.Run("unreachable redis", func(t *testing.T) {
		rdb := unreachableRedis(t)
		c := &countsCache{rdb: rdb}
		org := uuid.New()
		UseRedis(rdb)
		t.Cleanup(func() { UseRedis(nil) })
		if _, hit := c.get(ctx, org); hit {
			t.Error("an unreachable redis reported a hit")
		}
		c.set(ctx, org, Counts{Products: 1}) // logged and swallowed
		if err := InvalidateCounts(ctx, org); err == nil {
			t.Error("InvalidateCounts swallowed an outage silently; the error is still returned for tracing")
		}
	})
}

func TestInvalidateCountsDropsTheKey(t *testing.T) {
	rdb := testutil.NewRedis(t)
	ctx := context.Background()
	UseRedis(rdb)
	t.Cleanup(func() { UseRedis(nil) })

	c := &countsCache{rdb: rdb}
	org := uuid.New()
	c.set(ctx, org, Counts{Products: 7, ByStatus: map[string]int{"active": 7}})
	if _, hit := c.get(ctx, org); !hit {
		t.Fatal("setup: key not warm")
	}

	if err := InvalidateCounts(ctx, org); err != nil {
		t.Fatalf("InvalidateCounts: %v", err)
	}
	if _, hit := c.get(ctx, org); hit {
		t.Fatal("the key survived invalidation")
	}
}

// With no client registered, InvalidateCounts is a no-op rather than an error.
// Any feature may call it unconditionally.
func TestInvalidateCountsWithoutARegisteredClient(t *testing.T) {
	UseRedis(nil)
	if err := InvalidateCounts(context.Background(), uuid.New()); err != nil {
		t.Fatalf("unregistered InvalidateCounts = %v, want nil", err)
	}
	if err := InvalidateCounts(context.Background(), uuid.Nil); err != nil {
		t.Fatalf("nil org InvalidateCounts = %v, want nil", err)
	}
}
