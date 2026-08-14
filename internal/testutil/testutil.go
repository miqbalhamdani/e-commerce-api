// Package testutil provides the shared integration-test fixtures: a real
// Postgres with every migration applied, a real Redis, and the two-org seed the
// tenant-isolation and RBAC suites build on.
//
// Every wave adds its migration to migrations/ and the isolation suite picks it
// up automatically — ApplyMigrations globs the directory in lexical order.
package testutil

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
)

// RepoRoot returns e-commerce-api/ regardless of the test's package directory.
func RepoRoot() string {
	_, thisFile, _, _ := runtime.Caller(0)
	return filepath.Clean(filepath.Join(filepath.Dir(thisFile), "..", ".."))
}

// MigrationsDir is where every migration lives.
func MigrationsDir() string { return filepath.Join(RepoRoot(), "migrations") }

// DB is a live Postgres for one test binary.
type DB struct {
	// Pool is connected as app_rw: NOBYPASSRLS, not a table owner. This is the
	// role the API uses, so every test exercises real RLS.
	Pool *pgxpool.Pool
	// AdminPool is connected as the superuser. Use it only to set up state that
	// RLS would otherwise block, or to assert on raw rows.
	AdminPool *pgxpool.Pool

	AppDSN   string
	AdminDSN string
}

// NewDB returns pools onto a private, freshly migrated Postgres database.
//
// The Postgres CONTAINER is shared across the calling test binary (see
// shared.go); the DATABASE is not. Every call clones a template that already
// has the full migration set applied, so each test still sees a pristine schema
// with nobody else's rows in it, and the database is dropped when the test ends.
// Behaviour is identical to the container-per-call version this replaced — the
// difference is that the migration set runs once per package instead of once per
// fixture.
func NewDB(t *testing.T) *DB {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping container-backed test in -short mode")
	}
	ctx := context.Background()

	adminDSN := freshDatabase(t)

	adminPool, err := pgxpool.New(ctx, adminDSN)
	if err != nil {
		t.Fatalf("testutil: admin pool: %v", err)
	}
	t.Cleanup(adminPool.Close)

	if err := adminPool.Ping(ctx); err != nil {
		t.Fatalf("testutil: ping as superuser: %v", err)
	}

	appDSN := rewriteUser(adminDSN, "app_rw", "app_rw")
	appPool, err := pgxpool.New(ctx, appDSN)
	if err != nil {
		t.Fatalf("testutil: app pool: %v", err)
	}
	t.Cleanup(appPool.Close)

	if err := appPool.Ping(ctx); err != nil {
		t.Fatalf("testutil: ping as app_rw: %v", err)
	}

	return &DB{Pool: appPool, AdminPool: adminPool, AppDSN: appDSN, AdminDSN: adminDSN}
}

func rewriteUser(dsn, user, password string) string {
	// postgres://postgres:postgres@host:port/db?params
	at := strings.Index(dsn, "@")
	scheme := strings.Index(dsn, "://")
	if at < 0 || scheme < 0 {
		return dsn
	}
	return dsn[:scheme+3] + user + ":" + password + dsn[at:]
}

// ApplyMigrations runs every *.sql in migrations/ in lexical order. Exported so
// the isolation suite can prove it ran against the complete set.
func ApplyMigrations(ctx context.Context, pool *pgxpool.Pool) error {
	entries, err := os.ReadDir(MigrationsDir())
	if err != nil {
		return fmt.Errorf("testutil: read migrations: %w", err)
	}
	var files []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".sql") {
			files = append(files, e.Name())
		}
	}
	sort.Strings(files)
	if len(files) == 0 {
		return fmt.Errorf("testutil: no migrations found in %s", MigrationsDir())
	}
	for _, name := range files {
		body, err := os.ReadFile(filepath.Join(MigrationsDir(), name))
		if err != nil {
			return err
		}
		if _, err := pool.Exec(ctx, string(body)); err != nil {
			return fmt.Errorf("testutil: apply %s: %w", name, err)
		}
	}
	return nil
}

