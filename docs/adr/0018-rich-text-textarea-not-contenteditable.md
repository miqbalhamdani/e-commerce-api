# 0018 — Rich text is a `<textarea>` plus a toolbar, not a contentEditable editor

- **Status:** Accepted
- **Date:** 2026-08-11
- **Traceability:** finding **P2**; cross-feature contract **item 10** (write-time sanitization); test **PRD-T02**

## Context

The product form needs a rich description field. The obvious route is a
contentEditable editor — Tiptap or ProseMirror. Two problems surfaced during
phase 3d.

First, size: Tiptap/ProseMirror ships 100 KB+, on a codebase that had already
measured its bundle carefully (ADR 0019).

Second, testability: a contentEditable surface is not exercisable in jsdom, so
every test written against it would be asserting mocks rather than behaviour.

## Decision

Ship a labelled `<textarea>` plus a formatting toolbar that wraps the current
selection in allowlisted tags, with a **sanitized preview**. No contentEditable,
**no new dependency** (the products frontend added none at all).

The accessibility bar for this project is "keyboard-operable and labelled",
which a `<textarea>` with a real `<label for>` meets natively — as opposed to a
contentEditable div, which has to reconstruct that.

Security does not rest on the client either way. Per contract item 10,
`description` is **allowlist-sanitized on write** by the server, with CSP as a
render backstop. Item 10 notes that PRD-T02's literal "strip script tags"
wording describes a bypassable blacklist, so an allowlist was used instead.

## Consequences

- The editing experience is plainer than a WYSIWYG: users see tags in the
  textarea and formatted output in the preview.
- Tests assert real DOM behaviour rather than an editor's mocked API.
- The bundle stays free of a six-figure-byte editor.
- If a true WYSIWYG is ever required, it is a dependency decision plus a move of
  the relevant tests to Playwright, and this ADR should be superseded.
