---
description: Run the full engineering loop (design → backend → frontend → close) for one or more features
argument-hint: <feature names, comma separated> [--phase N] [--serial]
---

Stack: Go + Postgres + Redis backend, React frontend, shadcn backoffice.

Features to build: **$ARGUMENTS**

You are the **orchestrator**. You do not write code yourself. You dispatch each
phase to a subagent, record the result, and move on.

## Why subagents

Each phase loads 3–4 skills. Loading them all in one context means every later
phase pays for every earlier skill, and compaction eventually starts eating the
design decisions. A subagent loads its skills, does the work, returns a summary,
and its context is discarded. Your context holds only file paths.

## Orchestrator rules

1. **Never design from source files yourself.** Read only `.feature-loop-state.md`,
   the docs in `docs/`, and the design files. If you need to know what exists,
   ask a subagent. **Carve-out: verifying a factual claim is not designing.** A
   `grep` to check whether a column, route or function exists costs a few
   hundred tokens and is always right — see rule 7. The rule is about not
   reconstructing a design out of source, not about refusing to check facts.
2. **Parallel by default, and mean it.** Inside a phase, dispatch one subagent
   per feature **concurrently, in a single message with multiple tool calls**.
   Two runs went sequential in phases 2 and 3 and paid 136 min for 60 min of
   work, 62 min for 22 min. Sequential is the expensive choice, so it needs a
   reason from **Dispatch strategy** — not a hunch that files might collide.
3. **Wait for each phase to finish before starting the next.** Phases are
   dependent.
4. Each subagent gets: its feature, the file paths it needs (design and/or
   contract — a merged design+backend agent has no design file yet, it writes
   one), the pre-flight doc findings for that feature, its **reading list** (see
   below), its skills, and an explicit "return a summary, not code" instruction.

### Reading list — give every agent the cheat sheets, not the full contracts

`frontend-foundation-contract.md` is 1044 lines and `auth-tenancy-contract.md`
750. Nine agents read them in full, at roughly 15–20k tokens each — **~150k
spent re-reading two files.** Three distilled sheets now exist:

| sheet | who reads it |
| ----- | ------------ |
| `docs/design/CHEATSHEET-api-conventions.md` (88 lines) | **every** agent, both stacks |
| `docs/design/CHEATSHEET-backend.md` (189 lines) | every Go agent |
| `docs/design/CHEATSHEET-frontend.md` (206 lines) | every React agent |

An agent reads its two sheets (~200 lines, ~3k tokens) and opens the full
contract **only** for a signature, a payload shape, or a rationale the sheet
omits — the sheets cross-reference by section number. Add `billing-frontend-contract.md`
§1 for any screen shipping under `/settings`.

The sheets are the source of truth for the settled conventions the build kept
re-deriving: `details` is an array and `VALIDATION_ERROR` is 400; cross-tenant
is 404 never 403; `limit` is rejected not clamped; `plan.Usage` is the sole
quota authority; the Radix `<button role>` naming trap that passes RTL and fails
axe; and what jsdom cannot test at all.
5. After every phase, update `.feature-loop-state.md` and print the checklist to
   the user. Then continue without asking permission — this is a full-auto run.
   The only things that interrupt it are in **Stopping** below.
6. **Never stop silently.** Every halt, drop, and deferral follows the stop
   procedure in **Stopping**. A run that ends without a written state file and a
   resume command is a bug, not a stop.
7. **Fact-check before adjudicating.** When two agents disagree, **verify with a
   grep before you rule** — do not weigh their arguments, check whether the
   premises are true. Billing and dashboard disagreed about product counts;
   billing cited an ADR claiming a `deleted_at` soft-delete override. Two
   commands settled it: the registered query is `where status <> 'archived'`,
   and no `deleted_at` column exists anywhere in `migrations/`. Billing's
   premise was false, and knowing that let the resolution delete the seam
   instead of managing it. Seconds, against a wrong architecture.

## Dispatch strategy

Serialization inside a phase was the largest cost in both runs, and it was an
orchestrator call, not a constraint of the work. Four shared files caused it.
**Two are now fixed and two are not — be precise about which.**

