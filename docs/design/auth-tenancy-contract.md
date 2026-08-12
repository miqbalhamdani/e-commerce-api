# `auth-tenancy` — Foundation Contract

**Status:** Implemented (wave 1). Module `github.com/escape/e-commerce-api`, Go 1.23+.
**Audience:** the categories, products and media backends, and phase-3 frontend.

> **Start with the cheat sheets.** `CHEATSHEET-api-conventions.md` +
> `CHEATSHEET-backend.md` carry everything a feature agent needs to begin, in ~200
> lines instead of 750. Come here for a signature they omit, a payload shape, or the
> reasoning behind a rule.

> This file is the interface. Code against it. You should never need to open
> `db/`, `web/`, `plan/`, `activity/` or `auth/` source to build on this
> foundation. If something you need is missing here, that is a bug in this file
> — say so rather than reading around it.

---

## 0. What you get, in one screen

| Package | Import path | Gives you |
|---|---|---|
| `db` | `github.com/escape/e-commerce-api/db` | pgx pool, `WithTenantTx*`, error classifiers |
| `web` | `.../web` | error envelope, `Decode`, pagination, identity, middleware, rate limiter |
| `plan` | `.../plan` | embedded `plans.json`, `CheckLimit`, `Usage` |
| `activity` | `.../activity` | `Record`, `RecordBatch` |
| `auth` | `.../auth` | the 10 endpoints, and the **worker tenant-context helpers** |

Dependency direction, enforced: `db` → nothing · `web` → `db` · `plan`,`activity` → `web`,`db` · features → all four. Never the reverse.

Rules that are law, not style:
1. One folder per feature: `handler.go` + `store.go`.
2. Handlers never write SQL. Stores never touch `http.ResponseWriter`.
3. `db.WithTenantTx` is the only way a store gets a `pgx.Tx`.
4. Cross-tenant access is **404**, never 403.

---

## 1. `db` — transactions and tenancy

```go
func WithTenantTx[T any](ctx context.Context, pool *pgxpool.Pool, fn func(pgx.Tx) (T, error)) (T, error)
func WithTenantTxAs[T any](ctx context.Context, pool *pgxpool.Pool, orgID, userID uuid.UUID, fn func(pgx.Tx) (T, error)) (T, error)
func WithTx[T any](ctx context.Context, pool *pgxpool.Pool, fn func(pgx.Tx) (T, error)) (T, error)

func WithOrg(ctx context.Context, orgID, userID uuid.UUID) context.Context
func OrgFrom(ctx context.Context)  (uuid.UUID, bool)
func UserFrom(ctx context.Context) (uuid.UUID, bool)

var ErrNoTenant error   // WithTenantTx with no org in context; web.ErrorFrom maps it to 401

func IsUniqueViolation(err error, constraint string) bool  // "" matches any 23505; otherwise substring match on the constraint name
func IsForeignKeyViolation(err error) bool
func IsCheckViolation(err error) bool
func IsNoRows(err error) bool
func ConstraintName(err error) string
func PgError(err error) (*pgconn.PgError, bool)

func Open(ctx context.Context, cfg Config) (*pgxpool.Pool, error)
func Health(ctx context.Context, pool *pgxpool.Pool) error
```

**Exact behaviour of `WithTenantTx*`:**

```
BEGIN;
select set_config('app.current_org', $1, true),      -- parameterised, transaction-local
       set_config('app.current_user', $2, true);
<fn>
COMMIT;                                              -- any error or panic -> ROLLBACK
```

- `set_config(..., true)` — **never** a string-interpolated `SET LOCAL`. There is no injection path into the tenant variable.
- Transaction-local means a pooled connection carries no tenant state back to the pool. Verified by ISO-T03.
- **Nested calls are not supported.** One handler → one store call → one transaction. If you need two operations atomically, do both inside one `fn`.
- `WithTx` sets no tenant variable. Use it **only** for the three non-RLS tables: `users`, `refresh_tokens`, `one_time_tokens`.

**Gotcha that cost us a real bug:** returning an error from `fn` rolls the transaction back. If a code path must persist writes *and* then report failure to the caller (e.g. revoking a stolen token family and still answering 401), return the outcome as **data**, commit, and construct the error after `WithTenantTx` returns.

Inside `fn`, SQL may write `organization_id` as `app_current_org()` and may omit the tenant predicate on reads — RLS covers it — but **still write the predicate** for defence in depth and index use.

---

## 2. `web` — errors

