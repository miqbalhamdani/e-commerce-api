# Media — API contract

Wave 2, migration `0004_product_images.sql`. This file is the **complete**
description of the product-image API. Phase 3 builds the uploader from this
document alone and must not read `e-commerce-api/media/*.go`.

Read alongside:

- `auth-tenancy-contract.md` — the error envelope, cookies, CSRF, RBAC, the
  `ReadOnlyGuard`, rate limits. Everything in §8 (wave-2 obligations) is
  honoured here.
- `products-contract.md` — `Product.images[]` is the only way to *read* images.
  Media has no list endpoint.

Base path: `/v1`. Every route is authenticated and **manager+**.

---

## 1. The image object

One shape, returned by `POST /v1/media/images` and by
`PUT /v1/products/{id}/images/reorder`.

```json
{
  "id": "5b21c0de-1111-2222-3333-444444444444",
  "product_id": "9f1d2e3a-4b5c-6d7e-8f90-a1b2c3d4e5f6",
  "url": "https://cdn.example.com/orgs/0f9c…/img/Xq7f…/orig.jpg",
  "thumb_url": null,
  "alt_text": "Front view",
  "sort_order": 3,
  "created_at": "2026-08-11T10:04:12Z"
}
```

| Field | Type | Notes |
|---|---|---|
| `id` | uuid | server-assigned |
| `product_id` | uuid \| **null** | `null` while the image is uploaded but not yet attached to a product |
| `url` | string | the original, always present, always renderable |
| `thumb_url` | string \| **null** | 200 px variant. `null` means *not ready yet* — or *permanently failed*. See §6 |
| `alt_text` | string \| null | ≤ 300 chars. `null` when absent, never `""` |
| `sort_order` | integer | **0..9**. Dense from 0 within a product: there are no gaps |
| `created_at` | string | UTC ISO-8601, always `…Z` |

**`Product.images[]` (products contract §1) carries the same rows** minus
`product_id` and `created_at`, ordered by `sort_order` ascending. That embedded
array is the read path; there is no `GET /v1/media/images`.

### Constants

```
MAX_IMAGES_PER_PRODUCT = 10
MAX_IMAGE_BYTES        = 5 * 1024 * 1024   (5 MiB)
ACCEPTED_IMAGE_TYPES   = image/jpeg, image/png, image/webp
MAX_ALT_TEXT           = 300 characters
```

SVG, GIF, AVIF, HEIC, PDF and everything else are refused — at presign time if
declared, and at register time regardless of what was declared (§4).

---

## 2. Endpoints

| Method | Path | Role | Success |
|---|---|---|---|
| POST | `/v1/media/uploads` | manager+ | **201** presign grant |
| POST | `/v1/media/images` | manager+ | **201** image |
| DELETE | `/v1/media/images/{id}` | manager+ | **204** no body |
| PUT | `/v1/products/{id}/images/reorder` | manager+ | 200 `{images}` |

`viewer` gets **403** on all four. An organization past its payment grace window
gets 403 `{"issue": "org_read_only"}` on all four.

A malformed uuid in `{id}` is **400** `[{field:"id", issue:"invalid_uuid"}]`,
not 404 — it is a client bug and answering 404 would hide it.

Every cross-tenant id is **404**, byte-identical to an id that does not exist.

---

## 3. The upload sequence — follow it exactly

```
  browser                      API                      object storage
     │                          │                              │
     │ 1. POST /media/uploads   │                              │
     │─────────────────────────►│  issues a one-key,           │
     │◄─────────────────────────│  5-minute, single-use grant  │
     │   {upload_url, fields,   │                              │
     │    storage_key}          │                              │
     │                                                         │
     │ 2. POST multipart directly to upload_url                │
     │────────────────────────────────────────────────────────►│
     │◄──────────────────────────────────────────────── 204 ───│
     │                          │                              │
     │ 3. POST /media/images    │  HEAD + ranged read,         │
     │─────────────────────────►│  content sniff, promote      │
     │◄─────────────────────────│                              │
     │   201 {…, thumb_url:null}│                              │
     │                          │                              │
     │ 4. poll GET /products/{id} until thumb_url is non-null  │
```