| shared file | status |
| ----------- | ------ |
| `e-commerce-web/lib/nav.ts` (`NAV_ITEMS`) | **fixed** — refactored into per-feature manifests. Frontend features no longer collide here. Do not serialize phase 3 for nav. |
| `migrations/NNNN_*.sql` | **manageable** — pre-allocate numbers in pre-flight (this worked) and run the guard script. |
| `internal/server/router.go` | **still shared** — every feature mounts routes here. Refactor deliberately excluded. |
| `internal/testutil/testutil.go` (`TenantTables`) | **still shared** — every feature appends here. Refactor deliberately excluded. |

**The migration constraint, plainly:** golang-migrate tracks **one version
integer**, so creating `0006` before `0005` exists advances the database to
version 6 and `0005` is **never applied** when it appears — permanently
stranded. Only migration-owning features are ordered by this. **A feature adding
no migration, no route and no tenant table has no ordering constraint at all —
always run it in parallel.** `team-settings` and `dashboard` were serialized in
run 2 for nothing.

For the two files still shared, use the **wiring-agent pattern** in phase 2: fan
out the backend features in parallel with `router.go` and `testutil.go`
off-limits, then apply all their shared-file edits in one small follow-up agent.
Prompts are in phase 2. Expected ~60 min + ~5 min, against 136 min sequential.
Phase 3 needs no equivalent — `nav.ts` is fixed, so just fan out.

## Flags

- `--phase N` — start at phase N instead of phase 1 (resume after a stop).
  Phase 0 pre-flight still runs — it is cheap and rebuilds the doc context the
  new session lost.
- `--serial` — one shared subagent per phase handling all features together.
  Skills load once instead of once per feature and no two agents can collide,
  but this is now the **last** resort, not the fallback. Try the wiring-agent
  pattern first; reserve `--serial` for features that genuinely rewrite the same
  package, not merely append to the same file.
- Resuming a subset is just the feature list: `/feature-loop <feature-b> --phase 3`.
  Only the features you name are touched; the others keep their state-file rows.

## Stopping

There are exactly **three** ways this run can stop, and they are not
interchangeable. Pick by blast radius, not by severity of feeling.

### HALT — the whole run ends

Stop dispatching entirely. Everything not yet done becomes `[>] deferred`.
Trigger HALT only when continuing would corrupt work or waste budget wholesale:

- **Budget exhausted** — remaining budget is below the next phase's floor
  (see the budget gate). This is the expected, non-error way a big run ends.
- **Shared foundation failed** — a phase-2 failure on a feature that other
  features' contracts depend on, or a migration that will not apply. Downstream
  phases would build on a broken base.
- **Every feature in a phase failed** — that is a systemic problem (bad design
  file, broken toolchain, tests that cannot run), not per-feature bad luck.
- **Repo is not clean enough to work in** — build already broken before phase 1,
  or a migration sequence collision you cannot resolve.

### DROP — one feature ends, the rest continue

The default response to a single subagent failure under parallel dispatch. Mark
that feature `[!] failed` at that phase, mark its remaining phases `[>]`, and
**let the other features finish their phases.** Do not punish `feature-b` for
`feature-a`'s failing tests. Phase 5 then closes only the features that survived
every phase; name the dropped ones in its prompt as explicitly excluded.

Drop, don't halt, when: tests fail for one feature, one design file is
incoherent, one contract mismatches, one feature's scope turned out bigger than
its budget slice.

### ASK — block and wait for the user

Costs the user their attention, so reserve it for decisions that are genuinely
theirs and cannot be made from the docs or the code. Only these:

- **Material doc contradiction** — `docs/02-Data-Model-Schema-Design.md` and
  `docs/03-API-Spec.md` disagree on something you must implement. Picking one at
  random produces confidently wrong code.
- **Destructive migration** — a feature requires dropping or rewriting a column
  or table that already holds data.
- **Feature is underspecified past guessing** — pre-flight found nothing in any
  doc and the name alone does not determine an API surface.
- **A stated budget ceiling would be crossed** by continuing.