```go
type ErrorCode string
const (
    CodeValidation      ErrorCode = "VALIDATION_ERROR"
    CodeUnauthenticated ErrorCode = "UNAUTHENTICATED"
    CodePlanLimit       ErrorCode = "PLAN_LIMIT_REACHED"
    CodeForbidden       ErrorCode = "FORBIDDEN"
    CodeNotFound        ErrorCode = "NOT_FOUND"
    CodeConflict        ErrorCode = "CONFLICT"
    CodeRateLimited     ErrorCode = "RATE_LIMITED"
    CodeUnavailable     ErrorCode = "UNAVAILABLE"
    CodeInternal        ErrorCode = "INTERNAL"
)

type FieldIssue struct {
    Field string `json:"field"`
    Issue string `json:"issue"`
}

type PlanLimitDetails struct {
    Resource string `json:"resource"`
    Used     int    `json:"used"`
    Limit    *int   `json:"limit"`   // null = unlimited
    Plan     string `json:"plan"`
}

type APIError struct {
    Status  int       `json:"-"`
    Code    ErrorCode `json:"code"`
    Message string    `json:"message"`
    Details any       `json:"details,omitempty"`
}
func (e *APIError) Error() string
func (e *APIError) Unwrap() error

// Constructors — stores return these; handlers pass them to ErrorFrom.
func Validation(msg string, issues ...FieldIssue) *APIError        // 400
func Unauthenticated(msg string) *APIError                         // 401
func PlanLimit(resource string, used int, limit *int, plan string) *APIError // 402
func Forbidden(msg string) *APIError                               // 403
func ForbiddenWith(msg string, details any) *APIError              // 403 + details
func NotFound(resource string) *APIError                           // 404
func Conflict(msg string, details any) *APIError                   // 409
func RateLimited(retryAfter int) *APIError                         // 429 + Retry-After
func Unavailable() *APIError                                       // 503
func Internal(err error) *APIError                                 // 500, cause logged only

// Handlers use exactly one of these two.
func ErrorFrom(w http.ResponseWriter, r *http.Request, err error)
func Error(w http.ResponseWriter, r *http.Request, status int, err error)
```

### Wire envelope — canonical

```json
{ "error": { "code": "VALIDATION_ERROR",
             "message": "SKU must be unique within your organization.",
             "details": [{ "field": "sku", "issue": "already_exists" }] } }
```

### Full HTTP code table

| HTTP | `code` | When | `details` |
|---|---|---|---|
| 400 | `VALIDATION_ERROR` | schema/validator failure, bad enum, bad page/limit | `[{field, issue}]` |
| 401 | `UNAUTHENTICATED` | missing/expired/invalid access cookie, epoch mismatch, bad credentials, no tenant | `null` |
| 402 | `PLAN_LIMIT_REACHED` | `plan.CheckLimit` failed | `{resource, used, limit, plan}` |
| 403 | `FORBIDDEN` | role insufficient, CSRF mismatch, org read-only, unverified email at login | `{required_roles:[...]}` / `{issue:"..."}` |
| 404 | `NOT_FOUND` | row absent **or** outside tenant | `null` |
| 409 | `CONFLICT` | unique violation, business conflict (last admin, has children) | free-form object or `[{field, issue}]` |
| 429 | `RATE_LIMITED` | limiter tripped; `Retry-After` header set | `{retry_after}` |
| 503 | `UNAVAILABLE` | deadline exceeded | `null` |
| 500 | `INTERNAL` | anything else; message is always `"Something went wrong."` | `{request_id}` |

### `ErrorFrom` mapping, in order

`*APIError` → as-is · `db.ErrNoTenant` → 401 · `pgx.ErrNoRows` → 404 · `23505` → 409 `[{field, issue:"already_exists"}]` · `23503` → 409 `[{field, issue:"invalid_reference"}]` · `context.DeadlineExceeded` → 503 · anything else → 500 with the cause logged, **never** returned.

A 500 body never contains the underlying error string. Verified by test.

### Known `issue` strings

`required` · `too_short` · `too_long` · `too_small` · `too_large` · `invalid_email` · `invalid_uuid` · `invalid_url` · `unsupported_value` · `unknown_field` · `malformed_json` · `invalid_type` · `too_large` (body) · `already_exists` · `invalid_reference` · `too_common` · `invalid_or_expired` · `csrf_invalid` · `org_read_only` · `email_not_verified` · `last_admin` · `invitation_mismatch` · `already_member`

---

## 3. `web` — requests and responses

```go
const MaxBodyBytes int64 = 1 << 20   // 1 MiB cap on every JSON body

func Decode(r *http.Request, dst any) error   // cap + DisallowUnknownFields + validator; returns a ready 400
func Validate(dst any) error                  // validator only, for already-populated structs
func Validator() *validator.Validate          // register custom rules at init time

func JSON(w http.ResponseWriter, status int, v any)
func NoContent(w http.ResponseWriter)                  // 204
func Collection[T any](w http.ResponseWriter, items []T) // 200 {"data":[...]} — no meta
func Page[T any](w http.ResponseWriter, data []T, m Meta) // 200 {"data":[...],"meta":{...}}

type Meta struct {
    Page       int `json:"page"`
    Limit      int `json:"limit"`
    Total      int `json:"total"`
    TotalPages int `json:"total_pages"`
}
type List[T any] struct {
    Data []T  `json:"data"`
    Meta Meta `json:"meta"`
}

type PageParams struct{ Page, Limit int }
func ParsePage(r *http.Request) (PageParams, error)
func (p PageParams) Offset() int
func NewMeta(p PageParams, total int) Meta

var AllowedLimits = []int{25, 50, 100}
const DefaultPage, DefaultLimit = 1, 25
```

