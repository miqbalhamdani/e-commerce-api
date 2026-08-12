# 0015 — Add `family_id`, `replaced_by` and `users.token_epoch` for refresh-token security

- **Status:** Accepted
- **Date:** 2026-08-11
- **Traceability:** cross-feature contract **item 13**; ruling **R4**; tests **AUTH-T05**, **AUTH-T06**; `e-commerce-api/migrations/0001_foundation.sql`; `docs/02-Data-Model-Schema-Design.md` §3.9

## Context

Two test-plan requirements cannot be implemented against the columns in
`docs/02-Data-Model-Schema-Design.md` §3.9:

- **AUTH-T06** — reuse of an already-rotated refresh token must revoke the whole
  session family. Detecting "already rotated" and finding the family needs
  lineage on the token row.
- **AUTH-T05** — a password reset must revoke all sessions, including ones whose
  tokens are still individually valid.

## Decision

Add three columns beyond docs/02 §3.9:

- `refresh_tokens.family_id` — groups a rotation chain so one reuse revokes all
  of it.
- `refresh_tokens.replaced_by` — records the successor, which is what makes a
  presented-but-superseded token detectable.
- `users.token_epoch` — bumped on reset, invalidating every outstanding token in
  one write without touching each row.

R4 also accepted two unrelated additive columns:
`subscriptions.past_due_since` and `memberships.last_used_at`.

A real bug in this area was caught by the feature's own tests in phase 2:
refresh-reuse detection was a **no-op**. The reuse branch revoked the family and
then returned an error, which rolled back the very revocation — so a stolen
family survived. Fixed by returning the outcome as data and constructing the 401
**after** commit.

## Consequences

- Revocation is now possible at three granularities: one token, one family, all
  of a user's sessions.
- `token_epoch` must be checked on every access-token validation, or AUTH-T05
  silently stops holding.
- The rollback trap is a general lesson for this codebase: a security side effect
  performed inside a transaction that then returns an error is not performed.

## Divergences from shipped docs

- `docs/02-Data-Model-Schema-Design.md` §3.9's auth column list is **stale** —
  it lacks all three columns. Item 13 records this explicitly.
