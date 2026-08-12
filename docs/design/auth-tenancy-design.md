# Feature Design — `auth-tenancy`

**Status:** Design (no implementation)
**Owns:** `e-commerce-api/migrations/0001_foundation.sql`, `db/`, `web/`, `plan/`, `activity/`, `auth/`, and the `e-commerce-web/` skeleton.
**Depended on by:** every other feature (category, product, media, importer, exporter, org, billing, dashboard, landing).

> Read §10 (**Shared Contract**) if you are implementing a *different* feature. It is written so you never need to open the Go source of this one.

---

## 0. Decisions locked by this design

| # | Decision | Consequence for other features |
|---|---|---|
| D1 | Access JWT carries `user_id`, `org_id`, `sid`, `epoch` — **not** `role`. Role is resolved per request from `memberships`. | Role changes take effect on the next request (TEAM-T03); removed members 401 immediately (TEAM-T04). |
| D2 | `SET LOCAL` is done via `select set_config('app.current_org', $1, true)` — parameterised, never string-interpolated. | No injection path into the tenant variable. |
| D3 | RLS policies use `current_setting('app.current_org', true)` (missing-ok) so an unset var yields **zero rows**, not a 42704 error. | ISO-T06 passes deterministically. |
| D4 | Every tenant table is `ENABLE` **and** `FORCE ROW LEVEL SECURITY`; the app connects as `app_rw`, which is *not* the table owner and has no `BYPASSRLS`. | RLS cannot be silently bypassed by owner-privilege. |
| D5 | Cross-tenant access returns **404**, never 403. | Handlers must not distinguish "exists elsewhere" from "does not exist". |
| D6 | Cookies use the `__Host-` prefix; back-office and API must share a registrable domain (`app.example.com` / `api.example.com`). | Frontend must run on a custom domain, not `*.vercel.app`. |
| D7 | Plan limits live in `plan/plans.json`, embedded into Go with `go:embed` and mirrored to `e-commerce-web/lib/plans.json`, diffed in CI. | LP-03: landing page and billing show identical numbers. |
| D8 | `refresh_tokens` gains two additive columns (`family_id`, `replaced_by`) beyond docs/02 §3.9. | Required by AUTH-T06 (reuse detection). Documented deviation, §2.3. |

---

## 1. Package layout (backend)

```
e-commerce-api/
├── cmd/
│   ├── api/main.go            # config, pool, redis, router wiring, graceful shutdown
│   └── worker/main.go         # asynq server (emails for this feature)
├── db/                        # SHARED — pgx pool + tenant tx helper. Imports nothing from us.
│   ├── db.go                  # Pool(), Close(), health
│   ├── tenant.go              # WithTenantTx / WithTenantTxAs / WithTx, ctx org+user keys
│   └── errors.go              # IsUniqueViolation, IsForeignKeyViolation, IsNoRows
├── web/                       # SHARED — HTTP only. Imports db.
│   ├── respond.go             # JSON, NoContent, Page
│   ├── errors.go              # APIError, code table, constructors, ErrorFrom
│   ├── decode.go              # Decode (json + go-playground/validator)
│   ├── page.go                # ParsePage, Meta, List[T]
│   ├── identity.go            # Identity, Role, ctx accessors
│   ├── session.go             # TokenCodec: sign/verify access JWT, cookie set/clear
│   ├── middleware.go          # RequestID, RealIP, Recoverer, SecureHeaders, CORS,
│   │                          # Authenticate, Tenant, RequireRole, CSRF
│   └── ratelimit.go           # RateLimitUser, RateLimitIP (Redis)
├── plan/                      # SHARED — plan limits. Imports web + db.
│   ├── plans.json             # SOURCE OF TRUTH for limits (go:embed)
│   └── plans.go               # Limits(), CheckLimit(), Usage()
├── activity/                  # SHARED — audit trail. Imports web + db.
│   ├── record.go              # Record(ctx, tx, ...)
│   ├── handler.go             # (owned by product feature's routes; lives here)
│   └── store.go
├── auth/                      # THIS FEATURE
│   ├── handler.go             # the 10 endpoints in §3
│   ├── store.go               # SQL + rules: signup, login, tokens, oauth, invites-on-signup
│   ├── password.go            # argon2id hash/verify, dummy-hash constant
│   ├── tokens.go              # opaque token mint + sha256 hashing
│   ├── google.go              # OAuth code flow + PKCE + state
│   ├── mail.go                # asynq task payloads: verify, reset, invite
│   └── store_test.go
├── migrations/
│   └── 0001_foundation.sql    # ONLY migration this feature owns
├── internal/testutil/         # testcontainers Postgres+Redis, seed two orgs (ISO suite)
└── go.mod
```

**Rules (from TDD §4, restated as law):**
1. One folder per feature: `handler.go` + `store.go`.
2. Handlers never write SQL. Stores never touch `http.ResponseWriter`.
3. Shared code only in `web/`, `db/`, `plan/`, `activity/`. (`plan` and `activity` are shared *because* three features call them; they still follow rule 2.)
4. No interfaces until a second implementation exists.
5. Dependency direction: `db` → (nothing) ; `web` → `db` ; `plan`,`activity` → `web`,`db` ; features → all four. Never the reverse.

### 1.1 Router wiring (`cmd/api/main.go`)

```
r := chi.NewRouter()
r.Use(web.RequestID, web.RealIP, web.Recoverer, web.SecureHeaders, web.CORS(cfg.Origins))
r.Route("/v1", func(r chi.Router) {

  // Public + IP-rate-limited. No CSRF on GET; CSRF on POST once a session exists.
  r.Group(func(r chi.Router) {
    r.Use(web.RateLimitIP(rdb, 10))          // 10 req/min/IP
    r.Post("/auth/signup", h.Signup)
    r.Post("/auth/login", h.Login)
    r.Post("/auth/forgot-password", h.ForgotPassword)
    r.Post("/auth/reset-password", h.ResetPassword)
    r.Post("/auth/verify-email", h.VerifyEmail)
    r.Post("/auth/refresh", h.Refresh)        // CSRF-checked inside handler
    r.Get ("/auth/google", h.GoogleStart)
    r.Get ("/auth/google/callback", h.GoogleCallback)
    r.Post("/invitations/accept", h.AcceptInvite)   // org feature reuses this handler shape
  })

  // Authenticated, tenant-scoped, org-rate-limited.
  r.Group(func(r chi.Router) {
    r.Use(web.Authenticate(codec))            // 401 UNAUTHENTICATED
    r.Use(web.RateLimitUser(rdb, 100))        // 100 req/min/user
    r.Use(web.CSRF())                         // mutations only
    r.Use(web.Tenant(pool))                   // resolves role, puts org+user in ctx
    r.Post("/auth/logout", h.Logout)
    r.Get ("/auth/me", h.Me)
    // ... other features mount here, e.g.:
    // r.With(web.RequireRole("admin","manager")).Post("/products", p.Create)
  })
})
```

Middleware order is **auth → rate-limit → csrf → tenant → role**. Rate limiting after auth so the key can be the user id; auth endpoints get the IP limiter instead.

---

## 2. Database

### 2.1 Migration `0001_foundation.sql` — contents, in order