Pagination contract: `?page=1&limit=25`. `page ≥ 1`. `limit ∈ {25,50,100}`, anything else → `400 {field:"limit", issue:"unsupported_value"}`; a bad page → `{field:"page", issue:"must_be_positive_integer"}`. `total_pages = ceil(total/limit)`, minimum `1`. A page past the end is an empty `data` array with correct meta — **not** a 404. `data` never serialises as `null`.

`Decode` rejects: a non-`application/json` Content-Type, bodies over 1 MiB, unknown fields, trailing content after the object.

---

## 4. `web` — identity, middleware, rate limiting

```go
type Role string
const (
    RoleAdmin   Role = "admin"
    RoleManager Role = "manager"
    RoleViewer  Role = "viewer"
)
func (r Role) Valid() bool

type Identity struct {
    UserID    uuid.UUID
    OrgID     uuid.UUID
    Role      Role
    SessionID uuid.UUID // refresh family_id
    Email     string
    Epoch     int
    ReadOnly  bool      // organization is past_due beyond grace
}

func WithIdentity(ctx context.Context, ident Identity) context.Context
func Ident(ctx context.Context) (Identity, bool)
func MustIdent(ctx context.Context) Identity   // panics outside an authenticated route
func RequestIDOf(ctx context.Context) string
func ClientIP(ctx context.Context) string
func ClaimsOf(ctx context.Context) (*Claims, bool)
```

### Middleware

```go
func RequestID(next http.Handler) http.Handler
func RealIP(next http.Handler) http.Handler
func Recoverer(next http.Handler) http.Handler
func SecureHeaders(next http.Handler) http.Handler
func CORS(origins []string) func(http.Handler) http.Handler

type EpochFunc func(ctx context.Context, userID uuid.UUID) (int, error)
func Authenticate(codec *TokenCodec, epoch EpochFunc) func(http.Handler) http.Handler

type TenantConfig struct{ PastDueGrace time.Duration }   // default 7 days
func Tenant(pool *pgxpool.Pool, cfg TenantConfig) func(http.Handler) http.Handler

func ReadOnlyGuard(next http.Handler) http.Handler
func RequireRole(roles ...Role) func(http.Handler) http.Handler
func CSRF(allowedOrigins []string) func(http.Handler) http.Handler
func CheckCSRF(r *http.Request, allowed map[string]struct{}) error

func NewLimiter(rdb *redis.Client) *Limiter
func RateLimitUser(l *Limiter, limit int) func(http.Handler) http.Handler  // fails OPEN
func RateLimitIP(l *Limiter, limit int) func(http.Handler) http.Handler    // fails CLOSED
func (l *Limiter) Allow(ctx context.Context, key string, limit int, window time.Duration) (bool, int, error)
func (l *Limiter) AllowEmail(ctx context.Context, email string, limit int) error
func HashEmail(email string) string
```

**Fixed chain order on the authenticated group:**

```
Authenticate -> RateLimitUser -> CSRF -> Tenant -> (ReadOnlyGuard) -> RequireRole
```

Rate limiting sits after auth so the key can be the user id; the public auth routes get `RateLimitIP` instead.

**Guarantees on any route mounted in the authenticated group:** `MustIdent(ctx)` is populated with a valid `Role`, `db.OrgFrom(ctx)` and `db.UserFrom(ctx)` are set, and the CSRF check has already passed for mutations.

### Mounting a wave-2 route

```go
r.Group(func(r chi.Router) {
    r.Use(web.Authenticate(codec, store.Epoch))
    r.Use(web.RateLimitUser(limiter, cfg.RateLimitUser))
    r.Use(web.CSRF(cfg.AllowedOrigins))
    r.Use(web.Tenant(pool, web.TenantConfig{PastDueGrace: cfg.PastDueGrace}))

    r.With(web.RequireRole(web.RoleAdmin, web.RoleManager, web.RoleViewer)).
        Get("/products", products.List)
    r.With(web.ReadOnlyGuard).
        With(web.RequireRole(web.RoleAdmin, web.RoleManager)).
        Post("/products", products.Create)
})
```

`RequireRole` is a **variadic allowlist with no hierarchy**. There is no implicit "admin can do anything" — every route names its roles so the RBAC matrix is greppable.

### RBAC matrix — mount exactly these

