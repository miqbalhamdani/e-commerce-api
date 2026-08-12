# Media — frontend contract

**Status:** shipped in `e-commerce-web/`. Authoritative for anyone importing the
uploader. Backend semantics live in `media-contract.md`; this document is only
about the React surface.

There is no `/media` route and there never will be one. Media ships as **one
exported component that lives inside the product form**.

```ts
import { ProductImageUploader } from "@/components/media/product-image-uploader";
import type { ProductImage } from "@/types/media";
```

---

## 1. Props

```ts
type ProductImageUploaderProps = {
  /** The product these images belong to, or null while it does not exist yet. */
  productId: string | null;

  /** Controlled value: the product's images, in display order. */
  value: ProductImage[];

  /** Called with the COMPLETE next list on every add, reorder and delete. */
  onChange: (images: ProductImage[]) => void;

  /** Disables every mutation control, e.g. while the parent form submits. */
  disabled?: boolean;

  /** Renders the grid with no mutation controls at all. */
  readOnly?: boolean;

  /** Visible section heading. Default "Images". */
  label?: string;

  /** Id of a heading you already render; suppresses the component's own. */
  labelledBy?: string;

  /** Default 10 (the contract's cap). Only lower/raise it in tests. */
  maxImages?: number;

  /** Thumbnail-poll interval overrides. Tests only; production uses §6 of the API contract. */
  pollingOptions?: { fastMs?; slowMs?; backOffAfterMs?; stopAfterMs? };

  className?: string;
};
```

`ProductImage` is exported from `@/types/media` and is **byte-identical to the
`Product.images[]` element** in the products contract:

```ts
type ProductImage = {
  id: string;
  url: string;
  thumb_url: string | null;   // null = not ready yet, or permanently failed
  alt_text: string | null;
  sort_order: number;         // 0..9, dense
};
```

Also exported from `@/types/media`: `MediaImage`, `toProductImage()`,
`MAX_IMAGES_PER_PRODUCT`, `MAX_IMAGE_BYTES`, `ACCEPTED_IMAGE_TYPES`,
`ACCEPTED_IMAGE_ACCEPT`, `UploadItem`, `MediaErrorCode` and the per-code
`*Details` shapes.

---

## 2. Who owns what

| Concern | Owner |
|---|---|
| `image_ids` on `POST`/`PATCH /products` | **the product form** |
| The `value` array and its order | **the product form** (it holds the state) |
| Presign, upload, register, delete, reorder, thumbnail polling | the uploader |
| Client pre-validation (size, MIME, magic bytes) | the uploader |
| The 10-image cap, and the 409 when the server disagrees | the uploader |
| Alt text | the uploader, at register time only — see §5 |
| Role gating (`viewer` sees no controls) | the uploader (`useCan`) |

### `image_ids` before the product exists

`POST /media/images` accepts `product_id: null`, so images can be registered
before the product is. That is exactly what the uploader does when `productId`
is `null`:

- each file is registered **detached** and appended to `value`;
- reordering is **local only** (there is no product to reorder against);
- deleting still calls `DELETE /media/images/{id}` — the row is real.

The product form therefore submits:

```ts
image_ids: images.map((i) => i.id)   // in `value` order
```

The server assigns `sort_order` from that order at attach time. Nothing else is
needed; do not send `sort_order` yourself.

Once the product exists, pass its id and the uploader switches to
`PUT /products/{id}/images/reorder` for order changes.

---

## 3. Wiring it into the product form

Create mode and edit mode are the same call:

```tsx
const [images, setImages] = useState<ProductImage[]>(product?.images ?? []);

<ProductImageUploader
  productId={product?.id ?? null}
  value={images}
  onChange={setImages}
  disabled={form.formState.isSubmitting}
/>
```

Notes for the products feature:

- **Do not** wrap it in `<Field>`. It is not a single control; it renders its own
  `<section>` with an `<h3>`. Pass `labelledBy` if your layout already provides a
  heading for the block.
- **Do not** re-pad it. It emits `space-y-3` and nothing outer.
- Keeping the images in react-hook-form state is fine
  (`watch("images")` + `setValue("images", next, { shouldDirty: true })`);
  the component only needs `value`/`onChange`.
- Uploads are **not** transactional with the form. An image registered and then
  abandoned (the user leaves without saving) becomes a detached row; the API's
  lifecycle rules cover it. Do not try to "roll back" images on cancel.
- The uploader never toasts a validation failure of its own — per-file errors are
  inline with a Retry where retrying can help.

---

## 4. Behaviour worth knowing

- **Pre-validation** runs before any network call: size ≤ 5 MB, declared type in
  {jpeg, png, webp}, and the first 12 bytes matched against the real signatures.
  An HTML file named `.jpg` never leaves the browser. This is UX, not security.
