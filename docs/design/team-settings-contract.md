# Team & Organization Settings — API contract

Wave 3. **No migration.** `memberships`, `invitations`, the `member_role` and
`invitation_status` enums, `accept_invitation`, `resolve_pending_invitation`,
`users.token_epoch` and `refresh_tokens` all shipped in `0001_foundation.sql`.
This feature adds **no table, no column, no index, no enum value and no
`SECURITY DEFINER` function** — the count of definer functions in this codebase
is unchanged.

This file is the **complete** description of the organization-profile,
member-management and invitation API. Phase 3 builds the Team and Organization
screens from this document alone and must not read `e-commerce-api/org/*.go`.

Read alongside:

- `auth-tenancy-contract.md` — the error envelope, cookies, CSRF, RBAC, the
  `ReadOnlyGuard`, pagination, rate limits.
- `media-contract.md` — `POST /v1/media/uploads`, which the logo upload reuses
  **verbatim**. The logo does **not** use `POST /v1/media/images`.
- `billing-contract.md` — `usage.users` is the same number as `seats.used` here.
  See §9.

Base path: `/v1`. All bodies JSON. Every response uses the shared envelope.

---

## 1. Endpoint table

| Method | Path | Auth | Roles | Read-only guard | Success |
|---|---|---|---|:--:|---|
| GET | `/organization` | session + tenant | admin, manager, viewer | — | 200 |
| PATCH | `/organization` | session + tenant | **admin** | yes | 200 |
| GET | `/members` | session + tenant | **admin** | — | 200 paginated |
| PATCH | `/members/{id}` | session + tenant | **admin** | yes | 200 |
| DELETE | `/members/{id}` | session + tenant | **admin** | yes | 204 |
| POST | `/invitations` | session + tenant | **admin** | yes | 201 |
| GET | `/invitations` | session + tenant | **admin** | — | 200 paginated |
| POST | `/invitations/{id}/resend` | session + tenant | **admin** | yes | 200 |
| DELETE | `/invitations/{id}` | session + tenant | **admin** | yes | 204 |
| GET | `/invitations/lookup?token=…` | **public** | — | — | 200 |
| POST | `/invitations/lookup` | **public** | — | — | 200 |
| POST | `/invitations/accept` | **session, NO tenant** | any | — | 200 |

`manager` and `viewer` receive **403 `FORBIDDEN`** with
`details: {"required_roles":["admin"]}` on **every admin row above**. The only
tenant-scoped route they can reach is `GET /organization`, because the app shell
renders the organization name and logo for every role.

### 1.1 Conventions that hold everywhere here

- `VALIDATION_ERROR` is **HTTP 400**, never 422. There is no 422 in this feature.
- `details` is an **array** `[{field, issue}]` for `VALIDATION_ERROR` and for the
  409s below. It is an **object** only for `DELETE /invitations/{id}` on an
  already-accepted invitation (`{"status":"accepted"}`) and for the 402
  (`{resource, used, limit, plan}`).
- A cross-tenant id is **404**, byte-identical to an id that does not exist.
  Never 403. (The one exception is `DELETE /invitations/{id}`, which is
  idempotent and answers **204** for anything it cannot see — see §6.4.)
- A malformed uuid in a path is **400** `[{field:"id", issue:"invalid_uuid"}]`,
  not 404: it is a client bug and answering 404 would hide it.
- `?limit` must be one of `25 | 50 | 100`. Anything else is
  **400** `[{field:"limit", issue:"unsupported_value"}]` — it is **rejected, not
  clamped**. A bad `page` is `[{field:"page", issue:"must_be_positive_integer"}]`.
- A page past the end is an empty `data` array with correct `meta`, not a 404.
  `data` never serialises as `null`.
- All timestamps are RFC3339 UTC, always `…Z`.

---

## 2. `GET /organization` → 200

Viewer-readable. Carries **no member emails**.

```json
{
  "id": "0f9c1d2e-3a4b-5c6d-7e8f-901a2b3c4d5e",
  "name": "Acme Inc",
  "slug": "acme-inc",
  "logo_url": "https://cdn.example.com/orgs/0f9c…/logos/Xq7f…/orig.png",
  "created_at": "2026-01-04T09:12:00Z",
  "member_count": 3,
  "pending_invitation_count": 1,
  "seats": { "used": 4, "limit": 3, "plan": "starter" }
}
```

| Field | Type | Notes |
|---|---|---|
| `logo_url` | string \| **null** | server-derived only, never client-settable |
| `member_count` | integer | rows in `memberships` for this organization |
| `pending_invitation_count` | integer | pending **and not yet expired** |
| `seats.used` | integer | `member_count` + `pending_invitation_count` — see §9 |
| `seats.limit` | integer \| **null** | `null` = unlimited |
| `seats.plan` | `"free" \| "starter" \| "pro"` | the effective plan; a canceled subscription reports `free` |

`seats.used` may legitimately **exceed** `seats.limit` (a downgrade, or a plan
lapsing to Free). Render that as "4 of 3 seats used", not as an error.

---

## 3. `PATCH /organization` → 200

```jsonc
{
  "name": "Acme Incorporated",                   // optional, 1..80 characters
  "logo_storage_key": "orgs/0f9c…/pending/Xq7f…" // optional; null CLEARS the logo
}
```

Returns the **same body as §2**.

- **At least one field is required.** `{}` → 400 `[{field:"", issue:"required"}]`.
- `name` is trimmed. Empty after trimming → 400 `[{field:"name", issue:"required"}]`.
  Over 80 characters → 400 `[{field:"name", issue:"too_long"}]`.