**Step 2 is the part that is easy to get wrong.**

1. Build a `FormData`.
2. Append **every** entry of `fields`, in any order, **first**.
3. Append the file **last**, under the field name `file`. Object storage ignores
   anything after the file part, so a field appended after it is silently
   dropped and the upload is rejected as unsigned.
4. `POST` it to `upload_url` with **`xhr.withCredentials = false`** and no
   `Authorization` header. App cookies must never be sent to the bucket origin.
5. Do **not** set `Content-Type` on the request yourself — the browser must set
   the multipart boundary. The `Content-Type` *field* inside the form is
   separate and comes from `fields`.
6. Use `XMLHttpRequest`, not `fetch`: only XHR exposes `upload.onprogress`, and
   `xhr.abort()` is what powers cancel.

A successful upload answers **204 with an empty body**. Any 4xx is an XML error
document, not JSON — do not try to parse it as an API error envelope.

**The grant expires in 5 minutes and the key can be registered exactly once.**
If step 3 fails for any reason other than a transient network error, start again
from step 1; re-posting the same `storage_key` returns `UPLOAD_NOT_FOUND`.

Bytes that are uploaded but never registered are deleted by a bucket lifecycle
rule after one day. Nothing is served from the upload prefix at any point — the
CDN cannot reach it — so an unregistered file is never publicly readable.

---

## 4. `POST /v1/media/uploads` → 201

```json
{ "filename": "tee-front.jpg", "content_type": "image/jpeg", "size_bytes": 812345 }
```

| Field | Required | Rules |
|---|---|---|
| `filename` | **yes** | 1..255 chars. Used only for logging and as a suggested `alt_text`; **it never appears in the storage key** |
| `content_type` | **yes** | exactly one of `image/jpeg`, `image/png`, `image/webp`. Case-sensitive, no parameters (`image/jpeg; charset=…` is rejected) |
| `size_bytes` | **yes** | integer > 0 and ≤ 5242880 |

Response:

```json
{
  "upload_url": "https://bucket.s3.eu-west-1.amazonaws.com",
  "fields": {
    "key": "orgs/0f9c…/pending/Xq7fabcDEF0123456789",
    "Content-Type": "image/jpeg",
    "acl": "private",
    "x-amz-server-side-encryption": "AES256",
    "x-amz-algorithm": "AWS4-HMAC-SHA256",
    "x-amz-credential": "…",
    "x-amz-date": "20260811T100000Z",
    "policy": "eyJ…",
    "x-amz-signature": "…"
  },
  "storage_key": "orgs/0f9c…/pending/Xq7fabcDEF0123456789",
  "expires_at": "2026-08-11T10:05:00Z",
  "max_bytes": 5242880
}
```

`fields` is an opaque `Record<string, string>`. **Do not enumerate, reorder,
filter or rewrite it** — the exact set is signed, and the key set differs
between environments (local development has no `x-amz-server-side-encryption`).

| Status | `code` | When |
|---|---|---|
| 400 | `VALIDATION_ERROR` | missing/blank `filename` or `content_type`, `size_bytes` ≤ 0, unknown field |
| 400 | `FILE_TOO_LARGE` | `size_bytes` > 5242880 |
| 400 | `UNSUPPORTED_MEDIA_TYPE` | `content_type` outside the accepted set |
| 403 | `FORBIDDEN` | viewer, or organization read-only |
| 429 | `RATE_LIMITED` | more than **60 presigns per minute per organization**, on top of the global 100/min/user |

`size_bytes` is advisory. The signed policy pins a `content-length-range` of
`[1, 5242880]`, so storage rejects an oversize body **at the edge** whatever the
client declared. Validate client-side too, so the user gets an instant error.

---

## 5. `POST /v1/media/images` → 201

```json
{ "storage_key": "orgs/0f9c…/pending/Xq7f…", "product_id": "…uuid…", "alt_text": "Front view" }
```

| Field | Required | Rules |
|---|---|---|
| `storage_key` | **yes** | exactly the `storage_key` from step 1 |
| `product_id` | no | omit or `null` to register a **detached** image, then attach it with `POST`/`PATCH /v1/products` `image_ids` |
| `alt_text` | no | ≤ 300 chars; `""` is stored as `null` |