| Capability | Routes | admin | manager | viewer |
|---|---|:--:|:--:|:--:|
| View catalog | `GET /products`, `/categories`, `/dashboard/stats`, `/products/:id/activity` | ✅ | ✅ | ✅ |
| Create/edit/delete products & categories | `POST/PATCH/PUT/DELETE /products*`, `/categories*` | ✅ | ✅ | 403 |
| Bulk actions | `POST /products/bulk` | ✅ | ✅ | 403 |
| Media upload/register/delete | `/media/*`, `/products/:id/images/reorder` | ✅ | ✅ | 403 |
| CSV import | `POST /imports`, `GET /imports*` | ✅ | ✅ | 403 |
| CSV export | `POST /exports`, `GET /exports/:id` | ✅ | ✅ | ✅ |
| Org profile read | `GET /organization` | ✅ | ✅ | ✅ |
| Org settings update | `PATCH /organization` | ✅ | 403 | 403 |
| Members & invitations | `/members*`, `/invitations*` (except `accept`) | ✅ | 403 | 403 |
| Billing | `/billing*` (except `webhooks/stripe`) | ✅ | 403 | 403 |
| Session self-service | `/auth/me`, `/auth/logout`, `/auth/refresh` | ✅ | ✅ | ✅ |

Mount `web.ReadOnlyGuard` on every mutating group **except** `/billing*` and `/auth*`.

### Cookies and tokens

```go
const (
    CookieAccess  = "__Host-at"
    CookieRefresh = "__Host-rt"
    CookieCSRF    = "__Host-csrf"
    HeaderCSRF    = "X-CSRF-Token"
)
const (
    AccessTTL  = 15 * time.Minute
    RefreshTTL = 30 * 24 * time.Hour
)

func NewOpaqueToken() (string, error)   // 32 random bytes, base64url
func HashToken(token string) string     // sha256 hex — store this, never the plaintext
func HashCSRF(token string) string

type CookieWriter struct{ Insecure bool }   // Insecure is local dev only
func (cw CookieWriter) SetSession(w http.ResponseWriter, access, refresh, csrf string)
func (cw CookieWriter) ClearSession(w http.ResponseWriter)

func NewTokenCodec(secret []byte, kid string) (*TokenCodec, error)   // secret >= 32 bytes
func (c *TokenCodec) SignAccess(userID, orgID, sid uuid.UUID, epoch int, email, csrfToken string) (string, error)
func (c *TokenCodec) ParseAccess(raw string) (*Claims, error)
```

Access JWT claims (HS256, `kid` header):

```jsonc
{ "sub": "<user_id>", "org": "<org_id>", "sid": "<refresh family_id>",
  "epoch": 3, "csrf": "<sha256 hex of the csrf cookie>", "email": "…",
  "iat": …, "nbf": …, "exp": …, "jti": "…", "iss": "e-commerce-api", "aud": "back-office" }
```

**`role` is deliberately absent.** It is resolved per request from `memberships`, so a role change is live on the next request and a removed member is 401 immediately. Do not add it.

CSRF is double-submit **plus** session binding: the header must equal the cookie *and* `sha256(header)` must equal the token's `csrf` claim. `Origin` (falling back to `Referer`) must be in the allowlist; a missing Origin on a state-changing request is rejected.

---

## 5. `plan` — limits

`plan/plans.json` is the **single source of truth** for the whole product. Go `go:embed`s it; `e-commerce-web/lib/plans.json` is a byte-identical mirror and `TestWebMirrorIsIdentical` fails the build on drift.

```json
{
  "version": 1,
  "plans": [
    { "id": "free",    "label": "Free",    "priceMonthlyCents": 0,
      "maxProducts": 50,    "maxCategories": 10,   "maxUsers": 1  },
    { "id": "starter", "label": "Starter", "priceMonthlyCents": 1900,
      "maxProducts": 1000,  "maxCategories": null, "maxUsers": 3  },
    { "id": "pro",     "label": "Pro",     "priceMonthlyCents": 4900,
      "maxProducts": 10000, "maxCategories": null, "maxUsers": 10 }
  ]
}
```

- `priceMonthlyCents` is an **integer number of cents**. Never a float, never dollars.
- `null` means **unlimited**.
- `id` doubles as the public URL slug (`/pricing/<id>`) and matches the `plan_code` enum in Postgres.
- Order is display order, cheapest first.

```go
type Code string
const (CodeFree Code = "free"; CodeStarter Code = "starter"; CodePro Code = "pro")

type Resource string
const (
    ResourceProducts   Resource = "products"
    ResourceCategories Resource = "categories"
    ResourceUsers      Resource = "users"
)

type Plan struct {
    ID                Code   `json:"id"`
    Label             string `json:"label"`
    PriceMonthlyCents int    `json:"priceMonthlyCents"`
    MaxProducts       *int   `json:"maxProducts"`
    MaxCategories     *int   `json:"maxCategories"`
    MaxUsers          *int   `json:"maxUsers"`
}
func (p Plan) Limit(r Resource) *int

func All() []Plan
func For(code string) Plan   // unknown/canceled -> Free
func Raw() []byte            // the embedded bytes, served by GET /v1/plans

// Run INSIDE the caller's transaction, BEFORE the INSERT.
func CheckLimit(ctx context.Context, tx pgx.Tx, r Resource) error
func CheckLimitN(ctx context.Context, tx pgx.Tx, r Resource, n int) error   // bulk / CSV import
func Usage(ctx context.Context, tx pgx.Tx) (map[Resource]UsageEntry, error)
func Current(ctx context.Context, tx pgx.Tx) (Plan, error)

type UsageEntry struct {
    Used  int  `json:"used"`
    Limit *int `json:"limit"`
}

// Override the usage query for a resource you own.
func RegisterCount(r Resource, table, query string)
```

