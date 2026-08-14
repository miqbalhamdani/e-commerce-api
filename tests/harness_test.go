package tests

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/hibiken/asynq"
	"github.com/redis/go-redis/v9"

	"github.com/escape/e-commerce-api/auth"
	"github.com/escape/e-commerce-api/billing"
	"github.com/escape/e-commerce-api/exporter"
	"github.com/escape/e-commerce-api/importer"
	"github.com/escape/e-commerce-api/internal/blob"
	"github.com/escape/e-commerce-api/internal/config"
	"github.com/escape/e-commerce-api/internal/server"
	"github.com/escape/e-commerce-api/internal/testutil"
	"github.com/escape/e-commerce-api/media"
	"github.com/escape/e-commerce-api/plan"
	"github.com/escape/e-commerce-api/web"
)

const testPassword = "a-long-enough-passphrase"

// Billing test constants. The webhook secret is used to sign the recorded event
// fixtures through the real, unmodified verification path — there is no
// test-only branch that skips verification.
const (
	testWebhookSecret = "whsec_integration_test_secret"
	testPriceStarter  = "price_test_starter"
	testPricePro      = "price_test_pro"
)

type harness struct {
	t      *testing.T
	db     *testutil.DB
	rdb    *redis.Client
	store  *auth.Store
	mailer *auth.RecordingMailer
	srv    *httptest.Server
	client *http.Client
	origin string

	// Media, populated only when harnessOpts.withMedia is set.
	minio       testutil.ObjectStore
	storage     blob.Store
	mediaStore  *media.Store
	mediaWorker *media.Worker
	asynq       *asynq.Client
	inspector   *asynq.Inspector

	// CSV import/export, populated only when harnessOpts.withCSV is set.
	objects      blob.Store
	importStore  *importer.Store
	importWorker *importer.Worker
	exportStore  *exporter.Store
	exportWorker *exporter.Worker
	slots        *importer.Slots

	// Billing, populated only when harnessOpts.withBilling is set. The Stripe
	// client is always the stub: the webhook re-fetches the authoritative
	// object, so an integration test that feeds a recorded fixture must stub
	// GetSubscription.
	stripe        *billing.StubClient
	billingStore  *billing.Store
	billingWorker *billing.Worker
	billingSecret string
	// billingProvider is the constructed adapter. Tests that need to call the
	// port directly (SetPlan, Cancel, the conformance suite) use it.
	billingProvider billing.Provider
	// billingNow is the store's clock. Advancing it is how BIL-T04 crosses a
	// seven-day grace window without sleeping for a week.
	billingNow *fakeClock
}

// fakeClock is a settable clock shared with billing.Store.SetClock.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

type harnessOpts struct {
	ipLimit   int
	userLimit int
	mailLimit int
	// withMedia starts MinIO and mounts the media routes. Off by default so the
	// suites that do not need object storage do not pay for the container.
	withMedia bool
	// withCSV starts MinIO and mounts the import/export routes and workers.
	withCSV bool
	// withBilling mounts the billing routes and the public Stripe webhook,
	// backed by the stub Stripe client. No object storage is needed.
	withBilling bool
	// billingProvider is BILLING_PROVIDER. Empty means "stripe", so every test
	// written before the port existed keeps exercising the Stripe adapter
	// unchanged — that is BILL-T09's "dormant, not deleted" assertion.
	billingProvider string
}

