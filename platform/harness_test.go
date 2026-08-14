package platform

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pquerna/otp/totp"
	"github.com/redis/go-redis/v9"

	"github.com/escape/e-commerce-api/auth"
	"github.com/escape/e-commerce-api/billing"
	"github.com/escape/e-commerce-api/category"
	"github.com/escape/e-commerce-api/internal/testutil"
	"github.com/escape/e-commerce-api/org"
	"github.com/escape/e-commerce-api/product"
	"github.com/escape/e-commerce-api/web"
)

func TestMain(m *testing.M) { testutil.Main(m) }

const (
	tenantPassword   = "a-long-enough-passphrase"
	platformPassword = "another-long-enough-passphrase"
	// The app_platform password the fixture provisions. 0009 ships the role
	// NOLOGIN and passwordless on purpose; granting LOGIN is an operator step,
	// and the fixture performs exactly that step rather than a special case.
	platformDBPassword = "app_platform"
)

var (
	tenantJWTSecret   = []byte("0123456789abcdef0123456789abcdef")
	platformJWTSecret = []byte("fedcba9876543210fedcba9876543210")
	platformTOTPKey   = []byte("0123456789abcdef0123456789abcdef")
)

// harness is a real Postgres, a real Redis, both pools, the platform handler,
// and a router assembled exactly as internal/server/router.go assembles it —
// including the one-argument change that lets an impersonating admin reach
// tenant routes through the identical middleware stack.
type harness struct {
	t        *testing.T
	db       *testutil.DB
	rdb      *redis.Client
	platform *pgxpool.Pool
	handler  *Handler
	seed     testutil.Seed
	srv      *httptest.Server
	client   *http.Client
	origin   string
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	ctx := context.Background()

	d := testutil.NewDB(t)
	rdb := testutil.NewRedis(t)
	seed := testutil.SeedTwoOrgs(t, d)

	// THE OPERATOR STEP. 0009 creates app_platform NOLOGIN with no password so
	// that no credential lives in SQL; an operator grants LOGIN out of band.
	if _, err := d.AdminPool.Exec(ctx,
		`alter role app_platform login password '`+platformDBPassword+`'`); err != nil {
		t.Fatalf("harness: grant app_platform LOGIN: %v", err)
	}
	platformDSN := rewriteUser(d.AdminDSN, "app_platform", platformDBPassword)
	ppool, err := pgxpool.New(ctx, platformDSN)
	if err != nil {
		t.Fatalf("harness: platform pool: %v", err)
	}
	t.Cleanup(ppool.Close)
	if err := ppool.Ping(ctx); err != nil {
		t.Fatalf("harness: ping as app_platform: %v", err)
	}
	assertCurrentUser(t, ppool, "app_platform")
	assertCurrentUser(t, d.Pool, "app_rw")

	srv := httptest.NewUnstartedServer(nil)
	srv.Start()
	t.Cleanup(srv.Close)

	limiter := web.NewLimiter(rdb)
	codec, err := web.NewTokenCodec(tenantJWTSecret, "test")
	if err != nil {
		t.Fatalf("harness: tenant codec: %v", err)
	}
	mailer := &auth.RecordingMailer{}
	authStore := auth.NewStore(d.Pool, rdb, codec, mailer, 1000)
	authHandler := auth.NewHandler(authStore, auth.NewGoogleClient(auth.GoogleConfig{}, rdb),
		web.CookieWriter{Insecure: true}, srv.URL, []string{srv.URL})

	billingStore := billing.NewStore(d.Pool, billing.EmptyPriceMap(), 7*24*time.Hour)
	provider, err := billing.NewProvider(billing.ProviderConfig{
		Name: billing.ProviderManual, AppBaseURL: srv.URL, Prices: billing.EmptyPriceMap(),
	}, billingStore, nil)
	if err != nil {
		t.Fatalf("harness: billing provider: %v", err)
	}

	h, err := NewHandler(Deps{
		Platform: ppool, Tenant: d.Pool, Redis: rdb, Limiter: limiter, Billing: provider,
		Config: Config{
			JWTSecret: platformJWTSecret, JWTKID: "test",
			TOTPKey: platformTOTPKey, TOTPIssuer: "Platform Test",
			SessionTTL: 8 * time.Hour, IdleTTL: 30 * time.Minute,
			EnrolmentTTL: 48 * time.Hour, RateLimit: 100000, Insecure: true,
		},
	})
	if err != nil {
		t.Fatalf("harness: platform handler: %v", err)
	}

	orgHandler := org.NewHandler(org.NewStore(d.Pool), rdb, mailer, nil, limiter,
		org.Config{MailsPerHour: 1000})

	// The route tree, assembled per internal/server/router.go, of which it is a
	// subset — the tenant groups here carry the SAME middleware chain,
	// including the web.IdentityFallback argument that lets an impersonating
	// admin through it (router.go:193).
	var fallback web.IdentityFallback = h

	r := chi.NewRouter()
	r.Use(web.RequestID, web.RealIP, web.Recoverer, web.SecureHeaders, web.CORS([]string{srv.URL}))
	r.Route("/v1", func(r chi.Router) {
		r.Group(func(r chi.Router) {
			r.Use(web.RateLimitIP(limiter, 100000))
			authHandler.MountPublic(r)
			orgHandler.MountPublic(r)
			h.MountPublic(r)
		})
		r.Group(func(r chi.Router) {
			r.Use(web.AuthenticateWith(codec, authStore.Epoch, fallback))
			r.Use(web.RateLimitUser(limiter, 100000))
			r.Use(web.CSRF([]string{srv.URL}))
			orgHandler.MountSession(r)
		})
		r.Group(func(r chi.Router) {
			r.Use(web.AuthenticateWith(codec, authStore.Epoch, fallback))
			r.Use(web.RateLimitUser(limiter, 100000))
			r.Use(web.CSRF([]string{srv.URL}))
			r.Use(web.Tenant(d.Pool, web.TenantConfig{PastDueGrace: 7 * 24 * time.Hour}))
			authHandler.MountSession(r)
			category.NewHandler(category.NewStore(d.Pool)).Mount(r)
			billing.NewHandler(billingStore, nil, billing.EmptyPriceMap(), provider,
				billing.Config{AppBaseURL: srv.URL, OrgRateLimit: 100000}, limiter).Mount(r)
			product.NewHandler(product.NewStore(d.Pool, rdb)).Mount(r)
			orgHandler.Mount(r)
		})
		// The platform group. NOT a variant of the tenant chain: no web.Tenant
		// and no web.ReadOnlyGuard.
		r.Group(func(r chi.Router) {
			r.Use(h.Authenticate())
			r.Use(h.RateLimitAdmin())
			r.Use(web.CSRF([]string{srv.URL}))
			h.MountAdmin(r)
		})
	})
	srv.Config.Handler = r

	jar, _ := cookiejar.New(nil)
	return &harness{
		t: t, db: d, rdb: rdb, platform: ppool, handler: h, seed: seed, srv: srv,
		origin: srv.URL,
		client: &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}},
	}
}

