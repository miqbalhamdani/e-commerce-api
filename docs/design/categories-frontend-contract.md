# `categories` — Frontend Contract

**Status:** shipped. Route `app/(app)/categories/`, components `components/categories/`.
**Audience:** the products feature (step 3d), and anyone else who needs to pick categories.

This file is the interface to the one piece of the Category Manager that is
meant to be reused: **`CategoryTreeSelect`**. Everything else in
`components/categories/` is private to the Category Manager screen.

API semantics live in `docs/design/categories-contract.md`; shared UI
conventions live in `docs/design/frontend-foundation-contract.md`. Neither is
repeated here.

---

## 1. Shared types — `types/categories.ts`

Import from `@/types/categories`. **Do not redeclare them.**

```ts
Category, CategoryNode, CategoryFlatItem, CategoryDetail
CreateCategoryInput, UpdateCategoryInput
ReorderInput, ReorderResult, DeleteStrategy
HasChildrenDetails, HasProductsDetails, CategoryConflictDetails
CategoryStatus, CategoryFieldIssue

MAX_DEPTH = 2
canHaveChildren(c: Pick<Category,"depth">): boolean
```

They live in `types/` rather than the design doc's `lib/categories/types.ts`,
matching the foundation contract §9 and `types/media.ts`.

Two count fields, and they are not interchangeable:

| Field | Meaning | Use it for |
|---|---|---|
| `product_count` | products linked **directly** to this node | the delete guard, "contains N products" |
| `total_product_count` | **distinct** products across the subtree | the badge on a node |

---

## 2. `CategoryTreeSelect`

```ts
import { CategoryTreeSelect } from "@/components/categories/category-tree-select";
import type { CategoryTreeSelectProps } from "@/components/categories/category-tree-select";
```

A tree-shaped **multi-select**. It is a plain form control: no dialogs, no
mutations, no page chrome. It renders `role="tree"` + `aria-multiselectable`
with ARIA APG keyboard behaviour and a single roving tabstop.

### 2.1 Props

| Prop | Type | Default | Notes |
|---|---|---|---|
| `value` | `string[]` | — | **Controlled.** Presence of this prop makes the component controlled. |
| `defaultValue` | `string[]` | `[]` | Uncontrolled initial selection. Ignored when `value` is given. |
| `onChange` | `(ids: string[]) => void` | — | Fires with the **complete next array**, never a delta. |
| `nodes` | `CategoryNode[]` | *self-fetch* | Supply a tree to skip the request. Omit and it calls `GET /categories?view=tree` through the shared query cache. |
| `id` | `string` | — | Spread from `<Field>`. Lands on the `role="tree"` element. |
| `aria-describedby` | `string` | — | Spread from `<Field>`. |
| `aria-invalid` | `boolean` | — | Spread from `<Field>`. |
| `label` | `string` | `"Categories"` | Accessible name of the tree. |
| `name` | `string` | — | Emits one `<input type="hidden">` per selected id, for a native form post. |
| `disabled` | `boolean` | `false` | Disables every row and the filter box. |
| `max` | `number` | — | Once reached, **unselected** rows go `aria-disabled`; selected ones stay togglable. |
| `maxSelectableDepth` | `0 \| 1 \| 2` | `MAX_DEPTH` (2) | Deepest `depth` that may be **selected**. |
| `disabledIds` | `string[]` | — | Explicitly unselectable ids. |
| `includeArchived` | `boolean` | `false` | See §2.3. |
| `searchable` | `boolean` | `true` | Filter box above the tree. |
| `emptyMessage` | `string` | `"No categories yet."` | Shown when there is nothing to pick. |
| `className` | `string` | — | Applied to the wrapper. |

### 2.2 Controlled vs uncontrolled

- **Controlled** — pass `value` *and* `onChange`. The component renders exactly
  what `value` says and never mutates on its own; a click that the parent does
  not act on visibly does nothing. This is the mode a react-hook-form field uses.
- **Uncontrolled** — pass `defaultValue` (or nothing). It keeps its own state and
  still calls `onChange` on every change.

Switching a mounted instance between the two is not supported (standard React
rule). `onChange` always receives the full next array, so it can be handed
straight to a form setter.

### 2.3 Depth cap and archived nodes

