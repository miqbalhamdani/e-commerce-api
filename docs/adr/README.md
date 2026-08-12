# Architecture Decision Records

Decisions taken during the feature-loop runs that built the nine PRD features.

- **0001–0023** — waves 1 and 2 (auth-tenancy, categories, products, media,
  landing-page). Authoritative source: `.feature-loop-state.md` at the repo
  root — rulings R1–R10, numbered cross-feature contract items, and the
  M/P/C/L/F/X findings series. Dated 2026-08-11.
- **0024–0032** — wave 3 (csv-import-export, team-settings, billing,
  dashboard). Authoritative source: `.feature-loop-state-wave3.md` — rulings
  W1–W4, the per-feature design outcomes (D/T/B/V series) and the
  G/S/Z/Y/F/W/N/C/P findings series. Dated 2026-08-12.

Each ADR cites the specific id it comes from. 0023 spans both runs: it is the
open-questions register and was updated in wave 3.

> **Numbering note.** `.feature-loop-state-wave3.md`'s pre-flight recorded
> "26 ADRs in `docs/adr/`". There were **23** (0001–0023); 0024, 0025 and 0026
> have never existed in this repository or in its git history. The wave-3 batch
> is therefore numbered **0024–0032**, contiguously, rather than starting at
> 0027 and leaving a three-record gap that would imply deleted decisions. No
> existing ADR was renumbered or rewritten; 0023 was updated in place, as
> planned.

| # | Title | Status | Summary |
|---|---|---|---|
| [0001](0001-go-chi-pgx-plain-sql.md) | Go + chi + pgx with plain SQL | Accepted | TDD §1.2/§8 overrides PRD §8's suggested NestJS/Laravel; no ORM, golang-migrate. |
| [0002](0002-shared-schema-rls-tenancy.md) | Shared-schema multi-tenancy: RLS, `WithTenantTx`, `app_definer` | Accepted | R1/R2 — four SECURITY DEFINER functions, contained in a NOLOGIN BYPASSRLS role owning nothing else. |
| [0003](0003-category-link-chokepoint.md) | One `INSERT … SELECT` chokepoint for category links | Accepted | FK validation bypasses RLS, so ISO-T04 needs a single RLS-scoped linking statement (item 9). |
| [0004](0004-plans-json-single-source-of-truth.md) | `plans.json` is the canonical plan config | Accepted | Items 12 & 4 — Go `go:embed`s it, web imports a typed accessor, CI diffs the mirror. |
| [0005](0005-api-error-envelope.md) | One API error envelope | Accepted | R5/R8/item 10 — array `details` for VALIDATION_ERROR, 400 not 422, cross-tenant 404 not 403. |
| [0006](0006-split-product-count-and-subtree-rollup.md) | Two category counts, not one | Accepted | Item 1 — direct `product_count` plus subtree `total_product_count`; docs/03 §3 is stale. |
| [0007](0007-categories-composite-self-fk.md) | Composite self-FK + `UNIQUE (organization_id, id)` in 0002 | Accepted | Items 3/7/8/2 — blocks cross-tenant reparenting at the DB; one constraint serves two features. |
| [0008](0008-upload-content-sniffing-at-registration.md) | Sniff at registration behind `pending/` + a Redis intent | Accepted | Item 18 / R10 — 64 KiB ranged read, org-bound single-use intent; unverified bytes never servable. |
| [0009](0009-imaging-over-libvips.md) | Pure-Go `imaging` over libvips | Accepted | Item 19 — cgo would forfeit the static binary; variants ship JPEG/PNG, not WebP. |
| [0010](0010-media-schema-invariants.md) | Media schema invariants | Accepted | R10 / item 17 — dropped `UNIQUE(storage_key)`, `media_assign_slot` trigger, `media_deletions` outbox. |
| [0011](0011-keyset-pagination-redis-cursor.md) | Keyset pagination behind a `page`/`limit` API | Accepted | Item 11 — Redis cursor map, bounded OFFSET cold path, `Searcher` seam returning ids only. |
| [0012](0012-reject-out-of-range-limit.md) | Reject a bad `limit`, never clamp | Accepted | R9 / P5 — server 400s, and the client passes it through so the bug stays visible. |
| [0013](0013-host-cookie-prefix-single-registrable-domain.md) | `__Host-` cookies, one registrable domain | Accepted | Item 15 — deploy `example.com` + `api.example.com` rather than weaken the prefix. |
| [0014](0014-signup-409-enumeration-tradeoff.md) | Signup 409 on a taken email | Accepted | Item 14 — docs/04 §2 decides it; enumeration risk accepted, capped by the 10/min/IP limit. |
| [0015](0015-additive-auth-token-columns.md) | `family_id`, `replaced_by`, `users.token_epoch` | Accepted | Item 13 — AUTH-T05/T06 are unimplementable without them; docs/02 §3.9 is stale. |
| [0016](0016-worker-tenant-context.md) | Generic `auth.ContextWithOrg` for workers | Accepted | Item 16 (BLOCKING) — background tasks rebuild tenant context from the payload, or run no RLS-correct SQL. |
| [0017](0017-plan-registercount-soft-delete-semantics.md) | Features declare quota counts via `plan.RegisterCount` | Accepted | R3 — without it, soft-deleted rows block Free-tier tenants. |
| [0018](0018-rich-text-textarea-not-contenteditable.md) | Rich text is a textarea + toolbar | Accepted | P2 — no 100 KB+ editor dependency, no untestable contentEditable; server sanitizes on write. |
| [0019](0019-provider-split-and-bundle-budget.md) | Provider split, and the ≤60 kB budget is the defect | Accepted | L1/X1/X2 — `/` went 177.7→145.9 kB gzip, but 87.5 kB is Next 14's framework floor. |
| [0020](0020-marketing-static-purity-as-a-test.md) | Marketing static-purity enforced by a test | Accepted | L5 / item 5 — no ESLint config exists, so the rule became `tests/marketing/static.test.ts`. |
| [0021](0021-category-reorder-disabled-under-filter.md) | Reorder disabled under an active filter | Accepted | C2 — a filtered tree cannot supply the complete sibling set the API requires. |
| [0022](0022-radix-select-requires-explicit-aria-label.md) | Every Radix `<button role="…">` control (`Select`, `Checkbox`) needs an explicit `aria-label` | Accepted | C1 — a `<label for>` cannot name a role-carrying button; passes RTL, fails axe. |
| [0023](0023-open-questions.md) | Open questions carried out of the run | **Open / Undecided** | Updated in wave 3. `needs_onboarding` **closed** (→ 0031); EXIF on originals, editable alt text, HSTS `includeSubDomains`, legal copy and LP-T06 (still unmet, LCP 3061 ms on `/`) remain open, joined by the org-wide category name constraint, the `invitations` index debt and the `/settings` nav roles. |