Everything else: choose the sane option, write it in the state file under
`assumptions`, and keep going. Do not ASK to confirm progress, to ask whether to
proceed to the next phase, or to report good news.

### Precedence

If more than one applies at once: **ASK beats HALT beats DROP.** A doc
contradiction discovered mid-phase-2 is an ASK even though the failing agent
looks like a DROP — the user's answer may make the failure irrelevant.

### Stop procedure — run this for every HALT, DROP, and ASK

Do all five, in order. This is what makes a stop resumable instead of a mess.

1. **Let in-flight agents finish.** Never abandon a dispatched subagent
   mid-write — a half-written Go package is worse than a failed one. Collect
   their summaries first, then stop. (Exception: a stated budget ceiling is a
   hard stop — do not dispatch anything new, and report what was in flight.)
2. **Write `.feature-loop-state.md`** with the real per-feature status. Never
   `[x]` something that failed. Include the reason, verbatim from the subagent,
   on the failing row.
3. **Leave the working tree as-is.** Do not revert, delete, or `git checkout`
   partial work — the user decides what to keep. Do not commit it either, unless
   phase 5 already ran. Say plainly which files are half-finished.
4. **Print the stop block** to the user:
   - which kind — HALT, DROP, or ASK
   - what stopped it, in one sentence, with the actual error not a paraphrase
   - what completed and is safe
   - what is half-finished, by file path
   - the exact resume command, copy-pasteable
   - for ASK: the specific question and the options you see, and nothing else
     pending — ASK means you are waiting, so stop working
5. **Stop.** Do not start the next phase to be helpful. Do not retry the failed
   subagent with the same prompt — either fix the input first (once) or drop it.

### Retry policy

One retry per subagent, only when the failure looks transient (a tool error, a
truncated return, a flaky test that passes on rerun) **and** you change
something about the input. Same prompt twice is a waste of budget. Two failures
on one feature is a DROP. Never retry a failure that is clearly about the design
— that is a design bug, and it goes back to phase 1 or to the user.

## Phase 0 — PRE-FLIGHT (always, before dispatching anything)

Do this yourself; do not dispatch. Existing docs are the source of truth — never
design against an assumption a doc already answers.

### 0a. Environment probe — before the first dispatch, not after the second failure

Three environmental failures cost ~170k tokens and several hours: the host slept
twice, a stale worker competed for the asynq queue, and port 8080 was an
unrelated PHP server so the API silently moved to 8081.

1. Run `scripts/preflight.sh` — ports free, no stale workers, docker up,
   migrations applied. Read its output; do not dispatch over a warning.
2. Start `caffeinate -dimsu &` **now**. Not after an agent dies mid-write.
3. Run `e-commerce-api/scripts/check-migrations.sh` to confirm the migration
   numbers are contiguous before you pre-allocate the next ones.
4. Note for phase 5: **E2E is unrunnable at the shipped
   `RATE_LIMIT_IP_PER_MIN=10`** — 17 tests died on signup → 429. Raise it
   (≈1000) for the E2E run. A prerequisite, not a discovery.

A probe failure is a warning to fix, not a HALT — unless it is the "repo is not
clean enough to work in" case.

### 0b. Doc inventory

1. `ls docs/` and `ls docs/design/` to see what exists. The baseline set is
   `docs/PRD.md` (83 KB — **grep only, never read whole**),
   `01-Technical-Design-Doc`, `02-Data-Model-Schema-Design`, `03-API-Spec`,
   `04-User-Flow`, `05-Test-Plan`.
2. For each feature, grep those files for the feature name and its obvious
   synonyms. Record, per feature: existing tables/columns, existing endpoints,
   the user flow, and the test cases already specified.
3. If `docs/design/<feature>-design.md` already exists, phase 1 is already done
   for that feature — skip it and reuse the file.
4. Write the findings into `.feature-loop-state.md` under `pre-flight` and pass
   the relevant slice to each subagent, so no subagent re-greps the PRD.
5. If the docs contradict each other on something material (schema vs API spec),
   that is an **ASK** — follow the stop procedure. Everything else, note it under
   `assumptions` in the state file and continue.
