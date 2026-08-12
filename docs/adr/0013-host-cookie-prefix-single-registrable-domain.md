# 0013 — Keep the `__Host-` cookie prefix; deploy web and API on one registrable domain

- **Status:** Accepted
- **Date:** 2026-08-11
- **Traceability:** cross-feature contract **item 15**; finding **F3**; `e-commerce-api/web/session.go:18–30`; landing-page contract item 6

## Context

Sessions are httpOnly cookies: `at` (900s), `rt` (2592000s) and `csrf`. The
`__Host-` prefix is the strongest available binding — the browser rejects the
cookie unless it is `Secure`, `Path=/` and carries **no `Domain` attribute**,
which means it cannot be scoped across sites.

That last property collides with the deployment sketch in TDD §1.2, which puts
the web app on Vercel and the API on ECS/Fly. Those are different registrable
domains by default, so `__Host-` cookies set by the API would not be sent to the
web app's origin.

## Decision

**Keep the prefix and change the deployment.** Ship as `example.com` plus
`api.example.com` — one registrable domain, standard production practice —
rather than weakening the cookie prefix to accommodate two vendors' default
hostnames.

`web/session.go` defines `__Host-at`, `__Host-rt`, `__Host-csrf`. Local
development is the documented exception: browsers reject `__Host-` outright
without `Secure`, so dev mode emits **unprefixed** names (`at`/`rt`/`csrf`).
`getCsrfToken()` and `middleware.ts` on the frontend already accept both forms
(F3, live-verified by curl against the running backend).

## Consequences

- A DNS and deployment constraint is now a security invariant. Moving either app
  to a different registrable domain silently breaks authentication.
- This is the **same coordination item** as the HSTS `includeSubDomains`
  question (landing-page item 6 / finding L4) — one subdomain owner, one
  conversation. That half is still open; see ADR 0023.
- Dev/prod cookie names differ, so any new cookie reader must handle both, as
  the existing two do.

## Alternatives considered

- **Weaken the prefix** (drop `__Host-`, set an explicit `Domain`) to allow
  cross-domain hosting. Rejected in item 15: a deployment convenience is not
  worth losing the browser-enforced binding.
