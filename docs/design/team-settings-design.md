# `team-settings` — Design

**Status:** design only. Wave 3, extends a green codebase.
**Owns:** `org/` (backend), `app/(app)/settings/**` + `app/(auth)/accept-invite` (frontend).
**Builds on:** `docs/design/auth-tenancy-contract.md` (foundation),
`docs/design/frontend-foundation-contract.md` (design system),
`docs/design/media-contract.md` (presign, for the logo only).

**Migration: none.** `memberships`, `invitations`, the `member_role` and
`invitation_status` enums, `accept_invitation`, `resolve_pending_invitation`,
`users.token_epoch` and `refresh_tokens.family_id` all shipped in `0001`. §3.6
records one shipped-schema smell and why it is handled in the store rather than
with `0007_team.sql`.

---

## 0. The five things that make this feature non-trivial

1. **The last-admin invariant is a concurrency problem, not a UI check.** Two
   admins demoting each other at the same instant must not both succeed. Solved
   with a deterministic `FOR UPDATE` lock over the org's admin set (§4).
2. **Accepting an invitation is inherently cross-tenant** — the accepting user is
   not yet a member, so RLS cannot see the target org. That is *why*
   `accept_invitation` is `SECURITY DEFINER`. We use it; we do not add a fifth
   definer function (§5).
3. **Role changes are already live per request** because the foundation
   deliberately keeps `role` out of the JWT. Our job is to *not break that* (§6).
4. **Removing a member must 401 them immediately**, which means `token_epoch` +
   refresh-family revocation + the Redis epoch cache, in that order (§7).
5. **Pending invitations consume plan seats.** Otherwise an org invites past its
   limit and the 402 lands on the invitee, who cannot fix it (§8).

---

## 1. API surface

Base `/v1`. Every response uses the foundation envelope. `VALIDATION_ERROR` is
**400**. `details` is an **array** `[{field,issue}]` for validation and for the
409s below. Cross-tenant ids are **404**, never 403. `limit ∉ {25,50,100}` → 400.

| Method | Path | Auth | Roles | Read-only guard | Success |
|---|---|---|---|---|---|
| GET | `/organization` | session+tenant | admin, manager, viewer | — | 200 |
| PATCH | `/organization` | session+tenant | **admin** | yes | 200 |
| GET | `/members` | session+tenant | **admin** | — | 200 paginated |
| PATCH | `/members/{id}` | session+tenant | **admin** | yes | 200 |
| DELETE | `/members/{id}` | session+tenant | **admin** | yes | 204 |
| POST | `/invitations` | session+tenant | **admin** | yes | 201 |
| GET | `/invitations` | session+tenant | **admin** | — | 200 paginated |
| POST | `/invitations/{id}/resend` | session+tenant | **admin** | yes | 200 |
| DELETE | `/invitations/{id}` | session+tenant | **admin** | yes | 204 |
| GET | `/invitations/lookup` | **public** | — | — | 200 |
| POST | `/invitations/accept` | **session, no tenant** | any | — | 200 |

`manager` and `viewer` get **403 FORBIDDEN** `{required_roles:["admin"]}` on every
admin row. This matches TDD §3.2 and the contract's RBAC matrix verbatim.

**Two additions beyond docs/03 §7, both justified:**

- `POST /invitations/{id}/resend` — docs/04 §7 mandates a **Resend** control on
  every pending-invitation row. The alternative (re-`POST /invitations` with the
  same address) collides with `UNIQUE (organization_id, email, status)` and would
  force the create endpoint to be secretly an upsert. An explicit, admin-only,
  email-rate-limited route is smaller and honest.
- `GET /invitations/lookup?token=…` — the accept-invite screen must render *"You
  have been invited to **Acme Inc** as a **Manager**"* **before** the visitor has
  a session (they may not have an account yet). The only alternative is putting
  the org name in the email link as a query parameter, which is spoofable. The
  token is 32 random bytes, so this is not an enumeration oracle; it is public and
  IP-rate-limited. **It needs no new `SECURITY DEFINER` function** — see §5.1.

### 1.1 `GET /organization` → 200

```jsonc
{
  "id": "0f9c…", "name": "Acme Inc", "slug": "acme-inc",
  "logo_url": "https://cdn.example.com/orgs/0f9c…/logos/Xq7f….png",   // or null
  "created_at": "2026-01-04T09:12:00Z",
  "member_count": 3,
  "pending_invitation_count": 1,
  "seats": { "used": 4, "limit": 3, "plan": "starter" }               // limit null = unlimited
}
```

`seats` comes from `plan.Usage(ctx, tx)["users"]` plus `plan.Current(...)`, so it
carries the same semantics as the 402 the invite endpoint throws. No member
emails here — this endpoint is viewer-readable.

### 1.2 `PATCH /organization` → 200

```jsonc
{ "name": "Acme Incorporated",                    // optional, 1..80
  "logo_storage_key": "orgs/0f9c…/pending/Xq7f…"  // optional; null clears the logo
}
```

- Returns the same body as §1.1.
- **`logo_url` is never client-settable.** The client sends a `storage_key` it
  obtained from `POST /media/uploads`; the server verifies the bytes and derives
  the URL (§9). Accepting a URL would let an admin point every member's app shell
  at an attacker-controlled host — a stored-XSS/SSRF/IP-logging vector with no
  upside.
- **`slug` is not editable.** It is globally unique and is the key
  `list_user_organizations` and every stored link resolve against; renaming it is
  a separate, larger change.
- Empty body (`{}`) → 400 `[{field:"", issue:"required"}]`. At least one field.
- 400 `[{field:"name", issue:"too_long"}]` over 80 characters.
- Writes `activity_logs`: `EntityOrganization` / `ActionUpdated`, diff limited to
  the changed fields (`name`, `logo_url`).

### 1.3 `GET /members?page=&limit=` → 200 `web.Page`

```jsonc
{ "data": [
    { "id": "mem_uuid",                    // membership id — the {id} in the routes below
      "user_id": "usr_uuid",
      "email": "jane@acme.com",
      "full_name": "Jane Doe",
      "avatar_url": null,
      "role": "admin",
      "joined_at": "2026-01-04T09:12:00Z",
      "last_active_at": "2026-08-11T07:44:00Z",   // memberships.last_used_at, nullable
      "is_you": true }
  ],
  "meta": { "page": 1, "limit": 25, "total": 3, "total_pages": 1 } }
```

`is_you` is computed server-side from the JWT `sub`, so no client compares ids to
decide whether to hide the "remove yourself" affordance.

Ordering: `role` (admin, manager, viewer) then `full_name` — admins first, which
is what an admin auditing the list wants. `member_role` is a Postgres enum, so
`ORDER BY role` already sorts in declaration order.

### 1.4 `PATCH /members/{id}` → 200

```jsonc
{ "role": "manager" }   // required, one of admin|manager|viewer
```

Returns the updated member object (§1.3).

| Status | code | details | When |
|---|---|---|---|
| 400 | `VALIDATION_ERROR` | `[{field:"role", issue:"unsupported_value"}]` | not one of the three roles |
| 400 | `VALIDATION_ERROR` | `[{field:"id", issue:"invalid_uuid"}]` | malformed path id (a client bug — not 404) |
| 403 | `FORBIDDEN` | `{required_roles:["admin"]}` | manager/viewer |
| 404 | `NOT_FOUND` | `null` | no such membership **or** another org's |
| **409** | `CONFLICT` | `[{field:"role", issue:"last_admin"}]` | demoting the only admin |
| 503 | `UNAVAILABLE` | `null` | lock timeout / deadlock under contention (§4.3) |

Setting the role a member already has is a **200 no-op** and writes no activity
entry.

### 1.5 `DELETE /members/{id}` → 204