func newHarness(t *testing.T, opts ...harnessOpts) *harness {
	t.Helper()

	o := harnessOpts{ipLimit: 10000, userLimit: 10000, mailLimit: 1000}
	if len(opts) > 0 {
		if opts[0].ipLimit > 0 {
			o.ipLimit = opts[0].ipLimit
		}
		if opts[0].userLimit > 0 {
			o.userLimit = opts[0].userLimit
		}
		if opts[0].mailLimit > 0 {
			o.mailLimit = opts[0].mailLimit
		}
		o.withMedia = opts[0].withMedia
		o.withCSV = opts[0].withCSV
		o.withBilling = opts[0].withBilling
		o.billingProvider = opts[0].billingProvider
	}
	if o.billingProvider == "" {
		o.billingProvider = billing.ProviderStripe
	}

	d := testutil.NewDB(t)
	rdb := testutil.NewRedis(t)

	codec, err := web.NewTokenCodec([]byte("0123456789abcdef0123456789abcdef"), "test")
	if err != nil {
		t.Fatalf("codec: %v", err)
	}
	mailer := &auth.RecordingMailer{}
	store := auth.NewStore(d.Pool, rdb, codec, mailer, o.mailLimit)

	h := &harness{t: t, db: d, rdb: rdb, store: store, mailer: mailer}

	// The server URL is only known after Start, so build the router with a
	// placeholder origin and rewrite it once the listener is up.
	srv := httptest.NewUnstartedServer(nil)
	srv.Start()
	t.Cleanup(srv.Close)
	h.srv = srv
	h.origin = srv.URL

	cfg := config.Config{
		Env:             "test",
		AllowedOrigins:  []string{srv.URL},
		AppBaseURL:      srv.URL,
		RateLimitIP:     o.ipLimit,
		RateLimitUser:   o.userLimit,
		RateLimitMail:   o.mailLimit,
		PastDueGrace:    7 * 24 * time.Hour,
		InsecureCookies: true, // httptest serves over http; __Host- semantics are unit-tested
	}
	handler := auth.NewHandler(store, auth.NewGoogleClient(auth.GoogleConfig{}, rdb),
		web.CookieWriter{Insecure: true}, srv.URL, cfg.AllowedOrigins)

	deps := server.Deps{
		Config: cfg, Pool: d.Pool, Redis: rdb, Codec: codec, Store: store, Auth: handler,
		InviteMailer: mailer,
	}

	if o.withMedia || o.withCSV {
		h.minio = testutil.NewMinIO(t)

		// ONE store for media, imports and exports — the whole point of the
		// blob port. MinIO offers no SSE-S3 out of the box, so the presign
		// policy pins everything except encryption here; production keeps
		// AES256, and OpenValidated is what refuses a driver that cannot.
		storage, err := blob.OpenValidated(blob.Config{
			Bucket: h.minio.Bucket, Region: h.minio.Region,
			Endpoint: h.minio.Endpoint, PathStyle: true,
			AccessKey: h.minio.AccessKey, SecretKey: h.minio.SecretKey,
			CDNBaseURL: h.minio.Endpoint + "/" + h.minio.Bucket,
			SSE:        "",
			PresignTTL: 5 * time.Minute,
		})
		if err != nil {
			t.Fatalf("blob store: %v", err)
		}
		if err := storage.EnsureBucket(context.Background()); err != nil {
			t.Fatalf("create bucket: %v", err)
		}

		redisOpt := asynq.RedisClientOpt{Addr: rdb.Options().Addr, DB: rdb.Options().DB}
		h.asynq = asynq.NewClient(redisOpt)
		t.Cleanup(func() { _ = h.asynq.Close() })
		h.inspector = asynq.NewInspector(redisOpt)
		t.Cleanup(func() { _ = h.inspector.Close() })

		h.storage = storage
		h.mediaStore = media.NewStore(d.Pool)
		h.mediaWorker = media.RegisterTasks(asynq.NewServeMux(), media.Deps{
			Pool: d.Pool, Store: h.mediaStore, Storage: storage,
			Client: h.asynq, Concurrency: 2,
		})

		if o.withMedia {
			deps.Media = media.NewHandler(h.mediaStore, storage,
				media.NewIntents(rdb), h.asynq, web.NewLimiter(rdb))
			deps.MediaCDNHost = storage.CDNHost()
		}
	}

	if o.withCSV {
		// The same store media uses. CSV keeps its own key derivation, size cap
		// and TTL — those are the caller's policy — but there is one client.
		objects := h.storage
		h.objects = objects
		h.slots = importer.NewSlots(rdb)
		h.importStore = importer.NewStore(d.Pool)
		h.exportStore = exporter.NewStore(d.Pool)

		// The workers are registered against a THROWAWAY mux: the tests drive
		// their handlers directly rather than running an asynq server, so a job
		// runs exactly when the test says it does.
		h.importWorker = importer.RegisterTasks(asynq.NewServeMux(), importer.Deps{
			Pool: d.Pool, Store: h.importStore, Objects: objects,
			Client: h.asynq, Slots: h.slots, Concurrency: 2,
		})
		h.exportWorker = exporter.RegisterTasks(asynq.NewServeMux(), exporter.Deps{
			Pool: d.Pool, Store: h.exportStore, Objects: objects,
			Client: h.asynq, Slots: h.slots, Concurrency: 2,
		})
		h.importWorker.OnStuckExport(h.exportWorker.ReapHook())

		deps.Importer = importer.NewHandler(h.importStore, objects,
			importer.NewIntents(rdb), h.slots, h.asynq, web.NewLimiter(rdb))
		deps.Exporter = exporter.NewHandler(h.exportStore, objects,
			h.slots, h.asynq, web.NewLimiter(rdb))
	}

	if o.withBilling {
		// Under `manual` the price map is EMPTY and no Stripe client is built —
		// the exact shape cmd/api takes on a free deployment. NewPriceMap fails
		// closed by design, so calling it there would make a free boot refuse.
		prices := billing.EmptyPriceMap()
		if o.billingProvider == billing.ProviderStripe {
			m, err := billing.NewPriceMap(map[plan.Code]string{
				plan.CodeStarter: testPriceStarter,
				plan.CodePro:     testPricePro,
			})
			if err != nil {
				t.Fatalf("billing price map: %v", err)
			}
			prices = m
		}
		h.stripe = billing.NewStubClient()
		h.billingSecret = testWebhookSecret
		h.billingNow = &fakeClock{t: time.Now().UTC()}
		h.billingStore = billing.NewStore(d.Pool, prices, cfg.PastDueGrace)
		h.billingStore.SetClock(h.billingNow.Now)
		// A THROWAWAY mux, as elsewhere in this harness: the test drives the
		// reconciler directly rather than running an asynq server, so a sweep
		// runs exactly when the test says it does.
		h.billingWorker = billing.RegisterTasks(asynq.NewServeMux(), billing.Deps{
			Store: h.billingStore, Client: h.stripe,
		})
		// The Stripe client is passed only on the stripe branch, so the manual
		// harness proves NewHandler tolerates a nil Client exactly as a free
		// deployment does.
		var client billing.Client
		if o.billingProvider == billing.ProviderStripe {
			client = h.stripe
		}
		provider, err := billing.NewProvider(billing.ProviderConfig{
			Name:           o.billingProvider,
			AppBaseURL:     srv.URL,
			WebhookSecrets: []string{testWebhookSecret},
			Prices:         prices,
		}, h.billingStore, client)
		if err != nil {
			t.Fatalf("billing provider %q: %v", o.billingProvider, err)
		}
		h.billingProvider = provider
		deps.Billing = billing.NewHandler(h.billingStore, client, prices, provider, billing.Config{
			AppBaseURL:     srv.URL,
			WebhookSecrets: []string{testWebhookSecret},
			OrgRateLimit:   1000,
		}, web.NewLimiter(rdb))
	}

	srv.Config.Handler = server.New(deps)

	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatalf("cookiejar: %v", err)
	}
	h.client = &http.Client{
		Jar: jar,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	return h
}