Returns the image object (§1) with **`thumb_url: null`**.

### What the server does before it answers

This is worth knowing because it explains the error codes:

1. Verifies the key is a pending key belonging to **your** organization.
2. Consumes the single-use upload intent.
3. Re-reads the object's size.
4. **Sniffs the actual bytes** and requires them to be a real JPEG, PNG or WebP
   *and* to match the type declared at presign. The declared type and the file
   extension are both ignored as evidence.
5. Checks the declared pixel dimensions against a decompression-bomb guard.
6. Copies the object into the CDN-served prefix with a **server-set**
   `Content-Type`, and deletes the unverified copy.

A file that fails any of these leaves **no row** and the uploaded bytes are
deleted. Nothing unverified is ever servable.

| Status | `code` | `details` | When |
|---|---|---|---|
| 400 | `VALIDATION_ERROR` | `[{field, issue}]` | missing `storage_key`, `alt_text` > 300, malformed uuid, unknown field |
| 400 | `UPLOAD_NOT_FOUND` | `[{field:"storage_key", issue:"invalid_or_expired"}]` | never issued, expired, already registered, another org's key, or the object is missing |
| 400 | `UNSUPPORTED_MEDIA_TYPE` | `{detected, accepted}` | the bytes are not a JPEG/PNG/WebP, **or** they disagree with the declared type |
| 400 | `FILE_TOO_LARGE` | `{size_bytes, max_bytes}` | the stored object is over 5 MiB |
| 400 | `IMAGE_TOO_LARGE` | `{width, height, max_width, max_height, max_pixels}` | over 12000 px on an edge or over 50 MP |
| 404 | `NOT_FOUND` | `null` | `product_id` is not visible in your organization (absent **or** another tenant) |
| 409 | `IMAGE_LIMIT_REACHED` | `{limit: 10}` | the product already holds ten images |
| 403 / 429 | | | as §4 |

`UPLOAD_NOT_FOUND` deliberately does not distinguish expired from replayed from
never-issued. Treat it as "start over from `POST /media/uploads`".

---

## 6. `thumb_url: null` — the transient state

`thumb_url` is generated by a background job. It is `null`:

- for a few seconds after `201`, while the job runs, **and**
- forever, if the job failed permanently.

**These are not distinguishable, on purpose, and the UI must not need to
distinguish them.** `url` is always present and always renderable, so the
fallback is a correct picture, just a heavier one.

Recommended client behaviour:

1. Render the tile immediately from the `201` response with a skeleton in place
   of the thumbnail.
2. Re-fetch `GET /v1/products/{id}` every **2 s** while any image has
   `thumb_url === null`.
3. After 10 s, back off to every **5 s**.
4. **Stop at 30 s.** Then render `url` directly with `loading="lazy"` and CSS
   sizing.
5. Never show an error for a missing thumbnail. There is no user action that
   would fix it.

There is no status field, no webhook and no polling endpoint of its own; the
product resource is the only place the state appears.

---

## 7. `DELETE /v1/media/images/{id}` → 204

No body. Removes the row immediately and the stored objects shortly afterwards.

- The remaining images of that product are **compacted**, so `sort_order` stays
  dense from 0. Re-fetch the product rather than adjusting local indices.
- Deleting an image that a duplicated product still references does **not**
  remove the underlying file — only the last reference does.
- Storage cleanup is asynchronous and typically sub-second. It is durable: it
  survives a crash between the delete and the cleanup.

| Status | `code` | When |
|---|---|---|
| 204 | — | deleted |
| 400 | `VALIDATION_ERROR` | `[{field:"id", issue:"invalid_uuid"}]` |
| 404 | `NOT_FOUND` | absent, or another organization's image |
| 403 / 429 | | as §4 |

Deleting a **product** deletes its images too; you do not need to delete them
first.

---

## 8. `PUT /v1/products/{id}/images/reorder` → 200

```json
{ "image_ids": ["…uuid-c…", "…uuid-a…", "…uuid-b…"] }
```