| Status | code | details | When |
|---|---|---|---|
| 404 | `NOT_FOUND` | `null` | absent or cross-tenant |
| **409** | `CONFLICT` | `[{field:"id", issue:"last_admin"}]` | removing the only admin |
| **409** | `CONFLICT` | `[{field:"id", issue:"cannot_remove_self"}]` | `id` is your own membership |

**Self-removal is refused.** It would revoke the caller's own session
mid-request, and there is no "leave organization" flow in scope. Self-*demotion*
via `PATCH` is allowed (subject to the last-admin guard) — that is the legitimate
"hand over admin" action. `cannot_remove_self` is a new `issue` string; add it to
`web`'s known list and to `issueMessage` in `lib/errors.ts`.

Side effects, all in the same transaction (§7): membership deleted, every refresh
token for that user revoked, `users.token_epoch` incremented,
`activity_logs` entry (`EntityMember` / `ActionDeleted`). After commit, the Redis
epoch key is rewritten.

### 1.6 `POST /invitations` → 201

```jsonc
// request
{ "email": "sam@acme.com", "role": "manager" }
// 201
{ "id": "inv_uuid", "email": "sam@acme.com", "role": "manager",
  "status": "pending", "expires_at": "2026-08-19T09:00:00Z",
  "created_at": "2026-08-12T09:00:00Z",
  "invited_by": { "id": "usr_uuid", "full_name": "Jane Doe" } }
```

docs/03 §7 shows a thinner 201 (`{id,status,expires_at}`); returning the full
object is a superset and lets the UI append the row without a refetch.

| Status | code | details | When |
|---|---|---|---|
| 400 | `VALIDATION_ERROR` | `[{field:"email", issue:"invalid_email"}]` | not RFC5322 / over 254 chars |
| 400 | `VALIDATION_ERROR` | `[{field:"role", issue:"unsupported_value"}]` | bad role |
| **402** | `PLAN_LIMIT_REACHED` | `{resource:"users", used, limit, plan}` | seat quota (§8) |
| 403 | `FORBIDDEN` | `{issue:"org_read_only"}` | past-due org |
| 409 | `CONFLICT` | `[{field:"email", issue:"already_member"}]` | that address is already a member (incl. yourself) |
| 409 | `CONFLICT` | `[{field:"email", issue:"already_exists"}]` | a live pending invitation exists — use Resend |
| 429 | `RATE_LIMITED` | `{retry_after}` | 20 invitations/hour/org, or 3 mails/hour/address |

**The response is byte-identical whether or not a user account exists for that
address.** No `user_exists` flag, no invitee name, no timing fork — the row is
inserted and the email is queued either way. `already_member` is not an
enumeration leak because an admin can already read the member list.

The token is never in the response, never in a log line, and never in an activity
diff. It exists in plaintext exactly once: in the email body.

### 1.7 `GET /invitations?page=&limit=` → 200 `web.Page`

Lists **pending** invitations only (docs/03: "List pending invites"). A row whose
`expires_at` has passed is still `status: "pending"` in the database but is
reported as `expired`, which is what gives Resend something to act on:

```jsonc
{ "data": [
    { "id": "inv_uuid", "email": "sam@acme.com", "role": "manager",
      "status": "expired",                      // "pending" | "expired" (derived)
      "expires_at": "2026-08-05T09:00:00Z",
      "created_at": "2026-07-29T09:00:00Z",
      "invited_by": { "id": "usr_uuid", "full_name": "Jane Doe" } }
  ],
  "meta": { … } }
```

Ordering: `created_at DESC`.

### 1.8 `POST /invitations/{id}/resend` → 200

No body. Returns the invitation object with a **new** `expires_at` (now + 7 days).
Rotates `token_hash` — **the previous link stops working immediately**, which is
the point: a forwarded or leaked old link must not survive a resend. Works on
both live and lapsed pending rows.

`404` if absent/cross-tenant/not pending. `429` on 3 mails/hour/address.

### 1.9 `DELETE /invitations/{id}` → 204 (revoke)

| Outcome | Response |
|---|---|
| was pending (live or lapsed) | **204** — row deleted, activity entry written |
| already deleted / never existed / cross-tenant | **204** — idempotent; the admin's intent already holds |
| already `accepted` | **409** `CONFLICT` `{ "status": "accepted" }` (object details) — revoking is meaningless; use Remove member |

Revocation **deletes the row** rather than setting `status='revoked'`. See §3.6.

### 1.10 `GET /invitations/lookup?token=…` → 200 (public)

```jsonc
{ "organization": { "name": "Acme Inc", "logo_url": null },
  "role": "manager",
  "email": "sam@acme.com",
  "expires_at": "2026-08-19T09:00:00Z",
  "invited_by": "Jane Doe" }
```

Any failure — unknown token, revoked, expired, already accepted, empty token — is
one indistinguishable **400** `VALIDATION_ERROR`
`[{field:"token", issue:"invalid_or_expired"}]`. This is TEAM-T02: the screen
renders a friendly panel, never a stack trace, and the four failure modes are not
distinguishable to whoever holds the link.

No org id, no member list, no invitation id. The full `email` is returned because
the holder of the link already received it in their inbox, and the frontend needs
it to detect "you are logged in as someone else" (§13.4).

Rate limit: `RateLimitIP`, 10/min, **fails closed** — same group as the public
auth routes.

### 1.11 `POST /invitations/accept` → 200

```jsonc
// request
{ "token": "…" }
// 200
{ "organization": { "id": "0f9c…", "name": "Acme Inc", "slug": "acme-inc",
                    "logo_url": null },
  "role": "manager" }
```

Requires a **session** but **no tenant context and no role** (§2.2). The auth
contract §9 already lists this route as session-authenticated; auth's own design
sketch mounts a stub in the public group. This feature owns the real handler —
see the coordination note in §14.

| Status | code | details | When |
|---|---|---|---|
| 400 | `VALIDATION_ERROR` | `[{field:"token", issue:"invalid_or_expired"}]` | unknown/expired/revoked/already-accepted/empty token |
| 401 | `UNAUTHENTICATED` | `null` | no session — the frontend routes to login first |
| **402** | `PLAN_LIMIT_REACHED` | `{resource:"users", …}` | the *inviting* org is at its seat quota (§8.2) |
| 403 | `FORBIDDEN` | `[{field:"token", issue:"invitation_mismatch"}]` | the invitation is for a different address than the session's |
| 200 | — | — | already a member: idempotent, existing role returned unchanged |

`token` is **not** marked `required` by the validator, mirroring the auth
contract's divergence #9: an absent token must be indistinguishable from a wrong
one.

`invitation_mismatch` and `already_member` are already in the foundation's known
`issue` list — they were reserved for exactly this.

---

## 2. Routing and middleware

### 2.1 Mount block (`cmd/api/main.go`)