- **`logo_url` is not accepted as input.** Sending it is 400
  `[{field:"logo_url", issue:"unknown_field"}]`. Accepting a URL would let an
  admin point every member's app shell at an attacker-controlled host — stored
  XSS, SSRF and IP logging in one field, with no upside.
- **`slug` is not editable.** Sending it is 400 `unknown_field`. It is globally
  unique and is what every stored link resolves against.
- Omitting `logo_storage_key` leaves the logo untouched. Sending `null` clears
  it. Sending a key promotes it (§8).

| Status | `code` | `details` | When |
|---|---|---|---|
| 400 | `VALIDATION_ERROR` | `[{field, issue}]` | empty body, blank/long name, unknown field |
| 400 | `UPLOAD_NOT_FOUND` | `[{field:"storage_key", issue:"invalid_or_expired"}]` | the logo key was never issued, expired, already used, or belongs to another organization |
| 400 | `UNSUPPORTED_MEDIA_TYPE` | `{detected, accepted}` | the logo bytes are not PNG/JPEG/WebP, or disagree with what was declared at presign |
| 400 | `FILE_TOO_LARGE` | `{size_bytes, max_bytes}` | the logo is over 2 MiB |
| 400 | `IMAGE_TOO_LARGE` | `{width, height, max_width, max_height, max_pixels}` | over 1024 px on an edge |
| 403 | `FORBIDDEN` | `{required_roles:["admin"]}` | manager or viewer |
| 403 | `FORBIDDEN` | `{issue:"org_read_only"}` | organization past its payment grace window |
| 503 | `UNAVAILABLE` | `null` | a logo key was sent but object storage is not configured |

---

## 4. `GET /members?page=&limit=` → 200

```json
{
  "data": [
    {
      "id": "b3f1…",
      "user_id": "9a2c…",
      "email": "jane@acme.com",
      "full_name": "Jane Doe",
      "avatar_url": null,
      "role": "admin",
      "joined_at": "2026-01-04T09:12:00Z",
      "last_active_at": "2026-08-11T07:44:00Z",
      "is_you": true
    }
  ],
  "meta": { "page": 1, "limit": 25, "total": 3, "total_pages": 1 }
}
```

- **`id` is the MEMBERSHIP id**, not the user id. It is the `{id}` in
  `PATCH`/`DELETE /members/{id}`. `user_id` is informational.
- `is_you` is computed **server-side** from the session. Never compare ids
  client-side to decide whether to hide the "remove yourself" affordance.
- Ordering: `role` (admin → manager → viewer), then `full_name`. Admins first,
  which is what an admin auditing the list wants.
- `last_active_at` may be `null` in the type; the server currently always sends a
  timestamp. It is login-time bookkeeping, not a precise activity feed.

---

## 5. Member mutations

### 5.1 `PATCH /members/{id}` → 200

```json
{ "role": "manager" }
```

`role` is required and must be one of `admin | manager | viewer`. Returns the
updated **member object** (§4).

Setting the role a member already has is a **200 no-op** and writes no audit
entry.

| Status | `code` | `details` | When |
|---|---|---|---|
| 400 | `VALIDATION_ERROR` | `[{field:"role", issue:"unsupported_value"}]` | not one of the three roles |
| 400 | `VALIDATION_ERROR` | `[{field:"role", issue:"required"}]` | absent |
| 400 | `VALIDATION_ERROR` | `[{field:"id", issue:"invalid_uuid"}]` | malformed path id |
| 403 | `FORBIDDEN` | `{required_roles:["admin"]}` | manager or viewer |
| 403 | `FORBIDDEN` | `{issue:"org_read_only"}` | past-due organization |
| 404 | `NOT_FOUND` | `null` | absent **or** another organization's membership |
| **409** | `CONFLICT` | `[{field:"role", issue:"last_admin"}]` | demoting the only admin |
| 503 | `UNAVAILABLE` | `null` | lock contention (§7) — safe and correct to retry |

**Self-demotion is allowed** when a second admin exists. That is the legitimate
"hand over admin" action.

### 5.2 `DELETE /members/{id}` → 204

No body.

| Status | `code` | `details` | When |
|---|---|---|---|
| 204 | — | | removed |
| 400 | `VALIDATION_ERROR` | `[{field:"id", issue:"invalid_uuid"}]` | malformed path id |
| 403 | `FORBIDDEN` | `{required_roles:["admin"]}` / `{issue:"org_read_only"}` | |
| 404 | `NOT_FOUND` | `null` | absent or cross-tenant |
| **409** | `CONFLICT` | `[{field:"id", issue:"cannot_remove_self"}]` | `{id}` is your own membership |
| **409** | `CONFLICT` | `[{field:"id", issue:"last_admin"}]` | the target is the only admin |
| 503 | `UNAVAILABLE` | `null` | lock contention |

**Self-removal is refused.** It would revoke the caller's own session
mid-request, and there is no "leave organization" flow in scope. Hide the
"Remove member" control entirely on your own row — the 409 is the boundary, not
the UI.

`cannot_remove_self` is a **new `issue` string**. Add it to `lib/errors.ts`'s
`issueMessage` map: *"You can't remove yourself from the organization."*

**Side effects of a successful removal**, all atomic in one transaction:

1. the `memberships` row is deleted;
2. **every** refresh token for that user is revoked;
3. `users.token_epoch` is incremented.