The list is the **complete** ordered set of that product's images, each exactly
once. A permutation is atomic by definition; a partial list would make the
result depend on unspecified tie-breaks, so it is refused.

```json
{ "images": [ /* image objects in the new order, sort_order 0..n-1 */ ] }
```

| Status | `code` | `details` | When |
|---|---|---|---|
| 200 | — | | reordered |
| 400 | `VALIDATION_ERROR` | `[{field, issue}]` | malformed uuid in the path, `image_ids` absent, empty, or longer than 10 |
| 404 | `NOT_FOUND` | `null` | the product is not visible in your organization |
| 422 | `INVALID_IMAGE_SET` | `{field:"image_ids", expected_count: 3}` | the list is not exactly the current set: missing, extra, duplicated, or an id belonging to another product |
| 403 / 429 | | | as §4 |

Optimistic UI is safe: apply the new order locally, send the request, and roll
back to the previous order on any error. Disable (do not hide) the grid while a
reorder is in flight so an order cannot be double-submitted.

**Accessibility is not optional here.** Drag-and-drop must never be the only
path — every tile needs a keyboard-reachable *Move left* / *Move right* that
issues the same call, and reorder announcements belong in an `aria-live`
region.

---

## 9. Error envelope

Identical to every other feature:

```json
{ "error": { "code": "…", "message": "…", "details": … } }
```

- `details` is an **array** of `{field, issue}` for `VALIDATION_ERROR` and
  `UPLOAD_NOT_FOUND`. Read `details[0].field`.
- `details` is an **object** for `UNSUPPORTED_MEDIA_TYPE`, `FILE_TOO_LARGE`,
  `IMAGE_TOO_LARGE`, `IMAGE_LIMIT_REACHED` and `INVALID_IMAGE_SET`.
- `VALIDATION_ERROR` is **HTTP 400**, never 422. The only 422 in this feature is
  `INVALID_IMAGE_SET`, which is a semantic rejection of a well-formed request.
- A 500 body never contains the underlying error.

---

## 10. Security notes the client must respect

- **CDN URLs are unauthenticated but unguessable** (128-bit random path
  segment). Product images are semi-public by nature. Do not build anything that
  assumes a `url` is access-controlled, and do not put a `url` in a place where
  leaking it matters.
- Storage keys are server-generated. The user's filename never enters one.
- Client-side validation (size, and reading the first 12 bytes for the JPEG /
  PNG / WebP magic numbers) is **UX, not security** — it saves a pointless round
  trip and gives an instant, specific message. The server sniff is the control,
  and it will reject anything the client missed.
- Never send app cookies, the CSRF header, or an `Authorization` header to
  `upload_url`.

---

## 11. TypeScript

Paste-ready.