```go
r.Route("/v1", func(r chi.Router) {

  // --- public, IP-limited (joins the existing auth public group) ---
  r.Group(func(r chi.Router) {
    r.Use(web.RateLimitIP(limiter, cfg.RateLimitIP))     // 10/min/IP, fails CLOSED
    r.Get("/invitations/lookup", org.H.LookupInvitation)
  })

  // --- session only: authenticated, but NOT tenant-scoped ---
  r.Group(func(r chi.Router) {
    r.Use(web.Authenticate(codec, authStore.Epoch))
    r.Use(web.RateLimitUser(limiter, cfg.RateLimitUser))
    r.Use(web.CSRF(cfg.AllowedOrigins))
    r.Post("/invitations/accept", org.H.AcceptInvitation)   // no web.Tenant, no RequireRole
  })

  // --- the standard authenticated, tenant-scoped group ---
  r.Group(func(r chi.Router) {
    r.Use(web.Authenticate(codec, authStore.Epoch))
    r.Use(web.RateLimitUser(limiter, cfg.RateLimitUser))
    r.Use(web.CSRF(cfg.AllowedOrigins))
    r.Use(web.Tenant(pool, web.TenantConfig{PastDueGrace: cfg.PastDueGrace}))

    r.With(web.RequireRole(web.RoleAdmin, web.RoleManager, web.RoleViewer)).
      Get("/organization", org.H.GetOrganization)

    r.With(web.ReadOnlyGuard, web.RequireRole(web.RoleAdmin)).
      Patch("/organization", org.H.UpdateOrganization)

    r.With(web.RequireRole(web.RoleAdmin)).Get("/members", org.H.ListMembers)
    r.With(web.RequireRole(web.RoleAdmin)).Get("/invitations", org.H.ListInvitations)

    r.With(web.ReadOnlyGuard, web.RequireRole(web.RoleAdmin)).Group(func(r chi.Router) {
      r.Patch ("/members/{id}",           org.H.UpdateMemberRole)
      r.Delete("/members/{id}",           org.H.RemoveMember)
      r.Post  ("/invitations",            org.H.CreateInvitation)
      r.Post  ("/invitations/{id}/resend",org.H.ResendInvitation)
      r.Delete("/invitations/{id}",       org.H.RevokeInvitation)
    })
  })
})
```

`RequireRole` is a flat allowlist with no hierarchy — every route names its roles,
so the RBAC matrix stays greppable.

### 2.2 Why `POST /invitations/accept` skips `web.Tenant`

`web.Tenant` resolves the caller's role in the org named by the JWT `org` claim.
The accepting user either has no org at all (fresh OAuth signup) or is currently
scoped to a **different** org. Running `Tenant` would either 401 them or, worse,
put the *wrong* org in `db.OrgFrom(ctx)` while the store writes to the inviting
org. The handler therefore establishes the target org itself, from the invitation
row, via `db.WithTenantTxAs` — the helper the foundation added for exactly this
("for signup and invite-accept, where the org is not yet in the context").

Consequence: the store may **not** call `db.WithTenantTx` on this path, and must
not call `web.MustIdent(...).OrgID`. It uses `ident.UserID` and `ident.Email` only.

---

## 3. Exactly what we touch in the database

### 3.1 Tables read/written

| Table | Ops | RLS | Notes |
|---|---|---|---|
| `organizations` | SELECT, UPDATE `name`, `logo_url`, `updated_at` | yes (`id = app_current_org()`) | `slug` never written |
| `memberships` | SELECT, SELECT…FOR UPDATE, UPDATE `role`, INSERT, DELETE | yes | `last_used_at` is **read only** here — login owns writes |
| `invitations` | SELECT, INSERT, UPDATE (`token_hash`, `expires_at`), DELETE | yes | `status` transitions only via `accept_invitation` |
| `users` | SELECT (`email`, `full_name`, `avatar_url`), UPDATE `token_epoch` | **no** | see §3.4 |
| `refresh_tokens` | UPDATE `revoked_at` | **no** | see §3.4 |
| `subscriptions` | SELECT (via `plan.CheckLimit` / `plan.Usage`) | yes | never written here |
| `activity_logs` | INSERT (via `activity.Record`) | yes | never read here |

**No new table, no new column, no new index, no new enum value, no new function.**
`testutil.TenantTables` needs no addition — `memberships` and `invitations` are
already in it from wave 1, and `SeedTwoOrgs` already seeds both, so the ISO-T01..T07
suite already covers everything we touch.

### 3.2 Functions used

| Function | Where | Why |
|---|---|---|
| `resolve_pending_invitation(p_email citext, p_token_hash text)` | lookup, accept | reads `invitations` with **no org context** — that is what the definer is for |
| `accept_invitation(p_invitation uuid)` | accept | atomic single-use `pending → accepted` claim |
| `app_current_org()`, `app_current_user()` | every write | the RLS session variables, never string-interpolated |

We call `resolve_pending_invitation(NULL, sha256hex(token))`. Its shipped
contract matches "on `token_hash` when supplied, otherwise on `email`", filtered
by `status='pending' AND expires_at > now()`. If the shipped signature rejects a
NULL email, that is a contract bug — raise it rather than adding a fifth definer
function.

**We add no `SECURITY DEFINER` function.** The org-name lookup that a naive design
would need one for is obtained instead by re-entering under the invitation's own
org: `db.WithTenantTxAs(ctx, pool, inv.OrganizationID, uuid.Nil, …)`. The caller
has already proven possession of a 32-byte token bound to that exact org, so
setting `app.current_org` to it is the same authorisation the definer function
would have performed — but scoped, transaction-local, and RLS-enforced for
everything else the transaction touches.

### 3.3 `plan.RegisterCount` override (§8)

```go
// org/store.go
func init() {
    plan.RegisterCount(plan.ResourceUsers, "memberships", `
        select (select count(*) from memberships)
             + (select count(*) from invitations
                 where status = 'pending' and expires_at > now())`)
}
```

Both sub-selects are RLS-scoped, so no org predicate is needed (one is still
written in the real queries elsewhere for index use; here the counts are over the
whole visible set by definition).

### 3.4 Touching the two non-RLS tables inside a tenant transaction

Member removal must atomically (a) delete an RLS-protected `memberships` row and
(b) revoke sessions in the non-RLS `users` / `refresh_tokens` tables. The
foundation forbids **nested** `WithTenantTx` and says `WithTx` is "only for the
three non-RLS tables". Those two rules are not in conflict: `WithTx` exists for
callers that have *no* tenant, not as a prohibition on writing unpoliced tables
from a tenant transaction. `refresh_tokens` and `users` carry no RLS policy, so
`app.current_org` being set is irrelevant to them.

So: **one `db.WithTenantTx`, all four statements inside it.** This is the only
place `org` writes an auth-owned table, and it is safe because the target
`user_id` comes from `DELETE … RETURNING user_id` — never from the request body.
RLS guarantees that row was in the caller's org, so an admin cannot revoke the
sessions of a user they cannot see.

### 3.5 Error classification the store must add

`web.ErrorFrom` does not map lock failures. The org store classifies them with
the already-exported `db.PgError`:

```
55P03 lock_not_available (lock_timeout, 5s session default)  -> web.Unavailable()   // 503
40P01 deadlock_detected                                      -> web.Unavailable()   // 503
23505 on invitations (organization_id,email,status)          -> 409 [{field:"email", issue:"already_exists"}]
```

503 is the honest answer to "too much concurrent admin churn, retry" — and the
frontend's `useApiMutation` already gives a 503 a working Retry action for free.

### 3.6 One shipped-schema smell, handled in the store (no migration)

`invitations` carries `UNIQUE (organization_id, email, status)`. That permits at
most **one row per status per (org, email)** — so a second invite→revoke cycle for
the same address would collide on a second `revoked` row, and an
invite→accept→remove→re-invite→accept cycle would collide on a second `accepted`
row. Both are ordinary user journeys.

**Chosen fix (store-level, no migration): terminal states are represented by row
deletion, not by a terminal `status` value.**

- Revoke **deletes** the row (§1.9).
- Lapsed pending rows are **deleted** lazily by `POST /invitations` before it
  inserts (§10.1, step 4) — no cron, no `expired` rows.
- `POST /invitations` also deletes any non-pending row for that address in the
  same transaction, so at most one `invitations` row per `(org, email)` exists at
  any moment and the constraint is trivially satisfied.

The audit trail is not lost: every create, revoke and acceptance writes an
`activity_logs` entry, which is the durable record.

**Rejected alternative:** `migrations/0007_team.sql` dropping the constraint in
favour of `CREATE UNIQUE INDEX invitations_one_pending ON invitations
(organization_id, email) WHERE status = 'pending'`. That is the *better* schema
and should be done if this table is ever touched again — but it mutates a
constraint on a table owned by migration `0001`, which every other feature's
fixtures and the whole ISO suite already depend on. A store-level convention with
identical observable behaviour is the smaller blast radius. **Flagged for the
orchestrator** as deliberate technical debt, not an oversight.