## Wave 3 — csv-import-export, team-settings, billing, dashboard

Source: `.feature-loop-state-wave3.md` (rulings W1–W4). All dated 2026-08-12.

| # | Title | Status | Summary |
|---|---|---|---|
| [0024](0024-plan-usage-is-the-single-quota-authority.md) | `plan.Usage` is the single quota authority | Accepted | W1 — billing's `deleted_at` premise was false; the catalog total includes archived and the quota count does not, guarded by `quota == draft + active`. |
| [0025](0025-security-definer-is-the-cost-of-force-rls.md) | `SECURITY DEFINER` is the cost of `FORCE RLS` + `NOBYPASSRLS` | Accepted | W2/W4 — one consolidated record for all **seven**; six containment rules, a rejected mapping table and a rejected session-flag policy. |
| [0026](0026-stripe-is-truth-webhook-event-is-a-trigger.md) | Stripe is lifecycle truth; the event is a trigger, not a payload | Accepted | B1/B2/Z4 — re-fetch from Stripe collapses replay, out-of-order delivery and reconciliation into one idempotent write path. |
| [0027](0027-invitations-deleted-on-revoke-and-expiry.md) | Invitations are deleted, not moved to a terminal status | Accepted | T2/Y8 — forced by 0001's `UNIQUE (organization_id, email, status)`; the replacement partial index is debt, recorded in 0023. |
| [0028](0028-last-admin-guard-is-a-row-lock-on-the-admin-set.md) | The last-admin guard is a `FOR UPDATE` lock | Accepted | T3/Y3 — `ORDER BY id`, `EvalPlanQual` re-qualification, 409 to the loser; a count-then-act check loses both admins. |
| [0029](0029-csv-streaming-batching-and-xmax.md) | CSV streams, batches 500 rows, and uses `xmax = 0` | Accepted | V4/S2/S3 — ~10 MiB steady; `ANY($1::citext[])` blew the timeout at 50k and became an `unnest()` join. |
| [0030](0030-formula-injection-escape-paired-with-an-inverse-strip.md) | Formula escaping paired with an exact inverse strip | Accepted | V6 — `StripFormulaGuard(EscapeFormula(s)) == s`; escaping alone corrupts every round trip (EXP-T02). |
| [0031](0031-needs-onboarding-is-a-panel-not-a-gate.md) | `needs_onboarding` is a panel, not a gate | Accepted | D6/N1 — closes 0023 item 2 after three deferrals; zero extra round trips, no redirect, self-extinguishing. |
| [0032](0032-429-cooldown-keyed-on-status-not-error-code.md) | The 429 cooldown is keyed on status, not code | Accepted | C1/P1 — `JOB_LIMIT_REACHED` is also a 429; no `Retry-After` means no invented cooldown. Also carries the Radix button-naming generalisation (P2/P3, ADR 0022). |

