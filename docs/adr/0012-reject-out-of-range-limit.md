# 0012 — An out-of-range `limit` is rejected, not clamped — on both server and client

- **Status:** Accepted
- **Date:** 2026-08-11
- **Traceability:** ruling **R9** (first bullet); finding **P5**; `e-commerce-api/web/page.go:9` (`AllowedLimits = []int{25, 50, 100}`)

## Context

`limit` is constrained to `{25, 50, 100}`. Two behaviours were available when a
caller sends something else: clamp to the nearest allowed value, or reject with
`VALIDATION_ERROR`. The foundation had already established rejection as the
house rule; the products feature had to decide whether to follow it.

The same question recurs on the frontend: should the client sanitise a bad
`limit` before it reaches the API?

## Decision

**Server (R9):** a `limit` outside `{25, 50, 100}` is **rejected** with a 400
`VALIDATION_ERROR` (per ADR 0005). The foundation rule wins over silently
correcting the input.

**Client (P5):** the products frontend passes `limit=7` through **uncorrected**
so the API's 400 surfaces in-page. Clamping client-side would hide the bug.

## Consequences

- A caller that guesses a limit gets a loud, diagnosable failure instead of
  silently different-sized pages.
- The set is closed: adding a page size means editing `web.AllowedLimits`, which
  is the intended chokepoint.
- Because the client does not sanitise, a UI bug that constructs a bad `limit` is
  visible in development rather than masked — but it also means a malformed
  deep-link produces a user-visible error page rather than a working list.
- Same reasoning as `sort` (contract item 10): a closed map of sort keys, with
  unknown keys rejected rather than defaulted, `sort` being the only
  non-parameterizable input in the query.