After the commit the server rewrites the Redis session-epoch cache. The removed
member's **next request is 401**, `POST /auth/refresh` is 401, and the frontend's
refresh-then-retry gives up and redirects to login.

**Accepted trade-off, documented not accidental:** `token_epoch` is a column on
`users` and refresh tokens are not organization-scoped, so removing someone from
Org A also ends their Org B session. They log back into Org B in one click.
Correctness — removal is effective *now, everywhere* — is worth more than the
convenience of an unrelated session surviving.

### 5.3 A role change is live on the very next request

`role` is deliberately **absent from the access token**. It is resolved per
request from `memberships`, so the instant a `PATCH /members/{id}` commits, the
affected user's existing, unexpired token is evaluated under the new role. There
is **no cache to invalidate and none was added.**

A demotion deliberately does **not** revoke the session: it is not a security
event, and random logouts on a role change would train users badly.

**Frontend obligation.** After a role change, invalidate `["members"]`. If the
changed row is the caller, also invalidate the session query and
`router.refresh()`, so the sidebar, `useCan()` and every role-gated control
re-render. Otherwise the *server* is correct and the *UI* is stale, which reads
as a bug.

---

## 6. Invitations

### 6.1 Lifecycle

```
                POST /invitations
                      │  201, token mailed, seat consumed
                      ▼
                  ┌────────┐   POST /invitations/{id}/resend
                  │pending │◄──── new token, +7 days, OLD LINK DIES
                  └───┬────┘
        expires_at    │           DELETE /invitations/{id}
        passes        │                  │
        ▼             ▼                  ▼
   status:"expired"   POST /accept   ROW DELETED
   (reported, not     or signup      (204, idempotent)
    stored) —         with the
    Resend revives    token
    it                     │
                           ▼
                   status 'accepted'
                   membership created
```

**Revocation and expiry DELETE the row. There is no `revoked` row and no
`expired` row.**

Why, stated plainly so nobody re-litigates it: the shipped schema carries
`UNIQUE (organization_id, email, status)` on `invitations`. That permits at most
**one row per status per (organization, address)** — so writing a terminal
status would make ordinary journeys collide:

- invite → revoke → re-invite → revoke would collide on a second `revoked` row;
- invite → accept → remove member → re-invite → accept would collide on a second
  `accepted` row.

Both are things real admins do. So terminal states are represented by **row
deletion**, and `POST /invitations` additionally reaps any non-pending or lapsed
row for that address before it inserts. At most one `invitations` row per
`(organization, address)` exists at any moment, and the constraint is trivially
satisfied.

**The audit trail is not lost.** Every create, revoke and acceptance writes an
`activity_logs` entry, which is the durable record. The `invitations` table is
working state, not history.

> **The constraint's shape is misleading and it is still there.** Anyone reading
> `UNIQUE (organization_id, email, status)` will reasonably assume the table
> keeps terminal rows. It does not, and it must not. If this table is ever
> touched by a migration again, the correct replacement — **recorded here as
> deliberate technical debt, not an oversight** — is:
>
> ```sql
> ALTER TABLE invitations DROP CONSTRAINT invitations_organization_id_email_status_key;
> CREATE UNIQUE INDEX invitations_one_pending
>     ON invitations (organization_id, email) WHERE status = 'pending';
> ```
>
> It was not done now because it mutates a constraint on a `0001`-owned table
> that every other feature's fixtures and the whole tenant-isolation suite depend
> on. A store-level convention with identical observable behaviour has the
> smaller blast radius.

**Expiry is 7 days.** A lapsed invitation frees its seat automatically because
the seat count carries `expires_at > now()`. **There is no cron job.**

### 6.2 `POST /invitations` → 201

```json
{ "email": "sam@acme.com", "role": "manager" }
```

```json
{
  "id": "c71e…",
  "email": "sam@acme.com",
  "role": "manager",
  "status": "pending",
  "expires_at": "2026-08-19T09:00:00Z",
  "created_at": "2026-08-12T09:00:00Z",
  "invited_by": { "id": "9a2c…", "full_name": "Jane Doe" }
}
```

**The response is identical whether or not an account exists for that address.**
No `user_exists` flag, no invitee name, no timing fork: the row is inserted and
the mail queued either way. `invited_by` names the **inviter**, whom the admin
already knows.

| Status | `code` | `details` | When |
|---|---|---|---|
| 400 | `VALIDATION_ERROR` | `[{field:"email", issue:"invalid_email"}]` | not an email, or over 254 characters |
| 400 | `VALIDATION_ERROR` | `[{field:"role", issue:"unsupported_value"}]` | bad role |
| **402** | `PLAN_LIMIT_REACHED` | `{resource:"users", used, limit, plan}` | seat quota (§9) |
| 403 | `FORBIDDEN` | `{required_roles:["admin"]}` / `{issue:"org_read_only"}` | |
| **409** | `CONFLICT` | `[{field:"email", issue:"already_member"}]` | that address is already a member, **including yourself** |
| **409** | `CONFLICT` | `[{field:"email", issue:"already_exists"}]` | a live pending invitation exists — use **Resend** |
| 429 | `RATE_LIMITED` | `{retry_after}` | 20 invitations/hour/organization, or 3 mails/hour/address |

`already_member` is not an enumeration leak: an admin can already read the full
member list.

**The token is never in the response, never in a log line and never in an audit
diff.** It exists in plaintext exactly once — in the email body.

