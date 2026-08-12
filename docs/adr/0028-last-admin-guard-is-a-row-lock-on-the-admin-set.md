# 0028 — The last-admin guard is a `FOR UPDATE` lock on the admin set, not a count

- **Status:** Accepted
- **Date:** 2026-08-12
- **Traceability:** team-settings design outcome **T3**; findings **Y3**, **Y7**, **W5**; `e-commerce-api/org/store.go:448` (`lockAdminSet`)

## Context

An organization must always retain at least one admin. The obvious
implementation — read the admin count, refuse if it is one — is wrong under
concurrency, and wrong in the specific way that matters: **two admins demoting
each other at the same moment.** Both transactions read `count = 2`, both pass
the check, both commit, and the organization is left with zero admins and no way
back in. The invariant spans rows, so no single-row lock and no `CHECK`
constraint can express it.

A UI-level guard (disable the control when you are the last admin) does not solve
this either. It is the correct affordance, but two browsers each see two admins.

## Decision

Take a **row-level lock on the whole admin set, before reading the target row**:

```sql
select id from memberships
 where organization_id = (select app_current_org())
   and role = 'admin'
 order by id
   for update
```

Two transactions that could jointly break the invariant now contend on the same
physical rows. Under `READ COMMITTED`, PostgreSQL re-qualifies the predicate
after the lock is granted (`EvalPlanQual`), so a row the winner has just demoted
**no longer satisfies `role = 'admin'` and drops out of the loser's result**: the
loser counts one, not two, and answers **409 `last_admin`**. That re-qualification
is precisely why the lock is taken with the `role = 'admin'` predicate rather than
by primary key.

- **`ORDER BY id`** makes lock acquisition order deterministic, so two
  transactions locking overlapping sets cannot deadlock on each other.
- **The lock is taken unconditionally**, even when the target is not an admin.
  The set is a handful of rows, and serialising every admin-set mutation for one
  organization through a single queue is easier to reason about than a
  conditional that must itself be race-free.
- `lock_timeout` (5 s, an `app_rw` session default) bounds any pathological wait;
  `55P03` and `40P01` are classified to **503 with a Retry**, not a 500.
- The same lock guards role changes **and** member removal.

## Alternatives considered

- **Count then act.** Rejected — the mutual-demotion race above.
- **`SERIALIZABLE` for these transactions.** Rejected: it moves the failure to a
  serialization error the caller must retry, on a path where an explicit 409 with
  a specific code is a better answer for both the API and the UI.
- **A trigger or `CHECK`.** Rejected: the invariant counts rows in a table, which
  a row constraint cannot see, and a statement trigger would still need the same
  lock.
- **UI-only.** Rejected as *the* guard; retained as the affordance.

## Consequences

- `TestLastAdminConcurrentDemotion` is a real concurrency test — two goroutines,
  two real transactions, mutual demotion — asserting exactly one winner and
  `count(admin) = 1` afterwards. It is not a mocked race.
- **`DELETE /members/{id}` returning `last_admin` is unreachable over HTTP** (Y7):
  the caller is always a second admin, or it is self, which answers
  `cannot_remove_self` first. It is implemented and tested at the store as
  defence in depth, and documented as unreachable so nobody deletes it as dead
  code.
- Every admin-set mutation for an organization serialises. This is a deliberate
  throughput cost on an operation measured in a handful per organization per
  year.
- The UI does not use a disabled `Select` for the guarded row (W5): it renders
  `<button aria-disabled="true">` — still tabbable — with a no-op activation, a
  Radix `Tooltip`, and `aria-describedby` pointing at a **permanently rendered**
  `sr-only` node, because Radix only mounts tooltip content while open and
  describing it with the portal node alone leaves a dangling id most of the time.
  The 409 from the losing transaction surfaces **inline on the row**, never as a
  toast.