func assertCurrentUser(t *testing.T, pool *pgxpool.Pool, want string) {
	t.Helper()
	var got string
	if err := pool.QueryRow(context.Background(), `select current_user`).Scan(&got); err != nil {
		t.Fatalf("harness: current_user: %v", err)
	}
	if got != want {
		t.Fatalf("harness: pool connected as %q, want %q", got, want)
	}
}

func rewriteUser(dsn, user, password string) string {
	at := strings.Index(dsn, "@")
	scheme := strings.Index(dsn, "://")
	if at < 0 || scheme < 0 {
		return dsn
	}
	return dsn[:scheme+3] + user + ":" + password + dsn[at:]
}

// ---------------------------------------------------------------------------
// Seeding
// ---------------------------------------------------------------------------

// seededAdmin is an enrolled platform admin plus the PLAINTEXT TOTP secret, so
// the tests can produce real six-digit codes through the real verification path.
// There is no test-only branch that skips TOTP.
type seededAdmin struct {
	Admin
	Secret   string
	Password string
}

// seedAdmin inserts an enrolled admin directly, sealing the secret exactly as
// CreateAdmin does. It uses the SUPERUSER pool so the fixture is not an
// assertion about app_platform's grants.
func (h *harness) seedAdmin(role Role, email string) seededAdmin {
	h.t.Helper()
	secret, _, err := newTOTPSecret("Platform Test", email)
	if err != nil {
		h.t.Fatalf("seedAdmin: totp: %v", err)
	}
	sealed, err := sealSecret(platformTOTPKey, secret)
	if err != nil {
		h.t.Fatalf("seedAdmin: seal: %v", err)
	}
	hash, err := auth.HashPassword(platformPassword)
	if err != nil {
		h.t.Fatalf("seedAdmin: hash: %v", err)
	}
	var id uuid.UUID
	if err := h.db.AdminPool.QueryRow(context.Background(), `
		insert into platform_admins
		    (email, password_hash, full_name, role, totp_secret, totp_confirmed_at)
		values ($1::citext, $2, $3, $4::platform_role, $5, now())
		returning id`,
		email, hash, "Test "+string(role), string(role), sealed).Scan(&id); err != nil {
		h.t.Fatalf("seedAdmin: insert: %v", err)
	}
	admin, err := h.handler.store.AdminByID(context.Background(), id)
	if err != nil {
		h.t.Fatalf("seedAdmin: read back: %v", err)
	}
	return seededAdmin{Admin: admin, Secret: secret, Password: platformPassword}
}