### 6.3 `GET /invitations?page=&limit=` → 200

Lists **live** invitation rows, newest first (`created_at DESC`).

```json
{
  "data": [
    {
      "id": "c71e…",
      "email": "sam@acme.com",
      "role": "manager",
      "status": "expired",
      "expires_at": "2026-08-05T09:00:00Z",
      "created_at": "2026-07-29T09:00:00Z",
      "invited_by": { "id": "9a2c…", "full_name": "Jane Doe" }
    }
  ],
  "meta": { "page": 1, "limit": 25, "total": 1, "total_pages": 1 }
}
```

**`status` is DERIVED, and only ever `"pending"` or `"expired"`.** A row past its
`expires_at` is still `pending` in the database; reporting it as `expired` is
what gives **Resend** something to act on. Accepted and revoked rows are never
listed — they do not exist (§6.1).

`invited_by` is `null` if the inviting user's account has since been deleted.

### 6.4 `POST /invitations/{id}/resend` → 200

No request body. Returns the **invitation object** (§6.2) with a new
`expires_at` (now + 7 days).

**It rotates the token: the previous link stops working immediately.** That is
the point — a forwarded or leaked old link must not survive a resend. Say so in
the success toast.

Works on both live and lapsed pending rows.

| Status | `code` | When |
|---|---|---|
| 200 | — | resent |
| 400 | `VALIDATION_ERROR` | malformed path id |
| 403 | `FORBIDDEN` | manager/viewer, or read-only organization |
| 404 | `NOT_FOUND` | absent, cross-tenant, or not pending |
| 429 | `RATE_LIMITED` | 3 mails/hour/address |

### 6.5 `DELETE /invitations/{id}` → 204 (revoke)

| Outcome | Response |
|---|---|
| was pending (live or lapsed) | **204** — the row is deleted, an audit entry is written |
| already deleted / never existed / **another organization's** | **204** — idempotent; the admin's intent already holds |
| already `accepted` | **409** `CONFLICT`, `details` is the **object** `{"status":"accepted"}` |

The accepted case means "revoking is meaningless here — use Remove member". This
is the one place in this feature where a cross-tenant id is not a 404: the
operation is idempotent and the answer carries no information about whether the
row exists.

---

## 7. The last-admin guard

**Invariant: every organization always has at least one admin.**

Two operations can break it — demoting the only admin and removing the only
admin — and it is a **concurrency problem, not a UI check**. Two admins demoting
each other at the same instant would each read a pre-image count of two under
READ COMMITTED and both succeed, leaving an organization with zero admins and
nobody who can fix it. No `CHECK` constraint can express it: the invariant spans
rows.

The server takes a deterministic `FOR UPDATE` lock over the organization's admin
set **before** it reads the target, so contending transactions serialize on the
same physical rows and the loser re-qualifies against committed reality. Exactly
one wins; the other gets **409**.

**409 payload — this exact shape:**

```json
{
  "error": {
    "code": "CONFLICT",
    "message": "An organization must always have at least one admin.",
    "details": [{ "field": "role", "issue": "last_admin" }]
  }
}
```

`field` is `"role"` from `PATCH /members/{id}` and `"id"` from
`DELETE /members/{id}`. `issue` is `last_admin` in both cases and is already in
the foundation's known-issue list and in `issueMessage`.

**Under heavy contention the answer may be `503 UNAVAILABLE` with `details:
null`** (a lock timeout or a deadlock). It is safe and correct to retry — the
mutation did not happen. The standard `useApiMutation` Retry action is the right
treatment; do not special-case it.

### 7.1 What the frontend should do

Compute
`isLastAdmin = members.filter(m => m.role === "admin").length === 1 && row.role === "admin"`
and make that row's role `Select` and its "Remove member" item non-actionable
with the explanation *"An organization must always have at least one admin."*

**This is courtesy only. The 409 is the boundary** — two tabs, or two admins,
will race past a stale list, and the 409 must be surfaced inline on the field
(400/409 are field-level by contract; never toast them).

The accessibility trap, stated plainly: a `disabled` control is not focusable and
a `title` attribute is not reliably announced, so "disable it and add a tooltip"
produces a control a keyboard or screen-reader user can neither reach nor
understand. Implement it as `aria-disabled="true"` (not `disabled`), a no-op
activation handler, a `Tooltip` for pointer users **plus** `aria-describedby`
pointing at the same text node.

### 7.2 What the guard does not cover

- **Promotion needs no guard.** It can only increase the count.
- **Invitations do not count as admins.** An organization with one admin and one
  pending `admin` invitation still has exactly one admin. An unaccepted
  invitation cannot administer anything.

---

## 8. The organization logo (SET-01)

The logo reuses media's **generic presign unchanged** and deliberately does
**not** use `POST /v1/media/images`, which would write a `product_images` row
for an organization logo — a lie in the data model. Verification (magic-byte
sniff, declared-type match, decompression-bomb guard, promote with a server-set
`Content-Type`, delete the unverified copy) is the same code path.

### 8.1 The sequence — follow it exactly

```
  browser                         API                       object storage
     │                             │                              │
     │ 1. POST /v1/media/uploads   │  one-key, 5-minute,          │
     │────────────────────────────►│  single-use grant            │
     │◄────────────────────────────│                              │
     │   {upload_url, fields, storage_key}                        │
     │                                                            │
     │ 2. POST multipart directly to upload_url                   │
     │───────────────────────────────────────────────────────────►│
     │◄──────────────────────────────────────────────────  204 ───│
     │                             │                              │
     │ 3. PATCH /v1/organization   │  sniff, bomb-guard, promote  │
     │    {logo_storage_key}       │                              │
     │────────────────────────────►│                              │
     │◄────────────────────────────│                              │
     │   200 {…, logo_url: "https://cdn…/logos/…/orig.png"}       │
```