6. **Pre-allocate migration numbers**, one per migration-owning feature, in a
   fixed order, into the state file. Features owning no migration get none and
   carry no ordering constraint.
7. **Classify each feature against the design+backend merge rule** (phase 2) and
   record the verdict, so the phase-1 fan-out knows who skips a design agent.
8. Pre-flight is the cheapest place to stop. A feature that no doc describes is
   an ASK **now**, before you have spent a phase-2 budget on guessing.

## Token budget gate

Before starting each feature and each phase, check remaining context/token
budget against what the phase costs. These figures are **measured**, from two
real runs of 9 features / 22 subagents against this codebase. The estimates they
replace were 2–3× low, which quietly made the 1.5× floor meaningless.

| phase | tokens | note |
| ----- | ------ | ---- |
| 1 design   | **60–215k per feature**, median ~120k | |
| 2 backend  | **195–465k per feature**, median ~285k | top end = 3 tables + async worker + streaming parser + scale test |
| 3 frontend | **118–270k per feature**, median ~215k | UI/UX + shadcn skills are heavy |
| 5 close    | **200–315k for the whole phase** | not per feature — one agent covers all survivors |

Orchestrator overhead — docs, prompts, state files — ran ~300–500k per run on top
of subagent totals. A 4–5 feature run costs ~3.0M all-in.

Rules:

- **The 1.5× floor.** If remaining budget is under 1.5× the phase's cost for all
  features in flight, do not dispatch the full fan-out. Run the features that
  fit; the rest become `[>] deferred (budget)` under the stop procedure.
- **Never start a phase you cannot finish.** A half-written backend is worse than
  a deferred one. Deferring is cheap and resumable; running out mid-phase is not.
- **A stated budget ceiling is hard, not a hint.** Crossing it is an ASK, and
  reaching it is a HALT — do not dispatch one more agent hoping it fits.
- **Check before each fan-out, on the total, not per agent** — in parallel mode
  every feature in the phase spends at once.
- Report actual spend per phase in the state file so the next estimate improves.

## Model tiering

No model overrides were used in either run — all 22 agents ran the top tier. Set
`model:` per dispatch:

- **cheaper tier:** contract-file transcription (transcribing an implementation
  that already exists), test scaffolding and fixtures (mechanical, heavily
  patterned), migration SQL from already-settled DDL (it is in `docs/02`).
- **top tier:** design (where conflicting counts and RLS gaps get caught),
  security passes (RLS-bypass reasoning is the hard part), phase 5 close (found
  3 production-breaking bugs behind 1289 green tests).

**Say the risk plainly:** the cheap stages are cheap *because* they are
patterned, and a misunderstood pattern propagates silently into everything
downstream that trusts it. **Trial this on one feature first.**

## Test tiers

Every agent in both runs ran the entire suite, and the Go suite spins Postgres,
Redis and MinIO through testcontainers per package. Three tiers instead:

| tier | who runs it | what |
| ---- | ----------- | ---- |
| **inner** | the agent, while working | its own package only — `go test ./<feature>/...`, or its own component tests |
| **gate** | the agent, before returning | own package **+ the tenant-isolation suite** + `go build ./...` (backend) or `typecheck` (frontend) |
| **full** | the orchestrator, once per phase | everything |

- **The isolation suite stays in the per-agent gate.** It is the one thing a
  single feature can break for *everyone*, and it is what caught the
  cross-tenant cases here. Do not demote it to the full tier to save minutes.
- **Scale tests stay behind build tags and must actually be run — not silently
  shrunk.** csv's 50k run found a query plan (`sku = ANY($1::citext[])` blowing
  a 15 s `statement_timeout`) that its 5k run passed happily. An agent that
  reduces a scale test's N to make it finish has deleted the test.
- **E2E runs once, in phase 5 only.** It is the slowest thing in the pipeline.

## State file

Maintain `.feature-loop-state.md` at repo root. Keep a per-feature checklist,
not one line per phase — with parallel dispatch, features finish out of order.