```ts
// ---------------------------------------------------------------------------
// Constants
// ---------------------------------------------------------------------------

export const MAX_IMAGES_PER_PRODUCT = 10;
export const MAX_IMAGE_BYTES = 5 * 1024 * 1024;
export const MAX_ALT_TEXT_LENGTH = 300;

export const ACCEPTED_IMAGE_TYPES = ['image/jpeg', 'image/png', 'image/webp'] as const;
export type AcceptedImageType = (typeof ACCEPTED_IMAGE_TYPES)[number];

// ---------------------------------------------------------------------------
// Core
// ---------------------------------------------------------------------------

/** Returned by POST /v1/media/images and the reorder endpoint. */
export interface MediaImage {
  id: string;
  product_id: string | null;
  url: string;
  /** null => the thumbnail is still being generated, or permanently failed. */
  thumb_url: string | null;
  alt_text: string | null;
  /** 0..9, dense within a product. */
  sort_order: number;
  created_at: string; // RFC3339, always Z
}

/** The shape embedded in Product.images[] — see the products contract §1. */
export interface ProductImage {
  id: string;
  url: string;
  thumb_url: string | null;
  alt_text: string | null;
  sort_order: number;
}

// ---------------------------------------------------------------------------
// POST /v1/media/uploads
// ---------------------------------------------------------------------------

export interface PresignRequest {
  filename: string;              // 1..255, never enters the storage key
  content_type: AcceptedImageType;
  size_bytes: number;            // > 0, <= MAX_IMAGE_BYTES
}

export interface PresignResponse {
  upload_url: string;
  /** Opaque and signed. Append ALL of these before the file part. */
  fields: Record<string, string>;
  storage_key: string;
  expires_at: string;            // RFC3339, ~5 minutes out
  max_bytes: number;
}

// ---------------------------------------------------------------------------
// POST /v1/media/images
// ---------------------------------------------------------------------------

export interface RegisterImageRequest {
  storage_key: string;
  product_id?: string | null;    // omit for an unattached image
  alt_text?: string | null;      // <= 300 chars
}

export type RegisterImageResponse = MediaImage;

// ---------------------------------------------------------------------------
// PUT /v1/products/{id}/images/reorder
// ---------------------------------------------------------------------------

/** The COMPLETE ordered set, each id exactly once. */
export interface ReorderImagesRequest {
  image_ids: string[];
}

export interface ReorderImagesResponse {
  images: MediaImage[];
}

// ---------------------------------------------------------------------------
// Errors
// ---------------------------------------------------------------------------

export type MediaErrorCode =
  | 'VALIDATION_ERROR'          // 400
  | 'UPLOAD_NOT_FOUND'          // 400
  | 'UNSUPPORTED_MEDIA_TYPE'    // 400
  | 'FILE_TOO_LARGE'            // 400
  | 'IMAGE_TOO_LARGE'           // 400
  | 'UNAUTHENTICATED'           // 401
  | 'FORBIDDEN'                 // 403
  | 'NOT_FOUND'                 // 404
  | 'IMAGE_LIMIT_REACHED'       // 409
  | 'INVALID_IMAGE_SET'         // 422
  | 'RATE_LIMITED'              // 429
  | 'INTERNAL';                 // 500

export interface FieldIssue {
  field: string;
  issue: string;                // 'required' | 'too_long' | 'invalid_uuid' | 'invalid_or_expired' | …
}

export interface UnsupportedMediaTypeDetails {
  detected: string;             // what the bytes actually are
  accepted: AcceptedImageType[];
}

export interface FileTooLargeDetails {
  size_bytes: number;
  max_bytes: number;
}

export interface ImageTooLargeDetails {
  width: number;
  height: number;
  max_width: number;
  max_height: number;
  max_pixels: number;
}

export interface ImageLimitDetails {
  limit: number;                // always 10
}

export interface InvalidImageSetDetails {
  field: 'image_ids';
  expected_count: number;       // how many the product actually has
}

export interface ApiErrorEnvelope<D = unknown> {
  error: {
    code: MediaErrorCode;
    message: string;
    details?: D;
  };
}

export type MediaApiError =
  | ApiErrorEnvelope<FieldIssue[]>                  // VALIDATION_ERROR, UPLOAD_NOT_FOUND
  | ApiErrorEnvelope<UnsupportedMediaTypeDetails>
  | ApiErrorEnvelope<FileTooLargeDetails>
  | ApiErrorEnvelope<ImageTooLargeDetails>
  | ApiErrorEnvelope<ImageLimitDetails>
  | ApiErrorEnvelope<InvalidImageSetDetails>
  | ApiErrorEnvelope<undefined>;                    // 401, 403, 404

// ---------------------------------------------------------------------------
// Client-side upload state (not a server type)
// ---------------------------------------------------------------------------

export type UploadStatus =
  | 'validating' | 'presigning' | 'uploading' | 'registering' | 'done' | 'error';

export interface UploadItem {
  localId: string;
  file: File;
  previewUrl: string;           // URL.createObjectURL — revoke on unmount
  status: UploadStatus;
  progress: number;             // 0..100
  error?: { code: MediaErrorCode; message: string };
  abort?: () => void;
}

// ---------------------------------------------------------------------------
// The upload sequence, in code
// ---------------------------------------------------------------------------

export async function uploadImage(
  api: { post<T>(path: string, body: unknown): Promise<T> },
  file: File,
  productId: string | null,
  onProgress?: (pct: number) => void,
): Promise<MediaImage> {
  const grant = await api.post<PresignResponse>('/v1/media/uploads', {
    filename: file.name,
    content_type: file.type as AcceptedImageType,
    size_bytes: file.size,
  });

  const form = new FormData();
  // Every signed field FIRST…
  for (const [k, v] of Object.entries(grant.fields)) form.append(k, v);
  // …and the file LAST. Anything after it is ignored by object storage.
  form.append('file', file);

  await new Promise<void>((resolve, reject) => {
    const xhr = new XMLHttpRequest();
    xhr.open('POST', grant.upload_url);
    xhr.withCredentials = false;              // never send app cookies to the bucket
    xhr.upload.onprogress = (e) =>
      e.lengthComputable && onProgress?.(Math.round((e.loaded / e.total) * 100));
    xhr.onload = () => (xhr.status < 400 ? resolve() : reject(new Error(`upload ${xhr.status}`)));
    xhr.onerror = () => reject(new Error('upload failed'));
    xhr.send(form);
  });

  return api.post<MediaImage>('/v1/media/images', {
    storage_key: grant.storage_key,
    product_id: productId,
    alt_text: file.name.replace(/\.[^.]+$/, ''),
  });
}
```