// TenantTables lists every RLS-protected table known so far. Wave-2 features
// append their tables here so the isolation suite covers them automatically.
var TenantTables = []string{
	"organizations",
	"memberships",
	"invitations",
	"subscriptions",
	"activity_logs",
	// wave 2 — categories (migration 0002)
	"categories",
	// wave 2 — products (migration 0003). product_categories is a join table
	// between two tenant-owned entities and carries its own denormalized
	// organization_id, so it needs its own policy and its own coverage here.
	"products",
	"product_categories",
	// wave 2 — media (migration 0004). media_deletions is deliberately absent:
	// it is the S3 garbage-collection outbox, holds only opaque storage keys,
	// is never exposed through the API, and is read by a worker that has no
	// tenant context to assume.
	"product_images",
	// wave 3 — csv import/export (migration 0005). All three are RLS-protected:
	// import_job_errors did NOT follow media_deletions in opting out, because
	// its worker always has a tenant (auth.RunAsTenant) and its rows are served
	// to users through the error report and the inline preview.
	"import_jobs",
	"import_job_errors",
	"export_jobs",
	// wave 3 — billing (migration 0006). billing_events IS tenant-owned: the
	// organization is resolved from the VERIFIED event before the insert, and
	// every write runs inside db.WithTenantTxAs, so the standard policy applies
	// unchanged. It did not follow media_deletions in opting out — a Stripe
	// event arriving before we know the org is a fact about the RESOLUTION step
	// (billing_org_for_customer, SECURITY DEFINER), not about the write.
	"billing_events",
	// wave 3 — feature flags (migration 0008). organization_features is a SPARSE
	// override table: a row means an explicit platform-admin choice, its absence
	// means the shipped default from feature/features.json. It is tenant-owned
	// and written only through db.WithTenantTxAs for the ONE target organization
	// — the platform admin re-enters under a tenant it already proved, so the
	// standard policy applies to its writes exactly as to a request's.
	"organization_features",
	// wave 3 — brands (migration 0010). products is already listed; brand_id is a
	// column on an already-covered table and adds no entry of its own.
	"brands",
	// wave 3 — variants (migration 0011). products is already listed;
	// option_names / variant_index / has_variants are columns on an
	// already-covered table and add no entry of their own. product_variants IS
	// tenant-owned: it carries its own denormalized organization_id plus a
	// composite same-org FK to products, so the standard policy applies
	// unchanged.
	"product_variants",
	// wave 3 — featured curation (migration 0012). product_curations is
	// tenant-owned and carries its own denormalized organization_id plus a
	// composite same-org FK to products, so the standard policy applies
	// unchanged. LiveTenantTables already skips it until 0012 is applied.
	"product_curations",
	// wave 3 — marketplace links (migration 0013). product_marketplace_links is a
	// join-shaped CHILD of a tenant-owned entity: it carries its own denormalized
	// organization_id, its own tenant_isolation policy, and a composite same-org FK
	// (organization_id, product_id) -> products (organization_id, id), so an Org A
	// link can never point at an Org B product (ISO-T04, ISO-T09). It has NO
	// updated_at column and no set_updated_at trigger, deliberately — a link is
	// never updated in place, the replace-set deletes and re-inserts — so any future
	// assertion that every tenant table has updated_at must exempt it.
	// LiveTenantTables already skips it until 0013 is applied.
	"product_marketplace_links",
}

// LiveTenantTables returns the subset of TenantTables that actually exists in
// the database, so the suite still passes before later migrations land.
func LiveTenantTables(ctx context.Context, pool *pgxpool.Pool) ([]string, error) {
	out := make([]string, 0, len(TenantTables))
	for _, name := range TenantTables {
		var exists bool
		if err := pool.QueryRow(ctx, `select to_regclass($1) is not null`, name).Scan(&exists); err != nil {
			return nil, err
		}
		if exists {
			out = append(out, name)
		}
	}
	return out, nil
}

// ---------------------------------------------------------------------------
// Redis
// ---------------------------------------------------------------------------