---

## 4. The last-admin invariant

**Invariant:** for every organization, `count(memberships where role='admin') >= 1`.

Two operations can break it: demoting the only admin (`PATCH /members/{id}`) and
removing the only admin (`DELETE /members/{id}`). RBAC-T09.

### 4.1 Why the naive check is wrong

```
-- BROKEN
select count(*) from memberships where role='admin';   -- both txs read 2
update memberships set role='viewer' where id = $1;    -- both succeed
```

Under `READ COMMITTED` (the default, and what `WithTenantTx` uses), two
concurrent transactions each see the pre-image count of 2 and each demote a
different admin. Committed result: **zero admins, org permanently locked out.**
No `CHECK` constraint can express this — it spans rows.

### 4.2 The guard: a deterministic row lock over the admin set

Every admin-set mutation opens with the same statement, **before** it reads the
target:

```sql
SELECT id, user_id
  FROM memberships
 WHERE organization_id = (SELECT app_current_org())
   AND role = 'admin'
 ORDER BY id
   FOR UPDATE;
```

Three properties make this correct:

1. **It locks the rows the invariant is computed over.** Any two transactions that
   could jointly break the invariant contend on the same physical rows, so they
   serialize.
2. **`READ COMMITTED` re-qualifies after the lock is granted.** When the blocked
   transaction wakes, Postgres re-evaluates `role='admin'` against the *new* row
   version (EvalPlanQual). A row the winner just demoted no longer qualifies and
   drops out of the result — so the loser's count reflects reality, not its
   snapshot. This is precisely why the lock is taken with the `role='admin'`
   predicate rather than by primary key.
3. **`ORDER BY id` makes the lock order deterministic**, so two transactions
   locking the same set cannot deadlock on each other. `lock_timeout=5s` (an
   `app_rw` session default from `0001`) bounds any pathological wait, and §3.5
   turns the resulting `55P03` into a 503 with a Retry rather than a 500.

The lock is taken even when the target is *not* an admin (e.g. promoting a
viewer). The set is at most a handful of rows, and taking it unconditionally
means every admin-set mutation for an org is serialized through one queue —
simpler to reason about than a conditional lock, and cheap.

### 4.3 Timeline: two admins demoting each other

Org has admins **A** (id `aaa…`) and **B** (id `bbb…`). Tx1 demotes B; Tx2 demotes A.

| t | Tx1 | Tx2 |
|---|---|---|
| 1 | `BEGIN`, `set_config('app.current_org', …)` | `BEGIN`, `set_config(…)` |
| 2 | `SELECT … role='admin' ORDER BY id FOR UPDATE` → locks `aaa…`, `bbb…`; count = **2** | |
| 3 | | same statement → **blocks** on `aaa…` |
| 4 | target `bbb…` is admin, count 2 > 1 → allowed | *(blocked)* |
| 5 | `UPDATE memberships SET role='viewer' WHERE id='bbb…'` | *(blocked)* |
| 6 | `activity.Record(...)`; `COMMIT` | |
| 7 | | wakes; re-qualifies: `bbb…` is now `viewer` → drops out. Result = `{aaa…}`, count = **1** |
| 8 | | target `aaa…` is admin and count ≤ 1 → **409 `last_admin`**, `ROLLBACK` |

Org ends with exactly one admin. Symmetric if Tx2 wins the lock. Same mechanism
for `DELETE`, and for the mixed demote-vs-remove race.

### 4.4 What the guard does *not* cover

- **Promotion to admin needs no guard** — it can only increase the count.
- **Invitations do not count as admins.** An org with one admin and one pending
  `admin` invitation still has exactly one admin; the guard is about
  `memberships` only. Correct: an unaccepted invitation cannot administer anything.
- **The frontend check is advisory.** Two browser tabs can both render an enabled
  control against a stale list. The 409 is the boundary; the disabled control is
  courtesy (§13.3).

### 4.5 Rejected alternative

`pg_advisory_xact_lock(hashtext('org_admins:' || org_id))` serializes the same
operations with one lock and no `ORDER BY` subtlety. It was rejected because it
introduces a lock namespace that no other feature uses and that RLS does not
scope — a bug in the key derivation would silently serialize the wrong orgs, or
none. Keep it in the back pocket if a future operation must serialize across
`memberships` *and* another table.

---

## 5. Invitation acceptance — the cross-tenant operation

### 5.1 `GET /invitations/lookup` (public)

```
1. token empty or > 64 chars           -> 400 invalid_or_expired (no DB hit)
2. db.WithTx: select * from resolve_pending_invitation(NULL, sha256hex(token))
   no row                              -> 400 invalid_or_expired
3. db.WithTenantTxAs(ctx, pool, inv.organization_id, uuid.Nil, fn):
     select o.name, o.logo_url, u.full_name
       from organizations o
       join users u on u.id = (select invited_by from invitations where id = $1)
      where o.id = (select app_current_org())
4. 200 (§1.10)
```

Step 3 is the whole trick: instead of a fifth `SECURITY DEFINER` function to read
an org name without a session, we *become* that tenant for one read, having
already proven possession of a token bound to it. `uuid.Nil` as the user id is
fine — `app.current_user` is only consumed by `activity.Record`, and this path
writes nothing.

### 5.2 `POST /invitations/accept`

```
ident := web.MustIdent(ctx)             // UserID + Email; NO OrgID is used

1. db.WithTx: resolve_pending_invitation(NULL, sha256hex(token))
   no row                                    -> 400 invalid_or_expired
2. if !strings.EqualFold(inv.Email, ident.Email)
                                             -> 403 [{field:"token", issue:"invitation_mismatch"}]
3. db.WithTenantTxAs(ctx, pool, inv.OrganizationID, ident.UserID, func(tx) { … })
   a. select accept_invitation($inv_id)      // atomic pending -> accepted claim
      returns false                          -> 400 invalid_or_expired   (lost the race / revoked)
   b. plan.CheckLimit(ctx, tx, plan.ResourceUsers)  -> 402
   c. insert into memberships (organization_id, user_id, role)
      values ((select app_current_org()), $user, $role)
      on conflict (organization_id, user_id) do nothing
   d. select id, role from memberships
       where organization_id = (select app_current_org()) and user_id = $user
   e. if a row was actually inserted: activity.Record(EntityMember, id, ActionCreated, nil)
   f. select id, name, slug, logo_url from organizations
       where id = (select app_current_org())
4. 200 { organization, role }
```

Five things this ordering buys:

- **(a) before (b) is load-bearing.** Pending invitations count toward the seat
  quota (§8), so consuming the invitation *first* removes it from the count and
  `CheckLimit` then measures "members, excluding me" against the limit. The
  reverse order would double-count the accepting user and 402 every acceptance on
  a full-but-legal org.
- **(a) is the single-use enforcement.** `accept_invitation` is an
  `UPDATE … WHERE status='pending' AND expires_at > now()` that returns whether it
  changed a row. Two simultaneous accepts of the same link: one gets `true`, the
  other blocks on the row lock and then gets `false` → 400. No read-then-write
  race, exactly as the foundation enforces single-use for verification and reset
  tokens.
- **A 402 rolls the acceptance back.** Returning an error from `fn` rolls back the
  transaction *including* the `accept_invitation` update, so the invitation stays
  pending and the invitee can retry after the admin upgrades. That is the desired
  behaviour here — the opposite of the foundation's "commit then error" gotcha,
  which applies when a write must survive the failure.