**Step 2 is exactly the media contract §3 procedure** — every entry of `fields`
appended **first**, the file part named `file` appended **last**,
`xhr.withCredentials = false`, no `Authorization` header, no manually set
`Content-Type` on the request. Use `XMLHttpRequest`, not `fetch`, because only
XHR gives you `upload.onprogress` and `xhr.abort()`.

**The grant expires in 5 minutes and the key can be used exactly once.** Sending
the same `logo_storage_key` a second time is `400 UPLOAD_NOT_FOUND`. Start again
from step 1.

### 8.2 Rules

| Rule | Value | Why |
|---|---|---|
| Accepted types | `image/png`, `image/jpeg`, `image/webp` | **SVG is banned at every step.** It is script-capable and a logo renders into every member's app shell — stored XSS with no upside |
| Max bytes | **2 MiB** | a logo is chrome, not content. The presign policy's 5 MiB is the outer bound; 2 MiB is enforced server-side |
| Max dimensions | **1024 × 1024** | rendered at ≤ 32 px in the shell |
| Served key | `orgs/{org_id}/logos/{token}/orig.{png\|jpg\|webp}` | per-organization, CDN-served, server-set `Content-Type` |
| Thumbnails | **none** | so there is no transient-`null` state to poll for |
| Replaced object | deleted after commit, best effort | a failed delete is logged, never fatal |
| `logo_url` | **server-derived only** | §3 |

**Clearing the logo:** `PATCH /organization {"logo_storage_key": null}` →
`logo_url` becomes `null`.

**Client-side validation is UX, not security.** Check the size and the first 12
bytes for the PNG/JPEG/WebP magic numbers so the user gets an instant, specific
message; the server sniff is the control and will reject anything you missed.

---

## 9. Seats and the 402

**A seat is a member OR a live invitation.**

```
seats.used = member_count + pending, unexpired invitations
```

This is deliberate. Free allows 1 user, Starter 3, Pro 10. If only memberships
counted, an admin on Starter with three members could send twenty invitations,
every one of which would 402 **at accept time, in the invitee's browser** — a
person who cannot upgrade anything, cannot see the billing page and has no idea
whom to ask. Counting pending invitations puts the 402 in front of the admin, at
the moment they click Send, which is the only place it is actionable.

It is also self-maintaining:

- revoking an invitation frees its seat immediately (the row is deleted);
- an invitation lapsing frees its seat automatically (`expires_at > now()`);
- accepting converts a pending seat into a member seat — net zero.

**402 payload:**

```json
{
  "error": {
    "code": "PLAN_LIMIT_REACHED",
    "message": "You have reached the limit for your plan.",
    "details": { "resource": "users", "used": 3, "limit": 3, "plan": "starter" }
  }
}
```

**Do not build a plan-limit UI on the Team page.** The shared API client already
routes a 402 to the shared upgrade modal. Optionally close the invite dialog so
the modal is not stacked.

### 9.1 Cross-feature consequence (billing owners, read this)

`GET /billing`'s `usage.users.used` is the **same number** as `seats.used` here:
a seat count, not a headcount. It includes pending invitations. The Team page
labels it "Seats" and shows the breakdown — *"4 of 3 seats used · 3 members + 1
invited"* — so the number is never mysterious. Billing's downgrade guard uses the
same measure, so an organization with pending invitations can be blocked from
downgrading by seats it has not filled yet. That is intended: the invitations are
real commitments.

### 9.2 Accepting never spuriously 402s

The server consumes the invitation **before** it checks the quota, so the seat
being vacated is not counted against the person vacating it. A 402 on accept is
therefore only possible if the organization downgraded or its subscription lapsed
between invite and accept — and in that case the acceptance is rolled back, the
invitation stays pending, and the invitee can retry once the admin upgrades.

---

## 10. Accepting an invitation

### 10.1 `GET /invitations/lookup?token=…` and `POST /invitations/lookup` → 200

**Public. No session required** — the visitor may not have an account yet, and
the screen must be able to render *"You have been invited to **Acme Inc** as a
**Manager**"* before they do.

Both spellings return the same body. `POST {"token": "…"}` is **preferred**: it
keeps the token out of the query string, server access logs and browser history.
`GET` exists because it is the shape of the link the screen is loaded with.

```json
{
  "organization": { "name": "Acme Inc", "logo_url": null },
  "role": "manager",
  "email": "sam@acme.com",
  "expires_at": "2026-08-19T09:00:00Z",
  "invited_by": "Jane Doe"
}
```

No organization id, no member list, no invitation id. The full `email` is
returned because the holder of the link already received it in their inbox, and
the screen needs it to detect "you are signed in as someone else".

Rate limit: 10/min/IP, and this limiter **fails closed**.

**Every failure is one indistinguishable 400** — see §10.3.

### 10.2 `POST /invitations/accept` → 200

**Requires a session. Requires NO tenant context and NO role.** Authorization is
possession of the token plus an email match, not a role. This route is
deliberately not tenant-scoped: the accepting user is either scoped to a
different organization or to none.

```json
{ "token": "…" }
```