// NewRedis returns a client onto a private logical database of the shared Redis
// container (see shared.go). Each call gets its own database index, so keyspaces
// do not overlap — including asynq's queues, which inherit the index through
// RedisClientOpt{DB: rdb.Options().DB}.
func NewRedis(t *testing.T) *redis.Client {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping container-backed test in -short mode")
	}
	ctx := context.Background()

	addr, err := sharedRedis()
	if err != nil {
		t.Fatalf("testutil: shared redis: %v", err)
	}

	db := int(atomic.AddInt64(&redisSeq, 1) % redisDatabases)
	client := redis.NewClient(&redis.Options{Addr: addr, DB: db})
	t.Cleanup(func() {
		// Flushing on the way out keeps the container's memory flat across a
		// hundred fixtures, and makes the index safe to hand out again if the
		// counter ever wraps.
		_ = client.FlushDB(context.Background()).Err()
		_ = client.Close()
	})

	if err := client.Ping(ctx).Err(); err != nil {
		t.Fatalf("testutil: ping redis: %v", err)
	}
	// Belt and braces: start from an empty keyspace even if a previous holder of
	// this index died without cleaning up.
	if err := client.FlushDB(ctx).Err(); err != nil {
		t.Fatalf("testutil: flush redis db %d: %v", db, err)
	}
	return client
}

// ---------------------------------------------------------------------------
// Object storage
// ---------------------------------------------------------------------------

// ObjectStore is a live MinIO for one test binary. The media content-sniffing
// path has to be tested against something that really stores and returns bytes
// — that is the whole point of MED-T02 — so there is no fake here.
type ObjectStore struct {
	Endpoint  string // http://host:port
	AccessKey string
	SecretKey string
	Bucket    string
	Region    string
}

// NewMinIO returns connection details for a private bucket on the shared MinIO
// container (see shared.go). The same image the docker-compose local-development
// stack uses.
//
// The BUCKET is per-call, so one test cannot see another's objects. Callers
// create it with Storage.EnsureBucket, exactly as before, and every consumer
// reads the name off ObjectStore.Bucket rather than hardcoding it.
func NewMinIO(t *testing.T) ObjectStore {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping container-backed test in -short mode")
	}

	store, err := sharedMinIO()
	if err != nil {
		t.Fatalf("testutil: shared minio: %v", err)
	}
	store.Bucket = fmt.Sprintf("product-images-%04d", atomic.AddInt64(&minioSeq, 1))
	return store
}

// ---------------------------------------------------------------------------
// Seed
// ---------------------------------------------------------------------------

// User is a seeded user.
type User struct {
	ID    uuid.UUID
	Email string
	Role  string
}

// Org is a seeded organization with one admin, one manager and one viewer.
type Org struct {
	ID      uuid.UUID
	Name    string
	Slug    string
	Admin   User
	Manager User
	Viewer  User
}

// Users returns the three members in role order.
func (o Org) Users() []User { return []User{o.Admin, o.Manager, o.Viewer} }

// Seed is the two-org fixture ISO-T01..T07 and the RBAC matrix build on.
type Seed struct {
	A Org
	B Org
}

// SeedTwoOrgs creates Org A and Org B, each with an admin, a manager and a
// viewer, all with verified emails and the shared password below.
const SeedPassword = "correct-battery-horse-42"

// SeedTwoOrgs writes the fixture using the admin pool (RLS would otherwise
// block cross-tenant setup) and returns the ids.
func SeedTwoOrgs(t *testing.T, d *DB) Seed {
	t.Helper()
	ctx := context.Background()

	// A real argon2id hash of SeedPassword, computed once by the auth package in
	// tests that need login; seeded users get it injected by those tests.
	seed := Seed{
		A: seedOrg(t, ctx, d, "Org A", "org-a"),
		B: seedOrg(t, ctx, d, "Org B", "org-b"),
	}
	return seed
}