- **(c) `ON CONFLICT DO NOTHING` never changes an existing role.** If the user is
  somehow already a member, the invitation is consumed and the *existing* role is
  returned. An invitation must never be a privilege-escalation vector against a
  member who already has a role — a stale `admin` invite for a since-demoted
  member must not silently re-promote them.
- **No `web.Tenant`, no `RequireRole`.** Authorization here is possession of the
  token plus an email match, not a role.

### 5.3 The signup path (TEAM-T01, new account)

**Already shipped by auth; this feature adds nothing to it.** `POST /auth/signup`
with `invitation_token` (or with an email that has a pending invitation) resolves
the invite via `resolve_pending_invitation`, skips organization creation, inserts
the membership with the invite's role, marks the invitation accepted, and 402s if
the inviting org is at quota.

Our only obligation is **consistency**: `POST /invitations/accept` must produce the
same end state as that path (membership with the invitation's role, invitation
`accepted`, plan checked). It does. We do not duplicate, wrap, or re-implement it.

The frontend routes a visitor with no account to `/signup?invitation_token=…`
rather than calling our endpoint (§13.4).

---

## 6. Role change effective immediately (TEAM-T03)

**The foundation already guarantees this and the correct design is to change
nothing.** From the auth contract: *"`role` is deliberately absent [from the access
JWT]. It is resolved per request from `memberships`, so a role change is live on
the next request and a removed member is 401 immediately. Do not add it."* And:
*"do not cache role or membership, they must be live per request."*

So the enforcement point is `web.Tenant` → `resolve_membership(user, org)`, on
every single request, reading committed rows. The instant our `UPDATE memberships
SET role` commits, the next request the affected user makes resolves the new role.

What this feature must therefore **not** do:

- No `cache:org:{id}:members` or `cache:role:{user}:{org}` key. There is no
  Redis key in this feature's design that holds a role or a membership.
- No `role` field added to the JWT, the refresh token, or `Identity` beyond what
  `Tenant` already populates.
- No in-process memoisation of `resolve_membership` in the org store.

`memberships.last_used_at` is a login-time bookkeeping column (which org to select
at login), **not** a cache. We read it for the `last_active_at` display field and
never write it.

Frontend obligation (§13.3): after a role change, invalidate `["members"]`; if the
changed member is the caller, also invalidate the session so the sidebar,
`useCan()` and every role-gated control re-render under the new role — otherwise
the *server* is correct and the *UI* is stale, which reads as a bug.

---

## 7. Session revocation on removal (TEAM-T04)

**Mechanism: `users.token_epoch` + refresh-family revocation.** Both already
exist for password reset and refresh-reuse detection; we are the third consumer
and invent nothing.

Inside the single `db.WithTenantTx` of `DELETE /members/{id}`:

```sql
-- 1. the membership; RLS scopes this to the caller's org
DELETE FROM memberships
 WHERE id = $1 AND organization_id = (SELECT app_current_org())
 RETURNING user_id, role;                       -- no row -> 404

-- 2. kill every live session for that user  (no RLS on this table)
UPDATE refresh_tokens SET revoked_at = now()
 WHERE user_id = $userID AND revoked_at IS NULL;

-- 3. kill every live 15-minute access token  (no RLS on this table)
UPDATE users SET token_epoch = token_epoch + 1
 WHERE id = $userID
 RETURNING token_epoch;
```

then `activity.Record(EntityMember, membershipID, ActionDeleted, diff{email, role})`,
then `COMMIT`.

**After commit**, the handler refreshes the epoch cache:

```
SET auth:epoch:{user_id} = <new epoch>   EX 30d
```

This step is mandatory and is the easiest thing to forget. `web.Authenticate`
reads the epoch from Redis with a 30-day TTL and only falls back to Postgres on a
miss — so without the write, a stale epoch would keep accepting the removed
member's access tokens for up to 30 days. Writing the new value (rather than
`DEL`) also avoids a fallback stampede. It happens **after** commit because a
rolled-back removal must not leave a bumped epoch in Redis; a failed Redis write
is logged and does not fail the request (the value self-heals on TTL expiry, and
layer 1 below already holds).

### 7.1 Three layers, in the order they fire

1. **The membership row is gone.** `web.Tenant` calls `resolve_membership` on
   every request; with no row there is no role, and the request is rejected —
   even if the access token is still cryptographically valid. This alone
   satisfies TEAM-T04 for the removed org and needs zero token work.
2. **Epoch mismatch → 401.** The JWT carries `epoch`; `web.Authenticate` compares
   it to the (now incremented) stored value and rejects. This covers every org.
3. **Refresh tokens revoked → `POST /auth/refresh` 401.** The user cannot mint a
   new access token; the frontend's refresh-then-retry gives up and
   `SessionProvider` redirects to login.

### 7.2 Accepted trade-off: `token_epoch` is global to the user

Removing Jane from Org A also ends her Org B session, because `token_epoch` is a
column on `users` and `refresh_tokens` carries no organization column. She logs
back into Org B in one click.

This is deliberate. The alternative — revoking only the refresh families whose
`sid` was issued for Org A — is not available without adding an
`organization_id` column to `refresh_tokens`, which is an auth-owned table and a
much larger change than the requirement justifies. Correctness (removal is
effective *now*, everywhere) is worth more here than the convenience of an
unrelated session surviving. **Documented, not accidental.**

### 7.3 Role change deliberately does *not* revoke

A demotion bumps nothing. It does not need to: role is resolved per request
(§6), so the very next request already enforces the new role. Bumping the epoch
on every role change would log the user out for a change that is not a security
event, and would train users to expect random logouts. The one thing role change
must never do is *cache* the old role.

---

## 8. Plan seats — do pending invitations count?

**Yes.** Decided, with the counting override in §3.3:

```
seats_used = members + pending, unexpired invitations
```

### 8.1 Why

Free allows 1 user, Starter 3, Pro 10. If only memberships counted, an admin on
Starter with 3 members could send 20 invitations, all accepted with a 402 — and
the 402 would land on **the invitee**, who cannot upgrade anything, cannot see the
billing page, and has no idea who to ask. The plan-limit signal must reach the
person who can act on it: the admin, at the moment they click Send.

Counting pending invitations also makes the ledger self-maintaining:

- Revoking an invitation frees the seat immediately (the row is deleted).
- An invitation lapsing past `expires_at` frees the seat automatically, because
  the count carries `expires_at > now()` — **no cron job**.
- Accepting converts a pending seat into a member seat: net zero.

### 8.2 Consequences to be explicit about

- `plan.Usage()["users"]` now reports members + pending org-wide. That is what the
  shared 402 upgrade modal and the shell's `PlanUsageBadge` will show. Intended,
  and consistent — but **the billing feature owner should know** that "users used"
  is a seat count, not a headcount. The Team page labels it "Seats" and shows the
  breakdown (§13.3) so the number is never mysterious.
- `POST /invitations/accept` still calls `CheckLimit` (§5.2b). With invitations
  counted at invite time, a 402 there should be nearly impossible — it can only
  happen if the org downgraded or the subscription lapsed to Free between invite
  and accept. Keeping the check is defence in depth against exactly that window,
  and it is why the ordering in §5.2 matters.
- The foundation accepts a small over-count under concurrency (the check runs
  inside the inserting transaction). Two admins inviting simultaneously on a full
  plan may both squeak through by one seat. Accepted, consistent with how
  products and categories behave.

---

## 9. Org logo (SET-01)

**Decision: reuse media's presign unchanged; do *not* reuse
`POST /media/images`; ask media for one narrow exported helper.**

### 9.1 What is generic and what is not

`POST /v1/media/uploads` is entirely generic — it issues a one-key, 5-minute,
single-use, `content-length-range`-pinned grant under `orgs/{org}/pending/…`, and
knows nothing about products. **Reuse it verbatim.** It already gives us the
per-org key prefix, the 5 MiB edge cap, the 60/min/org presign limiter, and the
"nothing is servable from the pending prefix" property.

