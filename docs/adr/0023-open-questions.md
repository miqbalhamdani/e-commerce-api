# 0023 — Open questions carried out of the feature-loop run

- **Status:** **Open / Undecided**
- **Date:** 2026-08-11 · **updated 2026-08-12 (wave 3)**
- **Traceability:** see each item below

**Nothing in this ADR has been decided.** Each item is recorded with its options
so that a decision can be made deliberately rather than by default. Do not cite
any of these as settled.

**Wave 3 changes:** the `needs_onboarding` gate is **CLOSED** — see
[ADR 0031](0031-needs-onboarding-is-a-panel-not-a-gate.md) — and is recorded
below under "Closed". Four new open items were added (§7–§10).

---

## 1. EXIF on stored originals

*Source: `.feature-loop-state.md` "OPEN PRODUCT QUESTION"; `docs/design/media-design.md` §7.5; `docs/PRD.md` §5 Compliance*

Media strips EXIF from both generated variants (they are re-encoded — see
ADR 0009) but **keeps it on the stored original**. Original-resolution EXIF can
carry GPS coordinates and device identifiers, which interacts with the PRD's
"GDPR-ready: data export & account deletion" commitment.

Flagged as an open product decision in the media design and **still open**. Not
blocking; explicitly not decided by the orchestrator. Recorded options:

- strip EXIF from the original too (lossy for photographers);
- strip only GPS and maker-note tags;
- leave as-is and document it in the privacy policy.

## 2. ~~The `needs_onboarding` count gate~~ — **CLOSED in wave 3**

*Source: phase 4 task 3; findings **P6**, **C8**, **F7**(a), **N1**; dashboard design outcome **D6***

**Decided.** Resolved as a **dismissible dashboard panel, not a navigation
gate** — see [ADR 0031](0031-needs-onboarding-is-a-panel-not-a-gate.md). The
`app/(app)/layout.tsx` placement that made this a performance problem is
explicitly declined; the panel reads `totals` from the stats call the dashboard
page already makes, so it costs **zero extra round trips**, and being
non-blocking it needs neither a redirect-loop guard nor a designed escape hatch.

If a **hard gate** is ever genuinely wanted, ADR 0031 records the right shape:
a `needs_onboarding` boolean on `GET /auth/me`, which the layout already
fetches. Do not reintroduce the two-round-trip version.

**Nothing further is open on this item.** It is kept here, struck through, so
the three prior deferrals remain traceable.

## 3. Editable alt text

*Source: finding **M5**; `docs/design/media-design.md` §9.2; `docs/03-API-Spec.md` §5*

The media design specified an `image-alt-text-field.tsx`, but **docs/03 §5 only
ever defined four media endpoints and none updates an image**. Alt text is set
once at register time (filename sans extension). M5 classes this as a design
overreach, not a defect, and records it as a deferred enhancement — not built.

Deciding it means deciding whether to add `PATCH /media/images/{id}`. Until then,
alt text is not editable.

## 4. HSTS `includeSubDomains`

*Source: finding **L4**; landing-page contract **item 6**; related: ADR 0013*

HSTS ships **without** `includeSubDomains`, pending agreement with the API /
back-office subdomain owner. This is the same coordination item as the
single-registrable-domain cookie decision (ADR 0013) — one owner, one
conversation — but that half has not happened. Undecided.

## 5. Terms and Privacy copy

*Source: findings **L7**, **F7**(b)*

Both pages ship as **deliberate placeholders**, not oversights: a loud,
non-dismissible "has not been through legal review" banner, `robots: index:false`
and `TODO(legal):` markers. Stubbing real copy means inventing legal text, which
was explicitly refused.

**Exception:** the privacy page's "Cookies this site sets" section is factually
real and **must stay accurate if `lib/consent.ts` changes**.

Also still placeholder from L7: the hero screenshot
(`public/hero-catalog-placeholder.png`, 1200×750, `priority` + explicit
dimensions so CLS is 0 and the swap will not shift layout); the analytics vendor
(`NEXT_PUBLIC_ANALYTICS_SRC` unset makes `loadAnalytics()` a no-op); and the
domain plus `hello@` mailbox, which must exist before launch since LP-06 is a
`mailto:` (ADR 0020).

## 6. LP-T06 Lighthouse — measured, and FAILING on LCP

*Source: finding **L2**; related **L3**, **M6**, **P7**. Updated in phase 5.*

L2 recorded that Lighthouse had never been run — no headless Chrome was
available. It has now been run, through Playwright's bundled Chromium
(`e-commerce-web/scripts/lighthouse.mjs`, `npm run lighthouse`), so the gate no
longer depends on a system browser being installed.