1. Extensions: `citext`, `pg_trgm`, `pgcrypto`.
2. Roles + grants (§2.5).
3. Enums: `member_role`, `invitation_status`, `plan_code`, `subscription_status`, `activity_action`, `activity_entity`, `otp_purpose`.
4. Tables: `users`, `organizations`, `memberships`, `invitations`, `subscriptions`, `activity_logs`, `refresh_tokens`, `one_time_tokens` — DDL exactly as docs/02 §3.1/§3.2/§3.8/§3.9, plus the additive columns/indexes marked below.
5. `set_updated_at()` trigger function + `BEFORE UPDATE` triggers on `users`, `organizations`, `subscriptions`.
6. `app_current_org()` / `app_current_user()` helper functions (§2.4).
7. `resolve_membership(uuid, uuid)` `SECURITY DEFINER` function (§2.4).
8. RLS enable + force + policies on `memberships`, `invitations`, `subscriptions`, `activity_logs`, `organizations`.

> `categories`, `products`, `product_categories`, `product_images`, `import_jobs`, `export_jobs` and their RLS belong to migrations 0002–0005. Do **not** create them here.

### 2.2 Tables — this feature

| Table | RLS | Notes |
|---|---|---|
| `users` | no | Global identity. `email citext UNIQUE`, `password_hash` nullable (OAuth-only), `google_id` unique. Not tenant-owned — a user may belong to several orgs. |
| `organizations` | **yes** (`id = app_current_org()`) | Has no `organization_id`; the policy keys on `id`. |
| `memberships` | yes | `UNIQUE (organization_id, user_id)`; `idx_memberships_user`. |
| `invitations` | yes | `token_hash text UNIQUE`, `expires_at`, `UNIQUE (organization_id, email, status)`. |
| `subscriptions` | yes | One row per org, created at signup with `plan='free', status='active'`. |
| `activity_logs` | yes | Append-only from the app's perspective. |
| `refresh_tokens` | no | Keyed by user, not org. Access gated by token secret. |
| `one_time_tokens` | no | Same. |

### 2.3 Additive columns and indexes beyond docs/02

Everything below is **additive** — no doc'd column is changed or dropped.

```sql
-- refresh_tokens: required by AUTH-T06 (rotation + reuse detection)
family_id   uuid NOT NULL,           -- constant across a rotation chain = one login session
replaced_by uuid REFERENCES refresh_tokens(id),
user_agent  text,
ip          inet,

CREATE INDEX idx_refresh_user   ON refresh_tokens(user_id) WHERE revoked_at IS NULL;
CREATE INDEX idx_refresh_family ON refresh_tokens(family_id);
CREATE INDEX idx_refresh_expiry ON refresh_tokens(expires_at);   -- nightly purge

-- users: global session-revocation epoch (password reset, member removal)
token_epoch integer NOT NULL DEFAULT 0,

-- one_time_tokens
CREATE INDEX idx_ott_user_purpose ON one_time_tokens(user_id, purpose) WHERE used_at IS NULL;
CREATE INDEX idx_ott_expiry       ON one_time_tokens(expires_at);

-- invitations
CREATE INDEX idx_invitations_email ON invitations(email) WHERE status = 'pending';
```

`token_epoch` is incremented in the same transaction that revokes refresh tokens; the access JWT carries `epoch` and `web.Authenticate` rejects a mismatch. This is what makes a 15-minute access token revocable (AUTH-T05, TEAM-T04).

### 2.4 RLS pattern — the exact form to copy

Two helper functions keep policies short and let Postgres cache the value as an InitPlan:

```sql
CREATE FUNCTION app_current_org() RETURNS uuid
  LANGUAGE sql STABLE PARALLEL SAFE AS
  $$ SELECT nullif(current_setting('app.current_org', true), '')::uuid $$;

CREATE FUNCTION app_current_user() RETURNS uuid
  LANGUAGE sql STABLE PARALLEL SAFE AS
  $$ SELECT nullif(current_setting('app.current_user', true), '')::uuid $$;
```

**Copy this for every tenant-owned table in migrations 0002+:**

```sql
ALTER TABLE <t> ENABLE ROW LEVEL SECURITY;
ALTER TABLE <t> FORCE  ROW LEVEL SECURITY;

CREATE POLICY tenant_isolation ON <t>
  FOR ALL
  TO app_rw
  USING      (organization_id = (SELECT app_current_org()))
  WITH CHECK (organization_id = (SELECT app_current_org()));
```

- `nullif(..., true)` → unset variable yields `NULL` → `col = NULL` is `NULL` → row filtered. **Zero rows, no error** (ISO-T06).
- Wrapping in `(SELECT ...)` makes the call an InitPlan evaluated once per query instead of once per row.
- `FOR ALL` covers SELECT/INSERT/UPDATE/DELETE with one policy.
- `organizations` is the one exception: `USING (id = (SELECT app_current_org()))`.

**Membership lookup escape hatch.** `web.Tenant` must read the caller's role *before* an org context exists, and `memberships` is RLS-protected. Rather than weakening the membership policy (which would let an org-scoped query see rows from the caller's other orgs), expose exactly one narrow `SECURITY DEFINER` function:

```sql
CREATE FUNCTION resolve_membership(p_user uuid, p_org uuid)
RETURNS member_role
LANGUAGE sql STABLE SECURITY DEFINER SET search_path = public AS $$
  SELECT role FROM memberships WHERE user_id = p_user AND organization_id = p_org
$$;
REVOKE ALL ON FUNCTION resolve_membership(uuid, uuid) FROM public;
GRANT EXECUTE ON FUNCTION resolve_membership(uuid, uuid) TO app_rw;
```

It returns a single enum value for an exact `(user, org)` pair and cannot be used to enumerate anything. Together with `resolve_pending_invitation` (§3.1, signup) these are the *only two* `SECURITY DEFINER` objects in the system; adding a third requires a review.

### 2.5 Database roles

```sql
CREATE ROLE app_owner NOLOGIN;                 -- owns all tables; migrations run as this role
CREATE ROLE app_rw    LOGIN PASSWORD :'pw';    -- the API connects as this
-- app_rw: NOSUPERUSER, NOBYPASSRLS, not a member of app_owner
GRANT USAGE ON SCHEMA public TO app_rw;
GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA public TO app_rw;
ALTER DEFAULT PRIVILEGES FOR ROLE app_owner IN SCHEMA public
  GRANT SELECT, INSERT, UPDATE, DELETE ON TABLES TO app_rw;
REVOKE ALL ON SCHEMA public FROM public;
```

Session defaults on the app role: `statement_timeout = '15s'`, `idle_in_transaction_session_timeout = '30s'`, `lock_timeout = '5s'`.

### 2.6 `db.WithTenantTx` — semantics

```go
package db

// Context plumbing. web.Tenant middleware calls WithOrg; stores never do.
func WithOrg(ctx context.Context, orgID, userID uuid.UUID) context.Context
func OrgFrom(ctx context.Context) (uuid.UUID, bool)
func UserFrom(ctx context.Context) (uuid.UUID, bool)

// The helper. Acquires a conn, BEGIN, sets app.current_org + app.current_user
// LOCAL to the tx, runs fn, COMMIT. Any error (or panic) → ROLLBACK.
func WithTenantTx[T any](ctx context.Context, pool *pgxpool.Pool,
    fn func(pgx.Tx) (T, error)) (T, error)

// Same, but with an explicit org — for signup and invite-accept, where the org
// is created inside the tx and is not yet in the context.
func WithTenantTxAs[T any](ctx context.Context, pool *pgxpool.Pool,
    orgID, userID uuid.UUID, fn func(pgx.Tx) (T, error)) (T, error)

// No tenant var set. ONLY for the non-RLS auth tables:
// users, refresh_tokens, one_time_tokens.
func WithTx[T any](ctx context.Context, pool *pgxpool.Pool,
    fn func(pgx.Tx) (T, error)) (T, error)
```

