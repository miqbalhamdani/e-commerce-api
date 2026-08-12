# 0022 — Every Radix control that renders a `<button role="…">` carries an explicit `aria-label`

- **Status:** Accepted
- **Date:** 2026-08-11 (generalised 2026-08-12 from `Select` to every Radix button-role primitive)
- **Traceability:** finding **C1** (marked "propagate to every feature using Select"); related test gotchas **F6**, **C7**

## Context

A Radix `SelectTrigger` renders as `<button role="combobox">`. A `<label for>`
**cannot** name a button — the HTML label/control association does not apply — so
a visually labelled Select is nameless to assistive technology.

**This is not a `Select` quirk; it is the shape of every Radix primitive whose
control is a `<button>` carrying an ARIA role.** csv-import-export hit exactly
the same defect on Radix `Checkbox`, which renders `<button role="checkbox">`:
`<Label htmlFor>` next to it does not name it, axe fails `button-name`, and the
unit test is green. Assume the same for `Switch`, `RadioGroupItem` and
`ToggleGroupItem` until proven otherwise.

The trap is that this passes tests. React Testing Library's
`getByRole(name: …)` resolves the visible label anyway, so a component can be
green in the unit suite and fail axe.

Categories hit this on all three of its Selects: the status filter, the parent
picker and the reassign target.

## Decision

Every Radix control in this codebase that renders a `<button role="…">` —
`Select` triggers and `Checkbox` today — carries an **explicit `aria-label`** (or
`aria-labelledby` pointing at the visible `<Label>`'s `id`). Caught by the axe
gate in phase 3c and **fixed, not suppressed**.

The broader convention this establishes: the axe assertion is the accessibility
gate, not `getByRole`. Later features ran axe on their own screens — products on
the list, form (component and whole screen), detail, 402 modal and bulk dialog;
categories with six axe assertions.

## Consequences

- Any new Select **or Checkbox** needs the attribute; the visible `<label>` alone
  is not sufficient and the unit test will not catch its absence.
- Axe must stay in the frontend test gate, or this class of defect becomes
  invisible again.
- Same family of foundation-level a11y work as M1, where
  `components/ui/progress.tsx` never forwarded `value` to the Radix root, leaving
  every progress bar `aria-valuenow: undefined` while visibly filling
  (WCAG 4.1.2) — found by media, fixed in one line.
- Related test-infrastructure gotcha (F6): mocking `@/lib/toast`'s `notify`
  export does **not** intercept `toastApiError`, which closes over the
  module-local binding. Tests must mock `sonner`.
