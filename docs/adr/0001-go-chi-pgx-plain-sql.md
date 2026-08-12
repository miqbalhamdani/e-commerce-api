# 0001 — Go + chi + pgx with plain SQL, not NestJS/Laravel

- **Status:** Accepted
- **Date:** 2026-08-11
- **Traceability:** `.feature-loop-state.md` "pre-flight" bullet 1 and "assumptions" bullet 1; `docs/01-Technical-Design-Doc.md` §1.2, §8; `docs/02-Data-Model-Schema-Design.md` §7; `docs/PRD.md` §8

## Context

Two shipped documents named different stacks. `PRD.md` §8 "Suggested Tech Stack"
lists Node/NestJS or Laravel. `01-Technical-Design-Doc.md` §1.2 and §8 both
decide Go 1.23+ with chi and pgx, and `02-Data-Model-Schema-Design.md` §7
specifies golang-migrate for schema evolution.

Pre-flight flagged this as the only cross-document stack conflict in the five
input docs and had to settle it before wave 1 could create `go.mod`.

## Decision

Build the API in **Go 1.23+ / chi / pgx with hand-written SQL and no ORM**, with
migrations run by golang-migrate.

The PRD's list is explicitly labelled *suggested*; the TDD is the later and
decisive document, and it matches the stated stack. This was resolved by the
orchestrator, not escalated — it did not meet the ASK bar.

Consequences of "no ORM" run through every later decision in this set: the RLS
work in ADR 0002, the `INSERT … SELECT` chokepoint in ADR 0003 and the keyset
pagination in ADR 0011 all depend on writing the SQL directly.

Shipped shape: `e-commerce-api/` with `cmd/api`, `cmd/worker`, `web/`
(middleware), `db/`, `plan/`, `activity/`, plus one package per feature
(`auth/`, `category/`, `product/`, `media/`) and `migrations/0001`–`0004`.

## Consequences

- A single static binary (~20MB) with no cgo — which later constrains the image
  library choice (see ADR 0009).
- Postgres-specific SQL is used freely: generated `tsvector` columns, GIN +
  pg_trgm indexes, partial indexes, deferrable constraints, RLS policies. There
  is no database portability goal.
- `plans.ts` from `docs/02` §3.2 and TDD §5 has no Go equivalent, so it became
  `plan/plans.go` plus a mirrored `plans.json` (see ADR 0004).
- The frontend remains Next.js per TDD §1.2 — the landing page needs SSG and the
  LP-04 SEO/sitemap work depends on it.
- 4/4 backends shipped green on this stack: 924 tests passing, 0 failing.

## Alternatives considered

- **NestJS or Laravel per PRD §8.** Rejected as non-decisive: the PRD labels the
  list "suggested", and the TDD supersedes it.