- **Three concurrent uploads**; the rest queue. Each has a progress bar
  (`role="progressbar"` with a live `aria-valuenow`) and a cancel that aborts the
  XHR.
- **Rejection after a successful upload** is a first-class state: the content
  sniff happens at register time, so a file can upload to 100 % and *then* be
  refused. The queue item stays on screen with the reason in a `role="alert"`,
  plus Retry when retrying could help (`UPLOAD_NOT_FOUND`, 5xx, network) and no
  Retry when it cannot (`UNSUPPORTED_MEDIA_TYPE`, `FILE_TOO_LARGE`,
  `IMAGE_TOO_LARGE`, `IMAGE_LIMIT_REACHED`).
- **`thumb_url: null` is never an error.** The tile shows a skeleton while a poll
  is still expected, and falls back to `url` (always renderable, `loading="lazy"`)
  once polling stops at 30 s — or immediately when there is no product to poll.
  Polling uses the key `["media","thumbnails",productId]`, deliberately *not* the
  products cache key, so it cannot clobber the form's own query.
- **The 11th image is prevented, not just handled.** At 10 the dropzone is
  disabled and says why; a multi-file drop takes only what fits and reports the
  rest. The server's 409 `IMAGE_LIMIT_REACHED` is still surfaced verbatim.
- **Reorder is optimistic** and rolls the whole list back on any error. While the
  PUT is in flight the grid is `aria-busy` and moves are ignored — but the
  controls stay focusable (`aria-disabled`, not `disabled`), because a `disabled`
  element that holds focus drops it.
- **Delete is confirmed** (`useConfirm`), optimistic, and rolls back on failure.
  Focus moves to the "Add images" button, so it is never lost with the tile.
- **Keyboard reorder** works without any pointer: `Alt+←/→` (and `Alt+↑/↓`)
  anywhere in a tile, plus *Move left* / *Move right* in the tile menu. Focus
  follows the tile to its new position. Every move is announced in a polite live
  region.

---

## 5. Divergences from `media-design.md` §9

1. **No `image-alt-text-field.tsx`.** The shipped API has four endpoints and none
   of them updates an image, so alt text cannot be edited after registration. It
   is set once at register time, defaulted to the filename without its extension.
   *If editable alt text is wanted, the backend needs a `PATCH /media/images/{id}`.*
2. **No `@dnd-kit`.** Drag-and-drop uses native HTML5 drag events, so the feature
   adds zero dependencies. The accessibility requirement is met by the keyboard
   path, which is independent of the pointer sensor and is the tested one — jsdom
   cannot exercise drag at all either way.
3. **The upload sequence is not a `useApiMutation`.** One file is two API calls
   with a cross-origin XHR between them, each needing its own progress, cancel
   and inline error; `useApiMutation` models a single request. Presign 429s still
   use the foundation's `useCooldown` (the queue pauses and resumes), and reorder
   and delete — genuinely single requests — do go through `useApiMutation`.
4. **Thumbnail polling merges conservatively**: it refreshes `url`/`thumb_url`
   for ids already in `value` and ignores additions and removals, so a poll can
   never resurrect a just-deleted tile or drop a just-registered one.

## 6. One foundation fix landed with this feature

`components/ui/progress.tsx` never forwarded `value` to the Radix root, so every
progress bar reported `aria-valuenow: undefined` / `data-state="indeterminate"`
while visibly filling up. `value` is now passed through. The uploader was the
first consumer of that primitive, and it is a WCAG 4.1.2 fix, not a preference.

---

## 7. Files

```
types/media.ts                                 contract types + constants
lib/media/constants.ts                         concurrency, poll schedule, formatBytes
lib/media/validate.ts                          pre-validation + magic-byte sniff
lib/media/upload.ts                            presign / XHR / register + error mapping
hooks/media/use-image-upload.ts                the queue state machine
hooks/media/use-thumbnail-poll.ts              the thumb_url poll
components/media/product-image-uploader.tsx    the exported component
components/media/image-dropzone.tsx
components/media/image-grid.tsx
components/media/image-tile.tsx
components/media/upload-queue-item.tsx
tests/media/validate.test.ts
tests/media/product-image-uploader.test.tsx
tests/media/xhr-stub.ts                        transport stub, see below
```

**Testing note.** MSW's XHR interceptor hangs forever when the request body is a
`FormData` containing a jsdom `File`, so step 2 of the sequence is stubbed by
`tests/media/xhr-stub.ts`. The stub asserts the thing that is easy to get wrong
and impossible to see otherwise: every signed field is appended **before** the
file, the file is last under the name `file`, `withCredentials` is false and no
headers are set. Steps 1 and 3 stay on MSW against the real envelope shapes. A
real multipart upload and real drag-and-drop remain Playwright work (frontend
foundation contract §12.5).
