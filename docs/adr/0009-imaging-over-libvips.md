# 0009 — Use pure-Go `imaging` rather than libvips; variants are JPEG/PNG, not WebP

- **Status:** Accepted
- **Date:** 2026-08-11
- **Traceability:** cross-feature contract **item 19**; `e-commerce-api/go.mod:10` (`github.com/disintegration/imaging v1.6.2`); `docs/01-Technical-Design-Doc.md` §1.2, §4.5

## Context

Thumbnail generation (TDD §4.5 — 200px and 800px variants) runs in the asynq
worker. libvips is faster and produces WebP, but binding to it requires cgo,
which forfeits the static binary and ~20MB image that TDD §1.2 commits to.

The work in question is background work: nothing in the request path blocks on
it.

## Decision

Use **`github.com/disintegration/imaging`**, a pure-Go library. No cgo, so the
static binary and small image survive.

The accepted cost: variants are emitted as **JPEG/PNG, not WebP**, even though
WebP *uploads* are accepted and decoded.

## Consequences

- Resize throughput is lower than libvips would give. Acceptable — it is
  asynchronous and nobody waits on it.
- Variants are larger on the wire than WebP equivalents. This is a real, ongoing
  bandwidth cost, not a one-off.
- Deployment stays simple: one static binary, no system image libraries to
  install or keep patched in the runtime image.
- Both variants are re-encoded, which strips EXIF from them as a side effect.
  The **original** keeps its EXIF, which is an open question — see ADR 0023.
- Revisiting this means accepting cgo, so it is a stack-level decision, not a
  library swap.

## Divergences from shipped docs

- `docs/01-Technical-Design-Doc.md` §4.5 describes the 200px/800px variants in
  format-neutral terms. Item 19 records this as a minor divergence: the shipped
  variants are specifically JPEG/PNG and cannot be WebP under this decision.
