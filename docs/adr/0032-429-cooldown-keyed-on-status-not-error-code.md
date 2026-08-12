# 0032 — The client's 429 cooldown is keyed on the HTTP status, not on the error code

- **Status:** Accepted
- **Date:** 2026-08-12
- **Traceability:** findings **C1**, **P1**; related **C2**, **P2**, **P3** and ADR [0022](0022-radix-select-requires-explicit-aria-label.md); `e-commerce-web/hooks/use-api.ts:116–128`

## Context

`useApiMutation` starts a visible cooldown after a rate-limited write, so the
calling screen can disable its submit button and show "Try again in N s". It was
written keyed on `error.code === "RATE_LIMITED"`.

The API returns **429 under more than one code.** CSV's 5-concurrent-jobs cap
answers `JOB_LIMIT_REACHED` — same status, same `Retry-After` header (which the
client already parses into `retryAfter`), different code. So no cooldown started,
the button stayed live, and the user could hammer a request that was guaranteed
to fail.

The csv feature worked around it with a local `useCooldown` in **three** places.
That is the signal that the shared hook was wrong: three copies of a workaround
for one defect, and every future 429 code would need a fourth.

## Decision

**Key the cooldown on `error.status === 429`.** Any 429 starts a cooldown, using
`retryAfter` when the response carries a parseable `Retry-After`.

When there is **no** parseable `Retry-After`:

- `RATE_LIMITED` keeps its shipped **60 s default** — no behaviour regression for
  the path that already worked;
- **any other 429 gets no cooldown at all**, rather than an invented duration.

That asymmetry is the point: a dead button for a made-up minute is worse than a
live one. The client only disables the control for a duration the **server**
stated.

The 402 upgrade-modal path is untouched.

## Alternatives considered

- **Enumerate the codes** (`RATE_LIMITED | JOB_LIMIT_REACHED | …`). Rejected: it
  is the same bug with a longer list, and it fails silently every time the API
  adds a code.
- **Leave the local `useCooldown` copies.** Rejected: three copies of one
  behaviour is three places for it to diverge, and the fourth feature would write
  a fourth.
- **Default every 429 to 60 s.** Rejected: inventing a cooldown the server did
  not ask for disables a control that may well work immediately.

## Consequences

- **csv's three local `useCooldown` workarounds were removed** (all in
  `components/imports/`).
- **No existing test was modified.** The csv suites assert the user-visible
  disabled button and its "Try again in N s" label, which the shared hook now
  produces identically — the behaviour was always specified at the level the
  tests check.
- Any new 429 code gets the correct behaviour with no client change, provided the
  server sends `Retry-After`. **Sending it is now the server's obligation** for
  any new 429.

## A related generalisation, recorded here for the cross-reference

The same "documented too narrowly" defect turned up in the a11y contract. ADR
0022 originally covered `Select` only; a Radix `Checkbox` renders
`<button role="checkbox">` and has the identical naming trap — RTL's
`getByRole(name:)` resolves a `<Label htmlFor>` and passes, while axe fails
`button-name`.

An audit found **zero wrong usages** in the tree: all four `Checkbox` and all
twelve `SelectTrigger` usages were already correctly named, and
`DropdownMenuTrigger` / `SheetTrigger` / `TabsTrigger` are `asChild` over a real
`<Button>` and are not in this failure class. **The defect was the contract, not
the code** — so ADR 0022 was retitled and generalised to any Radix primitive
rendering a role-carrying `<button>`, the foundation contract §8.2 gained the
table and both correct patterns, and `tests/design/radix-button-name.test.tsx`
now pins **both halves** of the trap: that RTL finds it *and* that axe rejects it.
Pinning only the axe half would let someone "fix" a future failure by changing
the query.