`CheckLimit` reads `subscriptions.plan` for the current org (RLS-scoped, so it takes no org argument), counts the resource, and returns `nil` or a ready-made `*web.APIError` (402). Just `return err` from your store — `web.ErrorFrom` renders it.

**Default count queries** are `select count(*) from products | categories | memberships`. The table is probed with `to_regclass` first, so a resource whose migration has not run yet counts as zero instead of aborting your transaction.

> **products feature:** if you soft-delete, call this in an `init()`, or Free-plan tenants will be blocked by rows they already deleted:
> ```go
> func init() {
>     plan.RegisterCount(plan.ResourceProducts, "products",
>         `select count(*) from products where deleted_at is null`)
> }
> ```

A `canceled` subscription reverts to Free limits: existing data is retained, creation past Free is blocked. Counting inside the insert transaction permits a small over-count under concurrency; that is accepted.

---

## 6. `activity` — audit trail

```go
type EntityType string
const (
    EntityProduct      EntityType = "product"
    EntityCategory     EntityType = "category"
    EntityOrganization EntityType = "organization"
    EntityMember       EntityType = "member"
    EntityMedia        EntityType = "media"
    EntityImport       EntityType = "import"
    EntityExport       EntityType = "export"
)

type Action string
const (
    ActionCreated  Action = "created"
    ActionUpdated  Action = "updated"
    ActionDeleted  Action = "deleted"
    ActionArchived Action = "archived"
    ActionRestored Action = "restored"
    ActionImported Action = "imported"
    ActionExported Action = "exported"
)

type Change struct {
    Old any `json:"old"`
    New any `json:"new"`
}
type Diff map[string]Change

type Entry struct {
    EntityType EntityType
    EntityID   uuid.UUID
    Action     Action
    Diff       Diff
}

func Record(ctx context.Context, tx pgx.Tx, entityType EntityType, entityID uuid.UUID, action Action, diff Diff) error
func RecordBatch(ctx context.Context, tx pgx.Tx, entries []Entry) error
```

`organization_id` comes from the RLS session variable; `user_id` from the context. Call `Record` in the **same transaction** as the mutation, so a rolled-back change leaves no log entry. Pass `nil` diff for created/deleted. `Diff` holds only changed fields, values rendered as the API renders them (money as decimal strings). Never log secrets or full request bodies.

These enum values are the complete set in migration 0001. Adding one is `ALTER TYPE ... ADD VALUE` in your own migration.

---

## 7. Worker tenant context — use this, not your own

A background task carries its tenant in its **payload**, not in an HTTP request. This is the generic path for every worker job — thumbnails, CSV import, CSV export, scheduled work.

```go
package auth

type TenantRef struct {
    OrganizationID uuid.UUID `json:"organization_id"`
    UserID         uuid.UUID `json:"user_id"`
    Role           web.Role  `json:"role,omitempty"`
}

func ContextWithOrg(ctx context.Context, orgID, userID uuid.UUID, role web.Role) context.Context
func ContextFromRef(ctx context.Context, ref TenantRef) context.Context

func RunAsTenant[T any](ctx context.Context, pool *pgxpool.Pool, ref TenantRef,
    fn func(ctx context.Context, tx pgx.Tx) (T, error)) (T, error)
```

`ContextWithOrg` populates **both** `db.OrgFrom`/`db.UserFrom` (so `db.WithTenantTx` works and `activity.Record` attributes the action) and `web.Ident`/`web.MustIdent` (so shared helpers that read the identity work unchanged).

Embed `TenantRef` in your task payload and use `RunAsTenant`:

```go
type ThumbnailTask struct {
    auth.TenantRef
    ImageID uuid.UUID `json:"image_id"`
}

func handleThumbnail(ctx context.Context, t *asynq.Task) error {
    var p ThumbnailTask
    if err := json.Unmarshal(t.Payload(), &p); err != nil {
        return fmt.Errorf("bad payload: %w: %w", err, asynq.SkipRetry)
    }
    _, err := auth.RunAsTenant(ctx, pool, p.TenantRef,
        func(ctx context.Context, tx pgx.Tx) (struct{}, error) {
            // RLS-correct: app.current_org is set for this transaction.
            if _, err := tx.Exec(ctx, `update product_images set … where id = $1`, p.ImageID); err != nil {
                return struct{}{}, err
            }
            return struct{}{}, activity.Record(ctx, tx, activity.EntityMedia, p.ImageID, activity.ActionUpdated, nil)
        })
    return err
}
```

