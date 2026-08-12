# 0021 — Category reorder is disabled while a filter is active, and says so

- **Status:** Accepted
- **Date:** 2026-08-11
- **Traceability:** finding **C2**; ruling **R6**; `incomplete_sibling_set` in `e-commerce-api/category/types.go`, `e-commerce-api/tests/categories_test.go`, `e-commerce-web/types/categories.ts`

## Context

`PUT /categories/reorder` requires the **complete** sibling list for the level
being reordered — it rejects a partial list with `incomplete_sibling_set`. This
is deliberate: a partial list makes the resulting order ambiguous.

The categories tree UI also supports `?status` and `?search` filters. A filtered
tree by definition cannot supply the complete sibling set, so drag-reorder under
an active filter can only fail.

This was not in the categories design; the API contract forced it during
phase 3c.

## Decision

**Disable reorder whenever a `?status` or `?search` filter is active**, and have
the toolbar explain why inline, rather than letting the user drag and then
receive a server error.

The related server-side choice (R6): `?status`-filtered skeleton nodes keep their
full data flagged `filtered:true` rather than being blanked, so the tree stays
renderable under a filter even though it is not reorderable.

## Consequences

- Reordering requires clearing filters first. This is a genuine workflow cost on
  a large tree, accepted in exchange for never silently corrupting sort order.
- The `incomplete_sibling_set` discriminator still exists server-side as the
  backstop; the UI restriction is a courtesy, not the enforcement.
- Any future partial-reorder feature must change the API contract first, not the
  UI.
- Residual test noise (C7): React `act()` warnings on `fireEvent.keyDown` reorder
  tests, because the optimistic update settles outside `act`. Cosmetic —
  assertions use `waitFor`.