// code produces a live six-digit code for the admin.
func (h *harness) code(a seededAdmin) string {
	h.t.Helper()
	c, err := totp.GenerateCode(a.Secret, time.Now())
	if err != nil {
		h.t.Fatalf("code: %v", err)
	}
	return c
}

// resetLimits clears the credential rate-limit buckets.
//
// The limits are REAL and deliberately tight (5/min/IP and 10/hour/email-hash on
// login, both failing closed). A test that signs in a dozen times would trip
// them, so the fixture clears the buckets rather than the handler relaxing them.
// TestPlatformCredentialLimitsFailClosed asserts the limits themselves.
func (h *harness) resetLimits() {
	h.t.Helper()
	keys, err := h.rdb.Keys(context.Background(), "rl:*").Result()
	if err != nil {
		h.t.Fatalf("resetLimits: %v", err)
	}
	if len(keys) > 0 {
		if err := h.rdb.Del(context.Background(), keys...).Err(); err != nil {
			h.t.Fatalf("resetLimits: %v", err)
		}
	}
}

// signIn drives the REAL two-step flow: password, then TOTP. It never shortcuts.
//
// It clears the TOTP replay watermark first. Two sign-ins inside one 30-second
// window would otherwise present the same code and the second would be refused
// as a replay — which is correct behaviour, asserted by PLAT-T02b, and merely
// inconvenient here.
func (h *harness) signIn(a seededAdmin) {
	h.t.Helper()
	h.resetLimits()
	h.exec(`update platform_admins set totp_last_step = null where id = $1`, a.ID)
	resp := h.do(http.MethodPost, "/v1/admin/auth/login",
		map[string]string{"email": a.Email, "password": a.Password})
	if resp.Status != http.StatusOK {
		h.t.Fatalf("admin login: %d %s", resp.Status, resp.Body)
	}
	var step1 struct {
		TOTPRequired bool   `json:"totp_required"`
		Challenge    string `json:"challenge"`
	}
	resp.JSON(h.t, &step1)
	resp = h.do(http.MethodPost, "/v1/admin/auth/totp",
		map[string]string{"challenge": step1.Challenge, "code": h.code(a)})
	if resp.Status != http.StatusOK {
		h.t.Fatalf("admin totp: %d %s", resp.Status, resp.Body)
	}
}

// signInTenant logs a seeded tenant user in, so the authorization matrix can be
// run with a VALID tenant session against every /admin route.
func (h *harness) signInTenant(u testutil.User) {
	h.t.Helper()
	hash, err := auth.HashPassword(tenantPassword)
	if err != nil {
		h.t.Fatalf("signInTenant: hash: %v", err)
	}
	testutil.SetPassword(h.t, h.db, u.ID, hash)
	resp := h.do(http.MethodPost, "/v1/auth/login",
		map[string]string{"email": u.Email, "password": tenantPassword})
	if resp.Status != http.StatusOK {
		h.t.Fatalf("tenant login: %d %s", resp.Status, resp.Body)
	}
}