func seedOrg(t *testing.T, ctx context.Context, d *DB, name, slug string) Org {
	t.Helper()
	org := Org{ID: uuid.New(), Name: name, Slug: slug}

	if _, err := d.AdminPool.Exec(ctx,
		`insert into organizations (id, name, slug) values ($1, $2, $3)`,
		org.ID, name, slug); err != nil {
		t.Fatalf("testutil: seed org %s: %v", name, err)
	}
	if _, err := d.AdminPool.Exec(ctx,
		`insert into subscriptions (organization_id, plan, status) values ($1, 'pro', 'active')`,
		org.ID); err != nil {
		t.Fatalf("testutil: seed subscription %s: %v", name, err)
	}

	for _, role := range []string{"admin", "manager", "viewer"} {
		u := User{ID: uuid.New(), Email: fmt.Sprintf("%s-%s@example.test", slug, role), Role: role}
		if _, err := d.AdminPool.Exec(ctx, `
			insert into users (id, email, full_name, email_verified_at)
			values ($1, $2, $3, now())`, u.ID, u.Email, name+" "+role); err != nil {
			t.Fatalf("testutil: seed user %s: %v", u.Email, err)
		}
		if _, err := d.AdminPool.Exec(ctx, `
			insert into memberships (organization_id, user_id, role)
			values ($1, $2, $3::member_role)`, org.ID, u.ID, role); err != nil {
			t.Fatalf("testutil: seed membership %s: %v", u.Email, err)
		}
		switch role {
		case "admin":
			org.Admin = u
		case "manager":
			org.Manager = u
		case "viewer":
			org.Viewer = u
		}
	}

	// One row in every remaining RLS table, so the ISO-T06 probe is never
	// vacuous: a zero result there proves RLS rather than an empty table.
	if _, err := d.AdminPool.Exec(ctx, `
		insert into invitations (organization_id, email, role, token_hash, expires_at)
		values ($1, $2, 'viewer', $3, now() + interval '7 days')`,
		org.ID, "invitee-"+slug+"@example.test", "seed-token-hash-"+slug); err != nil {
		t.Fatalf("testutil: seed invitation %s: %v", name, err)
	}
	if _, err := d.AdminPool.Exec(ctx, `
		insert into activity_logs (organization_id, user_id, entity_type, entity_id, action)
		values ($1, $2, 'organization', $1, 'created')`, org.ID, org.Admin.ID); err != nil {
		t.Fatalf("testutil: seed activity log %s: %v", name, err)
	}
	// categories (migration 0002). Seeded only when the migration has run, so
	// the fixture keeps working if the suite is ever pointed at 0001 alone.
	var hasCategories bool
	if err := d.AdminPool.QueryRow(ctx,
		`select to_regclass('categories') is not null`).Scan(&hasCategories); err != nil {
		t.Fatalf("testutil: probe categories: %v", err)
	}
	var seedCategory uuid.UUID
	if hasCategories {
		if err := d.AdminPool.QueryRow(ctx, `
			insert into categories (organization_id, name, slug, depth, sort_order)
			values ($1, $2, $3, 0, 0) returning id`,
			org.ID, "Seed Category "+slug, "seed-category-"+slug).Scan(&seedCategory); err != nil {
			t.Fatalf("testutil: seed category %s: %v", name, err)
		}
	}

	// products + product_categories (migration 0003). Seeding BOTH matters:
	// ISO-T06 proves RLS by asserting a zero result, and a zero result from an
	// empty table proves nothing.
	var hasProducts bool
	if err := d.AdminPool.QueryRow(ctx,
		`select to_regclass('products') is not null`).Scan(&hasProducts); err != nil {
		t.Fatalf("testutil: probe products: %v", err)
	}
	if hasProducts {
		var productID uuid.UUID
		if err := d.AdminPool.QueryRow(ctx, `
			insert into products (organization_id, name, sku, price, status, tags, created_by)
			values ($1, $2, $3, 19.99, 'active', array['seed'], $4) returning id`,
			org.ID, "Seed Product "+slug, "SEED-"+strings.ToUpper(slug), org.Admin.ID).Scan(&productID); err != nil {
			t.Fatalf("testutil: seed product %s: %v", name, err)
		}
		if seedCategory != uuid.Nil {
			if _, err := d.AdminPool.Exec(ctx, `
				insert into product_categories (product_id, category_id, organization_id)
				values ($1, $2, $3)`, productID, seedCategory, org.ID); err != nil {
				t.Fatalf("testutil: seed product_categories %s: %v", name, err)
			}
		}

		// product_images (migration 0004). Same reason as above: ISO-T06 proves
		// RLS by asserting a zero result, and a zero result from an empty table
		// proves nothing.
		var hasImages bool
		if err := d.AdminPool.QueryRow(ctx,
			`select to_regclass('product_images') is not null`).Scan(&hasImages); err != nil {
			t.Fatalf("testutil: probe product_images: %v", err)
		}
		if hasImages {
			key := "orgs/" + org.ID.String() + "/img/seed-" + slug + "/orig.jpg"
			if _, err := d.AdminPool.Exec(ctx, `
				insert into product_images
				    (organization_id, product_id, storage_key, url, alt_text, sort_order)
				values ($1, $2, $3, $4, $5, 0)`,
				org.ID, productID, key, "https://cdn.example.test/"+key,
				"Seed image "+slug); err != nil {
				t.Fatalf("testutil: seed product_images %s: %v", name, err)
			}
		}

		// product_variants (migration 0011). Same reason as everything above:
		// ISO-T06 proves RLS by asserting a zero result, and a zero result from an
		// empty table proves nothing.
		//
		// EXACTLY ONE variant, deliberately. A product with one variant exports as
		// ONE CSV row, exactly as a product with none does (variants-contract.md
		// §7.2), so no export row count anywhere in the suite moves. Two would.
		//
		// option_names is written in the SAME statement set as the variant, with
		// matching cardinality, because the arity invariant
		// (cardinality(option_values) == cardinality(option_names)) is enforced in
		// Go and this fixture bypasses that chokepoint — an inconsistent fixture
		// would make a legitimate future assertion fail for a reason that is not a
		// bug. price is left at the product's 19.99 and the variant's price is the
		// same value, so the derived from-price already agrees and a later
		// RecomputeFromPrice is a genuine no-op.
		var hasVariants bool
		if err := d.AdminPool.QueryRow(ctx,
			`select to_regclass('product_variants') is not null`).Scan(&hasVariants); err != nil {
			t.Fatalf("testutil: probe product_variants: %v", err)
		}
		if hasVariants {
			if _, err := d.AdminPool.Exec(ctx,
				`update products set option_names = array['Size'] where id = $1`,
				productID); err != nil {
				t.Fatalf("testutil: seed option_names %s: %v", name, err)
			}
			if _, err := d.AdminPool.Exec(ctx, `
				insert into product_variants
				    (organization_id, product_id, option_values, sku, price, position)
				values ($1, $2, array['M'], $3, 19.99, 0)`,
				org.ID, productID, "SEEDVAR-"+strings.ToUpper(slug)); err != nil {
				t.Fatalf("testutil: seed product_variants %s: %v", name, err)
			}
		}

		// product_curations (migration 0012). Five rows per org, at
		// deliberately NON-SEQUENTIAL positions: docs/05 §56, and a read that
		// accidentally orders by id or created_at must not pass. Same reason as
		// everything above — ISO-T06 proves RLS by asserting a zero result, and a
		// zero result from an empty table proves nothing.
		var hasCurations bool
		if err := d.AdminPool.QueryRow(ctx,
			`select to_regclass('product_curations') is not null`).Scan(&hasCurations); err != nil {
			t.Fatalf("testutil: probe product_curations: %v", err)
		}
		if hasCurations {
			// Four more active products, so there are five to curate.
			ids := []uuid.UUID{productID}
			for i := 1; i < 5; i++ {
				var extra uuid.UUID
				if err := d.AdminPool.QueryRow(ctx, `
					insert into products (organization_id, name, sku, price, status, created_by)
					values ($1, $2, $3, 19.99, 'active', $4) returning id`,
					org.ID, fmt.Sprintf("Seed Featured %s %d", slug, i),
					fmt.Sprintf("SEEDFEAT-%s-%d", strings.ToUpper(slug), i),
					org.Admin.ID).Scan(&extra); err != nil {
					t.Fatalf("testutil: seed featured product %s: %v", name, err)
				}
				ids = append(ids, extra)
			}
			// Positions 3, 0, 4, 1, 2 — not id order, and not dense-ascending.
			for i, pos := range []int{3, 0, 4, 1, 2} {
				if _, err := d.AdminPool.Exec(ctx, `
					insert into product_curations
					    (organization_id, product_id, position, created_by)
					values ($1, $2, $3, $4)`,
					org.ID, ids[i], pos, org.Admin.ID); err != nil {
					t.Fatalf("testutil: seed product_curations %s: %v", name, err)
				}
			}
		}

		// product_marketplace_links (migration 0013). Same reason as everything
		// above — ISO-T06 proves RLS by asserting a zero result, and a zero result
		// from an empty table proves nothing.
		//
		// TWO rows at NON-SEQUENTIAL positions and on the SAME marketplace. Both
		// choices are deliberate: positions 1 and 0 (not 0 and 1) mean a read that
		// accidentally orders by id or created_at does not pass, and two `shopee`
		// rows on one product encode MKT-T05 — uniqueness is on
		// (product_id, position), never on (product_id, marketplace).
		//
		// The links attach to the FIRST product only, so this composes with the
		// four extra products the curation block above creates.
		var hasMarketplaceLinks bool
		if err := d.AdminPool.QueryRow(ctx,
			`select to_regclass('product_marketplace_links') is not null`).Scan(&hasMarketplaceLinks); err != nil {
			t.Fatalf("testutil: probe product_marketplace_links: %v", err)
		}
		if hasMarketplaceLinks {
			for _, seedLink := range []struct {
				marketplace string
				label       any
				url         string
				position    int
			}{
				{"shopee", "Seed Outlet " + slug, "https://shopee.co.id/seed-" + slug + "/outlet", 1},
				{"shopee", nil, "https://shopee.co.id/seed-" + slug + "/main", 0},
			} {
				if _, err := d.AdminPool.Exec(ctx, `
					insert into product_marketplace_links
					    (organization_id, product_id, marketplace, label, url, position)
					values ($1, $2, $3::marketplace, $4, $5, $6)`,
					org.ID, productID, seedLink.marketplace, seedLink.label,
					seedLink.url, seedLink.position); err != nil {
					t.Fatalf("testutil: seed product_marketplace_links %s: %v", name, err)
				}
			}
		}
	}

	// import_jobs / import_job_errors / export_jobs (migration 0005). Same
	// reason as everything above: ISO-T06 proves RLS by asserting a zero result,
	// and a zero result from an empty table proves nothing. The import job is
	// seeded in a TERMINAL state so it does not consume one of the five
	// concurrent-job slots in tests that then create their own jobs.
	var hasJobs bool
	if err := d.AdminPool.QueryRow(ctx,
		`select to_regclass('import_jobs') is not null`).Scan(&hasJobs); err != nil {
		t.Fatalf("testutil: probe import_jobs: %v", err)
	}
	if hasJobs {
		var importJobID uuid.UUID
		if err := d.AdminPool.QueryRow(ctx, `
			insert into import_jobs
			    (organization_id, created_by, source_file_key, source_filename,
			     column_mapping, options, status, total_rows, processed_rows,
			     success_rows, created_rows, error_rows, error_count, finished_at)
			values ($1, $2, $3, $4, $5::jsonb, $6::jsonb, 'completed_with_errors',
			        2, 2, 1, 1, 1, 1, now())
			returning id`,
			org.ID, org.Admin.ID,
			"orgs/"+org.ID.String()+"/imports/seedseedseedseedseed1.csv",
			"seed-"+slug+".csv",
			`{"SKU":"sku","Name":"name"}`,
			`{"update_existing_by_sku":true,"create_missing_categories":false}`,
		).Scan(&importJobID); err != nil {
			t.Fatalf("testutil: seed import_jobs %s: %v", name, err)
		}
		if _, err := d.AdminPool.Exec(ctx, `
			insert into import_job_errors
			    (organization_id, import_job_id, row_number, column_name, field,
			     value, issue, message, sku)
			values ($1, $2, 3, 'Price', 'price', '-2', 'invalid_number',
			        'Price must be a number with at most 2 decimal places.', $3)`,
			org.ID, importJobID, "SEED-"+strings.ToUpper(slug)); err != nil {
			t.Fatalf("testutil: seed import_job_errors %s: %v", name, err)
		}
		if _, err := d.AdminPool.Exec(ctx, `
			insert into export_jobs
			    (organization_id, created_by, filters, status, file_key, file_bytes,
			     row_count, finished_at)
			values ($1, $2, $3::jsonb, 'completed', $4, 128, 1, now())`,
			org.ID, org.Admin.ID, `{"status":"active"}`,
			"orgs/"+org.ID.String()+"/exports/seed/products-seed.csv"); err != nil {
			t.Fatalf("testutil: seed export_jobs %s: %v", name, err)
		}
	}

	// billing_events (migration 0006). Same reason as everything above: ISO-T06
	// proves RLS by asserting a zero result, and a zero result from an empty
	// table proves nothing. The seeded subscription also gets a Stripe customer
	// id so billing_org_for_customer has something to resolve.
	var hasBillingEvents bool
	if err := d.AdminPool.QueryRow(ctx,
		`select to_regclass('billing_events') is not null`).Scan(&hasBillingEvents); err != nil {
		t.Fatalf("testutil: probe billing_events: %v", err)
	}
	if hasBillingEvents {
		if _, err := d.AdminPool.Exec(ctx, `
			update subscriptions
			   set stripe_customer_id = $2, stripe_subscription_id = $3
			 where organization_id = $1`,
			org.ID, "cus_seed_"+slug, "sub_seed_"+slug); err != nil {
			t.Fatalf("testutil: seed stripe ids %s: %v", name, err)
		}
		if _, err := d.AdminPool.Exec(ctx, `
			insert into billing_events
			    (event_id, organization_id, type, stripe_created_at, payload_digest,
			     applied_plan, applied_status)
			values ($1, $2, 'customer.subscription.updated', now(), $3, 'pro', 'active')`,
			"evt_seed_"+slug, org.ID,
			"0000000000000000000000000000000000000000000000000000000000000000"); err != nil {
			t.Fatalf("testutil: seed billing_events %s: %v", name, err)
		}
	}

	// organization_features (migration 0008). Same reason as everything above:
	// ISO-T06 proves RLS by asserting a zero result, and a zero result from an
	// empty table proves nothing. Seeded ASYMMETRICALLY — Org A gets
	// variants = true, Org B gets variants = false — because ISO-T11 asks
	// whether one org's flags leak into the other's resolution, and identical
	// values would make a leak look like a correct answer.
	var hasFeatures bool
	if err := d.AdminPool.QueryRow(ctx,
		`select to_regclass('organization_features') is not null`).Scan(&hasFeatures); err != nil {
		t.Fatalf("testutil: probe organization_features: %v", err)
	}
	if hasFeatures {
		if _, err := d.AdminPool.Exec(ctx, `
			insert into organization_features (organization_id, feature, enabled)
			values ($1, 'variants', $2)
			    on conflict (organization_id, feature) do update set enabled = excluded.enabled`,
			org.ID, slug == "org-a"); err != nil {
			t.Fatalf("testutil: seed organization_features %s: %v", name, err)
		}
	}

	// brands (migration 0010). Same reason as everything above: ISO-T06 proves RLS
	// by asserting a zero result, and a zero result from an empty table proves
	// nothing. The seeded PRODUCT is deliberately left UNBRANDED — that is the
	// state 0010 leaves every pre-existing row in, and the brands package's own
	// tests attach products themselves.
	var hasBrands bool
	if err := d.AdminPool.QueryRow(ctx,
		`select to_regclass('brands') is not null`).Scan(&hasBrands); err != nil {
		t.Fatalf("testutil: probe brands: %v", err)
	}
	if hasBrands {
		if _, err := d.AdminPool.Exec(ctx, `
			insert into brands (organization_id, name, slug, website_url)
			values ($1, $2, $3, $4)`,
			org.ID, "Seed Brand "+slug, "seed-brand-"+slug,
			"https://seed-"+slug+".example.test"); err != nil {
			t.Fatalf("testutil: seed brands %s: %v", name, err)
		}
	}

	return org
}

// SetPassword writes a pre-computed argon2id hash for a seeded user.
func SetPassword(t *testing.T, d *DB, userID uuid.UUID, hash string) {
	t.Helper()
	if _, err := d.AdminPool.Exec(context.Background(),
		`update users set password_hash = $2 where id = $1`, userID, hash); err != nil {
		t.Fatalf("testutil: set password: %v", err)
	}
}

// RawQueryAsApp runs a query on a fresh app_rw connection with NO tenant
// variable set. This is the ISO-T06 probe: it must return zero rows.
func RawQueryAsApp(ctx context.Context, d *DB, sql string, args ...any) (int, error) {
	conn, err := pgx.Connect(ctx, d.AppDSN)
	if err != nil {
		return 0, err
	}
	defer conn.Close(ctx)

	var n int
	if err := conn.QueryRow(ctx, sql, args...).Scan(&n); err != nil {
		return 0, err
	}
	return n, nil
}
