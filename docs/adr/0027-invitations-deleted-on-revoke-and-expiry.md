# 0027 — Invitations are DELETED on revoke and expiry, not moved to a terminal status

- **Status:** Accepted
- **Date:** 2026-08-12
- **Traceability:** team-settings design outcome **T2**; finding **Y8**; `migrations/0001_foundation.sql` (invitations); `e-commerce-api/org/store.go:680,828`; `docs/design/team-settings-contract.md` §6.1

## Context

`invitations` shipped in migration 0001 with

```sql
UNIQUE (organization_id, email, status)
```

The shape reads like "one live invitation per address per org", but that is not
what it does: it permits **one row per status per address**. Two ordinary
sequences collide on it:

- invite → revoke → re-invite (a `revoked` row and a new `pending` row are fine,
  but a **second** revoke of a **second** invite to the same address is not);
- invite → accept → remove the member → re-invite (the `accepted` row is
  permanent, and a second accept collides).

Team-settings found this in shipped schema, mid-run, with wave-1 and wave-2 data
already written against it.

The pressure was to write terminal statuses (`revoked`, `expired`) because that
is the obvious lifecycle model — and it is exactly what the constraint punishes.

## Decision

**Revoke and expiry `DELETE` the invitation row.** No terminal status is ever
written. The only statuses that exist on a live row are `pending` and `accepted`.

The audit trail is not lost: it lives in `activity_logs`, which is where the rest
of the product already records who did what to whom. An invitation row is
operational state — "this token is live" — not history.

## Alternatives considered

- **Write terminal statuses anyway and drop the constraint in a wave-3
  migration.** Rejected for this run: it is a schema change against shipped data
  in a wave that already carried two new migrations, for a problem that has a
  correct behavioural answer.
- **Encode uniqueness into the status value** (e.g. `revoked:<timestamp>`).
  Rejected: it defeats the constraint by making it meaningless, and leaves a
  status column nobody can query by equality.
- **Replace the constraint with a partial index** —
  ```sql
  CREATE UNIQUE INDEX ON invitations (organization_id, email)
      WHERE status = 'pending';
  ```
  This is the *right* shape: it says what the constraint was trying to say, and
  it would allow terminal statuses. **Recorded as deliberate debt and not
  taken** — see ADR 0023.

## Consequences

- Re-invitation works in every order, with no special cases in the store.
- **The 0001 constraint remains misleading in the schema.** A future reader will
  read `UNIQUE (organization_id, email, status)` as a live-invite guard, and it
  is not one. The behaviour that makes the table correct lives in Go, not in the
  DDL — the exact kind of invariant that decays. This is the cost, and it is why
  the replacement index is recorded as debt rather than dropped.
- Pending invitations consume plan seats (T6, via a `plan.RegisterCount`
  override), so a deleted invitation immediately frees one. That made the
  ordering of `accept_invitation` and `plan.CheckLimit` load-bearing, and exposed
  a latent bug in shipped auth code: both `Signup` and `AcceptInvite` checked the
  limit **before** accepting, so once invitations consumed seats **every
  legitimate invited signup on a full-but-legal org would 402**. Ordering
  swapped; both still in one transaction (Y1).
- Anything that wants invitation *history* must read `activity_logs`. There is no
  query that lists revoked invitations from `invitations`, and there should not
  be one added without first taking the partial-index migration.