`POST /v1/media/images` is product-specific: it *requires* a `product_images` row,
enforces `MAX_IMAGES_PER_PRODUCT`, returns an image object, and schedules a
thumbnail job. None of that applies to a logo. Reusing it would mean writing a
`product_images` row for an organization logo — a lie in the data model.

But the valuable part of that endpoint is not the row; it is the **verification
and promotion sequence**: consume the single-use intent, re-read the object size,
sniff the magic bytes and require them to match what was declared at presign,
apply the decompression-bomb guard, copy into the CDN-served prefix with a
server-set `Content-Type`, delete the unverified copy. Re-implementing that in
`org/` is exactly the "reinvent the foundation" failure.

### 9.2 The ask on the media owner (one function, no endpoint)

```go
// media/promote.go — new, exported, no org/product knowledge
type PromoteOptions struct {
    Prefix    string   // e.g. "logos"; the caller's served-prefix segment
    MaxBytes  int64
    Accept    []string // content types
    MaxPixels int
}
type Promoted struct {
    StorageKey, URL, ContentType string
    Width, Height int
    Bytes int64
}
func Promote(ctx context.Context, key string, opt PromoteOptions) (Promoted, error)
```

`org` imports `media` and calls
`media.Promote(ctx, key, media.PromoteOptions{Prefix: "logos", MaxBytes: 2<<20,
Accept: []string{"image/png","image/jpeg","image/webp"}, MaxPixels: 1024*1024})`.
`media` learns nothing about organizations; `org` contains no byte-sniffing code.
This is a feature→feature import; the foundation's dependency rule only constrains
features→shared, so it is permitted, but it is a **coordination item** (§14).

**Fallback if media declines to export it:** extract the sniff+promote into a tiny
shared `imagekit/` package that both features import. Do *not* copy the code.

### 9.3 Logo rules

| Rule | Value | Why |
|---|---|---|
| Accepted types | `image/png`, `image/jpeg`, `image/webp` | same as media. **SVG stays banned** — it is script-capable and would be a stored-XSS vector rendered into every member's app shell |
| Max bytes | 2 MiB | a logo is chrome, not content; the presign policy's 5 MiB is the outer bound and `Promote` enforces 2 MiB |
| Max pixels | 1024×1024 | rendered at ≤ 32px in the shell; no thumbnail job needed, so no `thumb_url`-style transient-null state |
| Served prefix | `orgs/{org_id}/logos/{key}` | per-org, CDN-served, server-set `Content-Type` |
| Old object | deleted after commit, best-effort | a failed delete is logged, never fatal |
| `logo_url` | **server-derived only** | §1.2 |

Clearing the logo: `PATCH /organization {"logo_storage_key": null}` sets
`organizations.logo_url = NULL` and deletes the old object after commit.

---

## 10. Store operations (SQL sketches)

All inside `db.WithTenantTx` unless noted. Every query writes its
`organization_id` predicate explicitly even where RLS already covers it — defence
in depth and index use, per the foundation's instruction.

### 10.1 `CreateInvitation`

```
tx:
 1. rate limit (handler, before the tx): rl:invite:{org}:{hour} 20/h  -> 429
                                          AllowEmail(email, 3)        -> 429
 2. email := lower(trim(email));  reject email == ident.Email -> 409 already_member
 3. SELECT 1 FROM memberships m JOIN users u ON u.id = m.user_id
     WHERE m.organization_id = (SELECT app_current_org()) AND u.email = $1
    -- constrained to THIS org's memberships, so joining the non-RLS users table
    -- leaks nothing.                                      found -> 409 already_member
 4. DELETE FROM invitations
     WHERE organization_id = (SELECT app_current_org()) AND email = $1
       AND (status <> 'pending' OR expires_at <= now())    -- §3.6 lazy reap
 5. plan.CheckLimit(ctx, tx, plan.ResourceUsers)           -> 402
 6. token := web.NewOpaqueToken(); hash := web.HashToken(token)
    INSERT INTO invitations (organization_id, email, role, token_hash,
                             invited_by, expires_at)
    VALUES ((SELECT app_current_org()), $1, $2, $3,
            (SELECT app_current_user()), now() + interval '7 days')
    RETURNING id, status, expires_at, created_at
    -- 23505 -> 409 [{field:"email", issue:"already_exists"}]
 7. activity.Record(EntityMember, inv.id, ActionCreated,
                    Diff{"email":{nil,email}, "role":{nil,role}})
return (invitation, token)                                 -- token as DATA, never logged
handler, AFTER the store returns: auth.EnqueueInviteEmail(...)  // never inside the tx
```

Step 4 runs **before** step 5 so a just-reaped lapsed invitation does not count
against the quota it no longer occupies.

The activity diff carries `email` and `role` but **never** the token or its hash.
`activity_entity` has no `invitation` value; we use `EntityMember` with the
invitation id, and the presence of `email` in the diff distinguishes "invited"
from "joined". Adding an enum value would require `ALTER TYPE` in a migration —
not worth it.

### 10.2 `UpdateMemberRole`

```
 1. SELECT id, user_id FROM memberships
     WHERE organization_id = (SELECT app_current_org()) AND role='admin'
     ORDER BY id FOR UPDATE;                               -- §4.2
 2. SELECT id, user_id, role FROM memberships
     WHERE id = $1 AND organization_id = (SELECT app_current_org());   -- none -> 404
 3. if target.role = 'admin' and $2 <> 'admin' and len(admins) <= 1
        -> 409 [{field:"role", issue:"last_admin"}]
 4. if target.role = $2  -> return target unchanged, no activity entry (200 no-op)
 5. UPDATE memberships SET role = $2 WHERE id = $1
     AND organization_id = (SELECT app_current_org()) RETURNING *;
 6. activity.Record(EntityMember, id, ActionUpdated, Diff{"role":{old,new}})
 7. re-read the joined member row (users.email, full_name, avatar_url) and return it
```

### 10.3 `RemoveMember`

```
 0. if {id} resolves to the caller's own membership -> 409 cannot_remove_self
 1. admin-set lock (identical to 10.2 step 1)
 2. SELECT role, user_id FROM memberships WHERE id=$1 AND organization_id=…  -> 404
 3. if target.role='admin' and len(admins) <= 1 -> 409 [{field:"id", issue:"last_admin"}]
 4. DELETE FROM memberships WHERE id=$1 AND organization_id=… RETURNING user_id, role
 5. UPDATE refresh_tokens SET revoked_at=now() WHERE user_id=$u AND revoked_at IS NULL
 6. UPDATE users SET token_epoch = token_epoch+1 WHERE id=$u RETURNING token_epoch
 7. activity.Record(EntityMember, membershipID, ActionDeleted, Diff{email, role})
return (userID, newEpoch)                                  -- as DATA
handler, AFTER commit: redis SET auth:epoch:{userID} newEpoch EX 30d   -- §7
```

Note step 0 uses `ident.UserID`, not a body field. Note step 4's `RETURNING
user_id` is the *only* source of the id used in steps 5–7.

### 10.4 `RevokeInvitation` / `ResendInvitation`

```
Revoke:
  SELECT status FROM invitations WHERE id=$1 AND organization_id=…
    none          -> 204 (idempotent)
    'accepted'    -> 409 CONFLICT {"status":"accepted"}
    'pending'     -> DELETE …; activity.Record(EntityMember, id, ActionDeleted,
                                               Diff{"email":{email,nil}}); 204

Resend:
  AllowEmail(email, 3)                                     -> 429
  UPDATE invitations
     SET token_hash = $newhash, expires_at = now() + interval '7 days'
   WHERE id=$1 AND organization_id=(SELECT app_current_org()) AND status='pending'
   RETURNING …                                             -- no row -> 404
  handler after commit: auth.EnqueueInviteEmail(...)