Implementation contract, verbatim behaviour other features rely on:

```
BEGIN;
SELECT set_config('app.current_org',  $1::text, true);   -- true = transaction-local
SELECT set_config('app.current_user', $2::text, true);
<fn>
COMMIT;
```

- `set_config(..., true)` — **not** `SET LOCAL '<interpolated>'`. Parameterised, so the org id can never be injected.
- Transaction-local means a pooled connection returned to the pool carries no tenant state.
- `WithTenantTx` returns `web.Unauthenticated(...)` if the context has no org — a store cannot accidentally run untenanted.
- Nested calls are **not** supported. One handler → one store call → one transaction. If a store needs two operations atomically, it does both inside one `fn`.
- Signup ordering trick: the org UUID is generated in Go (uuid v7) and passed to `WithTenantTxAs` *before* the `INSERT INTO organizations`, so the `WITH CHECK (id = app_current_org())` policy passes on the very first insert.

---

## 3. API surface

Base URL `/v1`. All bodies JSON. Cookies described in §4.2.

### 3.0 Error envelope (docs/03 §1.1) — canonical

```json
{ "error": { "code": "VALIDATION_ERROR",
             "message": "SKU must be unique within your organization.",
             "details": [{ "field": "sku", "issue": "already_exists" }] } }
```

| HTTP | `code` | When | `details` |
|---|---|---|---|
| 400 | `VALIDATION_ERROR` | schema/validator failure, bad enum, bad page/limit | `[{field, issue}]` |
| 401 | `UNAUTHENTICATED` | missing/expired/invalid access cookie, epoch mismatch, bad credentials | `null` |
| 402 | `PLAN_LIMIT_REACHED` | `plan.CheckLimit` failed | `{resource, used, limit, plan}` |
| 403 | `FORBIDDEN` | role insufficient, CSRF mismatch, org read-only (past_due) | `{required_roles:[...]}` optional |
| 404 | `NOT_FOUND` | row absent **or** outside tenant | `null` |
| 409 | `CONFLICT` | unique violation, business conflict (last admin, has children) | free-form object |
| 429 | `RATE_LIMITED` | limiter tripped; `Retry-After` header set | `{retry_after}` |
| 500 | `INTERNAL` | anything else; message is always `"Something went wrong."` | `{request_id}` |

500 responses never contain the underlying error string. The wrapped error is logged with the `request_id` and sent to Sentry.

### 3.1 Auth endpoints

| Method | Path | Auth | Rate limit | CSRF |
|---|---|---|---|---|
| POST | `/auth/signup` | public | 10/min/IP | no |
| POST | `/auth/login` | public | 10/min/IP | no |
| GET | `/auth/google` | public | 10/min/IP | no |
| GET | `/auth/google/callback` | public | 10/min/IP | no (state param) |
| POST | `/auth/logout` | session | 100/min/user | yes |
| POST | `/auth/refresh` | refresh cookie | 10/min/IP | yes |
| POST | `/auth/verify-email` | public | 10/min/IP | no |
| POST | `/auth/forgot-password` | public | 10/min/IP + 3/hour/email | no |
| POST | `/auth/reset-password` | public | 10/min/IP | no |
| GET | `/auth/me` | session | 100/min/user | no |

---

**POST /auth/signup**

```jsonc
// Request
{ "full_name": "Jane Doe", "email": "jane@acme.com",
  "password": "correct horse battery staple", "organization_name": "Acme Inc",
  "invitation_token": null }        // optional; present when arriving from an invite link

// 201 — normal path (new org created)
{ "user": { "id": "01927…", "email": "jane@acme.com", "full_name": "Jane Doe" },
  "organization": { "id": "01927…", "name": "Acme Inc", "slug": "acme-inc" },
  "email_verification": "sent" }

// 201 — pending-invitation path (docs/04 §2 edge case, AUTH-T08)
{ "user": {…},
  "organization": { "id": "<inviting org>", "name": "Acme Inc", "slug": "acme-inc" },
  "email_verification": "sent",
  "joined_via_invitation": true }
```

Validation: `full_name` 1–120; `email` RFC5322 ≤ 254, lowercased; `password` 12–128 chars, checked against a 10k-entry common-password list, no other composition rules; `organization_name` 1–80 — **required unless** a pending invitation exists for the email (or `invitation_token` is supplied), in which case it is ignored.

Store logic, one transaction:
1. Look for a live invitation. `invitations` is RLS-protected and no org context exists yet, so this goes through a second narrow `SECURITY DEFINER` function alongside `resolve_membership`:
   `resolve_pending_invitation(p_email citext, p_token_hash text)` → `(id, organization_id, role, email)`, matching on `token_hash` when `invitation_token` was supplied, otherwise on `email`, and always filtered by `status='pending' AND expires_at > now()`. It returns at most one row for an address the caller just proved they typed, so it is not an enumeration oracle.
2. If an invite exists → **do not create an organization**. Insert user, insert membership with the invite's role, mark invitation `accepted`.
3. Else → generate `org_id` (uuid v7), `WithTenantTxAs(org_id, user_id)`, insert `organizations`, `memberships(role='admin')`, `subscriptions(plan='free')`.
4. Slug: `slugify(organization_name)`; on collision append `-2`, `-3`, … (max 20 tries, then a 6-char suffix).
5. Mint an `email_verification` one-time token (24h) and enqueue the email task.

Errors: `409 CONFLICT {field:"email", issue:"already_exists"}` when the email is taken (docs/04 §2 requires the inline "email taken → link to Login" affordance; the enumeration cost is accepted and mitigated by the 10/min/IP limiter — see §6.4). `402 PLAN_LIMIT_REACHED` on the invitation path if the org is at its user quota. No session cookies are issued — the user must verify first (AUTH-T01).

---

**POST /auth/login**

```jsonc
// Request
{ "email": "jane@acme.com", "password": "…", "organization_id": null }  // org optional; see below
// 200 — same body as GET /auth/me, plus Set-Cookie ×3
```

- Wrong password, unknown email, and OAuth-only account all return the identical `401 UNAUTHENTICATED` / `"Invalid email or password."` (AUTH-T03). On unknown email the handler still runs an argon2id verify against a fixed dummy hash so the response time does not fork.
- Unverified email → `403 FORBIDDEN` with `details.issue = "email_not_verified"`, so the client can show the resend screen (docs/04 §3). This is *after* a successful password check, so it leaks nothing to an attacker who does not already know the password.
- Multi-org users: if `organization_id` is omitted the most recently used membership is chosen; if supplied it must be a membership of the user, else `403`.
- On success: increment nothing, but **rotate everything** — new `family_id`, new refresh token, new access token, new CSRF token (session-fixation defence).

---

**POST /auth/refresh** — `{}` body. Reads the refresh cookie.

```
200 → { "expires_in": 900 }  + three fresh Set-Cookie headers
401 → UNAUTHENTICATED (missing/expired/revoked/unknown token)
```

Rotation algorithm (AUTH-T06):