## Documents these decisions have made stale

| Doc | What is stale | ADR |
|---|---|---|
| `docs/02-Data-Model-Schema-Design.md` §3.9 | Missing `refresh_tokens.family_id`, `replaced_by`, `users.token_epoch` | [0015](0015-additive-auth-token-columns.md) |
| `docs/03-API-Spec.md` §3 | Single `product_count`; should be direct + subtree rollup | [0006](0006-split-product-count-and-subtree-rollup.md) |
| `docs/03-API-Spec.md` §3 prose vs §1.1 | `details.field` object form; §1.1's array is normative | [0005](0005-api-error-envelope.md) |
| `docs/design/products-design.md` | 422 for unknown sort keys; VALIDATION_ERROR is 400 | [0005](0005-api-error-envelope.md) |
| `docs/design/landing-page-design.md` | ≤60 kB bundle budget, set below the framework floor | [0019](0019-provider-split-and-bundle-budget.md) |
| `docs/01-Technical-Design-Doc.md` §4.5 | Format-neutral variants; shipped variants are JPEG/PNG only | [0009](0009-imaging-over-libvips.md) |
| `docs/design/frontend-foundation-contract.md` §1 | Lists three non-RLS tables; `media_deletions` is a fourth | [0010](0010-media-schema-invariants.md) |
| `docs/design/media-design.md` §9.2 | Specifies an alt-text field with no endpoint behind it | [0023](0023-open-questions.md) |
| Any doc claiming products soft-delete via a `deleted_at` column | No migration defines one; the registered quota query is `status <> 'archived'` | [0024](0024-plan-usage-is-the-single-quota-authority.md) |
| `migrations/0001_foundation.sql` §9 comment | "There are exactly FOUR" definer functions; there are now seven | [0025](0025-security-definer-is-the-cost-of-force-rls.md) |
| `migrations/0001_foundation.sql` (invitations) | `UNIQUE (organization_id, email, status)` reads as a live-invite guard and is not one | [0027](0027-invitations-deleted-on-revoke-and-expiry.md) |
| `docs/design/billing-design.md` §9.7 | `BillingSummary` omits `has_stripe_customer` and `cancel_at_period_end`; the shipped contract §9 has both | [0026](0026-stripe-is-truth-webhook-event-is-a-trigger.md) |
| `docs/design/dashboard-design.md` §2.2 | `idx_activity_org`; the real index is `idx_activity_org_created` | [0024](0024-plan-usage-is-the-single-quota-authority.md) |
| `docs/design/frontend-foundation-contract.md` §12.1 | Places the `needs_onboarding` gate in `app/(app)/layout.tsx`; it ships as a dashboard panel | [0031](0031-needs-onboarding-is-a-panel-not-a-gate.md) |
| `docs/01-Technical-Design-Doc.md` §6, `docs/02-Data-Model-Schema-Design.md` §7 | Both specify golang-migrate; it is not a dependency and no runtime migrator exists | [0023](0023-open-questions.md) §11 |