Two of the three thresholds are met. **LCP is not.**

| route | Performance (≥90) | SEO (≥90) | LCP (<2000ms) | a11y |
|---|---|---|---|---|
| `/` | 94 | 100 | **3061 ms** | 100 |
| `/pricing` | 97 | 100 | **2555 ms** | 100 |

FCP is 905 ms / 755 ms, TBT is 0 ms and CLS is 0.000 on both, so this is not a
blocking-script or layout-stability problem — it is time-to-largest-paint under
Lighthouse's default mobile emulation (4x CPU throttling, simulated slow 4G).

**What is open is the response, not the measurement.** The largest element on
`/` is the hero screenshot, which is still
`public/hero-catalog-placeholder.png` — a placeholder that cannot be finalised
until the catalog UI it depicts is worth photographing (L7). Whether LP-T06 is
met may change entirely when the real asset lands, so tuning against a
placeholder would be optimising the wrong image. Nobody has decided whether to
(a) re-measure once the real screenshot ships and only then act, (b) treat the
text headline as the intended LCP element and stop shipping a hero image above
the fold, or (c) relax the 2 s threshold for throttled mobile.

**Still open after wave 3.** Nothing in wave 3 touched the hero asset or the
marketing routes, so the measurement above stands unchanged and LP-T06 remains
**unmet**.

Related: the ≤60 kB First Load JS budget from the same design is not a target
and is deliberately not checked by this script — it was set below Next 14's own
framework floor. See ADR 0019.

The adjacent gaps L2 listed alongside this one are now **closed**, by the
Playwright suite in `e-commerce-web/e2e/`: LP-T01 asserts real geometry at
360/768/1440, real file upload drives the presign -> storage -> register
sequence, real drag-and-drop reorders both images and categories, and focus
order across a page transition is asserted — which found and fixed a WCAG 2.4.3
defect present on every navigation.

---

# Opened in wave 3

## 7. `categories.UNIQUE (organization_id, name)` is org-wide

*Source: wave-3 "OPEN PRODUCT QUESTION", surfaced by csv-import-export; `migrations/0002_categories.sql`; docs/02 §3.3; docs/05 CAT-T01*

A category name may appear **only once per tenant, regardless of parent**. So
`"Apparel > Men"` and `"Shoes > Men"` **cannot coexist**.

