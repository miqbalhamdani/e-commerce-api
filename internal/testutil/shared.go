package testutil

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/testcontainers/testcontainers-go"
	tcminio "github.com/testcontainers/testcontainers-go/modules/minio"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
	tcredis "github.com/testcontainers/testcontainers-go/modules/redis"
	"github.com/testcontainers/testcontainers-go/wait"
)

// Shared container fixtures — one Postgres, one Redis and one MinIO per TEST
// BINARY, with per-test isolation carved out INSIDE each container.
//
// WHY
// ---
// Before this, every call to NewDB / NewRedis / NewMinIO started its own
// container. The tests package alone builds its harness 113 times, so a full
// run started well over a hundred Postgres containers and applied the whole
// migration set to each. That churn was the bulk of the suite's wall clock, and
// it was also a flake source: under contention Docker Desktop occasionally
// hands back a container whose port map is not published yet, which surfaced as
// `testutil: connection string: port "5432/tcp" not found`.
//
// HOW ISOLATION IS PRESERVED — this is the part that matters
// ---------------------------------------------------------
// Reuse must not weaken the isolation suite, which proves RLS by asserting that
// a query returns ZERO rows. A shared, dirty database would make those
// assertions meaningless, and the two-org seed would collide on
// organizations.slug the second time it ran. So nothing is actually shared at
// the level a test can observe:
//
//	Postgres — the container is shared; the DATABASE is not. Migrations are
//	           applied ONCE into a template database, and every NewDB call gets
//	           a fresh `create database ... template ec_template`. That is a
//	           byte-for-byte copy: same tables, same policies, same grants, same
//	           extensions, no rows from anyone else. to_regclass answers exactly
//	           as it did before. The database is dropped when the test ends.
//
//	           Roles (app_rw, app_owner, app_definer) are cluster-scoped, so
//	           they are created once by 0001 and inherited — which is also why
//	           the migration set must run only once per container.
//
//	Redis    — the container is shared; the LOGICAL DATABASE is not. The server
//	           runs with 4096 databases and each NewRedis call takes the next
//	           index. Separate keyspaces, and asynq already carries the index
//	           through (`RedisClientOpt{DB: rdb.Options().DB}`), so a queue in
//	           one test is invisible to the next.
//
//	MinIO    — the container is shared; the BUCKET is not. Each NewMinIO call
//	           gets its own bucket name, which the harness then creates with
//	           EnsureBucket. Every consumer derives its config from
//	           ObjectStore.Bucket, so nothing hardcodes the old name.
//
// LIFETIME
// --------
// Containers outlive individual tests, so they cannot be torn down with
// t.Cleanup. Each package that uses these fixtures declares
// `func TestMain(m *testing.M) { testutil.Main(m) }`, which terminates them
// after the last test. Testcontainers' Ryuk reaper is the backstop if a binary
// is killed before TestMain returns.
//
// NOT USED: testcontainers.WithReuseByName (the v0.44 spelling of "reuse")
// would share containers ACROSS package binaries, which run in parallel under
// `go test ./...`. Two binaries racing to create the same named container is a
// documented sharp edge, and reused containers are deliberately NOT reaped —
// they survive the run and the next run inherits their state. Per-binary reuse
// gets most of the win with none of that. See the note at the bottom of this
// file.

// ---------------------------------------------------------------------------
// Postgres
// ---------------------------------------------------------------------------

// templateDB holds the migrated schema. Nothing ever connects to it after
// migrations are applied — `create database ... template` refuses to run while
// the source has live sessions, so it is also marked datallowconn = false.
const templateDB = "ec_template"

type sharedPG struct {
	container *tcpostgres.PostgresContainer
	// control is connected to the `postgres` maintenance database. It exists to
	// run create/drop database, which cannot run inside a transaction and
	// cannot run from the database being created.
	control *pgxpool.Pool
	baseDSN string // DSN of the maintenance database
}

var (
	pgOnce sync.Once
	pgRef  *sharedPG
	pgErr  error
	pgMu   sync.Mutex // serializes create/drop database
	pgSeq  int64
)

