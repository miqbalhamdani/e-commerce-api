# 0006 — Categories expose two counts: `product_count` and `total_product_count`

- **Status:** Accepted
- **Date:** 2026-08-11
- **Traceability:** cross-feature contract **item 1** (from the categories design); `e-commerce-api/category/types.go:69`, `category/tree.go:15`; tests CAT-T07 (`category/tree_test.go:69`), `category/store_test.go:728`

## Context

`docs/03-API-Spec.md` §3 shows categories carrying a single `product_count`. Its
own worked example is self-contradicting: parent values exceed the sum of their
children, which is only possible if the parent number is a subtree rollup — but
the field is also used as if it were a direct count.

The two readings drive different behaviour. The delete guard and the "this
category contains N products" reassignment modal need the **direct** count; the
tree display wants the rollup so a collapsed parent is not shown as empty.

## Decision

Ship **both** fields on every category node:

- `product_count` — products linked directly to this node.
- `total_product_count` — `COUNT(DISTINCT product_id)` across the node's whole
  subtree, so a product linked to two descendants counts once
  (`category/tree.go:15`, asserted by CAT-T07).

Products' phase 2 was made responsible for exposing both in the shared types,
since it owns the `product_categories` join table.

## Consequences

- The destructive path (delete + reassign) is driven by the direct count, so a
  category with only descendants' products is not falsely reported as holding
  them.
- `total_product_count` is a `DISTINCT` rollup, not a sum — it is not derivable
  by adding children, and any client that tries will be wrong.
- Two counts must stay consistent under a `?status` filter; filtered skeleton
  nodes keep their full data flagged `filtered:true` rather than being blanked
  (ruling R6).

## Divergences from shipped docs

- `docs/03-API-Spec.md` §3's single `product_count` is **stale**. Item 1 records
  this explicitly as a divergence.
