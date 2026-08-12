# 0020 — Marketing static-purity is enforced by a test, not an ESLint rule

- **Status:** Accepted
- **Date:** 2026-08-11
- **Traceability:** findings **L5**, **L4**; cross-feature contract **item 5**; `e-commerce-web/tests/marketing/static.test.ts`; `e-commerce-web/next.config.mjs`

## Context

Contract item 5 requires that **no marketing route reads cookies, headers or
searchParams**, so no session assumption can leak into a CDN-cached page. The
landing-page design specified enforcing this with an ESLint
`no-restricted-imports` rule.

That mechanism does not exist here: the repo has no ESLint config, and
`next lint` is disabled during builds. A rule nobody runs enforces nothing.

## Decision

Enforce it as a **test**: `tests/marketing/static.test.ts` scans source and

- forbids `cookies()`, `headers()`, `searchParams`, `dynamic` and `revalidate`
  in marketing routes;
- asserts **exactly three** `"use client"` files in `components/marketing/` — a
  fourth client island fails the suite;
- forbids importing `@/lib/api`, `@/lib/session`, `@/hooks/use-api` and
  `@/app/(app)`.

Related decisions in the same static-purity envelope:

- **LP-06 is a `mailto:`, not a contact form** (item 5). A form needs a backend
  that does not exist for a Should-priority requirement, and would be the page's
  only abuse surface.
- **CSP retains `'unsafe-inline'` on `script-src`** (L4). Removing it needs a
  per-response nonce, which needs dynamic rendering, which contradicts the SSG
  constraint. Documented in `next.config.mjs` and handoff §6, not hidden.

## Consequences

- The constraint runs on every `npm test`, which is the gate that actually runs
  in this repo — a stronger guarantee than a lint rule that is switched off.
- The "exactly three client islands" assertion is intentionally brittle: adding
  one is a deliberate act requiring a test edit and a justification.
- `'unsafe-inline'` on the marketing CSP is a knowingly accepted weakness tied to
  the SSG choice. Revisiting it means giving up static rendering.
- HSTS ships **without** `includeSubDomains`, pending coordination — see
  ADR 0023.