func sharedPostgres() (*sharedPG, error) {
	pgOnce.Do(func() { pgRef, pgErr = startPostgres() })
	return pgRef, pgErr
}

func startPostgres() (*sharedPG, error) {
	ctx := context.Background()

	container, err := tcpostgres.Run(ctx, "postgres:16-alpine",
		// The maintenance database, not the application one. The application
		// schema lives in the template, and each test gets a copy of that.
		tcpostgres.WithDatabase("postgres"),
		tcpostgres.WithUsername("postgres"),
		tcpostgres.WithPassword("postgres"),
		testcontainers.WithWaitStrategy(
			wait.ForLog("database system is ready to accept connections").
				WithOccurrence(2).WithStartupTimeout(120*time.Second)),
	)
	if err != nil {
		return nil, fmt.Errorf("start postgres: %w", err)
	}

	baseDSN, err := container.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		_ = container.Terminate(ctx)
		return nil, fmt.Errorf("connection string: %w", err)
	}

	control, err := pgxpool.New(ctx, baseDSN)
	if err != nil {
		_ = container.Terminate(ctx)
		return nil, fmt.Errorf("control pool: %w", err)
	}

	if _, err := control.Exec(ctx, `create database `+quoteIdent(templateDB)); err != nil {
		control.Close()
		_ = container.Terminate(ctx)
		return nil, fmt.Errorf("create template database: %w", err)
	}

	tmplDSN, err := withDatabase(baseDSN, templateDB)
	if err != nil {
		control.Close()
		_ = container.Terminate(ctx)
		return nil, err
	}
	tmplPool, err := pgxpool.New(ctx, tmplDSN)
	if err != nil {
		control.Close()
		_ = container.Terminate(ctx)
		return nil, fmt.Errorf("template pool: %w", err)
	}
	if err := ApplyMigrations(ctx, tmplPool); err != nil {
		tmplPool.Close()
		control.Close()
		_ = container.Terminate(ctx)
		return nil, err
	}
	tmplPool.Close()

	// Close() returns before the server has necessarily reaped the backends, and
	// `create database ... template` fails outright if any session is still
	// attached. Barring connections makes that race impossible rather than
	// unlikely.
	if _, err := control.Exec(ctx,
		`update pg_database set datallowconn = false where datname = $1`, templateDB); err != nil {
		control.Close()
		_ = container.Terminate(ctx)
		return nil, fmt.Errorf("seal template database: %w", err)
	}
	if _, err := control.Exec(ctx,
		`select pg_terminate_backend(pid) from pg_stat_activity where datname = $1`,
		templateDB); err != nil {
		control.Close()
		_ = container.Terminate(ctx)
		return nil, fmt.Errorf("drain template database: %w", err)
	}

	return &sharedPG{container: container, control: control, baseDSN: baseDSN}, nil
}

// freshDatabase clones the template and returns the admin DSN for the copy. The
// copy is dropped when the test finishes, so a long package does not accumulate
// a hundred databases on the container's volume.
func freshDatabase(t *testing.T) string {
	t.Helper()
	sp, err := sharedPostgres()
	if err != nil {
		t.Fatalf("testutil: shared postgres: %v", err)
	}
	ctx := context.Background()

	name := fmt.Sprintf("ec_test_%04d", atomic.AddInt64(&pgSeq, 1))

	pgMu.Lock()
	_, err = sp.control.Exec(ctx,
		fmt.Sprintf(`create database %s template %s`, quoteIdent(name), quoteIdent(templateDB)))
	pgMu.Unlock()
	if err != nil {
		t.Fatalf("testutil: clone template into %s: %v", name, err)
	}

	t.Cleanup(func() {
		pgMu.Lock()
		defer pgMu.Unlock()
		// WITH (FORCE) terminates leftover sessions rather than failing on them.
		// A test that leaks a connection should not leak a database too.
		_, _ = sp.control.Exec(context.Background(),
			fmt.Sprintf(`drop database if exists %s with (force)`, quoteIdent(name)))
	})

	dsn, err := withDatabase(sp.baseDSN, name)
	if err != nil {
		t.Fatalf("testutil: %v", err)
	}
	return dsn
}