```
h := sha256(cookie)
row := SELECT * FROM refresh_tokens WHERE token_hash = h FOR UPDATE
if row missing                      -> 401
if row.revoked_at IS NOT NULL       -> REUSE DETECTED:
      UPDATE refresh_tokens SET revoked_at = now()
        WHERE family_id = row.family_id AND revoked_at IS NULL;
      UPDATE users SET token_epoch = token_epoch + 1 WHERE id = row.user_id;
      log security event; -> 401
if row.expires_at < now()           -> 401
new := insert(family_id = row.family_id, expires_at = now()+30d)
UPDATE refresh_tokens SET revoked_at = now(), replaced_by = new.id WHERE id = row.id
issue access JWT + set cookies
```

Bumping `token_epoch` on reuse means the stolen family's still-valid 15-minute access tokens die too.

---

**POST /auth/logout** — revokes the current refresh token and its family; clears all three cookies. Always `204`, even if the session was already gone.

---

**POST /auth/verify-email** — `{ "token": "<opaque>" }`

`200` → `{ "verified": true }` + session cookies (auto-login per docs/04 §2). Token is single-use (`used_at` set inside the same tx, `WHERE used_at IS NULL` guarding the update), 24h TTL. Expired/used/unknown → `400 VALIDATION_ERROR {field:"token", issue:"invalid_or_expired"}` — one indistinguishable response, with a `resend_available: true` hint so the UI can show the resend button (AUTH-T02).

Related: **POST /auth/verify-email/resend** `{ "email": "…" }` → always `202 {"status":"sent"}`, 3/hour/email.

---

**POST /auth/forgot-password** — `{ "email": "…" }` → **always** `202 { "status": "sent" }`, regardless of whether the account exists (docs/04 §3, AUTH-T03). 1h single-use token, 3/hour/email in addition to the IP limit.

**POST /auth/reset-password** — `{ "token": "…", "password": "…" }` → `200 { "reset": true }`, **no cookies issued** (user is bounced to login per docs/04 §3). In one transaction: mark token used, write the new argon2id hash, set `email_verified_at` if null (possession of the mailbox is proven), revoke **all** refresh tokens for the user, and `token_epoch = token_epoch + 1` (AUTH-T05: all sessions revoked).

---

**GET /auth/google** → `302` to Google. Query: `?return_to=/products` (optional). Generates `state` (32 random bytes) and a PKCE `code_verifier`; stores `{verifier, return_to, invitation_token}` in Redis under `oauth:state:<state>` with a 10-minute TTL. `return_to` must match `^/(?!/)` — relative, single leading slash — else it is dropped (open-redirect defence).

**GET /auth/google/callback** → `?code&state`. Deletes the state key (single use); exchanges the code with PKCE; requires `email_verified == true` in the ID token.