This is faithfully implemented from docs/02 §3.3 and docs/05 CAT-T01 ("unique
name/slug per org"), so it is per spec — but it is a real product limitation in a
feature whose whole point is a **3-level hierarchy**, and duplicate leaf names
under different parents are ordinary in real catalogues.

csv-import-export works around it rather than changing shipped schema mid-run:
path resolution matches by name globally and reports `category_path_mismatch` /
`category_name_conflict` instead of silently attaching a product to the wrong
branch.

Recorded options:

- **leave as specified**, and document the limitation for customers;
- **relax to `UNIQUE (organization_id, parent_id, name)`** — which means a
  migration against **shipped data** (existing rows must be checked for the
  slug collision the relaxed constraint no longer prevents), a decision about
  whether slugs stay org-unique, and a **change to CAT-T01**.

**Not decided by the orchestrator.** Worth a product decision before this reaches
customers.

## 8. The `invitations` unique-constraint debt

*Source: team-settings design outcome **T2**, finding **Y8**; `docs/design/team-settings-contract.md` §6.1; see ADR [0027](0027-invitations-deleted-on-revoke-and-expiry.md)*

`invitations UNIQUE (organization_id, email, status)` shipped in 0001 and reads
like "one live invitation per address per org". It is not: it permits one row
**per status**, so invite→revoke→re-invite and invite→accept→remove→re-invite
both collide.

ADR 0027 solves the behaviour by **deleting** the row on revoke and expiry rather
than writing a terminal status. The **schema-level fix was deliberately not
taken**:

```sql
DROP CONSTRAINT invitations_organization_id_email_status_key;
CREATE UNIQUE INDEX invitations_one_pending_per_email
    ON invitations (organization_id, email)
    WHERE status = 'pending';
```

Open, because the constraint stays **misleading** in 0001 and the invariant that
makes the table correct now lives in Go rather than in the DDL — the kind of
invariant that decays. Recorded options: take the migration; or keep the
behavioural answer and add a comment on the constraint. Taking it is also the
precondition for ever storing invitation history in `invitations` rather than
`activity_logs`.

## 9. The `/settings` nav entry could be admin-only

*Source: finding **W6**; `e-commerce-web/lib/nav.ts`; `docs/design/billing-frontend-contract.md` §1.4*

All three settings sections (organization, team, billing) are now admin-only, so
per the billing-frontend contract §1.4 the `/settings` entry in `lib/nav.ts`
could take `roles: ["admin"]`.

**Deliberately not taken.** `tests/settings/settings-frame.test.tsx` explicitly
endorses a viewer landing on the honest "Nothing to configure here" empty state,
and changing `lib/nav.ts` would touch shell tests team-settings does not own.
Flagged rather than done silently.

Open because it is a genuine product choice, not a code detail: is a visible
nav entry that leads to an honest empty state better than no entry at all for a
viewer? Recorded options: take the one-liner and update the frame test; or keep
the empty state and delete §1.4's suggestion.

## 10. Wave-3 items that are NOT open

For the avoidance of doubt, these were decided in wave 3 and must not be
re-litigated as open questions: the counts authority split
([0024](0024-plan-usage-is-the-single-quota-authority.md)), the `SECURITY
DEFINER` containment rules ([0025](0025-security-definer-is-the-cost-of-force-rls.md)),
Stripe as lifecycle truth ([0026](0026-stripe-is-truth-webhook-event-is-a-trigger.md)),
invitation deletion ([0027](0027-invitations-deleted-on-revoke-and-expiry.md)),
the last-admin lock ([0028](0028-last-admin-guard-is-a-row-lock-on-the-admin-set.md)),
CSV streaming and batching ([0029](0029-csv-streaming-batching-and-xmax.md)),
formula-injection escaping ([0030](0030-formula-injection-escape-paired-with-an-inverse-strip.md)),
`needs_onboarding` ([0031](0031-needs-onboarding-is-a-panel-not-a-gate.md)) and
the 429 cooldown key ([0032](0032-429-cooldown-keyed-on-status-not-error-code.md)).

**Items 1, 3, 4 and 5 (EXIF on stored originals, editable alt text, HSTS
`includeSubDomains`, and the legal/placeholder copy) all remain open from waves
1–2, unchanged.** Item 6 (LP-T06) also remains open and unmet.

## 11. There is no runtime migrator — `golang-migrate` was never wired in

*Source: wave-3 phase 5 E2E, verified independently; docs/01 §6 (three places) and docs/02 §7; `e-commerce-api/docker-compose.yml:15`; related ADR 0001*

Opened late in wave 3, when the E2E suite could not reach the CSV import
feature: `GET /v1/imports` answers 500 with
`relation "import_jobs" does not exist (SQLSTATE 42P01)`. Migrations 0005 and
0006 exist, are correct, and pass in the Go suite — and are **not applied to
any long-lived database.**

The facts, each checked rather than inferred:

- `docker-compose.yml:15` mounts `./migrations` into
  `/docker-entrypoint-initdb.d`, which Postgres runs **only on the first boot
  of a fresh volume**. The dev volume predates both files.
- **`golang-migrate` is not a dependency.** `grep -i migrate go.mod` → 0
  matches.
- The only code that applies migrations is
  `internal/testutil/testutil.go:ApplyMigrations`, which exists to seed
  per-package testcontainers. There is no migrator in `cmd/api`, `cmd/worker`
  or `internal/`.
- **docs/01 §6 and docs/02 §7 both specify golang-migrate** ("plain SQL,
  forward-only, reviewed in PR"). ADR 0001 records the same choice. It was
  never implemented.

**The consequence is not a dev-environment annoyance.** There is no supported
way to apply a migration to an existing database — in development or in
production. Nine features have shipped against a migration story that does not
exist, and the gap only became visible when a wave finally added a migration
*after* a volume had already been created.

Applying 0005 and 0006 to the existing dev volume by hand unblocks the E2E
suite, and the exact commands are in `e-commerce-web/e2e/README.md`. **A human
must run them** — agent tooling refuses DDL against a live database — and they
are a workaround, not the fix.

The decision that is genuinely open is what the migration path should be, and
it is **required work before any deploy**. Recorded options:

- **embed `golang-migrate` in `cmd/api`** and run it at boot — simplest, matches
  docs/01 and ADR 0001, but couples migration to process start and turns a bad
  migration into a boot failure across every replica;
- **a separate `cmd/migrate` binary** run as a deploy step or an init container
  — keeps schema change an explicit, auditable action, at the cost of one more
  thing to sequence;
- **an external tool** (Atlas, Flyway, a platform-native step), which would make
  ADR 0001's `golang-migrate` choice stale rather than merely unimplemented.

Nothing here is decided. Whichever path is chosen must run as a role that can
`SET ROLE app_definer`: the `SECURITY DEFINER` functions (ADR 0025) are created
by migrations under that role, so a plain `app_rw` connection cannot apply them.