// ---------------------------------------------------------------------------
// Redis
// ---------------------------------------------------------------------------

// redisDatabases is well above the ~113 fixtures any one package builds, so the
// index never wraps in practice. It wraps safely if it ever does: the keyspace
// is flushed on the way in as well as on the way out.
const redisDatabases = 4096

var (
	redisOnce sync.Once
	redisC    *tcredis.RedisContainer
	redisAddr string
	redisErr  error
	redisSeq  int64
)

func sharedRedis() (string, error) {
	redisOnce.Do(func() {
		ctx := context.Background()
		c, err := tcredis.Run(ctx, "redis:7-alpine",
			// Matches the docker-compose development stack, plus the database
			// count that gives each fixture its own keyspace.
			testcontainers.WithCmdArgs(
				"--save", "",
				"--appendonly", "no",
				"--maxmemory-policy", "allkeys-lru",
				"--databases", fmt.Sprint(redisDatabases),
			),
		)
		if err != nil {
			redisErr = fmt.Errorf("start redis: %w", err)
			return
		}
		endpoint, err := c.Endpoint(ctx, "")
		if err != nil {
			_ = c.Terminate(ctx)
			redisErr = fmt.Errorf("redis endpoint: %w", err)
			return
		}
		redisC, redisAddr = c, endpoint
	})
	return redisAddr, redisErr
}

// ---------------------------------------------------------------------------
// MinIO
// ---------------------------------------------------------------------------

var (
	minioOnce sync.Once
	minioC    *tcminio.MinioContainer
	minioBase ObjectStore
	minioErr  error
	minioSeq  int64
)

func sharedMinIO() (ObjectStore, error) {
	minioOnce.Do(func() {
		ctx := context.Background()
		c, err := tcminio.Run(ctx, "minio/minio:RELEASE.2024-12-18T13-15-44Z")
		if err != nil {
			minioErr = fmt.Errorf("start minio: %w", err)
			return
		}
		endpoint, err := c.ConnectionString(ctx)
		if err != nil {
			_ = c.Terminate(ctx)
			minioErr = fmt.Errorf("minio endpoint: %w", err)
			return
		}
		minioC = c
		minioBase = ObjectStore{
			Endpoint:  "http://" + endpoint,
			AccessKey: c.Username,
			SecretKey: c.Password,
			Region:    "us-east-1",
		}
	})
	return minioBase, minioErr
}

// ---------------------------------------------------------------------------
// Lifetime
// ---------------------------------------------------------------------------

// Main is the TestMain body for every package that uses these fixtures:
//
//	func TestMain(m *testing.M) { testutil.Main(m) }
//
// It exists only to terminate the shared containers after the last test. The
// containers outlive individual tests by design, so t.Cleanup cannot own them.
func Main(m *testing.M) {
	code := m.Run()
	Shutdown()
	os.Exit(code)
}

// Shutdown terminates whichever shared containers were actually started. Safe
// to call when none were — a package running under -short never starts any.
func Shutdown() {
	ctx := context.Background()
	if pgRef != nil {
		pgRef.control.Close()
		_ = pgRef.container.Terminate(ctx)
		pgRef = nil
	}
	if redisC != nil {
		_ = redisC.Terminate(ctx)
		redisC = nil
	}
	if minioC != nil {
		_ = minioC.Terminate(ctx)
		minioC = nil
	}
}

// ---------------------------------------------------------------------------
// DSN helpers
// ---------------------------------------------------------------------------

// withDatabase returns dsn pointed at a different database, query string intact.
func withDatabase(dsn, name string) (string, error) {
	u, err := url.Parse(dsn)
	if err != nil {
		return "", fmt.Errorf("parse dsn: %w", err)
	}
	u.Path = "/" + name
	return u.String(), nil
}

// quoteIdent quotes a generated identifier. Every caller passes a name this
// file built, but interpolating identifiers unquoted is a habit worth not
// having.
func quoteIdent(s string) string {
	out := make([]rune, 0, len(s)+2)
	out = append(out, '"')
	for _, r := range s {
		if r == '"' {
			out = append(out, '"')
		}
		out = append(out, r)
	}
	return string(append(out, '"'))
}