- Existing user with matching `google_id` → log in.
- Existing user with matching email **and** `email_verified_at IS NOT NULL` → link `google_id`, log in (AUTH-T04).
- Existing user with matching email but **unverified** → do **not** link. Redirect to `/login?error=verify_email_first`. (Otherwise anyone could pre-register a victim's address and later inherit the account.)
- No user → create user (`email_verified_at = now()`), no org yet → redirect to `/onboarding/organization` where the client calls `POST /auth/signup`-equivalent `POST /onboarding/organization { name }`. If a pending invitation exists for the email, join that org instead and skip the prompt.

Final response is a `302` to `app.example.com<return_to>` with cookies set.

---

**GET /auth/me** — the shape every frontend page depends on.

```jsonc
{
  "user": { "id": "…", "email": "jane@acme.com", "full_name": "Jane Doe",
            "email_verified": true, "avatar_url": null },
  "organization": { "id": "…", "name": "Acme Inc", "slug": "acme-inc", "logo_url": null },
  "role": "admin",                                   // admin | manager | viewer
  "subscription": { "plan": "starter", "status": "active",
                    "current_period_end": "2026-09-01T00:00:00Z" },
  "organizations": [ { "id": "…", "name": "Acme Inc", "role": "admin" } ]  // for the org switcher
}
```

`401` when unauthenticated. This endpoint is the frontend's session probe.

### 3.2 Pagination contract

Query: `?page=1&limit=25`. `page ≥ 1` (default 1). `limit ∈ {25, 50, 100}` (default 25); anything else → `400 VALIDATION_ERROR {field:"limit", issue:"unsupported_value"}`. Response:

```json
{ "data": [ … ], "meta": { "page": 1, "limit": 25, "total": 342, "total_pages": 14 } }
```

`total_pages = ceil(total/limit)`, minimum `1`. `page` beyond the end returns an empty `data` array with correct `meta` — not a 404.

---

## 4. Auth mechanics

### 4.1 Password hashing

argon2id, `golang.org/x/crypto/argon2`. Parameters: `time=3`, `memory=64 MiB`, `parallelism=2`, `saltLen=16`, `keyLen=32`. Stored as a PHC string in `users.password_hash` so parameters can be upgraded per-user on next successful login. Comparison via `subtle.ConstantTimeCompare`. A package-level `dummyHash` (a real argon2id hash of a random constant) is verified whenever the user lookup misses.

### 4.2 Tokens and cookies

| Token | Form | TTL | Cookie |
|---|---|---|---|
| Access | JWT, HS256, 32-byte secret from env, `kid` header for rotation | 15 min | `__Host-at`; HttpOnly; Secure; SameSite=Lax; Path=/ |
| Refresh | 32 random bytes, base64url; DB stores `sha256` hex in `token_hash` | 30 d | `__Host-rt`; HttpOnly; Secure; SameSite=Lax; Path=/ |
| CSRF | 32 random bytes, base64url | 30 d | `__Host-csrf`; **not** HttpOnly; Secure; SameSite=Lax; Path=/ |

Access JWT claims:

```jsonc
{ "sub": "<user_id>", "org": "<org_id>", "sid": "<refresh family_id>",
  "epoch": 3, "csrf": "<sha256 of csrf token>",
  "iat": …, "exp": …, "jti": "…", "iss": "e-commerce-api", "aud": "back-office" }
```

Note `role` is absent (D1) and `csrf` binds the CSRF cookie to the session, so an attacker who can *set* a cookie on a sibling subdomain still cannot forge a matching pair.

Email-verification, password-reset and invitation tokens are 32 random bytes stored as `sha256` hex (`token_hash`, unique). They are high-entropy, so a fast hash is correct here; argon2 is only for user-chosen passwords. Lookups are by hash, never by plaintext, and comparison of the found row's expiry/used flags happens in the same `UPDATE … WHERE used_at IS NULL RETURNING *` so single-use is enforced by the database, not by a read-then-write race.

### 4.3 CSRF — double-submit, session-bound

- Applies to `POST`, `PUT`, `PATCH`, `DELETE`. Never to `GET`/`HEAD`/`OPTIONS`.
- The client reads `__Host-csrf` (readable JS cookie) and sends it as `X-CSRF-Token`.
- `web.CSRF()` requires: header present, `sha256(header) == claims.csrf`, and constant-time equality with the cookie. Failure → `403 FORBIDDEN {issue:"csrf_invalid"}`.
- `Origin` (falling back to `Referer`) must be in the allowlist; a missing Origin on a state-changing request is rejected.
- `/auth/refresh` is CSRF-checked even though it is "public": it is authenticated by a cookie, so it is a CSRF target.
- CSRF token is regenerated on every login, refresh rotation, and password reset.

### 4.4 Middleware behaviour

| Middleware | Reads | Writes to ctx | Failure |
|---|---|---|---|
| `web.RequestID` | — | `request_id` | — |
| `web.SecureHeaders` | — | — | sets HSTS, `X-Content-Type-Options: nosniff`, `X-Frame-Options: DENY`, `Referrer-Policy: strict-origin-when-cross-origin`, `Permissions-Policy`, and a CSP for API responses |
| `web.CORS(origins)` | `Origin` | — | exact-match allowlist, `Allow-Credentials: true`, no `*` |
| `web.Authenticate(codec)` | `__Host-at` | `user_id`, `org_id`, `sid`, `epoch` | 401 `UNAUTHENTICATED` |
| `web.RateLimitUser` | ctx user | — | 429 + `Retry-After` |
| `web.CSRF` | cookie + header + claims | — | 403 |
| `web.Tenant(pool)` | ctx user+org | `role` via `resolve_membership`; `db.WithOrg` | 401 if membership gone (TEAM-T04) |
| `web.RequireRole(...)` | ctx role | — | 403 `FORBIDDEN` |

`web.Authenticate` additionally compares the JWT `epoch` against `users.token_epoch`, read from Redis (`auth:epoch:<user_id>`, TTL 30 d, written on every change, DB fallback on miss).

### 4.5 RBAC matrix (TDD §3.2 + docs/05 §4.3), encoded

| Capability | Route group | admin | manager | viewer |
|---|---|---|---|---|
| View catalog | `GET /products`, `/categories`, `/dashboard/stats`, `/products/:id/activity` | ✅ | ✅ | ✅ |
| Create/edit/delete products & categories | `POST/PATCH/PUT/DELETE /products*`, `/categories*` | ✅ | ✅ | ❌ 403 |
| Bulk actions | `POST /products/bulk` | ✅ | ✅ | ❌ 403 |
| Media upload/register/delete | `/media/*`, `/products/:id/images/reorder` | ✅ | ✅ | ❌ 403 |
| CSV import | `POST /imports`, `GET /imports*` | ✅ | ✅ | ❌ 403 |
| CSV export | `POST /exports`, `GET /exports/:id` | ✅ | ✅ | ✅ |
| Org profile read | `GET /organization` | ✅ | ✅ | ✅ |
| Org settings update | `PATCH /organization` | ✅ | ❌ 403 | ❌ 403 |
| Members & invitations | `/members*`, `/invitations*` (except `accept`) | ✅ | ❌ 403 | ❌ 403 |
| Billing | `/billing*` (except `webhooks/stripe`) | ✅ | ❌ 403 | ❌ 403 |
| Session self-service | `/auth/me`, `/auth/logout`, `/auth/refresh` | ✅ | ✅ | ✅ |

In Go: `web.RequireRole("admin", "manager")` — variadic allowlist, **not** a hierarchy. There is no implicit "admin can do anything"; every route names its roles explicitly, so the matrix above is greppable. Business guard, enforced in the org feature's store, not middleware: the last `admin` of an org cannot be demoted or removed → `409 CONFLICT {issue:"last_admin"}` (RBAC-T09).

Read-only mode: when `subscriptions.status = 'past_due'` and the grace window has elapsed, `web.Tenant` marks the context read-only and every non-GET outside `/billing*` and `/auth/*` returns `403 FORBIDDEN {issue:"org_read_only"}`.

---

## 5. Redis key layout

| Key | Type | TTL | Written by | Purpose |
|---|---|---|---|---|
| `rl:u:{user_id}:{window}` | counter | 60 s | `web.RateLimitUser` | 100 req/min/user |
| `rl:ip:{ip}:{window}` | counter | 60 s | `web.RateLimitIP` | 10 req/min/IP on auth routes |
| `rl:email:{sha256(email)}:{hour}` | counter | 3600 s | auth store | 3 verification/reset emails per hour per address |
| `auth:epoch:{user_id}` | string int | 30 d | auth store | session-revocation epoch cache |
| `oauth:state:{state}` | hash | 10 min | auth handler | PKCE verifier + `return_to` + `invitation_token` |
| `cache:dash:{org_id}` | json | 60 s | dashboard feature | *namespace reserved* |
| `lock:{feature}:{org_id}:{key}` | string | ≤30 s | any feature | `SET NX PX` advisory lock |

`{window}` is `floor(unix_seconds / 60)` — fixed window via `INCR` + `EXPIRE` on first hit (one pipelined round trip). On overflow the response carries `Retry-After: <seconds to window end>` and `429 RATE_LIMITED {retry_after}`.

**Redis is never the source of truth.** If Redis is unavailable the limiter **fails open** for the general 100/min limiter (availability) and **fails closed** for the auth 10/min limiter (brute-force protection). `auth:epoch` misses fall through to Postgres.

Namespacing rule for other features: `<kind>:<feature>:<org_id>:<rest>` where `kind ∈ {rl, cache, lock, job}`. Never put a bare user id or email in a key — hash emails.

---

## 6. Security pass (threat model)

Trust boundaries: browser → API (cookies, JSON, CSRF), Google OAuth → API (ID token), API → Postgres (RLS session var), API → Redis, email links → API (opaque tokens).

### 6.1 Session and authentication

| Threat | Control | Test |
|---|---|---|
| Session fixation | Every credential event (login, verify-email auto-login, OAuth callback, password reset) issues a brand-new `family_id`, refresh token, access token and CSRF token. No pre-auth session value is ever carried forward. | AUTH-T05 |
| Refresh-token theft | Rotation on every use; presenting an already-rotated token revokes the whole `family_id` **and** bumps `token_epoch`, killing live access tokens. | AUTH-T06 |
| Stolen access token | 15-minute TTL + `epoch` check on every request; any revocation event is effective within one request. | AUTH-T05, TEAM-T04 |
| XSS lifting the session | Access and refresh cookies are HttpOnly; nothing auth-related is stored in `localStorage`. CSP on app pages; rich-text product descriptions are sanitized server-side (owned by the product feature, but the policy is set here: allowlist tags, strip `script`/`on*`/`javascript:`). | PRD-T02 |
| Credential stuffing / brute force | 10/min/IP on all auth routes; argon2id at 64 MiB makes offline cracking expensive; common-password list at signup and reset. | AUTH-T07 |
| Password-reset token replay | Single-use enforced by `UPDATE … WHERE used_at IS NULL RETURNING`; 1 h TTL; all sessions revoked on success. | AUTH-T05 |
| Timing-based user enumeration on login | Dummy argon2id verify on lookup miss; identical response body and status. | AUTH-T03 |
| Enumeration on forgot-password | Always `202`; email queued only if the account exists. | AUTH-T03 |
| Enumeration on signup | **Accepted risk** — docs/04 §2 mandates an inline "email taken" error. Mitigated by 10/min/IP and by the fact that no other endpoint confirms account state. Revisit if abuse appears. | — |
| OAuth account takeover | Auto-link only when Google reports `email_verified` **and** the local account is already verified; never link to an unverified local account. | AUTH-T04 |
| OAuth CSRF / code injection | 32-byte `state`, single-use, Redis-backed with 10-min TTL; PKCE S256; `redirect_uri` exact-match registered. | AUTH-T04 |
| Open redirect | `return_to` must match `^/(?!/)`; anything else is discarded. | — |

### 6.2 Tenant isolation

| Threat | Control | Test |
|---|---|---|
| Forgetting the tenant filter | `db.WithTenantTx` is the only way a store gets a `pgx.Tx`; it always sets `app.current_org`. A store that forgets an explicit `organization_id` predicate is still covered by RLS. | ISO-T03 |
| RLS bypass by table owner | `FORCE ROW LEVEL SECURITY` on every tenant table; app connects as `app_rw`, not `app_owner`; `NOBYPASSRLS`. | ISO-T06 |
| Unset tenant var reads everything | `current_setting(..., true)` → `NULL` → zero rows. CI asserts a raw query as `app_rw` with no var set returns 0 rows for every tenant table. | ISO-T06 |
| Tenant var leaking across pooled requests | `set_config(..., true)` is transaction-scoped; the value is discarded at COMMIT/ROLLBACK. | ISO-T03 |
| Injection into the tenant var | `set_config` is called with a bind parameter; the org id is a parsed `uuid` from a signed JWT. | — |
| IDOR / cross-tenant probing | RLS makes the row invisible; `pgx.ErrNoRows` maps to `404 NOT_FOUND`, identical to a genuinely missing id. No 403 for cross-tenant. | ISO-T01, ISO-T02 |
| Cross-tenant join (Org A product ↔ Org B category) | `product_categories` carries a denormalized `organization_id` with its own RLS policy; the insert's `WITH CHECK` fails. Owned by 0003 but the pattern is mandated here. | ISO-T04 |
| `resolve_membership` abused as an oracle | Takes an exact `(user, org)` pair and returns one enum; `EXECUTE` granted only to `app_rw`; the user id comes from a signed JWT, never from the request body. | — |

### 6.3 Authorization

`web.RequireRole` is an allowlist per route with no hierarchy, so a new role cannot silently inherit permissions. RBAC is asserted by an integration test that walks every mutating route as each of the three roles (docs/05 §4.3). The frontend hides controls a viewer cannot use (docs/04 §10) — presentation only; the server is the boundary.

### 6.4 Other

- Secrets (`JWT_SECRET`, `DATABASE_URL`, `GOOGLE_CLIENT_SECRET`, `REDIS_URL`, `RESEND_API_KEY`) come from the environment; `.env` is gitignored and `.env.example` carries placeholders only.
- Request body cap: 1 MiB via `http.MaxBytesReader` in `web.Decode` (CSV goes to S3, never through the API).
- Logs never contain passwords, raw tokens, or cookie values. Security events (`login_failed`, `refresh_reuse_detected`, `csrf_failed`, `role_denied`) are logged with user id, IP and request id.
- `ReadHeaderTimeout 5s`, `ReadTimeout 15s`, `WriteTimeout 30s`, `IdleTimeout 60s` on the HTTP server.
- Nightly asynq cron purges expired `refresh_tokens` and `one_time_tokens`.

---

## 7. Frontend design

### 7.1 App skeleton

```
e-commerce-web/
├── app/
│   ├── layout.tsx                     # <html>, fonts, ThemeProvider, <Toaster/>, QueryProvider
│   ├── globals.css                    # Tailwind + shadcn CSS variables
│   ├── error.tsx  not-found.tsx        # global error + 404
│   ├── (marketing)/                   # SSG, no auth, no API client
│   │   ├── layout.tsx                 # MarketingHeader / MarketingFooter
│   │   ├── page.tsx                   # landing (owned by the landing feature)
│   │   └── pricing/page.tsx           # reads lib/plans.json (LP-03)
│   ├── (auth)/                        # centred card layout, no shell
│   │   ├── layout.tsx                 # AuthLayout: logo, card, legal footer
│   │   ├── signup/page.tsx
│   │   ├── login/page.tsx
│   │   ├── forgot-password/page.tsx
│   │   ├── reset-password/page.tsx    # ?token=
│   │   ├── verify-email/page.tsx      # ?token= ; auto-submits, shows resend on failure
│   │   ├── check-email/page.tsx       # post-signup interstitial
│   │   └── accept-invite/page.tsx     # ?token= ; branches to login or signup
│   └── (app)/                         # authenticated shell
│       ├── layout.tsx                 # server component: getSession() → redirect or <AppShell>
│       ├── onboarding/page.tsx        # 2 skippable steps (docs/04 §2)
│       ├── dashboard/page.tsx
│       ├── products/…  categories/…  settings/…   # other features mount here
│       └── not-found.tsx              # friendly 404 inside the shell (docs/04 §11)
├── components/
│   ├── ui/                            # shadcn: button, input, form, dialog, sheet, dropdown-menu,
│   │                                  # table, badge, skeleton, sonner, alert, tabs, avatar, select
│   ├── shell/  { AppShell, Sidebar, SidebarNav, OrgSwitcher, UserMenu, MobileNav, Topbar }
│   ├── auth/   { AuthCard, PasswordField, GoogleButton, PasswordStrengthMeter, ResendButton }
│   ├── feedback/ { UpgradeModal, ConfirmDialog, EmptyState, ErrorState, PageSkeleton,
│   │               TableSkeleton, FormSkeleton, InlineFieldError }
│   └── providers/ { QueryProvider, SessionProvider, UpgradeModalProvider }
├── lib/
│   ├── api.ts        # the client — §7.3
│   ├── errors.ts     # ApiError, PlanLimitError, isApiError, code constants
│   ├── session.ts    # getSession() server-side, useSession() client-side
│   ├── plans.json    # MIRROR of e-commerce-api/plan/plans.json, CI-diffed
│   ├── plans.ts      # typed accessors over plans.json
│   └── utils.ts      # cn(), formatMoney, formatDate
├── hooks/ { useApiQuery, useApiMutation, useDebounce, useToastError }
├── middleware.ts     # edge: redirect unauthenticated (cookie presence only) away from (app)
└── types/api.ts      # hand-written mirrors of §10 payloads
```

Libraries: `@tanstack/react-query` v5 (lists, polling, optimistic updates), `react-hook-form` + `zod` + `@hookform/resolvers` (every form), `sonner` (toasts, via shadcn), `lucide-react` (icons).

### 7.2 Component tree — authenticated shell

```
RootLayout
└── QueryProvider ▸ SessionProvider ▸ UpgradeModalProvider ▸ Toaster
    └── (app)/layout  [server: GET /auth/me → redirect(/login?next=…) on 401]
        └── AppShell
            ├── Sidebar
            │   ├── OrgSwitcher      (session.organizations; single org → static label)
            │   ├── SidebarNav       Dashboard · Products · Categories · Import/Export · Settings
            │   │                    (items filtered by session.role — hidden, not disabled)
            │   └── PlanUsageBadge   (plan name + "Upgrade" for admins)
            ├── Topbar
            │   ├── Breadcrumbs
            │   ├── PastDueBanner    (subscription.status === 'past_due')
            │   └── UserMenu         Profile · Theme · Log out
            └── <main>{children}</main>   ← Suspense boundary + <PageSkeleton/> fallback
```

Auth screens:

```
(auth)/layout ▸ AuthCard
├── SignupForm         full_name, email, PasswordField+StrengthMeter, organization_name
│                      GoogleButton · "Already have an account?"
├── LoginForm          email, password, GoogleButton, "Forgot password?"
├── ForgotPasswordForm email → always shows the generic confirmation panel
├── ResetPasswordForm  password ×2, token from searchParams
├── VerifyEmailPanel   auto-POSTs on mount → success redirect | expired + ResendButton
├── CheckEmailPanel    "We sent a link to {email}" + ResendButton (60s cooldown)
└── AcceptInvitePanel  org name + role → [Log in to join] | [Create account]
```

Onboarding (docs/04 §2) is inside `(app)` and gated by a `needs_onboarding` flag derived client-side from "org has zero categories and zero products"; both steps are skippable and route to `/dashboard`.

### 7.3 API client contract — `lib/api.ts`

```ts
export async function api<T>(
  path: string,
  init?: { method?: HttpMethod; body?: unknown; query?: Record<string, unknown>;
           signal?: AbortSignal }
): Promise<T>;
```

Behaviour, in order:

1. Prefixes `NEXT_PUBLIC_API_URL` + `/v1`; always `credentials: 'include'`.
2. For non-`GET`: reads the `__Host-csrf` cookie and sets `X-CSRF-Token`. If the cookie is absent it calls `/auth/refresh` once first.
3. **401 → single-flight refresh.** All concurrent 401s await one shared `POST /auth/refresh` promise; on success each original request is retried **once**; on failure the client clears state and does `router.replace('/login?next=' + encodeURIComponent(location.pathname))` with a `"Session expired"` toast (docs/04 §11). The retry never loops — a second 401 propagates.
4. **402 → `PlanLimitError`** carrying `{resource, used, limit, plan}`. The `UpgradeModalProvider` catches it globally (React Query `onError` + an error-boundary hook) and opens the single `UpgradeModal` — features never build their own (docs/04 §8).
5. **403** → `"You don't have permission to do that."` toast; if `details.issue === 'org_read_only'` the copy switches to the billing message with a link.
6. **404** → `ApiError` with code `NOT_FOUND`; page-level code renders the in-shell not-found.
7. **409** → returned to the caller so forms can attach an inline field error (`details[0].field` → `setError`).
8. **429** → toast "Too many requests — try again in {retry_after}s", with the submit button disabled for that duration.
9. **Network/5xx** → toast with a Retry button; form state is preserved (never reset on failure).
10. Success `204` → resolves `undefined`; otherwise parses JSON.

`useApiMutation` wraps `useMutation` with (4)(5)(8)(9) pre-wired, so a feature only handles (7).

### 7.4 Standard UI conventions (docs/04 §11)

| Situation | Component |
|---|---|
| Session expired | redirect to `/login?next=…` + `toast.info("Session expired")` |
| Offline / 5xx | `toast.error(msg, { action: { label: 'Retry', onClick } })`, form input preserved |
| 402 plan limit | `<UpgradeModal>` — usage bar, current/limit, plan name, `[View plans]` → `/settings/billing` |
| 403 role | `toast.error("You need Manager access")` |
| 404 | `(app)/not-found.tsx` inside the shell |
| List loading | `<TableSkeleton rows={limit} />`; detail pages `<FormSkeleton/>`; never a spinner for >1 element |
| Destructive action | `<ConfirmDialog>` — always, never single-click |
| Empty state | `<EmptyState icon title description action>` |

`UpgradeModal` and `ConfirmDialog` are singletons driven by context so any feature can open them from a hook: `useUpgradeModal().open(details)`, `useConfirm({title, description, destructive})`.

### 7.5 Route protection

`middleware.ts` (edge) does a cheap cookie-presence check to keep unauthenticated users out of `(app)` and authenticated users out of `(auth)`. It is **UX only** — the real check is `(app)/layout.tsx` calling `GET /auth/me` server-side (forwarding cookies) and the API's own middleware. Never trust the edge check for authorization.

---

## 8. Plan limits (LP-03)

`e-commerce-api/plan/plans.json` — single source of truth, `go:embed`ed:

```json
{
  "free":    { "label": "Free",    "price_monthly": 0,  "max_products": 50,    "max_categories": 10,   "max_users": 1 },
  "starter": { "label": "Starter", "price_monthly": 19, "max_products": 1000,  "max_categories": null, "max_users": 3 },
  "pro":     { "label": "Pro",     "price_monthly": 49, "max_products": 10000, "max_categories": null, "max_users": 10 }
}
```

`null` = unlimited. `e-commerce-web/lib/plans.json` is a byte-identical copy; CI runs `diff e-commerce-api/plan/plans.json e-commerce-web/lib/plans.json` and fails the build on drift. The landing page's pricing table, the billing page's usage bars, and the API's enforcement therefore cannot disagree.

```go
package plan

type Resource string
const (
    ResourceProducts   Resource = "products"
    ResourceCategories Resource = "categories"
    ResourceUsers      Resource = "users"
)

type Limits struct {
    Label         string `json:"label"`
    PriceMonthly  int    `json:"price_monthly"`
    MaxProducts   *int   `json:"max_products"`
    MaxCategories *int   `json:"max_categories"`   // nil = unlimited
    MaxUsers      *int   `json:"max_users"`
}

func For(code string) Limits

// CheckLimit runs INSIDE the caller's transaction, before the INSERT.
// Returns nil, or a *web.APIError with status 402 / code PLAN_LIMIT_REACHED
// and details {resource, used, limit, plan}.
func CheckLimit(ctx context.Context, tx pgx.Tx, r Resource) error

// CheckLimitN is for bulk paths (CSV import): checks used+n against the limit.
func CheckLimitN(ctx context.Context, tx pgx.Tx, r Resource, n int) error

// Usage powers GET /billing.
func Usage(ctx context.Context, tx pgx.Tx) (map[Resource]struct{ Used int; Limit *int }, error)
```

`CheckLimit` reads `subscriptions.plan` for the current org (RLS-scoped, so it needs no org argument), counts the resource, and compares. Counting happens inside the same transaction as the insert, which — combined with `SERIALIZABLE`-free `SELECT count(*)` — permits a small over-count under concurrency; that is accepted (a tenant may briefly hold 51 products on Free). If exactness ever matters, add a `FOR UPDATE` on the `subscriptions` row.

A `canceled` subscription reverts to Free limits: existing data is retained, creation past the Free limits is blocked (TDD §4.7).

---

## 9. Activity log

```go
package activity

type EntityType string  // "product" | "category"
type Action     string  // "created" | "updated" | "deleted" | "archived" | "restored" | "imported"

type Diff map[string]struct {
    Old any `json:"old"`
    New any `json:"new"`
}

// Record inserts one activity_logs row inside the caller's transaction.
// organization_id comes from the RLS session var; user_id from the context.
// Callers pass nil diff for created/deleted.
func Record(ctx context.Context, tx pgx.Tx,
    entityType EntityType, entityID uuid.UUID, action Action, diff Diff) error

// RecordBatch for importer/bulk paths — one multi-row INSERT.
func RecordBatch(ctx context.Context, tx pgx.Tx, entries []Entry) error
```

Rules: `Record` is called in the *same* transaction as the mutation, so a rolled-back change leaves no log entry. `Diff` contains only changed fields, values rendered as they appear in the API (money as decimal strings). Never log secrets or full request bodies. For worker-driven writes (`imported`) the acting user is the job's `created_by`; the worker sets it via `db.WithTenantTxAs(orgID, userID, …)`.

---

## 10. Shared contract — what every other feature imports

> This section is the interface. Code against it without reading `web/`, `db/`, `plan/` or `activity/`.

### 10.1 `db`

```go
func WithTenantTx[T any](ctx context.Context, pool *pgxpool.Pool, fn func(pgx.Tx) (T, error)) (T, error)
func WithTenantTxAs[T any](ctx context.Context, pool *pgxpool.Pool, orgID, userID uuid.UUID, fn func(pgx.Tx) (T, error)) (T, error)
func WithTx[T any](ctx context.Context, pool *pgxpool.Pool, fn func(pgx.Tx) (T, error)) (T, error)

func OrgFrom(ctx context.Context)  (uuid.UUID, bool)
func UserFrom(ctx context.Context) (uuid.UUID, bool)

func IsUniqueViolation(err error, constraint string) bool
func IsForeignKeyViolation(err error) bool
func IsNoRows(err error) bool
```

Use `WithTenantTx` for everything tenant-owned. Inside `fn`, SQL may write `organization_id` as `app_current_org()` and may omit the tenant predicate on reads (RLS covers it) — but **still write it** for defence in depth and index use.

### 10.2 `web` — errors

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
    CodeInternal        ErrorCode = "INTERNAL"
)