- **Depth cap.** Nodes deeper than `maxSelectableDepth` are still **rendered** —
  hiding them would misrepresent the taxonomy — but carry `aria-disabled="true"`
  and ignore clicks and Space/Enter. The default of `MAX_DEPTH` means every node
  is selectable, which is what a product form wants: a product may be linked to a
  leaf. Pass `1` only if you need "could be a parent" semantics.
- **Archived nodes.** Hidden by default, so a form never offers a dead option.
  The exception is deliberate: an archived category that is **already in
  `value`/`defaultValue` stays visible** (badged "Archived"), so an existing
  product link is never silently dropped when the form is saved. Pass
  `includeArchived` to show them all.
- **Filtering** keeps the ancestors of a hit, so the tree stays connected.

### 2.4 Keyboard

`↑`/`↓` move, `→`/`←` expand/collapse or step out to the parent, `Home`/`End`
jump, `Space`/`Enter` toggle selection, letters type-ahead. Everything reachable
by mouse is reachable by keyboard; the chevron is a pointer convenience only.

### 2.5 Wiring it into the product form (step 3d)

Inside `<Field>`, controlled by react-hook-form:

```tsx
import { Controller } from "react-hook-form";
import { Field } from "@/components/ui/field";
import { CategoryTreeSelect } from "@/components/categories/category-tree-select";

<Field
  name="category_ids"
  label="Categories"
  hint="Pick every category this product belongs to."
  error={form.formState.errors.category_ids?.message}
>
  {(p) => (
    <Controller
      control={form.control}
      name="category_ids"
      render={({ field }) => (
        <CategoryTreeSelect
          id={p.id}
          label="Categories"
          aria-describedby={p["aria-describedby"]}
          aria-invalid={p["aria-invalid"]}
          value={field.value ?? []}
          onChange={field.onChange}
        />
      )}
    />
  )}
</Field>
```

Notes for step 3d:

- Omit `nodes` unless the product page already fetched the tree. The self-fetch
  uses the same query key as the Category Manager, so nothing is fetched twice.
- On edit, seed `value` with the product's existing `category_ids`. Archived
  links stay visible automatically (§2.3).
- The empty case is real: a new tenant may have no categories. `emptyMessage` is
  the place to point at `/categories`.
- Testing: the rows are `role="treeitem"` with `aria-selected`. Query them with
  `getByRole("treeitem", { name: /Apparel/ })`, not by test id.

---

## 3. What is NOT reusable

`category-manager`, `category-tree`, `category-toolbar`, `category-flat-table`,
`category-form-panel`, `delete-category-dialog` and `product-count-badge` are
private to the screen. `ParentSelect` (`components/categories/parent-select.tsx`)
is a **single**-select parent picker and is exported only because the form panel
needs it — if another feature wants it, promote it deliberately.

`lib/categories/tree-utils.ts` is pure and safe to import (`findNode`,
`allNodes`, `moveWithinSiblings`, `flattenVisible`, `slugPreview`, …).

---

## 4. Divergences from `categories-design.md` §8

1. **Types live in `types/categories.ts`**, not `lib/categories/types.ts` —
   foundation contract §9 wins, and `types/media.ts` set the precedent.
2. **`category-tree-node.tsx` was not split out.** The tree owns roving focus,
   so the row stayed in `category-tree.tsx` rather than threading focus state
   through a second component.
3. **No `category-picker-dialog.tsx`.** The reassign target is a `Select`
   inside the delete dialog. A dialog stacked on a dialog buys nothing at this
   list size and costs a second focus trap.
4. **`page.tsx` does not prefetch server-side.** The client query owns the
   fetch, giving one loading contract instead of two. Revisit if first paint
   ever matters here.
5. **Reordering is disabled while a filter is active.** `PUT /categories/reorder`
   requires the **complete** sibling list (`incomplete_sibling_set`), and a
   `?status`/`?search`-filtered tree cannot supply one. The toolbar says so.
6. **The image field is a URL input, not an uploader.** `image_url` is an
   absolute `https://` URL per contract §5; swapping in `components/media`'s
   uploader is a one-line change once that lands.
7. **`components/ui/textarea.tsx` was added** — the description field needed it
   and no textarea primitive existed. It mirrors `input.tsx` exactly.