```
feature-loop run: <features>          mode: parallel | serial
budget: <spent> / <target or n/a>

pre-flight
  [x] docs/ inventoried | env probe: ports free, no stale worker, docker up, caffeinate on
  [x] <feature-a>: tables=orders,order_items | endpoints=POST /orders | flow=docs/04 §3.2
       tests=docs/05 §7 | migration=0007 | merge=no (migration + 4 endpoints)
  [x] <feature-b>: no schema; API spec silent -> new surface
       migration=none | merge=yes (1 endpoint, nothing blocked)

phase 1 design
  [x] <feature-a>  -> docs/design/<feature-a>-design.md   (reused, already existed)
  [-] <feature-b>  merged into phase 2 per the merge rule

phase 2 backend
  [x] <feature-a>  -> internal/orders/, migrations/0007_orders.sql   gate 12/12   ~285k
  [!] <feature-b>  DROP: 3/9 tests fail, "nil deref in service.Apply" — internal/promo/ half-written
  [x] wiring agent -> router.go, testutil.go   full suite 1276/1276   ~35k

phase 3 frontend    [~] <feature-a> running   [>] <feature-b> deferred (dropped at phase 2)
phase 4 perf        [-] skipped (no measured regression)
phase 5 close       [ ] pending — will cover <feature-a> only

assumptions
  - <feature-a>: docs/03-API-Spec.md silent on pagination; used cursor, matching orders list
stopped
  kind: DROP (<feature-b>)   resume: /feature-loop <feature-b> --phase 2
```

Legend: `[x]` done · `[~]` running · `[ ]` pending · `[-]` skipped · `[!]` failed
· `[>]` deferred.

Print the checklist block to the user after every phase so progress is visible
without opening the file. The `assumptions` and `stopped` sections are part of
it — a state file with a `[!]` row and no `stopped` section is incomplete.

---

## Phase 1 — DESIGN

Dispatch **one subagent per feature, concurrently** (one per phase with
`--serial`). Skip features whose design file already exists, and features
pre-flight marked as a design+backend merge — those go straight to phase 2.

Designs ran to 50 KB (`products-design.md` is 50,872 bytes); design totalled
1.08M across both runs. Cap the document and push rationale to the phase-5 ADR
batch, written once rather than once per feature.

> Design backend and frontend for this feature: `<feature>`.
> Pre-flight already read the docs for you — here is what exists:
> `<paste the feature's pre-flight slice: tables, endpoints, user flow, tests>`.
> Do not re-grep `docs/PRD.md`; ask the orchestrator if something is missing.
> Use `/senior-architect` for structure and `/postgres-patterns` for schema shape only.
> Then use `/security-and-hardening` for a threat pass over auth, login, session, authz.
> Write `docs/design/<feature>-design.md`, **capped at ~1,200 lines**, with
> exactly these sections and nothing else:
> **API surface · table schema · consumer contract · security pass · open questions.**
> Cache keys and component tree go under API surface and consumer contract.
> Do **not** write rationale, alternatives-considered, or migration narrative —
> those go to the phase-5 ADR batch. Reuse existing tables and endpoints named
> above rather than inventing parallel ones.
> Do not write ADRs. Return: the file path and a 3-line summary.

**Warning — do not cut harder than the cap.** Length is negotiable;
*independence* is not. Two agents reasoning separately about the same product
counts disagreed, and resolving it took one `grep`. Merged into a single design
pass, that disagreement would have shipped as two different product counts on
one screen, with both suites green.

## Phase 2 — BACKEND

Dispatch **one subagent per feature, concurrently**, using the wiring-agent
pattern from **Dispatch strategy**. Give each agent the migration number
pre-flight allocated to it, so two agents cannot claim the same sequence.

### Merging design into backend (small features only)

```
IF   feature adds ≤ 2 endpoints
AND  adds no migration
AND  introduces no new external dependency
AND  no other feature is blocked on its contract
THEN design + backend in ONE agent, emitting the contract file as its last step.
ELSE keep them separate.
```

`dashboard` cost 119k design + 212k backend across two agents plus a handoff
document — for one endpoint and no migration. It merges; `team-settings` (11
handlers, a concurrency invariant, cross-feature edits), `billing` and `csv` do
not. **Never merge backend and frontend:** the contract handoff is what let
phase-3 agents build without reading a line of Go, and it is what surfaced the
`has_stripe_customer` gap.