```

### 10.5 Listing

`GET /members` and `GET /invitations` both use `web.ParsePage`, a `count(*)` and a
`LIMIT/OFFSET` page in the same transaction, and `web.NewMeta`. `data` never
serialises as `null`. A page past the end is an empty array with correct meta, not
a 404.

---

## 11. Email

Invitations are the **third consumer** of the asynq mail path that already carries
verification and reset (`auth/mail.go` already names `verify, reset, invite`).

```go
// exported by auth; org calls it, org does not build a mailer
func EnqueueInviteEmail(ctx context.Context, p InviteEmail) error

type InviteEmail struct {
    To          string     // the invitee
    OrgName     string
    InviterName string
    Role        web.Role
    AcceptURL   string     // APP_URL + "/accept-invite?token=" + <plaintext>
    ExpiresAt   time.Time
}
```

Rules:

- **Enqueued from the handler, after the store transaction commits.** Enqueuing
  inside the transaction would mail an invitation that a later rollback erased.
- The plaintext token exists only in this payload and in the email body. It is
  never persisted by us (only its sha256), never logged, never in an API response,
  never in an activity diff.
- A failed enqueue does **not** fail the request — the invitation exists and the
  admin can Resend. Log it and return 201.
- Copy names the org, the inviter, the role, and the 7-day expiry, so the invitee
  can judge whether the link is legitimate before clicking.

---

## 12. Go package layout

```
e-commerce-api/
  org/
    handler.go     # 11 handlers + request/response DTOs + validator tags.
                   # No SQL. Reads web.MustIdent, calls the store, calls
                   # web.JSON / web.Page / web.NoContent / web.ErrorFrom.
                   # Owns: the two post-commit side effects (redis epoch write,
                   # invite-email enqueue) — both are "after the store returned".
    store.go       # All SQL. Never touches http.ResponseWriter. Returns
                   # *web.APIError for every business failure. init() registers
                   # the plan.ResourceUsers count override (§3.3).
    store_test.go  # testcontainers: last-admin concurrency, RLS, quota, revocation
    handler_test.go# RBAC matrix per route, envelope shapes, 402/409 bodies
```

Two files, per TDD §4 and the foundation's rule 1. Nothing else is added: no
`service.go`, no interfaces, no `models/`. The store returns concrete structs.

**Imports:** `db`, `web`, `plan`, `activity` (shared, allowed), plus `auth` (for
`EnqueueInviteEmail`) and `media` (for `Promote`) — two feature→feature edges,
both one-directional and both listed in §14.

**No migration file.** If the orchestrator overrules §3.6, the file would be
`migrations/0007_team.sql` (0005 and 0006 are claimed).

### 12.1 Test obligations

- `testutil.TenantTables` — **no change** (`memberships`, `invitations` already
  listed; `SeedTwoOrgs` already seeds both, so ISO-T06 is not vacuous).
- New: a concurrency test that runs two demotions in two real transactions against
  testcontainers Postgres and asserts exactly one 409 and `count(admin) = 1`
  (RBAC-T09). This cannot be asserted with mocks — it is a lock-behaviour test.
- New: a revocation test asserting a removed member's next request is 401 across
  all three layers of §7.1, including the Redis key value.
- RBAC: extend the existing "walk every mutating route as each role" integration
  test with the nine admin-only routes.

---

## 13. Frontend

### 13.1 Routes

```
app/(app)/settings/
  layout.tsx            # section sub-nav: Organization | Team | Billing
  page.tsx              # redirect -> /settings/organization
  organization/page.tsx # viewer+ reads; admin edits
  team/page.tsx         # admin only
  team/loading.tsx      # <TableSkeleton rows={limit} columns={5} />
app/(auth)/accept-invite/page.tsx   # EXTEND the existing shell — do not duplicate
```

`/settings` is already registered in `NAV_ITEMS` and currently 404s; this feature
owns and creates the segment. The nav entry stays visible to every role (org
profile is viewer-readable); the **Team** sub-nav item renders only under
`useCan("admin")` — hidden, not disabled, per the a11y contract's role rule.
Billing links to `/settings/billing`, still owned by the billing feature.

The page renders no layout, no padding, no title bar — the shell owns all three.
Each page opens with `<PageHeader>`; one `<h1>` per page.

### 13.2 Component tree

```
SettingsLayout
├── SettingsNav                     <nav aria-label="Settings"> + aria-current="page"
│
├── OrganizationSettingsPage        /settings/organization
│   ├── PageHeader "Organization"
│   ├── OrganizationForm            react-hook-form + zod, max-w-2xl
│   │   ├── Field name="name"       1..80
│   │   └── LogoUploader            presign -> XHR -> PATCH {logo_storage_key}
│   │       ├── Avatar preview + "Remove logo"
│   │       └── progress (XHR upload.onprogress), Cancel = xhr.abort()
│   └── (manager/viewer) read-only summary — the form is not rendered
│
├── TeamSettingsPage                /settings/team
│   ├── PageHeader "Team" actions={<InviteMemberButton/>}
│   ├── SeatUsage                   "4 of 3 seats used · 3 members + 1 invited"
│   ├── MemberTable                 <Table caption="Team members">
│   │   └── MemberRow
│   │       ├── MemberIdentity      avatar + full_name + email (TableCell asHeader)
│   │       ├── RoleSelect          Radix Select, aria-label={`Role for ${name}`}
│   │       ├── LastActiveCell      formatDate(last_active_at) -> "—" when null
│   │       └── MemberRowActions    DropdownMenu -> "Remove member"
│   ├── PendingInvitationsTable     <Table caption="Pending invitations">
│   │   └── InvitationRow
│   │       ├── StatusBadge         tone="info" Pending | tone="warning" Expired
│   │       └── [Resend] [Revoke]
│   └── InviteMemberDialog          Radix Dialog
│       ├── Field name="email"
│       ├── RoleSelect              aria-label="Role"  + per-role hint text
│       └── submit (disabled while cooldown.active)
│
└── AcceptInvitePanel               (auth) — five states, §13.4
```

### 13.3 Team page behaviour

**Role dropdown.** A Radix `Select`. Its `SelectTrigger` renders as
`<button role="combobox">`, and RTL resolves an adjacent label where axe does
not — so **every Select gets an explicit `aria-label`**, both the per-row one and
the one in the invite dialog. This is a build gate, not a preference.

Changing the value opens `useConfirm()` ("Change Sam's role to Manager? They will
have manager permissions on their next request."), then fires
`useApiMutation("/members/:id", "PATCH", { pathFor })`. On success:

```ts
invalidate: [["members"]]
// and, when the changed row is you:
//   invalidate the session query + router.refresh()
```

The second half is what keeps §6 honest from the user's side: the server enforces
the new role instantly, so the sidebar and every `useCan()` gate must re-render or
the UI shows controls that now 403.

**The last-admin guard.** Compute
`isLastAdmin = members.filter(m => m.role === "admin").length === 1 && row.role === "admin"`.
When true, the row's role Select and its "Remove member" item are non-actionable
with a tooltip: *"An organization must always have at least one admin."*

The a11y trap, stated plainly: **a `disabled` control is not focusable and a
`title` attribute is not reliably announced**, so the standard "disable it and add
a tooltip" produces a control a keyboard or screen-reader user can neither reach
nor understand. Implement it as:

- `aria-disabled="true"` (not the `disabled` attribute) so the control stays
  tabbable,
- a no-op activation handler,
- a Radix `Tooltip` for pointer users **plus** `aria-describedby` pointing at the
  same text node, so the reason is announced on focus.

This is courtesy only. The server 409 is the boundary — two tabs, or two admins,
will race past a stale list, and the mutation's 409 `last_admin` is surfaced
inline (never toasted; 400/409 are field-level by contract) via `issueMessage`,
which already maps `last_admin`.

**Remove member.** `useConfirm({ destructive: true, confirmLabel: "Remove member" })`,
description naming the person and the consequence: *"Sam will lose access
immediately and their active sessions will end."* Hidden entirely on your own row
(the server 409s `cannot_remove_self`; the UI should not offer it at all).

**Invite dialog.** `useApiMutation("/invitations", "POST", { invalidate:
[["invitations"], ["members"]], successMessage: "Invitation sent" })`.

- **402 → do nothing.** The api client already routes it to the shared upgrade
  modal. Optionally close the dialog so the modal is not stacked. Never build a
  plan-limit UI here.
- **409 `already_member` / `already_exists` → inline on the email field** via
  `useApiFormErrors`, with per-field copy overrides.
- **429 → `cooldown.active` disables submit** with the ticking label.

**Resend / Revoke.** Both `useApiMutation` with `pathFor`. Resend carries a
`cooldown` (3/hour/address) and its success toast says the previous link stopped
working. Revoke is confirmed and destructive.

**Empty states.** "No pending invitations" is an `<EmptyState>` with the invite
action — distinct from the loading skeleton and from `<ErrorState onRetry>`.
Never conflate the three.

### 13.4 Accept-invite screen (extend, do not duplicate)

`app/(auth)/accept-invite/page.tsx` already exists as an auth-feature shell. Read
`?token=`, then:

```
GET /invitations/lookup?token=…
├── 400 invalid_or_expired
│     -> "This invitation link is no longer valid."  (TEAM-T02)
│        friendly panel; "links expire after 7 days or may have been revoked";
│        actions: [Go to login] [Back to home]. No stack trace, no error code.
├── 200, visitor NOT logged in
│     ├── [Log in to join]     -> /login?next=/accept-invite?token=…
│     └── [Create account]     -> /signup?invitation_token=…   (auth's path;
│                                 org-name step is already suppressed there)
├── 200, logged in, session.user.email === invite.email
│     -> [Join {org}] -> POST /invitations/accept
└── 200, logged in, different email
      -> "This invitation is for sam@acme.com, but you are signed in as
          jane@acme.com."  actions: [Log out and switch] [Cancel]