```json
{
  "organization": {
    "id": "0f9c…", "name": "Acme Inc", "slug": "acme-inc", "logo_url": null
  },
  "role": "manager"
}
```

| Status | `code` | `details` | When |
|---|---|---|---|
| 200 | — | | joined, or already a member (idempotent — the **existing** role is returned unchanged) |
| 400 | `VALIDATION_ERROR` | `[{field:"token", issue:"invalid_or_expired"}]` | unknown / expired / revoked / already-used / **absent** token |
| 401 | `UNAUTHENTICATED` | `null` | no session — route to login first |
| **402** | `PLAN_LIMIT_REACHED` | `{resource:"users", …}` | the *inviting* organization is at its seat quota (§9.2) |
| **403** | `FORBIDDEN` | `[{field:"token", issue:"invitation_mismatch"}]` | the invitation is for a different address than the session's |

**The link is single use.** Two simultaneous accepts of the same link give one
200 and one 400; there is no read-then-write race.

**An invitation is never a privilege-escalation vector.** If the caller is
already a member, the invitation is consumed and their **existing** role is
returned — a stale `admin` invitation must not silently re-promote a
since-demoted member.

**After a successful accept the caller's session is still scoped to their
previous organization (or to none).** `POST /auth/login` with an
`organization_id` is the only way to change the active tenant, so route to
`/login?org=<new org id>&next=/dashboard` with a success toast naming the
organization.

### 10.3 Dead links (TEAM-T02)

Unknown token, expired token, revoked token, already-accepted token and an
**absent or empty** token all produce **one byte-identical 400** on both the
lookup and the accept:

```json
{
  "error": {
    "code": "VALIDATION_ERROR",
    "message": "That invitation link is no longer valid.",
    "details": [{ "field": "token", "issue": "invalid_or_expired" }]
  }
}
```

The four failure modes are **not distinguishable to whoever holds the link**, by
design. Render a friendly panel — *"This invitation link is no longer valid.
Links expire after 7 days, or may have been revoked."* — with **[Go to login]**
and **[Back to home]**. No stack trace, no error code on screen.

### 10.4 The two ways to accept (TEAM-T01)

```
GET/POST /invitations/lookup
├── 400 invalid_or_expired
│     → the friendly panel above
├── 200, visitor NOT signed in
│     ├── [Log in to join]   → /login?next=/accept-invite?token=…
│     └── [Create account]   → /signup?invitation_token=…
│                              (auth's shipped path; the org-name step is
│                               already suppressed there — do NOT call
│                               /invitations/accept for a new account)
├── 200, signed in, session email === invite email
│     → [Join {org}] → POST /invitations/accept
└── 200, signed in, different email
      → "This invitation is for sam@acme.com, but you are signed in as
         jane@acme.com."   [Log out and switch] [Cancel]
```

The **new-account branch belongs to auth**, and this feature does not duplicate
it. `POST /auth/signup` with `invitation_token` (or with an address that already
holds a pending invitation) joins the inviting organization with the invited
role, creates no second organization, requires no `organization_name`, and 402s
if the inviting organization is at quota. Both paths produce the identical end
state.

### 10.5 Token hygiene on the accept-invite screen

The token is in the URL query string, so:

- set `referrer: "no-referrer"` for the route, so it cannot leak in a `Referer`
  header to any third-party asset;
- after reading it into state, `router.replace("/accept-invite")` to strip it
  from the address bar, browser history and screenshots;
- **never persist it** — no localStorage, no cookie.

---

## 11. Rate limits

| Scope | Limit | Applies to |
|---|---|---|
| per IP | 10/min, **fails closed** | `/invitations/lookup` |
| per user | 100/min, fails open | every authenticated route here |
| per organization | **20 invitations/hour** | `POST /invitations` |
| per address | **3 mails/hour** | `POST /invitations` and `/invitations/{id}/resend` — the **same budget** auth's verification and reset mails draw on |

A 429 carries `details: {"retry_after": <seconds>}` and a `Retry-After` header.
Disable the submit button with a ticking label rather than letting the user
resubmit into another 429.

---

## 12. Audit trail

Every mutation writes an `activity_logs` row in the same transaction, so a
rolled-back change leaves no entry.

| Action | `entity_type` | `entity_id` | `action` | `diff` |
|---|---|---|---|---|
| organization updated | `organization` | organization id | `updated` | changed fields only: `name`, `logo_url` |
| invitation created | `member` | **invitation id** | `created` | `{email, role}` |
| invitation revoked | `member` | invitation id | `deleted` | `{email}` |
| member joined | `member` | membership id | `created` | — |
| role changed | `member` | membership id | `updated` | `{role}` |
| member removed | `member` | membership id | `deleted` | `{email, role}` |

`activity_entity` has no `invitation` value and adding one would need an
`ALTER TYPE` in a migration, so invitations are logged as `member` with the
invitation id; the presence of `email` in the diff distinguishes *invited* from
*joined*. **The token and its hash are never in a diff.**

---

## 13. Query keys and invalidation

```
["organization"]
["members",     { page, limit }]
["invitations", { page, limit }]
```

Invalidate by prefix.

| Mutation | Invalidate |
|---|---|
| `PATCH /organization` | `["organization"]`, and the session query (the shell shows name + logo) |
| `PATCH /members/{id}` | `["members"]`; **plus the session query and `router.refresh()` when the changed row is you** |
| `DELETE /members/{id}` | `["members"]`, `["organization"]` (seats moved) |
| `POST /invitations` | `["invitations"]`, `["organization"]` (a seat was consumed) |
| `POST /invitations/{id}/resend` | `["invitations"]` |
| `DELETE /invitations/{id}` | `["invitations"]`, `["organization"]` (a seat was freed) |
| `POST /invitations/accept` | everything — the active tenant is about to change |