Never hand-roll `set_config` in a worker, and never run untenanted SQL there.

The producer fills `TenantRef` from the request identity:

```go
ident := web.MustIdent(r.Context())
task := ThumbnailTask{
    TenantRef: auth.TenantRef{OrganizationID: ident.OrgID, UserID: ident.UserID, Role: ident.Role},
    ImageID:   img.ID,
}
```

---

## 8. Database — migration 0001 and the RLS template

### Roles

| Role | Attributes | Purpose |
|---|---|---|
| `app_owner` | NOLOGIN | owns every table; migrations 0002+ run as this role |
| `app_definer` | NOLOGIN, **BYPASSRLS** | owns the `SECURITY DEFINER` functions only (four here, seven in total — see below) |
| `app_rw` | LOGIN, NOSUPERUSER, **NOBYPASSRLS**, owns nothing | the role the API connects as |

Migration 0001 must run as a **superuser** (it creates roles). Session defaults on `app_rw`: `statement_timeout=15s`, `idle_in_transaction_session_timeout=30s`, `lock_timeout=5s`.

### Tables owned by 0001

`users` · `organizations` · `memberships` · `invitations` · `subscriptions` · `activity_logs` · `refresh_tokens` · `one_time_tokens`

RLS-protected: `organizations`, `memberships`, `invitations`, `subscriptions`, `activity_logs`.
**Not** RLS-protected (keyed by user, gated by a token secret): `users`, `refresh_tokens`, `one_time_tokens`.

Extensions available: `citext`, `pg_trgm`, `pgcrypto`.

Enums available: `member_role`, `invitation_status`, `plan_code`, `subscription_status`, `otp_purpose`, `activity_action`, `activity_entity`.

Helpers available to your migration:

```sql
app_current_org()  RETURNS uuid   -- nullif(current_setting('app.current_org',  true),'')::uuid
app_current_user() RETURNS uuid
set_updated_at()   -- trigger function; attach with BEFORE UPDATE FOR EACH ROW
```

### RLS template — copy verbatim into 0002/0003/0004

```sql
ALTER TABLE <t> ENABLE ROW LEVEL SECURITY;
ALTER TABLE <t> FORCE  ROW LEVEL SECURITY;

CREATE POLICY tenant_isolation ON <t>
  FOR ALL
  TO app_rw
  USING      (organization_id = (SELECT app_current_org()))
  WITH CHECK (organization_id = (SELECT app_current_org()));
```

Why each part matters:
- `current_setting(..., true)` → an unset variable is `NULL` → `col = NULL` is `NULL` → the row is filtered. **Zero rows, never a 42704 error.** This is ISO-T06.
- Wrapping in `(SELECT ...)` makes it an InitPlan evaluated once per query rather than once per row.
- `FOR ALL` covers SELECT/INSERT/UPDATE/DELETE with one policy.
- `FORCE` plus `app_rw` owning nothing means RLS cannot be bypassed by owner privilege.

Also required in your migration:

```sql
GRANT SELECT, INSERT, UPDATE, DELETE ON <t> TO app_rw;
CREATE TRIGGER <t>_set_updated_at BEFORE UPDATE ON <t>
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();   -- if the table has updated_at
CREATE INDEX idx_<t>_org ON <t> (organization_id);    -- always index the tenant key
```

**Cross-tenant join defence (mandated).** Any join table between two tenant-owned entities — `product_categories` is the case in point — must carry its own denormalized `organization_id` with its own `tenant_isolation` policy. Without it, an Org A product can be linked to an Org B category. This is ISO-T04.

### `SECURITY DEFINER` functions — this migration adds four; **seven now exist**

| Function | Returns | Why it exists |
|---|---|---|
| `resolve_membership(p_user uuid, p_org uuid)` | `member_role` | `web.Tenant` must read the caller's role before an org context exists |
| `resolve_pending_invitation(p_email citext, p_token_hash text)` | `(id, organization_id, role, email)` | signup has no org context yet |
| `accept_invitation(p_invitation uuid)` | `boolean` | same |
| `list_user_organizations(p_user uuid)` | `(organization_id, name, slug, logo_url, role, last_used_at)` | the org switcher is inherently cross-tenant |

Each takes an exact key the caller has already proven, returns a bounded result, and is `EXECUTE`-granted only to `app_rw`.

**Updated in wave 3:** three more were added — `csv_reap_stale(interval)` and
`csv_due_queued(interval, int)` in `0005_import_export_jobs.sql`, and
`billing_org_for_customer(text)` in `0006_billing_events.sql`. The reason is
structural, not incidental: under `FORCE ROW LEVEL SECURITY` with a `NOBYPASSRLS`
`app_rw`, **every untenanted background operation silently returns zero rows.**
**The register and the seven containment rules now live in ADR 0025** — read it
before proposing an eighth, and prefer `WithTenantTxAs` / `RunAsTenant` re-entry
first (team-settings needed zero). Any new function must update ADR 0025's table
in the same commit and carry its review comment in the migration.