### Feature agent prompt

> Implement the Go backend for: `<feature>`.
> **Read first:** `docs/design/CHEATSHEET-api-conventions.md` and
> `docs/design/CHEATSHEET-backend.md`. Then `docs/design/<feature>-design.md`.
> Open `auth-tenancy-contract.md` only for something the sheet omits — it is 750
> lines and the sheet cross-references it by section. Do not open frontend code.
> Your migration file is `migrations/<n>_<feature>.sql` — do not create any other.
> Skills, in order: `/golang-patterns` (handlers, services, domain),
> `/postgres-patterns` (schema + migration files), `/redis-patterns` (cache only
> where a read path justifies it), `/golang-testing` (table-driven tests, then run them).
> **Do not edit `internal/server/router.go` or `internal/testutil/testutil.go`** —
> parallel agents will collide there. Write your route mounting and your
> `TenantTables` entries into your own new file `internal/<feature>/wiring.md`,
> exactly as they should be applied; a wiring agent applies them after you return.
> **Tests:** inner tier while you work (`go test ./<feature>/...`); before
> returning, the gate tier — your package + the tenant-isolation suite +
> `go build ./...`. Do not run the full suite. Any scale test stays behind its
> build tag and **runs at its stated N — never reduce N to finish faster.**
> Write the API contract the frontend needs to `docs/design/<feature>-contract.md`
> so phase 3 never has to read Go source.
> Return: files created, test results **as measured**, anything that diverged
> from the design.

### Wiring agent prompt — dispatch once, after all backend agents return

> Apply the shared-file wiring for these features **only**: `<surviving features>`.
> Ignore any other `wiring.md` — dropped features must not be mounted.
> Read each `internal/<feature>/wiring.md` and apply its route mounting to
> `internal/server/router.go` and its `TenantTables` entries to
> `internal/testutil/testutil.go`, all in one pass. Change nothing else.
> Then run the **full** Go suite and `e-commerce-api/scripts/check-migrations.sh`.
> Return: the diff summary, full-suite results, and any conflict between two
> features' wiring files.

A wiring-agent failure is a **HALT**, not a DROP — nothing is mounted, so every
feature is affected.

## Phase 3 — FRONTEND

Dispatch **one subagent per feature, concurrently**. `lib/nav.ts` is now
per-feature manifests, so no shared file justifies serializing here — fan out
fully. Run the budget gate first; this is the second most expensive phase.

> Implement the React frontend for: `<feature>`.
> **Read first:** `docs/design/CHEATSHEET-api-conventions.md` and
> `docs/design/CHEATSHEET-frontend.md`. Then your feature's design and contract
> files. Open `frontend-foundation-contract.md` only for something the sheet
> omits — it is 1044 lines and the sheet cross-references it by section.
> Do not open Go source.
> Skills, in order: `/react-patterns` (components, data fetching, state),
> `/ui-ux-pro-max:ui-ux-pro-max` (backoffice UI/UX plan: layout, color system,
> typography, interaction states — before writing screens),
> `/shadcn` (backoffice screens), `/make-interfaces-feel-better` (one polish
> pass across all screens at the end, not per component), `/react-testing`.
> Register nav entries in **your own feature's nav manifest file**, never a shared list.
> **Tests:** inner tier while you work — your own components only; before
> returning, the gate tier — your components + `typecheck`. Do not run the full
> Vitest suite and **do not run Playwright** — E2E runs once, in phase 5.
> Return: files created, test results **as measured**, any contract mismatch found.

When all agents return, the orchestrator runs the **full** tier once: full
Vitest suite + `typecheck` across the web app.

## Phase 4 — PERFORMANCE / FOUNDATION CLEANUP (conditional)

Skip by default. **Two distinct triggers, and both have fired in practice:**

1. **A measured performance problem** — a slow render, an oversized bundle, a
   request waterfall — **with a number attached.** Run 1 qualified: the marketing
   route measured 101 kB against a 60 kB budget. Skill: `/react-performance`,
   scoped to that one metric.
