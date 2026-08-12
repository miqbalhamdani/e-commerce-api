# Feature-loop retrospective — 9 features, 2 runs

**Date:** 2026-08-12
**Scope:** the full `/feature-loop` build of the PRD — `auth-tenancy`, `categories`,
`products`, `media`, `landing-page` (run 1) and `csv-import-export`, `team-settings`,
`billing`, `dashboard` (run 2).
**Outcome:** all 9 shipped. 1276 Go tests, 515 Vitest, 41 Playwright — 0 failures.
Tags `v0.1.0` and `v0.2.0`, local, unpushed.

---

## 1. Summary

### 1.1 What ran

Two passes of a 5-phase loop — **pre-flight → design → backend → frontend → (perf) →
close** — orchestrated across **22 subagents**, 3 of which failed and were retried.

| | run 1 (waves 1–2) | run 2 (wave 3) |
|---|---|---|
| features | 5 | 4 |
| subagents | 13 (3 failed) | 9 (0 failed) |
| migrations | 0001–0004 | 0005–0006 |
| tests at end | 924 Go / 365 web / 33 E2E | 1276 Go / 515 web / 41 E2E |

### 1.2 Token spend

Figures are what each subagent reported. Failed agents returned no usage block, so
those are estimates and are labelled as such.

| phase | run 1 | run 2 | total |
|---|---|---|---|
| 1 design | 420k | 655k | **1.08M** |
| 2 backend | ~1.01M | 1.25M | **2.26M** |
| 3 frontend | ~1.10M | 809k | **1.91M** |
| 4 perf / cleanup | 144k | 108k | **252k** |
| 5 close | 315k | 201k | **516k** |
| failed attempts | ~170k *(est.)* | — | **~170k** |
| **subagent total** | **~3.0M** | **~3.0M** | **~6.0M** |

Orchestrator overhead — reading the 6 docs, writing 22 prompts, maintaining two state
files — is not separately measurable but is roughly **300–500k**. **All-in ≈ 6.5M.**

### 1.3 Wall clock

| phase | run 1 | run 2 |
|---|---|---|
| 1 design *(parallel)* | ~8 min | ~13 min |
| 2 backend *(sequential)* | ~115 min | ~136 min |
| 3 frontend *(mostly sequential)* | ~80 min | ~62 min |
| 4 perf | ~18 min | ~9 min |
| 5 close | ~43 min | ~73 min |
| **agent runtime** | **~4.4 h** | **~4.9 h** |

**~9.3 hours of agent runtime.** Calendar time was longer — two host-sleep failures
and a watchdog stall.

### 1.4 The five most expensive single agents

| agent | tokens | runtime | why |
|---|---|---|---|
| csv backend | 464k | 60 min | 3 tables, async worker, streaming parser, 50k scale test |
| auth-tenancy backend | 303k | 42 min | whole Go skeleton + RLS + 8 tables from nothing |
| team-settings backend | 304k | 28 min | concurrency guard, session revocation, cross-feature edits |
| billing backend | 270k | 29 min | Stripe SDK, webhook idempotency, grace machine |
| csv frontend | 265k | 22 min | 5-step wizard + 3 cross-feature link registrations |

### 1.5 What the spend bought

Ten real defects, **three of them in already-green shipped code**:

- `auth/store.go` ran `plan.CheckLimit` **before** `accept_invitation` — would have
  402'd every invited signup once invitations consumed seats.
- `AcceptInvitePanel` built `?invitation_token=` while the page read `?token=` —
  **silently lost the token** for anyone logging in from an invite link.
- The activity feed's ungated `coalesce` would have leaked member names to viewers.

Three more that **only a real browser could find**, behind 1289 green unit tests:

- Production CSP `connect-src 'self'` blocked **every** API call — jsdom does not
  enforce CSP, so the suite stayed green while `next start` was a dead app.
- Focus never reset after a route change (WCAG 2.4.3, every navigation).
- `S3_SSE=` (empty) coerced to `AES256`, so MinIO answered every upload with `501`.

And one only a scale test could find: `sku = ANY($1::citext[])` over 5 000 keys blew a
15 s `statement_timeout` on a 50k catalogue. The 5 000-row test passed happily.

---

## 2. Where the time actually went

### 2.1 It is waterfall — by design, and that is not the problem

The loop defines phases as ordered: design precedes backend because the backend codes
against the design; backend precedes frontend because the frontend codes against the
*shipped* contract. That ordering is sound and it is not where the time went.

### 2.2 Serialization *within* phases is the problem — and that was an orchestrator call

Four shared files forced it:

| file | what collides |
|---|---|
| `internal/server/router.go` | every feature mounts routes |
| `internal/testutil/testutil.go` | every feature appends to `TenantTables` |
| `e-commerce-web/lib/nav.ts` | every feature appends to `NAV_ITEMS` |
| `migrations/NNNN_*.sql` | golang-migrate tracks **one version integer** |