```

Both branches of TEAM-T01 are covered, and the new-account branch **routes into
auth's existing signup flow** rather than reimplementing it — the pre-linked-org
signup is already shipped and tested.

**Token hygiene on this page** (it is in the URL query string):

- Set `referrer: "no-referrer"` for the route so the token cannot leak to any
  third-party asset in a `Referer` header.
- After reading it into state, `router.replace("/accept-invite")` to strip it from
  the address bar, browser history and screenshots.
- Never persist it — no localStorage, no cookie.

**After a successful accept**, the caller's session is still scoped to their
previous org (or to none). Per the foundation, `POST /auth/login` with
`organization_id` is the only way to change the active tenant, and the shipped
org-switcher convention is `/login?org=<id>&next=<path>`. So:
`router.replace("/login?org=<new org id>&next=/dashboard")`, with a success toast
naming the org. Following the established convention beats inventing a silent
tenant switch; the extra step is honest about what is happening. *(If this proves
too abrupt in review, the fix is a new auth endpoint — out of scope here.)*

### 13.5 Shared types — `types/team.ts`

Hand-written, snake_case matching the wire format exactly, `| null` where the API
says nullable. `Role`, `PlanCode`, `Paginated<T>`, `SessionOrganization` are
imported from `types/api.ts` and **never redeclared**.

```ts
import type { Role, PlanCode, SessionOrganization } from "@/types/api";

export type Organization = {
  id: string; name: string; slug: string;
  logo_url: string | null;
  created_at: string;
  member_count: number;
  pending_invitation_count: number;
  seats: { used: number; limit: number | null; plan: PlanCode };
};

export type Member = {
  id: string;            // membership id — the path param
  user_id: string;
  email: string;
  full_name: string;
  avatar_url: string | null;
  role: Role;
  joined_at: string;
  last_active_at: string | null;
  is_you: boolean;
};

export type InvitationStatus = "pending" | "expired";

export type Invitation = {
  id: string;
  email: string;
  role: Role;
  status: InvitationStatus;
  expires_at: string;
  created_at: string;
  invited_by: { id: string; full_name: string };
};

export type UpdateOrganizationInput = {
  name?: string;
  logo_storage_key?: string | null;
};
export type InviteMemberInput   = { email: string; role: Role };
export type UpdateMemberInput   = { role: Role };
export type AcceptInviteInput   = { token: string };
export type AcceptInviteResult  = { organization: SessionOrganization; role: Role };

export type InvitationPreview = {
  organization: { name: string; logo_url: string | null };
  role: Role;
  email: string;
  expires_at: string;
  invited_by: string;
};
```

Query keys: `["organization"]`, `["members", { page, limit }]`,
`["invitations", { page, limit }]`. Invalidate by prefix.

Two additions to `lib/errors.ts`'s `issueMessage` map: `cannot_remove_self`
("You can't remove yourself from the organization.") and a team-flavoured
`last_admin` string if the generic one reads oddly in context.

### 13.6 Test obligations (vitest + MSW + jest-axe)

Per screen: happy path · loading skeleton · empty state · error state with retry ·
400 field mapping · 409 `last_admin` inline · 409 `already_member` inline · 402
opening the **shared** upgrade modal · the Team sub-nav absent for a manager
session · keyboard-only completion of invite and of a role change · **axe on the
page and separately on each open dialog** (a Radix portal is invisible to axe run
on the page root).

Playwright (33 specs exist): the accept-invite journey end to end for both TEAM-T01
branches, and the logo upload (real file input — out of scope for jsdom).

---

## 14. Coordination items and open questions

1. **`media.Promote`** (§9.2) — media must export a product-agnostic
   verify+promote helper, or agree to extract it into a shared `imagekit/`
   package. This is the only blocking dependency.
2. **`POST /invitations/accept` ownership** — auth's design sketch mounts a stub in
   the *public* group; the auth contract lists it as *session*. This feature owns
   the real handler and mounts it in a **session-only, no-tenant** group (§2.2).
   Auth must remove its stub so the route is not double-mounted.
3. **`auth.EnqueueInviteEmail`** — auth's `mail.go` already anticipates an `invite`
   payload; it needs to be exported.
4. **`resolve_pending_invitation(NULL, hash)`** — confirm the shipped function
   accepts a NULL `p_email` when `p_token_hash` is supplied. If it does not, that
   is a contract bug to fix in auth, **not** grounds for a fifth `SECURITY
   DEFINER` function.
5. **`plan.Usage()["users"]` now means seats**, not headcount (§8.2). The billing
   feature owner should be aware.
6. **`invitations` unique-constraint smell** (§3.6) — handled in the store with no
   migration; flagged as deliberate debt with the exact replacement index recorded.
7. **New `issue` string `cannot_remove_self`** must be added to the foundation's
   known list and to `lib/errors.ts`.

## 15. Requirement traceability

| Requirement | Where |
|---|---|
| TEAM-T01 accept as existing account / as new account | §5.2, §5.3, §13.4 |
| TEAM-T02 expired or revoked link → friendly error | §1.10, §3.6, §13.4 |
| TEAM-T03 role change effective immediately | §6, §10.2, §13.3 |
| TEAM-T04 removal revokes sessions → 401 | §7, §10.3 |
| TEAM-T05 plan user quota on invite → 402 | §8, §10.1 step 5 |
| RBAC-T09 cannot remove/demote last admin (409 + UI) | §4, §10.2, §10.3, §13.3 |
| SET-01 org logo | §9 |
| RBAC (TDD §3.2) manager/viewer 403 | §2.1 |