2. **A foundation defect two or more features had to work around.** Run 2
   qualified with no perf regression at all: `useApiMutation` cooled down only on
   `code === "RATE_LIMITED"`, so a job-limit 429 carrying the same `Retry-After`
   got nothing, and one feature wrote three local workarounds. Left alone, the
   next feature writes a fourth. Skill: `/react-patterns`, plus `/react-testing`
   for the regression test.

The second trigger is what makes this phase worth keeping. A workaround that
appears twice is a foundation bug wearing a disguise, and it compounds silently.

**Do not use this phase for scope you fancy.** No restyling, no refactors beyond
the listed defects. If neither trigger fired, skip it and **say so explicitly in
the state file** — an unstated skip reads as an oversight.

Run 1 also proved the phase can correct its own premise: the "provider stack"
diagnosis was wrong, the 87.3 kB was the Next framework floor, and `next build`
under-reports First Load JS. Require real before/after numbers measured from the
built output, not from the build table.

## Phase 5 — CLOSE

Dispatch **one** subagent, covering only the features that survived every phase.
If some were dropped or deferred, name them in the prompt as excluded so the
agent does not go looking for their code. If **no** feature survived, skip phase
5 entirely and HALT — there is nothing to close.

Run this on the **top model tier** — it found 3 production-breaking bugs behind
1289 green unit tests. Confirm the phase-0a E2E prerequisites first,
`RATE_LIMIT_IP_PER_MIN` above all.

> For features `<surviving features>`: run `/e2e-testing` over the happy path and auth flow,
> covering the cases already specified in `docs/05-Test-Plan.md` (`<paste the
> pre-flight test slice>`) before adding new ones.
> Then `/documentation-and-adrs` — one ADR batch covering every decision recorded
> in the design files and the phase summaries below: `<paste phase summaries>`.
> Then `/git-workflow-and-versioning` to branch, commit and tag backend and frontend.
> Return: test results, ADR paths, branch and tag names.

---

## Do not optimize these away

Everything above makes the loop cheaper. These are what must survive it — each
cost real tokens across two runs and each paid for itself. Cutting them is how
you get a fast run that ships broken software.

| keep | what it bought |
| ---- | -------------- |
| **Parallel independent design** | caught the billing/dashboard product-count conflict before either was built |
| **A dedicated security pass per design** | found that FK validation bypasses RLS → the ISO-T04 `INSERT … SELECT` chokepoint |
| **Phase 5 E2E against the real stack** | 3 production-breaking bugs behind 1289 green unit tests: CSP `connect-src 'self'` blocked every API call under `next start` (jsdom enforces no CSP, so the suite stayed green over a dead app), focus never reset after route change, and `S3_SSE=` coerced to `AES256` so MinIO 501'd every upload |
| **Scale tests at their real N** | the 50k run found a query plan the 5k run passed |
| **Contract files between phases** | phase 3 never read Go source; mismatches surfaced as questions, not bugs |
| **Agents reporting real numbers, not expected ones** | csv reported a baseline of 981 against an expected 987 and said it could not reconcile them, rather than asserting the expected figure |
| **Agents refusing out-of-scope work** | media declined to invent an alt-text endpoint `docs/03` never defined; dashboard declined the naive onboarding gate three times until a good shape existed |

Under a budget squeeze, cut design length, merge small features and drop model
tiers before you touch anything in this table.

## Final report

Print a table: feature × phase → status, plus links to design files, ADRs, and
the branch. Then:

- State how the run ended: **complete**, or HALT / DROP / ASK with the reason.
- Flag anything skipped, dropped, or deferred and why, each with its exact
  resume command.
- Name every half-finished file by path, so nothing partial is left implied.
- List the assumptions you recorded — they are the things most likely to be wrong.
- Report total token spend and per-phase spend.
- List any doc that is now stale because the implementation diverged from it
  (`docs/03-API-Spec.md`, `docs/02-Data-Model-Schema-Design.md`) — name the file
  and the divergence; do not edit them unless asked.
