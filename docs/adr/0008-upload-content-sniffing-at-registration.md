# 0008 — Sniff uploaded bytes at registration, behind a `pending/` prefix and a single-use Redis intent

- **Status:** Accepted
- **Date:** 2026-08-11
- **Traceability:** cross-feature contract **item 18**; ruling **R10** (first bullet); `e-commerce-api/media/handler.go:117, 171–218`, `media/intent.go`; test **MED-T02**

## Context

Uploads are presigned and go **straight from the browser to S3** — the bytes
never transit the API. MED-T02 nevertheless requires that a file with a faked
extension is rejected. Something has to inspect the bytes after they land but
before they are servable, and nothing may be reachable by a CDN until it has
been inspected.

## Decision

Presigned uploads land in a **non-CDN-reachable `pending/` prefix**. Validation
happens in `POST /media/images` (the registration call), **not in the worker**:
the handler does a `HEAD` plus a **ranged read of 64 KiB**, magic-byte checks the
content against the type declared at presign time, then `CopyObject`-promotes the
object with a server-set `Content-Type`. Unverified bytes are never servable.

**64 KiB, not 512 bytes** (R10). A JPEG's SOF marker sits past the EXIF
thumbnail, so a 512-byte read would have left the decompression-bomb guard
vacuous for JPEG while appearing to work. One ranged request serves both the
magic-byte check and the dimension guard.

Each presign issues a **single-use Redis upload intent** bound to the issuing
org (`media/intent.go`): `SETNX` on issue, `GETDEL` on consume, so a replay
cannot re-register the same key. Absent, expired, replayed and never-issued are
deliberately indistinguishable in the response. The handler additionally
re-checks `intent.OrgID` against the caller and the sniffed MIME against
`intent.ContentType`.

## Consequences

- MED-T02 passes despite the upload bypassing the API entirely.
- Registration is not free: it costs a HEAD, a 64 KiB ranged GET and a
  `CopyObject` per image. This is the price of never serving unverified bytes.
- Redis is a hard dependency of the upload path, not a cache. No intent means no
  registration.
- The org-scoped intent also replaces the dropped `UNIQUE (storage_key)`
  constraint — see ADR 0010.
- EXIF handling on the promoted original is **not** settled by this ADR; see
  ADR 0023.