type FieldIssue struct {
    Field string `json:"field"`
    Issue string `json:"issue"`
}

type APIError struct {
    Status  int
    Code    ErrorCode
    Message string
    Details any        // omitted from JSON when nil
}
func (e *APIError) Error() string
func (e *APIError) Unwrap() error

// Constructors — stores return these; handlers pass them to ErrorFrom.
func Validation(msg string, issues ...FieldIssue) *APIError   // 400
func Unauthenticated(msg string) *APIError                    // 401
func PlanLimit(resource string, used int, limit *int, plan string) *APIError  // 402
func Forbidden(msg string) *APIError                          // 403
func NotFound(resource string) *APIError                      // 404
func Conflict(msg string, details any) *APIError              // 409
func RateLimited(retryAfter int) *APIError                    // 429
func Internal(err error) *APIError                            // 500, wraps + logs

// Handlers use exactly one of these two.
func Error(w http.ResponseWriter, r *http.Request, status int, err error)
func ErrorFrom(w http.ResponseWriter, r *http.Request, err error)
```

`ErrorFrom` mapping, in order: `*APIError` → as-is · `pgx.ErrNoRows` → 404 · `23505` unique violation → 409 `{field, issue:"already_exists"}` · `23503` FK violation → 409 · `context.DeadlineExceeded` → 503 · anything else → 500 `INTERNAL` with the cause logged, never returned.

### 10.3 `web` — requests and responses

```go
// Decode: 1 MiB cap, DisallowUnknownFields, then go-playground/validator on
// struct tags. Returns a ready-made *APIError (400) with per-field issues.
func Decode(r *http.Request, dst any) error

