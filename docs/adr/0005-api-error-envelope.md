# 0005 — One API error envelope: array `details` for validation, 400 not 422, 404 not 403

- **Status:** Accepted
- **Date:** 2026-08-11
- **Traceability:** rulings **R5**, **R8**; cross-feature contract **item 10**; `e-commerce-api/web/errors.go` (lines 21–140); `docs/03-API-Spec.md` §1.1 vs §3; finding **C3**

## Context

`docs/03-API-Spec.md` contradicts itself. §1.1 defines the canonical envelope
with `details` as an **array**; §3's prose writes `details.field="parent_id"`,
an object. The categories dispatch brief copied the §3 prose. Separately the
products design and its brief both specified **422** for unknown sort keys,
while the frontend foundation contract's normative status table and the shipped
categories contract both use **400** — and `web.Validation` is a shared helper,
so a per-feature status would give the frontend two codes for one failure class.

## Decision

**R5 — `details` is an array `[{field, issue}]` for `VALIDATION_ERROR`,
API-wide.** §1.1 is the normative section and wins. Phase 3 reads
`details[0].field`.

Other error codes may legitimately carry a different `details` shape. The 409
`CONFLICT` case keeps an **object** (`{product_count, options}`) per docs/03 §3,
and 402 carries a `PlanLimitDetails` object. Only `VALIDATION_ERROR` is
standardised as an array. Both discriminated forms shipped and the categories
frontend confirmed the split works end to end (C3: "no contract mismatches
found … including the array-vs-object `details` split").

**R8 — `VALIDATION_ERROR` is HTTP 400, not 422, API-wide.** `INVALID_CATEGORY`
correctly stays 422: it is a different failure class (see ADR 0003), not a
malformed request.

**Item 10 — cross-tenant IDs return 404, never 403,** everywhere including
inside a bulk request's `errors[]`. A 500-id bulk call therefore cannot be used
as a membership oracle.

## Consequences

- The frontend has one parse path for validation errors and one status to branch
  on. `ApiErrorCode` in `lib/errors.ts` documents both `details` shapes per code
  (widened in phase 4, task 2a).
- 403 is reserved for role/RBAC failures on resources the caller can see.
- Distinguishing "does not exist" from "not yours" is deliberately impossible
  from the outside.

## Divergences from shipped docs

- `docs/03-API-Spec.md` §3's prose (`details.field`) is **stale** — §1.1 governs.
- `docs/design/products-design.md`'s 422 for unknown sort keys is **stale** —
  400 governs (R8).