The migration constraint is the hard one and deserves stating plainly: if `0006` is
created and applied while `0005` does not yet exist, the database advances to version 6
and **`0005` is never applied when it appears**. That alone forces migration-owning
features into a fixed order.

**The cost:** run 2's backend took **136 minutes sequentially when the slowest single
agent was 60**. Run 2's frontend took 62 minutes when the slowest was 22.

### 2.3 Every agent ran the entire test suite

The Go suite spins Postgres, Redis and MinIO through testcontainers. Nine agents ×
full-suite × container startup. csv's 60 minutes was substantially the 50k scale run
plus container churn.

### 2.4 Three environmental failures cost ~170k and several hours

- products backend — watchdog stall at 600 s. Retry found the implementation was
  already correct on all ten invariants and changed **no production code**.
- frontend foundation — host slept, twice. Cost two full attempts before `caffeinate`.

None were design or code faults. All were preventable.

---

## 3. How to optimize

Ranked by measured impact. Each item states the problem, the evidence from this run,
the concrete fix, and an honest estimate.

---

### OPT-1 — Kill the shared-file serialization

**Impact: ~50% wall clock. Tokens roughly unchanged. Effort: 1–2 hours. Risk: low.**

The single biggest win. Phases 2 and 3 fan out fully instead of running one at a time.

#### 1a. Router — a registry instead of a shared file

Today every feature edits `internal/server/router.go`. Replace with self-registration:

```go
// internal/server/registry.go  — written once, never edited again
package server

type Feature struct {
    Name  string
    Mount func(r chi.Router, deps Deps)
}

var features []Feature

func Register(f Feature) { features = append(features, f) }

func mountAll(r chi.Router, deps Deps) {
    for _, f := range features { f.Mount(r, deps) }
}
```

```go
// billing/register.go  — one new file per feature, zero shared edits
package billing

func init() {
    server.Register(server.Feature{
        Name:  "billing",
        Mount: func(r chi.Router, d server.Deps) { New(d.Pool, d.Redis).Mount(r) },
    })
}
```

Import the feature packages once in `cmd/api/main.go` for their side effects. That file
changes once when a feature is added, and a one-line import is a trivially resolvable
conflict — unlike interleaved route blocks.

#### 1b. `TenantTables` — the same treatment

```go
// internal/testutil/registry.go
var TenantTables []string
func RegisterTenantTables(names ...string) { TenantTables = append(TenantTables, names...) }
```

```go
// importer/register.go
func init() {
    testutil.RegisterTenantTables("import_jobs", "import_job_errors", "export_jobs")
}
```

`LiveTenantTables` already probes `to_regclass`, so ordering stays safe.

#### 1c. `NAV_ITEMS` — per-feature manifests

```ts
// lib/nav/manifest.ts
export type NavItem = { href: string; label: string; icon: LucideIcon; roles?: Role[] };
export const NAV_ITEMS: NavItem[] = [
  ...coreNav,        // lib/nav/core.ts
  ...billingNav,     // components/billing/nav.ts
  ...teamNav,        // components/team/nav.ts
];
```

Each feature owns its own file. `manifest.ts` changes by one line per feature.

> The `settings/` frame already proved this works — team-settings extended
> `SETTINGS_NAV` by appending one entry, and `settings-frame.test.tsx` passed
> **untouched**. Generalise that pattern to the other three files.

#### 1d. Migrations — keep pre-allocating, and add a guard

Pre-allocating numbers in pre-flight (as done here) is correct and cheap. Add a CI check
so the failure mode is loud rather than silent:

```bash
# fail if migration numbers are non-contiguous
ls migrations/*.sql | sed 's/.*\/\([0-9]*\)_.*/\1/' | sort -n | \
  awk 'NR!=$1+0 {print "gap or dup at " $1; exit 1}'
```

Features that add **no** migration (`team-settings`, `dashboard`) never needed ordering
at all and could always have run in parallel.

#### Projected effect on run 2

| phase | actual | with OPT-1 |
|---|---|---|
| backend | 136 min (sequential) | **~60 min** (slowest agent) |
| frontend | 62 min | **~22 min** |
| **total** | **198 min** | **~82 min** |

---

### OPT-2 — Tier the test strategy

**Impact: ~30–40% wall clock. Tokens ~5%. Effort: 1 hour. Risk: low.**

Every agent ran everything. Replace with three tiers:

| tier | when | what |
|---|---|---|
| **inner** | during agent work | own package only — `go test ./billing/...` |
| **gate** | before the agent returns | own package + **isolation suite** (release-blocking) + `go build ./...` |
| **full** | once, at phase end, by the orchestrator | entire suite |