---

## 12. Divergences from the media design document

Flagged for the orchestrator.

1. **`product_id` is nullable and optional on register.** The design made it
   required. The products contract §13 requires a nullable `product_id` — an
   uploaded-but-not-yet-attached image — because `POST`/`PATCH /v1/products`
   attach by `image_ids` and `PATCH` detaches by setting `product_id = NULL`.
   Registering without a product is therefore supported; the ten-image cap is
   applied at attach time as well as at register time.
2. **No `UNIQUE (storage_key)`.** The design's DDL had one. Products contract
   §13 requires `POST /v1/products/{id}/duplicate` to copy image *references* —
   two rows pointing at the same stored object — which that constraint would
   make impossible. Single-use registration is enforced by the Redis upload
   intent and the org-prefix check instead, and the GC trigger now only enqueues
   a storage deletion when the row being deleted was the **last** reference to
   that key.
3. **`VALIDATION_ERROR` is 400, not the 422 the design's tables show.** Same
   resolution as the products contract §14.1: the foundation's `web.Validation`
   produces 400 and a per-feature 422 would give the frontend two codes for one
   class of failure. `INVALID_IMAGE_SET` stays 422.
4. **One outbox row per image, holding the original key; the purge deletes the
   whole directory.** The design wrote three rows and derived the variant keys
   with a SQL regexp against `/200.webp`. Variants are emitted as `.jpg` or
   `.png` depending on whether the source has an alpha channel (design §6.4), so
   that regexp was already wrong for every real variant. Deleting by prefix
   needs no extension rule in SQL at all.
5. **A second trigger, `media_assign_slot`, was added.** The design has exactly
   one trigger (GC capture). But the products feature attaches images with
   `UPDATE product_images SET product_id = …` and neither knows nor should know
   about `sort_order`, so two detached images (both in slot 0) attached to the
   same product would collide with `uq_images_product_sort`. The trigger
   allocates the lowest free slot on insert and on attach, and raises
   `unique_violation` when all ten are taken. It deliberately does **not** fire
   on a reorder, which sets `sort_order` alone.
6. **`GET`-side sniffing reads 64 KiB, not 512 bytes.** 512 bytes is enough for
   every signature we accept, but a JPEG's SOF marker — which carries the
   dimensions the bomb guard needs — routinely sits past a multi-kilobyte EXIF
   thumbnail. Reading a single 64 KiB range serves both checks in one request
   and still never pulls a 5 MB object into API memory.
7. **`media_deletions` reads use `db.WithTx`.** The foundation contract §1
   reserves `WithTx` for `users`, `refresh_tokens` and `one_time_tokens`.
   `media_deletions` is a fourth non-RLS table by design (the purge worker has
   no tenant to assume), so it is the one place in media that uses it.
8. **EXIF is stripped from the variants but kept on the original.** The design
   flagged this as an open product decision (§7.5). Thumbnails and the 800 px
   variant are re-encoded from a decoded bitmap and therefore carry no EXIF, so
   the GPS-in-a-product-photo case survives only in `url`, not `thumb_url`.
   Still open.