func JSON(w http.ResponseWriter, status int, v any)   // sets Content-Type, no-store
func NoContent(w http.ResponseWriter)                 // 204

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
func ParsePage(r *http.Request) (PageParams, error)   // 400 if limit ∉ {25,50,100}
func (p PageParams) Offset() int
func NewMeta(p PageParams, total int) Meta

func Page[T any](w http.ResponseWriter, data []T, m Meta)   // writes 200 {data, meta}
```

Return `{"data": [...]}` with **no** `meta` for unpaginated collections (e.g. the category tree). `List[T]` always serialises `data` as `[]`, never `null`.

### 10.4 `web` — identity and middleware

```go
type Role string
const (
    RoleAdmin   Role = "admin"
    RoleManager Role = "manager"
    RoleViewer  Role = "viewer"
)

type Identity struct {
    UserID    uuid.UUID
    OrgID     uuid.UUID
    Role      Role
    SessionID uuid.UUID   // refresh family_id
    Email     string
    ReadOnly  bool        // org is past_due beyond grace
}

func Ident(ctx context.Context) (Identity, bool)
func MustIdent(ctx context.Context) Identity   // panics; only after Tenant middleware

func RequireRole(roles ...Role) func(http.Handler) http.Handler
func RequestIDOf(ctx context.Context) string
```

Guaranteed for any route mounted in the authenticated group: `MustIdent(ctx)` is populated, `db.OrgFrom(ctx)`/`db.UserFrom(ctx)` are set, and the CSRF check has already passed for mutations.

### 10.5 `plan` and `activity`

See §8 and §9 — those signatures are the contract.

### 10.6 Frontend contract

```ts
// lib/errors.ts
export type ApiErrorCode =
  | 'VALIDATION_ERROR' | 'UNAUTHENTICATED' | 'PLAN_LIMIT_REACHED' | 'FORBIDDEN'
  | 'NOT_FOUND' | 'CONFLICT' | 'RATE_LIMITED' | 'INTERNAL';