The isolation suite stays in the per-agent gate because it is the one thing a feature
can break for *everyone*, and it is exactly what caught the cross-tenant cases here.

Also:

- **Reuse containers.** `testcontainers.WithReuse(true)` or a single session-scoped
  Postgres avoids re-spinning per package.
- **Keep scale tests behind build tags** — csv already did this correctly with
  `//go:build csvscale`, and *ran it*. Do not let a later agent quietly shrink it.
- **Run the E2E suite once**, in phase 5 only. It is the slowest thing in the pipeline.

---

### OPT-3 — Compact the contracts

**Impact: ~5–8% tokens (~300–500k). Effort: 2 hours. Risk: low.**

`frontend-foundation-contract.md` is **988 lines**. Every phase-3 agent read it in full:
~15–20k tokens × 9 agents ≈ **150k spent re-reading one file**. The backend contracts
(`auth-tenancy-contract.md` is 35 KB) have the same profile.

Split each contract in two:

```
docs/design/
  foundation-CHEATSHEET.md      ~150 lines — ALWAYS read
  foundation-contract.md         988 lines — read ON DEMAND
```

The cheat sheet carries only what every consumer needs:

- error envelope + the status table (`VALIDATION_ERROR` is 400; `details` is an array)
- `db.WithTenantTx`, `plan.CheckLimit`, `activity.Record`, `auth.RunAsTenant` signatures
- pagination rules (`limit` ∈ {25,50,100}, **rejected not clamped**)
- cross-tenant → **404, never 403**
- the a11y traps (Radix `<button role>` naming; RTL passes where axe fails)
- the test gotcha (mock `sonner`, not `@/lib/toast`)

Everything else — rationale, alternatives, divergence history — stays in the full
document, referenced by section number.

> Evidence this matters: media concluded `<FormAlert>` did not exist because the
> contract's §1 directory map put it in the wrong folder. A shorter, denser cheat sheet
> is easier to keep accurate than a 988-line one.

---

### OPT-4 — Merge design+backend for small features

**Impact: ~15% tokens. Effort: none (a dispatch-rule change). Risk: low.**

`dashboard` cost **119k design + 212k backend across two agents plus a handoff
document — for one endpoint and no migration.** A single agent would plausibly have
done it for ~250k, saving ~80k and one full context handoff.

Decision rule:

```
IF   feature adds ≤ 2 endpoints
AND  adds no migration
AND  introduces no new external dependency
AND  no other feature is blocked on its contract
THEN design + backend in ONE agent, emitting the contract file as its last step.
ELSE keep them separate.
```

By that rule: `dashboard` merges. `team-settings` does not (11 handlers, a concurrency
invariant, cross-feature edits). `billing` and `csv` clearly do not.

**Do not merge backend and frontend.** The contract handoff is what let phase-3 agents
build without reading Go source, and it is what surfaced the `has_stripe_customer` gap.

---

### OPT-5 — Model tiering

**Impact: ~20–30% cost on the stages it applies to. Effort: none. Risk: medium.**

No model overrides were used — every agent ran the top tier. Candidates for a cheaper
tier:

| stage | tier | why |
|---|---|---|
| contract-file writing | cheaper | transcription from an existing implementation |
| test scaffolding / fixtures | cheaper | mechanical, heavily patterned |
| migration SQL from settled DDL | cheaper | the DDL is already in `docs/02` |
| **design** | **top** | this is where the counts conflict and ISO-T04 were caught |
| **security passes** | **top** | RLS-bypass reasoning is exactly the hard part |
| **close / E2E** | **top** | found 3 production-breaking bugs |

Risk is real: the cheap stages are cheap *because* they are patterned, and a
misunderstood pattern propagates. Trial on one feature before adopting.

---

### OPT-6 — Cap design-document length

**Impact: ~10% tokens. Effort: none. Risk: medium — see the warning.**

Some designs ran 50 KB (`products-design.md` is 50,872 bytes;
`media-design.md` 47,403). Design totalled **1.08M across both runs**.

Cap at ~1 200 lines with a required structure: API surface · schema · contract for
consumers · security pass · open questions. Push rationale into the ADR batch, which is
written once in phase 5 rather than per feature.

> **Warning — do not cut this too hard.** Parallel independent design is what caught the
> billing/dashboard counts conflict *before* either was built. Two agents reasoning
> separately about the same numbers disagreed, and resolving it took one `grep`. Had
> they been merged into one design pass, the disagreement would have shipped as **two
> different product counts on the same screen, with both suites green.**

---

### OPT-7 — Harden the environment before dispatching

**Impact: ~170k tokens + several hours. Effort: 10 minutes. Risk: none.**

Three failures, all preventable:

