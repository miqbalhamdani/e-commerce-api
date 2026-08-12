# 0014 — Signup returns 409 on a taken email, accepting the enumeration risk

- **Status:** Accepted
- **Date:** 2026-08-11
- **Traceability:** cross-feature contract **item 14**; `docs/04-User-Flow.md` §2; tests **AUTH-T03**; finding **F3**

## Context

`docs/04-User-Flow.md` §2 explicitly specifies the signup behaviour: "email
taken → inline error, link to Login". That requires the API to say the email is
taken, which is an account-enumeration oracle.

It sits in visible tension with AUTH-T03, the no-enumeration rule.

## Decision

**Signup returns 409 on a taken email.** The user-flow doc decides it — there is
a named, deliberate UX requirement, not an oversight.

The tension is narrower than it looks: AUTH-T03 governs **login**, not signup,
and login was live-verified to behave correctly (F3: bad password → 401
`UNAUTHENTICATED` with a generic message, no enumeration). Signup leaks
membership inherently — any flow that must tell a returning user to log in
instead does.

Mitigation: the existing auth rate limit of **10/min/IP** caps enumeration
throughput.

## Consequences

- An attacker with patience and IPs can test whether an address has an account.
  This is a knowingly accepted risk, recorded here so it is not rediscovered as
  a "bug".
- Login's no-enumeration guarantee is unaffected and must stay that way.
- If the rate limit is ever loosened, this decision should be revisited — it is
  the only thing bounding the leak.

## Alternatives considered

- **Always return 200 and send a "you already have an account" email** instead of
  a 409. Not chosen: it contradicts docs/04 §2's specified inline error and
  Login link, and the doc is decisive here.