### Test hooks — extend these, do not fork them

```go
package internal/testutil

func NewDB(t *testing.T) *DB          // Postgres 16 + every migration in lexical order
func NewRedis(t *testing.T) *redis.Client
func SeedTwoOrgs(t *testing.T, d *DB) Seed   // Org A / Org B, each with admin+manager+viewer
func ApplyMigrations(ctx context.Context, pool *pgxpool.Pool) error
func LiveTenantTables(ctx context.Context, pool *pgxpool.Pool) ([]string, error)
func RawQueryAsApp(ctx context.Context, d *DB, sql string, args ...any) (int, error)
func SetPassword(t *testing.T, d *DB, userID uuid.UUID, hash string)

var TenantTables []string   // <-- APPEND YOUR TABLES HERE

type DB struct {
    Pool      *pgxpool.Pool  // connected as app_rw — real RLS
    AdminPool *pgxpool.Pool  // superuser — setup and assertions only
    AppDSN    string
    AdminDSN  string
}
```

**Your obligation as a wave-2 feature:**
1. Append your RLS tables to `testutil.TenantTables`. The whole ISO-T01..T07 suite then covers them with no further work — it globs `migrations/` and probes every live tenant table.
2. Seed at least one row per new table in your own fixture, otherwise the ISO-T06 probe is vacuous (a zero result must prove RLS, not an empty table).
3. `ApplyMigrations` runs every `*.sql` in `migrations/` in lexical order. Shipped so far: `0002_categories.sql`, `0003_products.sql`, `0004_product_images.sql`, `0005_import_export_jobs.sql`, `0006_billing_events.sql` — claim the next free number before you write it. **`golang-migrate` tracks one version integer**: applying `0007` while `0006` is still missing advances the database past `0006`, which is then never applied. Migration-owning features must land in order.

---

## 9. API surface implemented by this feature

Base `/v1`. All bodies JSON. `GET /v1/plans` and `GET /healthz` are public and unauthenticated.

| Method | Path | Auth | Rate limit | CSRF |
|---|---|---|---|---|
| POST | `/auth/signup` | public | 10/min/IP | no |
| POST | `/auth/login` | public | 10/min/IP | no |
| POST | `/auth/refresh` | refresh cookie | 10/min/IP | **yes** (checked in-handler) |
| POST | `/auth/verify-email` | public | 10/min/IP | no |
| POST | `/auth/verify-email/resend` | public | 10/min/IP + 3/hour/email | no |
| POST | `/auth/forgot-password` | public | 10/min/IP + 3/hour/email | no |
| POST | `/auth/reset-password` | public | 10/min/IP | no |
| GET | `/auth/google` | public | 10/min/IP | no |
| GET | `/auth/google/callback` | public | 10/min/IP | no (state param) |
| GET | `/auth/me` | session | 100/min/user | no |
| POST | `/auth/logout` | session | 100/min/user | yes |
| POST | `/invitations/accept` | session | 100/min/user | yes |
| POST | `/onboarding/organization` | session | 100/min/user | yes |
| GET | `/plans` | public | — | no |

### `GET /auth/me` — the frontend session probe

```jsonc
{
  "user": { "id": "…", "email": "jane@acme.com", "full_name": "Jane Doe",
            "email_verified": true, "avatar_url": null },
  "organization": { "id": "…", "name": "Acme Inc", "slug": "acme-inc", "logo_url": null },
  "role": "admin",
  "subscription": { "plan": "free", "status": "active", "current_period_end": null },
  "organizations": [ { "id": "…", "name": "Acme Inc", "role": "admin" } ]
}
```

`organization` is `null` and `role` is `""` only for an OAuth user who has not completed onboarding. `401` when unauthenticated.

### `POST /auth/signup`

```jsonc
// Request — organization_name is REQUIRED unless a pending invitation exists
{ "full_name": "Jane Doe", "email": "jane@acme.com",
  "password": "correct horse battery staple", "organization_name": "Acme Inc",
  "invitation_token": null }

// 201 — new organization
{ "user": {…}, "organization": { "id": "…", "name": "Acme Inc", "slug": "acme-inc" },
  "email_verification": "sent" }

// 201 — joined an existing organization via a pending invitation
{ "user": {…}, "organization": { "id": "<inviting org>", … },
  "email_verification": "sent", "joined_via_invitation": true }
```

`409 CONFLICT [{field:"email", issue:"already_exists"}]` on a taken email — an accepted enumeration risk mandated by the product spec, mitigated by the 10/min/IP limiter. `402` on the invitation path when the inviting organization is at its user quota. **No session cookies are issued** — the user must verify first.

### Other bodies