```bash
# 1. Host sleeping killed 2 full agent attempts
caffeinate -dimsu &          # BEFORE the first dispatch, not after the second failure

# 2. Port conflict — 8080 was an unrelated PHP server; the API silently moved to 8081
lsof -nP -iTCP:8080 -sTCP:LISTEN

# 3. Stale worker from a previous run competed for the asynq queue
pgrep -fl 'ecworker|cmd/worker'

# 4. E2E is unrunnable at the shipped rate limit — 17 tests died on signup → 429
#    Document it as a prerequisite; do not discover it mid-suite.
RATE_LIMIT_IP_PER_MIN=1000
```

Add a **pre-flight environment probe** as step 0: ports free, no stale workers, docker
up, migrations applied, host awake. Cheap, and it converts three multi-hour failures
into three one-line warnings.

---

### OPT-8 — Verify cross-agent claims with a grep, not a debate

**Impact: prevented a wrong architecture. Effort: seconds.**

When billing and dashboard disagreed about counts, billing cited an ADR claiming
products registered `where deleted_at is null`. One command settled it:

```bash
grep -n "RegisterCount" -A3 product/model.go   # → where status <> 'archived'
grep -c "deleted_at" migrations/*.sql          # → 0, no such column anywhere
```

Billing's premise was false. **Make fact-checking a standing orchestrator habit** before
adjudicating any cross-agent disagreement. It is the cheapest tool available and it beat
both designs — the resolution removed the seam entirely rather than managing it.

---

## 4. Target pipeline

Applying OPT-1 through OPT-4 and OPT-7 to a repeat of run 2:

| phase | actual | optimized | mechanism |
|---|---|---|---|
| 0 pre-flight | ~5 min | ~5 min | + environment probe |
| 1 design | 13 min / 655k | 13 min / **~520k** | length cap; dashboard merged into phase 2 |
| 2 backend | 136 min / 1.25M | **~60 min / ~1.15M** | full fan-out; tiered tests |
| 3 frontend | 62 min / 809k | **~22 min / ~730k** | full fan-out; cheat sheets |
| 4 cleanup | 9 min / 108k | 9 min / 108k | unchanged |
| 5 close | 73 min / 201k | 73 min / 201k | unchanged — E2E is the point |
| **total** | **~4.9 h / 3.0M** | **~3.0 h / ~2.7M** | **−39% time, −10% tokens** |

With OPT-5 (model tiering) and OPT-6 (design caps) applied more aggressively:
**~2.7 h and ~2.1M — roughly −45% time and −30% tokens.**

---

## 5. What NOT to optimize

These cost real tokens and each one paid for itself. Cutting them is how you get a fast
run that ships broken software.

| keep | evidence |
|---|---|
| **Parallel independent design** | caught the billing/dashboard counts conflict pre-build |
| **A dedicated security pass per design** | found that FK validation bypasses RLS → the ISO-T04 `INSERT … SELECT` chokepoint |
| **Phase 5 E2E against the real stack** | found 3 production-breaking bugs behind 1289 green unit tests |
| **The 50k scale test** | found a query plan that only fails at scale; the 5k test passed |
| **Contract files between phases** | phase 3 never read Go source; mismatches surfaced as questions, not bugs |
| **Agents reporting real numbers** | csv reported a baseline of 981 vs the expected 987 and said it could not reconcile it, rather than asserting the expected figure |
| **Refusing out-of-scope work** | media declined to invent an alt-text endpoint `docs/03` never defined; dashboard declined the naive onboarding gate three times until a good shape existed |

---

## 6. Outstanding items from the build

Not optimizations — real work still owed. Full list in `docs/adr/0023-open-questions.md`.

1. **No runtime migrator.** `golang-migrate` is not a dependency; migrations apply only
   via the docker-compose `initdb` mount, i.e. on a fresh volume only. **There is no way
   to migrate an existing database, in dev or production**, despite `docs/01` §6 and
   `docs/02` §7 both specifying it. Recorded as open question 11.
2. **0005/0006 not applied to the dev DB** — see the runbook in `e-commerce-web/e2e/README.md`.
   Unblocks 4 of the 7 skipped E2E tests.
3. **LP-T06 unmet** — Lighthouse Performance 94/97 and SEO 100 pass, but LCP is 3061 ms
   against a <2000 ms target, measured on the **placeholder** hero.
4. **`categories.UNIQUE (organization_id, name)` is org-wide** — `"Apparel > Men"` and
   `"Shoes > Men"` cannot coexist. Spec-faithful, but a real limitation for a 3-level
   hierarchy.
5. **EXIF retained on stored originals** — GPS data, against the GDPR commitment.
6. **Terms/Privacy are deliberate placeholders** pending legal review.
7. Stripe test mode was never available, so scenario 4 is only half-verified.