// ---------------------------------------------------------------------------
// HTTP
// ---------------------------------------------------------------------------

type response struct {
	Status  int
	Body    []byte
	Headers http.Header
}

func (r response) JSON(t *testing.T, dst any) {
	t.Helper()
	if err := json.Unmarshal(r.Body, dst); err != nil {
		t.Fatalf("decode %s: %v", r.Body, err)
	}
}

type apiErrorBody struct {
	Error struct {
		Code    web.ErrorCode   `json:"code"`
		Message string          `json:"message"`
		Details json.RawMessage `json:"details"`
	} `json:"error"`
}

func (r response) APIError(t *testing.T) apiErrorBody {
	t.Helper()
	var out apiErrorBody
	r.JSON(t, &out)
	return out
}

func (h *harness) do(method, path string, body any) response {
	return h.doWith(method, path, body, nil)
}

func (h *harness) doWith(method, path string, body any, mutate func(*http.Request)) response {
	h.t.Helper()
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			h.t.Fatalf("marshal: %v", err)
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, h.srv.URL+path, reader)
	if err != nil {
		h.t.Fatalf("new request: %v", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Origin", h.origin)
	// Send BOTH csrf headers' worth of value: whichever cookie is in the jar is
	// the one web.CSRF will compare against, chosen by the token's audience.
	if token := h.cookie(web.CookiePlatformCSRF); token != "" {
		req.Header.Set(web.HeaderCSRF, token)
	} else if token := h.cookie(web.CookieCSRF); token != "" {
		req.Header.Set(web.HeaderCSRF, token)
	}
	if mutate != nil {
		mutate(req)
	}
	resp, err := h.client.Do(req)
	if err != nil {
		h.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return response{Status: resp.StatusCode, Body: raw, Headers: resp.Header}
}

func (h *harness) cookie(name string) string {
	req, _ := http.NewRequest(http.MethodGet, h.srv.URL, nil)
	for _, want := range []string{name, web.BareCookieName(name)} {
		for _, c := range h.client.Jar.Cookies(req.URL) {
			if c.Name == want {
				return c.Value
			}
		}
	}
	return ""
}

func (h *harness) clearCookies() {
	jar, _ := cookiejar.New(nil)
	h.client.Jar = jar
}

func (h *harness) exec(sql string, args ...any) {
	h.t.Helper()
	if _, err := h.db.AdminPool.Exec(context.Background(), sql, args...); err != nil {
		h.t.Fatalf("exec %q: %v", sql, err)
	}
}

// auditRows returns every audit entry for one action, read as SUPERUSER so the
// assertion never depends on the code path under test.
func (h *harness) auditRows(action string) int {
	h.t.Helper()
	var n int
	if err := h.db.AdminPool.QueryRow(context.Background(),
		`select count(*) from platform_audit_logs where action = $1`, action).Scan(&n); err != nil {
		h.t.Fatalf("auditRows: %v", err)
	}
	return n
}

// impersonate opens a live session for admin against org, driving the real
// endpoint. writable escalates through the real Owner-only endpoint.
func (h *harness) impersonate(a seededAdmin, orgID uuid.UUID, writable bool) uuid.UUID {
	h.t.Helper()
	resp := h.do(http.MethodPost, "/v1/admin/orgs/"+orgID.String()+"/impersonate",
		map[string]string{"reason": "ticket #482 — harness"})
	if resp.Status != http.StatusCreated {
		h.t.Fatalf("impersonate: %d %s", resp.Status, resp.Body)
	}
	var out struct {
		ID uuid.UUID `json:"id"`
	}
	resp.JSON(h.t, &out)
	if writable {
		esc := h.do(http.MethodPost, "/v1/admin/impersonate/escalate",
			map[string]string{"reason": "tenant asked us to fix the SKU"})
		if esc.Status != http.StatusOK {
			h.t.Fatalf("escalate: %d %s", esc.Status, esc.Body)
		}
	}
	return out.ID
}
