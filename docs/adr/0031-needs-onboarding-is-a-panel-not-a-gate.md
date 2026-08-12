# 0031 — `needs_onboarding` is a dashboard panel, not a navigation gate

- **Status:** Accepted
- **Date:** 2026-08-12
- **Traceability:** dashboard design outcome **D6**; findings **N1**, **N2**; closes ADR [0023](0023-open-questions.md) item 2 (previously **Open**); `docs/design/frontend-foundation-contract.md` §12.1; `e-commerce-web/components/dashboard/empty-catalog-panel.tsx`

## Context

The frontend foundation contract §12.1 specified a `needs_onboarding` gate in
`app/(app)/layout.tsx`: if the organization has no products and no categories,
redirect the user into an onboarding flow.

It went unimplemented **three times** — categories left it for products (C8),
products left it (P6), and wave-2 phase 4 skipped it for a better reason than
either: it *was* implementable once the list endpoints existed, but the specified
placement adds **two blocking server-side API round trips to every authenticated
navigation**, against that phase's performance goal. Its redirect-loop guard and
dismissal escape hatch were also unspecified.

Every objection that got it deferred was an objection to it being **a gate**, not
to the feature.

## Decision

Ship it as a **dismissible panel on the dashboard**. The
`app/(app)/layout.tsx` placement is explicitly declined.

- **Zero extra requests.** The panel reads `totals` from the stats call the
  dashboard page already makes.
- **No redirect**, therefore no loop to guard.
- **Non-blocking**, therefore skippable by construction — nothing needs an escape
  hatch designed for it.
- **Dismissal** is `localStorage["dash:onboarding-dismissed:<org_id>"]`,
  org-scoped, so dismissing it in one organization does not hide it in another.
- **It self-extinguishes permanently whenever either count is non-zero,
  regardless of the flag** — so a user who dismissed it and then imported a
  catalogue never sees it again, and a stale flag cannot resurrect it.
- **Hidden for viewers**, who cannot act on it.
- Plain `<div>` + `<h2>` in normal document order. No focus trap, no modal.
- The live org-presence gate in the layout is untouched.

## Alternatives considered

- **The specified layout gate.** Rejected: two blocking round trips per
  navigation, plus unspecified loop-guard and dismissal semantics.
- **A deferred/streamed stats call in the layout.** Rejected: still a
  layout-level dependency for a dashboard-level concern, and it puts a redirect
  decision behind a promise.
- **A `needs_onboarding` boolean on `GET /auth/me`.** Not rejected on merit —
  **this is the right shape if a hard gate is ever genuinely wanted**, because
  the layout already fetches the session and it costs no additional round trip.
  It is recorded here so the two-round-trip version is not reinvented a fourth
  time. That field would belong to auth, not dashboard.

## Consequences

- ADR 0023 item 2 is **closed**. It is no longer an open question.
- Onboarding guidance is discoverable only from the dashboard. A user who lands
  deep in the app never sees it — accepted, because it is guidance and not a
  requirement.
- The panel's dismissal state is client-local. Clearing site data brings it back
  for an org that is still empty, which is the correct behaviour for a hint.
- `components/shell/dashboard-welcome.tsx` — the placeholder this superseded —
  was **deleted**, grep-confirmed unreferenced and used by no test (N2). Only the
  import and one body element changed in `app/(app)/dashboard/page.tsx`;
  `app/(app)/layout.tsx`, `app-shell.tsx`, `globals.css`, `lib/nav.ts` and the
  MSW handlers are untouched.