- `POST /auth/login` → `200` + 3 cookies, body identical to `GET /auth/me`. Wrong password / unknown email / OAuth-only account are byte-identical `401 "Invalid email or password."`. Unverified email → `403 {issue:"email_not_verified"}`.
- `POST /auth/refresh` → `200 {"expires_in": 900}` + 3 fresh cookies. Reuse of a rotated token revokes the whole family, bumps `token_epoch` (killing live access tokens), and answers `401`.
- `POST /auth/logout` → `204`, always.
- `POST /auth/verify-email` → `200 {"verified": true}` + cookies (auto-login). Any failure → `400 {field:"token", issue:"invalid_or_expired", resend_available:true}` — one indistinguishable response.
- `POST /auth/forgot-password` → **always** `202 {"status":"sent"}`.
- `POST /auth/reset-password` → `200 {"reset": true}`, **no cookies**; revokes every session.
- `POST /onboarding/organization` `{name}` → `201 {"organization": {…}}`.
- `POST /invitations/accept` `{token}` → `200 {"organization": {…}}`.

---

## 10. Redis key layout

| Key | Type | TTL | Purpose |
|---|---|---|---|
| `rl:u:{user_id}:{window}` | counter | 60 s | 100/min/user — **fails open** |
| `rl:ip:{ip}:{window}` | counter | 60 s | 10/min/IP on auth routes — **fails closed** |
| `rl:email:{sha256(email)}:{window}` | counter | 3600 s | 3 mails/hour/address |
| `auth:epoch:{user_id}` | string int | 30 d | session-revocation epoch cache, Postgres fallback |
| `oauth:state:{state}` | string (JSON) | 10 min | PKCE verifier + return_to + invitation_token |

**Namespacing rule for other features:** `<kind>:<feature>:<org_id>:<rest>` where `kind ∈ {rl, cache, lock, job}`. Reserved: `cache:dash:{org_id}`, `lock:{feature}:{org_id}:{key}`. Never put a bare email in a key — use `web.HashEmail`.

Redis is never the source of truth. Cache only where a read path justifies it: **do not cache role or membership**, they must be live per request.

---

## 11. Configuration

`internal/config.Load()` reads the environment; see `.env.example`. Secrets have no defaults. Required: `DATABASE_URL`, `JWT_SECRET` (≥32 bytes), `ALLOWED_ORIGINS`. `INSECURE_COOKIES` is refused when `APP_ENV=production`.

`docker-compose.yml` brings up Postgres 16 (with `migrations/` mounted as init scripts), Redis, MinIO and Mailpit for local development.

---

## 12. Divergences from the design document

Flagged for the orchestrator; all are additive and none change a documented column.

1. **Four `SECURITY DEFINER` functions, not two** — at wave 1. Wave 3 took it to
   **seven**; see §8 and ADR 0025. The design allowed `resolve_membership` and `resolve_pending_invitation`. Implementation needed two more, both forced by RLS on `memberships`/`invitations`:
   - `accept_invitation(uuid)` — signup must mark the invite accepted before an org context exists.
   - `list_user_organizations(uuid)` — the `organizations` array in `GET /auth/me` and the "most recently used org" choice at login are inherently cross-tenant. The alternative (widening the memberships policy to `OR user_id = app_current_user()`) was rejected because it would let an org-scoped query see the caller's rows in *other* orgs.
2. **`app_definer` role added.** The design had the definer functions owned by `app_owner`, but `FORCE ROW LEVEL SECURITY` subjects the owner to RLS too, so those functions would have returned zero rows. They are now owned by a `NOLOGIN`, `BYPASSRLS` role that owns nothing else. `app_rw` is unchanged and still `NOBYPASSRLS`.
3. **`plans.json` shape follows the orchestrator's ruling**, not the design's §8: array of plans, `priceMonthlyCents` in integer cents, camelCase keys, `id` as slug. The design's `price_monthly` in dollars is gone.
4. **`plan.RegisterCount(resource, table, query)` added.** `plan` cannot hard-code the products/categories count semantics it does not own (soft delete in particular), and referencing a table from a later migration would abort the caller's transaction. Counts are now `to_regclass`-probed and overridable.
5. **`web.ForbiddenWith`, `web.Unavailable`, `web.Collection`, `web.ReadOnlyGuard` added** beyond the design's list; `web.Page`/`List[T]` unchanged. `ReadOnlyGuard` is separate middleware rather than logic inside `Tenant`, so `/billing*` and `/auth*` can opt out.
6. **`subscriptions.past_due_since`** column added, needed to implement the read-only grace window the design specifies but gives no column for.
7. **`memberships.last_used_at`** column added, needed for the design's "most recently used membership is chosen" login rule.
8. **`db.ErrNoTenant` sentinel** instead of `WithTenantTx` returning `web.Unauthenticated` — `db` cannot import `web` without inverting the dependency direction. `web.ErrorFrom` maps it to the same 401.
9. **`TokenInput.Token` is not `required`.** An empty token must produce the same `invalid_or_expired` response as a wrong one, otherwise the response distinguishes "no token" from "bad token".
10. `POST /auth/verify-email/resend` and `POST /onboarding/organization` are implemented here (the design mentions both in prose but omits them from the endpoint table).