export class ApiError extends Error {
  status: number; code: ApiErrorCode; details?: unknown;
}
export class PlanLimitError extends ApiError {
  resource: 'products' | 'categories' | 'users';
  used: number; limit: number | null; plan: 'free' | 'starter' | 'pro';
}
export function isApiError(e: unknown): e is ApiError;
export function fieldIssues(e: unknown): { field: string; issue: string }[];

// lib/api.ts
export function api<T>(path: string, init?: ApiInit): Promise<T>;

// lib/session.ts
export type Session = {
  user: { id: string; email: string; full_name: string; email_verified: boolean; avatar_url: string | null };
  organization: { id: string; name: string; slug: string; logo_url: string | null };
  role: 'admin' | 'manager' | 'viewer';
  subscription: { plan: 'free' | 'starter' | 'pro';
                  status: 'active' | 'past_due' | 'canceled';
                  current_period_end: string | null };
  organizations: { id: string; name: string; role: 'admin' | 'manager' | 'viewer' }[];
};
export async function getSession(): Promise<Session | null>;   // server components
export function useSession(): Session;                          // client, inside (app)
export function useCan(...roles: Session['role'][]): boolean;   // control visibility

// types/api.ts
export type Paginated<T> = { data: T[]; meta: { page: number; limit: number; total: number; total_pages: number } };

// hooks
export function useApiQuery<T>(key: unknown[], path: string, opts?): UseQueryResult<T>;
export function useApiMutation<TIn, TOut>(path: string, method: HttpMethod, opts?): UseMutationResult<TOut, ApiError, TIn>;

// feedback
export function useUpgradeModal(): { open(d: PlanLimitError['details']): void };
export function useConfirm(): (opts: { title: string; description: string; destructive?: boolean }) => Promise<boolean>;
```

Every feature: use `useApiQuery`/`useApiMutation`, render `<TableSkeleton>` while loading, `<EmptyState>` when `data.length === 0`, gate write controls with `useCan('admin','manager')` (hide, don't disable — docs/04 §10), and let 402/403/429/network errors fall through to the shared handlers.

---

## 11. Test hooks this feature must provide

- `internal/testutil.NewDB(t)` — testcontainers Postgres 16, runs `migrations/`, returns a pool connected as `app_rw`.
- `internal/testutil.SeedTwoOrgs(t, pool)` — Org A / Org B, one admin+manager+viewer each; the fixture ISO-T01…T07 and RBAC-T01…T09 build on.
- `internal/testutil.NewRedis(t)`, `testutil.AsRole(t, role)` returning an authenticated `*http.Client` with cookies.
- CI gate: the tenant-isolation suite runs against every migration (TDD §9); a raw-SQL assertion that each RLS table returns 0 rows with `app.current_org` unset.

---

## 12. Open items for the orchestrator

1. `refresh_tokens.family_id` / `replaced_by` and `users.token_epoch` extend docs/02 §3.9 — needed for AUTH-T06/T05. Flagged, not silently added.
2. Signup returns `409` on a taken email (docs/04 §2 requirement) rather than a generic response; enumeration risk accepted and rate-limited.
3. `resolve_membership` and `resolve_pending_invitation` are the only two `SECURITY DEFINER` functions; any third needs review.
4. Frontend and API must share a registrable domain for the `__Host-` cookies to work (D6) — affects deployment config.
</content>