// response is a decoded API response.
type response struct {
	Status  int
	Body    []byte
	Headers http.Header
}

// JSON decodes the body into dst.
func (r response) JSON(t *testing.T, dst any) {
	t.Helper()
	if err := json.Unmarshal(r.Body, dst); err != nil {
		t.Fatalf("decode body %s: %v", r.Body, err)
	}
}

// APIError is the decoded error envelope.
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

// do issues a request with the shared cookie jar, setting Origin and the CSRF
// header from the jar exactly as the browser client does.
func (h *harness) do(method, path string, body any) response {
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
	if token := h.csrfToken(); token != "" {
		req.Header.Set(web.HeaderCSRF, token)
	}

	resp, err := h.client.Do(req)
	if err != nil {
		h.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return response{Status: resp.StatusCode, Body: raw, Headers: resp.Header}
}

// doWith is do() with a hook that can tamper with the request, for negative
// CSRF and origin tests.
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
	if token := h.csrfToken(); token != "" {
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

// postRaw issues a request with NO cookie jar, NO Origin and NO CSRF header —
// exactly what Stripe's servers send. It is how the webhook tests prove the
// route is reachable without a session and without CSRF, and that its only
// gate is the signature.
func (h *harness) postRaw(path string, body []byte, headers map[string]string) response {
	h.t.Helper()

	req, err := http.NewRequest(http.MethodPost, h.srv.URL+path, bytes.NewReader(body))
	if err != nil {
		h.t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}

	// A bare client: no jar, so no session and no CSRF cookie can leak in.
	resp, err := (&http.Client{}).Do(req)
	if err != nil {
		h.t.Fatalf("POST %s: %v", path, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return response{Status: resp.StatusCode, Body: raw, Headers: resp.Header}
}

// setRefreshCookie replaces just the refresh cookie in the jar, simulating a
// thief replaying a token they captured earlier.
func (h *harness) setRefreshCookie(value string) {
	h.t.Helper()
	req, _ := http.NewRequest(http.MethodGet, h.srv.URL, nil)
	existing := h.client.Jar.Cookies(req.URL)
	out := make([]*http.Cookie, 0, len(existing))
	for _, c := range existing {
		if c.Name == web.CookieRefresh || c.Name == web.BareCookieName(web.CookieRefresh) {
			continue
		}
		out = append(out, &http.Cookie{Name: c.Name, Value: c.Value, Path: "/"})
	}
	// The harness serves over http, so the server writes the bare names.
	out = append(out, &http.Cookie{Name: web.BareCookieName(web.CookieRefresh), Value: value, Path: "/"})
	// /auth/refresh is CSRF-checked, and a caller replaying a refresh cookie
	// would carry the readable CSRF cookie too. Make sure one exists.
	if h.csrfToken() == "" {
		out = append(out, &http.Cookie{
			Name:  web.BareCookieName(web.CookieCSRF),
			Value: "replayed-csrf-token",
			Path:  "/",
		})
	}
	h.client.Jar.SetCookies(req.URL, out)
}

// csrfToken reads the CSRF cookie out of the jar.
func (h *harness) csrfToken() string {
	return h.cookie(web.CookieCSRF)
}

// cookie reads a session cookie by its canonical __Host- name, falling back to
// the bare name the server writes when Secure is off (as here, over http).
func (h *harness) cookie(name string) string {
	req, _ := http.NewRequest(http.MethodGet, h.srv.URL, nil)
	jar := h.client.Jar.Cookies(req.URL)
	for _, want := range []string{name, web.BareCookieName(name)} {
		for _, c := range jar {
			if c.Name == want {
				return c.Value
			}
		}
	}
	return ""
}

// clearCookies drops every cookie, simulating a fresh browser.
func (h *harness) clearCookies() {
	jar, _ := cookiejar.New(nil)
	h.client.Jar = jar
}

// signup registers a user and returns the verification token captured by the
// recording mailer.
func (h *harness) signup(fullName, email, orgName string) (response, string) {
	h.t.Helper()
	resp := h.do(http.MethodPost, "/v1/auth/signup", map[string]any{
		"full_name": fullName, "email": email,
		"password": testPassword, "organization_name": orgName,
	})
	token := ""
	if m, ok := h.mailer.Last("verification"); ok {
		token = m.Token
	}
	return resp, token
}

// signupAndVerify produces a fully usable, logged-in account.
func (h *harness) signupAndVerify(fullName, email, orgName string) {
	h.t.Helper()
	resp, token := h.signup(fullName, email, orgName)
	if resp.Status != http.StatusCreated {
		h.t.Fatalf("signup: status %d body %s", resp.Status, resp.Body)
	}
	if token == "" {
		h.t.Fatal("no verification token captured")
	}
	if v := h.do(http.MethodPost, "/v1/auth/verify-email",
		map[string]string{"token": token}); v.Status != http.StatusOK {
		h.t.Fatalf("verify-email: status %d body %s", v.Status, v.Body)
	}
}

// login signs in with the shared test password.
func (h *harness) login(email string) response {
	h.t.Helper()
	return h.do(http.MethodPost, "/v1/auth/login",
		map[string]string{"email": email, "password": testPassword})
}

// userIDOf looks up a seeded/created user by email using the admin pool.
func (h *harness) userIDOf(email string) uuid.UUID {
	h.t.Helper()
	var id uuid.UUID
	if err := h.db.AdminPool.QueryRow(context.Background(),
		`select id from users where email = $1::citext`, email).Scan(&id); err != nil {
		h.t.Fatalf("userIDOf(%s): %v", email, err)
	}
	return id
}

func (h *harness) orgIDOf(slug string) uuid.UUID {
	h.t.Helper()
	var id uuid.UUID
	if err := h.db.AdminPool.QueryRow(context.Background(),
		`select id from organizations where slug = $1::citext`, slug).Scan(&id); err != nil {
		h.t.Fatalf("orgIDOf(%s): %v", slug, err)
	}
	return id
}

func (h *harness) exec(sql string, args ...any) {
	h.t.Helper()
	if _, err := h.db.AdminPool.Exec(context.Background(), sql, args...); err != nil {
		h.t.Fatalf("exec %q: %v", sql, err)
	}
}
