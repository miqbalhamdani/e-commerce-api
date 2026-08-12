# 0004 — `plans.json` is the canonical plan-limit config, mirrored to Go and the web app

- **Status:** Accepted
- **Date:** 2026-08-11
- **Traceability:** cross-feature contract **item 12** (auth-tenancy) and **item 4** (landing-page, LP-03); ruling **R4**; `e-commerce-api/plan/plans.json`, `e-commerce-api/plan/plans.go:18` (`go:embed`); `e-commerce-web/scripts/check-plans.mjs`

## Context

`docs/02` §3.2 and TDD §5 both refer to a `plans.ts` config. In a Go backend
that becomes `plan/plans.go` — but the landing page's pricing table (LP-03) and,
later, billing must display exactly the numbers the API enforces. Two designs
then inverted each other: the landing-page design said Go *generates*
`plans.json`; the auth-tenancy design said Go `go:embed`s it.

Both designs independently converged on a CI drift check, so the disagreement
was only about which side is generated.

## Decision

**`plan/plans.json` is the single source of truth.** Go embeds it via
`go:embed` (`plan/plans.go:18`). The web app imports it through a typed
`plans.ts` accessor at build time. CI regenerates and diffs the mirrored copy —
`npm run plans:check` — and every frontend phase reported "plans:check
identical" as part of its green gate.

Field shape is the landing page's, not the Go design's: integer
`priceMonthlyCents` (not dollars), `null` means unlimited, and `id` doubles as
the public URL slug. R4 records this explicitly: "`plans.json` shipped in the
cents-denominated shape per item 12, not the design's dollar-denominated shape."

Marketing prose stays out of it. Per item 4, copy lives separately in
`planCopy.ts` keyed by `PlanId` so billing truth and marketing wording never mix.

## Consequences

- Changing a plan limit is a one-file edit; the drift check turns a stale mirror
  into a red build rather than a pricing page that lies.
- Money is integer cents end to end, so no float rounding reaches a price.
- `null`-means-unlimited must be handled at every read site; it is not `0` and
  not `-1`.
- The deferred billing feature inherits this file rather than defining its own.

## Alternatives considered

- **Codegen `plans.json` from `plan/plans.go`.** Rejected in item 12 as more
  machinery than a JSON file plus a diff check, given both designs already
  wanted the CI check.