---

## 14. TypeScript — paste-ready

```ts
import type { Role, PlanCode, SessionOrganization } from "@/types/api";

// ---------------------------------------------------------------------------
// Constants
// ---------------------------------------------------------------------------

export const INVITATION_TTL_DAYS = 7;
export const LOGO_MAX_BYTES = 2 * 1024 * 1024;
export const LOGO_MAX_DIMENSION = 1024;
export const LOGO_ACCEPTED_TYPES = ["image/png", "image/jpeg", "image/webp"] as const;
export type LogoType = (typeof LOGO_ACCEPTED_TYPES)[number];

export const ORG_NAME_MAX = 80;
export const INVITES_PER_HOUR_PER_ORG = 20;
export const MAILS_PER_HOUR_PER_ADDRESS = 3;

// ---------------------------------------------------------------------------
// Resources
// ---------------------------------------------------------------------------

export interface Seats {
  used: number;
  /** null => unlimited. `used` may legitimately exceed `limit`. */
  limit: number | null;
  plan: PlanCode;
}

export interface Organization {
  id: string;
  name: string;
  slug: string;
  /** Server-derived only. Never sent as input. */
  logo_url: string | null;
  created_at: string;
  member_count: number;
  /** Pending AND not yet expired. */
  pending_invitation_count: number;
  seats: Seats;
}

export interface Member {
  /** MEMBERSHIP id — this is the {id} in /members/{id}. Not the user id. */
  id: string;
  user_id: string;
  email: string;
  full_name: string;
  avatar_url: string | null;
  role: Role;
  joined_at: string;
  last_active_at: string | null;
  /** Computed server-side from the session. Never compare ids yourself. */
  is_you: boolean;
}

/** Derived, never stored: an unexpired row is "pending", a lapsed one "expired". */
export type InvitationStatus = "pending" | "expired";

export interface Invitation {
  id: string;
  email: string;
  role: Role;
  status: InvitationStatus;
  expires_at: string;
  created_at: string;
  /** The INVITER. null if that account has since been deleted. */
  invited_by: { id: string; full_name: string } | null;
}

export interface InvitationPreview {
  organization: { name: string; logo_url: string | null };
  role: Role;
  email: string;
  expires_at: string;
  invited_by: string;
}

// ---------------------------------------------------------------------------
// Requests
// ---------------------------------------------------------------------------

export interface UpdateOrganizationInput {
  name?: string;
  /** Omit to leave the logo alone. null CLEARS it. A key promotes it. */
  logo_storage_key?: string | null;
}

export interface InviteMemberInput {
  email: string;
  role: Role;
}

export interface UpdateMemberInput {
  role: Role;
}

export interface AcceptInviteInput {
  token: string;
}

export interface LookupInviteInput {
  token: string;
}

// ---------------------------------------------------------------------------
// Responses
// ---------------------------------------------------------------------------

export interface AcceptInviteResult {
  organization: SessionOrganization;
  /** The EXISTING role if you were already a member. */
  role: Role;
}

export interface Paginated<T> {
  data: T[];
  meta: { page: number; limit: number; total: number; total_pages: number };
}

export type MembersPage = Paginated<Member>;
export type InvitationsPage = Paginated<Invitation>;

// ---------------------------------------------------------------------------
// Errors
// ---------------------------------------------------------------------------

export type TeamErrorCode =
  | "VALIDATION_ERROR"        // 400 — never 422
  | "UPLOAD_NOT_FOUND"        // 400 — logo key
  | "UNSUPPORTED_MEDIA_TYPE"  // 400 — logo bytes
  | "FILE_TOO_LARGE"          // 400 — logo bytes
  | "IMAGE_TOO_LARGE"         // 400 — logo bytes
  | "UNAUTHENTICATED"         // 401
  | "PLAN_LIMIT_REACHED"      // 402
  | "FORBIDDEN"               // 403
  | "NOT_FOUND"               // 404
  | "CONFLICT"                // 409
  | "RATE_LIMITED"            // 429
  | "UNAVAILABLE"             // 503 — lock contention; retry is safe
  | "INTERNAL";               // 500

export interface FieldIssue {
  field: string;
  issue: TeamIssue;
}

export type TeamIssue =
  | "required"
  | "too_long"
  | "invalid_email"
  | "invalid_uuid"
  | "unsupported_value"
  | "unknown_field"
  | "already_exists"        // a live pending invitation for that address
  | "already_member"        // that address is already a member
  | "last_admin"            // 409 on demote/remove
  | "cannot_remove_self"    // 409 on removing your own membership  <-- NEW
  | "invitation_mismatch"   // 403 on accept
  | "invalid_or_expired"    // dead invitation link
  | "org_read_only";

export interface PlanLimitDetails {
  resource: "users";
  used: number;
  limit: number | null;
  plan: PlanCode;
}

export interface ForbiddenRoleDetails {
  required_roles: ["admin"];
}

export interface ForbiddenIssueDetails {
  issue: "org_read_only";
}

/** DELETE /invitations/{id} on an already-accepted invitation. */
export interface InvitationAcceptedDetails {
  status: "accepted";
}

export interface RateLimitedDetails {
  retry_after: number;
}

export interface ApiErrorEnvelope<D = unknown> {
  error: { code: TeamErrorCode; message: string; details?: D };
}

export type TeamApiError =
  | ApiErrorEnvelope<FieldIssue[]>
  | ApiErrorEnvelope<PlanLimitDetails>
  | ApiErrorEnvelope<ForbiddenRoleDetails>
  | ApiErrorEnvelope<ForbiddenIssueDetails>
  | ApiErrorEnvelope<InvitationAcceptedDetails>
  | ApiErrorEnvelope<RateLimitedDetails>
  | ApiErrorEnvelope<undefined>;   // 401, 404, 503

// ---------------------------------------------------------------------------
// Two additions to lib/errors.ts's issueMessage map
// ---------------------------------------------------------------------------

export const TEAM_ISSUE_MESSAGES: Partial<Record<TeamIssue, string>> = {
  cannot_remove_self: "You can't remove yourself from the organization.",
  last_admin: "An organization must always have at least one admin.",
};

// ---------------------------------------------------------------------------
// The logo upload, in code
// ---------------------------------------------------------------------------

export async function uploadOrganizationLogo(
  api: {
    post<T>(path: string, body: unknown): Promise<T>;
    patch<T>(path: string, body: unknown): Promise<T>;
  },
  file: File,
  onProgress?: (pct: number) => void,
): Promise<Organization> {
  const grant = await api.post<{
    upload_url: string;
    fields: Record<string, string>;
    storage_key: string;
  }>("/v1/media/uploads", {
    filename: file.name,
    content_type: file.type as LogoType,
    size_bytes: file.size,
  });

  const form = new FormData();
  // Every signed field FIRST…
  for (const [k, v] of Object.entries(grant.fields)) form.append(k, v);
  // …and the file LAST. Anything after the file part is ignored by storage.
  form.append("file", file);

  await new Promise<void>((resolve, reject) => {
    const xhr = new XMLHttpRequest();
    xhr.open("POST", grant.upload_url);
    xhr.withCredentials = false; // never send app cookies to the bucket
    xhr.upload.onprogress = (e) =>
      e.lengthComputable && onProgress?.(Math.round((e.loaded / e.total) * 100));
    xhr.onload = () => (xhr.status < 400 ? resolve() : reject(new Error(`upload ${xhr.status}`)));
    xhr.onerror = () => reject(new Error("upload failed"));
    xhr.send(form);
  });

  // The server verifies the bytes and derives logo_url. It is never sent.
  return api.patch<Organization>("/v1/organization", {
    logo_storage_key: grant.storage_key,
  });
}
```

