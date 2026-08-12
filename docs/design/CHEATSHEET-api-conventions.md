# CHEATSHEET — API conventions

**Read this always, backend or frontend. It is the whole wire contract in one screen.**
Open `auth-tenancy-contract.md` §2–§3 (Go side) or `frontend-foundation-contract.md`
§2 (TS side) only when you need a signature, a rationale, or a payload shape.

## Error envelope

```json
{ "error": { "code": "VALIDATION_ERROR",
             "message": "SKU must be unique within your organization.",
             "details": [{ "field": "sku", "issue": "already_exists" }] } }
```

`details` is an **ARRAY** `[{field, issue}]` for `VALIDATION_ERROR` and for
uniqueness/FK-derived 409s. It is a **free-form OBJECT** for 402 and for business
409s. **Never assume which** — on the client use `fieldIssues()` / `detailsObject()`,
never index it (`frontend-foundation-contract.md` §2.4).

## Status table

| HTTP | `code` | `details` |
|---|---|---|
| 400 | `VALIDATION_ERROR` | array `[{field, issue}]` |
| 401 | `UNAUTHENTICATED` | `null` |
| 402 | `PLAN_LIMIT_REACHED` | object `{resource, used, limit, plan}` |
| 403 | `FORBIDDEN` | `{required_roles:[…]}` or `{issue:"…"}` |
| 404 | `NOT_FOUND` | `null` — row absent **or** outside the tenant |
| 409 | `CONFLICT` | object **or** array |
| 429 | `RATE_LIMITED` | `{retry_after}` + `Retry-After` header |
| 503 | `UNAVAILABLE` | `null` |
| 500 | `INTERNAL` | `{request_id}`; message is always "Something went wrong." |

- **`VALIDATION_ERROR` is HTTP 400, never 422** (docs/03 §1.1 is normative; the
  422s in the `products-design.md` and `media-design.md` tables were superseded
  during the build — see `media-contract.md` §12 item 3, `billing-contract.md` §8).
- The only 422s that exist are **feature-specific semantic codes**, not validation:
  `INVALID_CATEGORY` (products), `INVALID_IMAGE_SET` (media),
  `INVALID_MAPPING` (csv).
- 402 carries `details.limit` (`null` = unlimited) and `details.plan`.
  A 402 is never handled per-feature on the client — see `CHEATSHEET-frontend.md`.

## Cross-tenant is 404, never 403

A resource in another organization is indistinguishable from one that does not
exist. This holds **inside bulk `errors[]` arrays too** (`products-contract.md`
§7, §10): a per-item `NOT_FOUND` carries the same message either way, so a bulk
request cannot be used as a membership oracle.

## Pagination

`?page=&limit=` · `page ≥ 1` · **`limit ∈ {25, 50, 100}` exactly**.
Out of range is **rejected, not clamped** — `400 {field:"limit", issue:"unsupported_value"}`
(ADR 0012). A bad page → `{field:"page", issue:"must_be_positive_integer"}`.

```json
{ "data": [...], "meta": { "page": 1, "limit": 25, "total": 342, "total_pages": 14 } }
```

`total_pages = ceil(total/limit)`, minimum 1. A page past the end is an **empty
`data` array with correct meta**, not a 404. `data` never serialises as `null`.
Non-paginated collections are `{"data":[...]}` with no `meta`.

## Data formats

- **Money:** decimal strings, `"19.99"`. Single currency (USD). Never a float.
  Plan prices are the exception — integer cents, see below.
- **Timestamps:** ISO 8601 UTC. **IDs:** UUID strings.
- **Field names:** snake_case on the wire, everywhere, both directions.

## CSRF

Every state-changing request sends `X-CSRF-Token` matching the CSRF cookie
(`__Host-csrf`, or `csrf` under `INSECURE_COOKIES` in local dev). The frontend
API client does this for you — you never touch CSRF in a feature.

## Plan limits — `plans.json` is the single source of truth

`e-commerce-api/plan/plans.json` is `go:embed`ed; `e-commerce-web/lib/plans.json`
is a byte-identical mirror. `TestWebMirrorIsIdentical` (Go) and
`npm run plans:check` (web) both fail on drift. **Never hardcode a limit or a price.**

- `priceMonthlyCents` — **integer cents**, never a float, never dollars.
- `null` limit means **unlimited**.
- `id` is also the public URL slug (`/pricing/<id>`) and the Postgres `plan_code` enum value.
- Array order is display order, cheapest first.

Full plan table: `auth-tenancy-contract.md` §5.