---

## 15. Divergences from the design document

Flagged for the orchestrator. All additive; none changes a documented column.

1. **`POST /invitations/lookup` exists alongside `GET /invitations/lookup`.** The
   design specified `GET …?token=`; a `POST` with the token in the body keeps it
   out of query strings, access logs and browser history. Both are mounted, both
   are public and IP-limited, both return the identical body. Clients should
   prefer `POST`.
2. **`media.Promote` is a method on `*media.Handler`, not a package-level
   function.** The verify-and-promote sequence needs the storage client and the
   single-use upload-intent store, both of which live on the handler. A
   package-level function would have needed a package-level client. It is
   accompanied by one further export, `(*media.Handler).DiscardURL`, which is
   what lets a replaced logo object be dropped **after** the organization update
   commits — the design asked for that behaviour but not for the second export.
   No existing media file was modified; the whole addition is a new
   `media/promote.go`, and media's tests are untouched.
3. **`POST /invitations/accept` was already implemented and mounted by auth**,
   not stubbed as the design assumed. This feature took ownership: auth's route
   registration was removed from `MountSession` and the route is now mounted in a
   session-only, no-tenant group. The response gained a `role` field (a superset
   of auth's documented `{organization}`) and the address-mismatch case moved
   from 400 to **403 `invitation_mismatch`** as the design specifies. No
   pre-existing test referenced the route.
4. **The plan-check ordering was corrected in two shipped auth paths.**
   `auth.Store.Signup` and `auth.Store.AcceptInvite` both ran
   `plan.CheckLimit` **before** `accept_invitation`. Once pending invitations
   consume seats (§9) that order double-counts the person joining and 402s every
   legitimate invited signup on a full-but-legal organization. Both were swapped;
   both statements remain in the same transaction, so a 402 still rolls the
   acceptance back.
5. **One shipped test fixture expectation was adjusted.** `TestBIL_T02` asserts
   that *products alone* block a downgrade, using the two-org seed fixture — which
   gives every organization three members **plus one pending invitation**, i.e.
   four seats against Starter's three. The test now deletes that seed invitation,
   with a comment, so it keeps asserting what it is about. No production behaviour
   changed; this is the seat-semantics consequence §9.1 warns billing about.
6. **`auth.RecordingMailer` gained `SendInvitation`.** The test double
   implemented only the two mail kinds that existed; invitations are the third.
7. **No migration `0007`.** The `invitations` unique-constraint smell is handled
   in the store by deleting terminal rows (§6.1), with the exact replacement index
   recorded there as deliberate technical debt.
8. **`DELETE /members/{id}` cannot return `last_admin` over HTTP.** The caller
   must be an admin, so a second admin always exists unless the target is the
   caller — which answers `cannot_remove_self` first. The guard is implemented and
   tested anyway, as defence in depth for any future caller. The 409 is documented
   in §5.2 because it is part of the contract even though today it is unreachable.
