package media

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/hibiken/asynq"

	"github.com/escape/e-commerce-api/auth"
	"github.com/escape/e-commerce-api/internal/blob"
	"github.com/escape/e-commerce-api/web"
)

// Handler is the HTTP layer. It writes no SQL.
type Handler struct {
	store   *Store
	storage blob.Store
	intents *Intents
	client  *asynq.Client
	limiter *web.Limiter
	now     func() time.Time
}

// NewHandler builds the handler. client may be nil, in which case background
// work is skipped rather than failing the request: a missing thumbnail is a
// degraded picture, not a failed upload.
func NewHandler(store *Store, storage blob.Store, intents *Intents,
	client *asynq.Client, limiter *web.Limiter) *Handler {
	return &Handler{
		store: store, storage: storage, intents: intents,
		client: client, limiter: limiter, now: time.Now,
	}
}

// Mount registers the four routes.
//
// PUT /products/{id}/images/reorder lives in the products URL space but its
// handler is here: the resource being mutated is product_images, and the
// ten-image cap and the sort_order invariants are media's rules. Splitting them
// across two stores would create exactly the shared-mutable-state coupling the
// architecture rules forbid.
//
// Every route is manager+ and blocked while the organization is past its
// payment grace window.
func (h *Handler) Mount(r chi.Router) {
	r.Group(func(r chi.Router) {
		r.Use(web.ReadOnlyGuard)
		r.Use(web.RequireRole(web.RoleAdmin, web.RoleManager))

		r.Post("/media/uploads", h.Presign)
		r.Post("/media/images", h.Register)
		r.Delete("/media/images/{id}", h.Delete)
		r.Put("/products/{id}/images/reorder", h.Reorder)
	})
}

// ---------------------------------------------------------------------------
// POST /media/uploads
// ---------------------------------------------------------------------------

type presignBody struct {
	Filename    string `json:"filename"     validate:"required,max=255"`
	ContentType string `json:"content_type" validate:"required,max=64"`
	SizeBytes   int64  `json:"size_bytes"`
}

// Presign issues a single-key, single-use upload grant.
func (h *Handler) Presign(w http.ResponseWriter, r *http.Request) {
	ident := web.MustIdent(r.Context())

	if h.limiter != nil {
		ok, _, err := h.limiter.Allow(r.Context(),
			"rl:media:"+ident.OrgID.String()+":presign", PresignRateLimit, time.Minute)
		if err == nil && !ok {
			web.ErrorFrom(w, r, web.RateLimited(60))
			return
		}
	}

	var in presignBody
	if err := web.Decode(r, &in); err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	if in.SizeBytes <= 0 {
		web.ErrorFrom(w, r, web.Validation("size_bytes must be a positive integer.",
			web.FieldIssue{Field: "size_bytes", Issue: "too_small"}))
		return
	}
	// Advisory only: the content-length-range condition in the policy is the
	// control, and object storage enforces it at the edge.
	if in.SizeBytes > MaxImageBytes {
		web.ErrorFrom(w, r, errFileTooLarge(in.SizeBytes))
		return
	}
	if !IsAcceptedType(in.ContentType) {
		web.ErrorFrom(w, r, errUnsupportedType(in.ContentType))
		return
	}

	token, err := NewToken()
	if err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	key := PendingKey(ident.OrgID, token)

	// h.now() is the SERVER clock. UploadSpec.Now must never be reachable from
	// request input: a client-controlled signing time extends the grant window.
	post, err := h.storage.PresignUpload(r.Context(), blob.UploadSpec{
		Key:         key,
		ContentType: in.ContentType,
		MinBytes:    1,
		MaxBytes:    MaxImageBytes,
		Now:         h.now(),
	})
	if err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	if err := h.intents.Issue(r.Context(), key, Intent{
		OrgID:        ident.OrgID,
		UserID:       ident.UserID,
		ContentType:  in.ContentType,
		DeclaredSize: in.SizeBytes,
		IssuedAt:     h.now().UTC(),
	}); err != nil {
		web.ErrorFrom(w, r, err)
		return
	}

	web.JSON(w, http.StatusCreated, PresignOutput{
		UploadURL:  post.URL,
		Fields:     post.Fields,
		StorageKey: key,
		ExpiresAt:  post.ExpiresAt,
		MaxBytes:   MaxImageBytes,
	})
}

// ---------------------------------------------------------------------------
// POST /media/images
// ---------------------------------------------------------------------------

type registerBody struct {
	StorageKey string     `json:"storage_key" validate:"required,max=1024"`
	ProductID  *uuid.UUID `json:"product_id"`
	AltText    *string    `json:"alt_text"    validate:"omitempty,max=300"`
}

// Register verifies the uploaded bytes, promotes them, and creates the row.
//
// The sniff happens HERE — synchronously, before any row exists and before the
// object is reachable from the CDN — and not in the worker. Sniffing in the
// worker would mean returning 201 for a malicious file and leaving a row with a
// live url until the worker caught up. Verification must gate row creation.
func (h *Handler) Register(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	ident := web.MustIdent(ctx)

	var in registerBody
	if err := web.Decode(r, &in); err != nil {
		web.ErrorFrom(w, r, err)
		return
	}

	// 1. Structural check, independent of Redis: the key must be a pending key
	// under THIS org's prefix. A Redis flush must degrade to "uploads fail",
	// never to "any key is registerable".
	if !IsPendingKeyOf(in.StorageKey, ident.OrgID) {
		web.ErrorFrom(w, r, errUploadNotFound())
		return
	}

	// 2. Consume the single-use intent. Absent, expired, replayed and
	// never-issued are indistinguishable on purpose. The intent is keyed by org,
	// so another tenant's valid key finds nothing here.
	intent, err := h.intents.Consume(ctx, ident.OrgID, in.StorageKey)
	if err != nil {
		if errors.Is(err, ErrNoIntent) {
			web.ErrorFrom(w, r, errUploadNotFound())
			return
		}
		web.ErrorFrom(w, r, err)
		return
	}
	if intent.OrgID != ident.OrgID {
		web.ErrorFrom(w, r, errUploadNotFound())
		return
	}

	// 3. Re-verify size at the source; do not trust that the policy held.
	info, err := h.storage.Head(ctx, in.StorageKey)
	if err != nil {
		if errors.Is(err, blob.ErrNotFound) {
			web.ErrorFrom(w, r, errUploadNotFound())
			return
		}
		web.ErrorFrom(w, r, err)
		return
	}
	if info.Size > MaxImageBytes {
		h.discard(ctx, in.StorageKey)
		web.ErrorFrom(w, r, errFileTooLarge(info.Size))
		return
	}

	// 4. Sniff the actual bytes. This is MED-T02.
	head, err := h.storage.GetRange(ctx, in.StorageKey, 0, SniffHeadBytes-1)
	if err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	detected, ok := Sniff(head)
	if !ok {
		h.discard(ctx, in.StorageKey)
		web.ErrorFrom(w, r, errUnsupportedType(detected.MIME))
		return
	}
	// The sniffed type must equal the type declared at presign. A mismatch
	// means the client lied at one of the two steps.
	if detected.MIME != intent.ContentType {
		h.discard(ctx, in.StorageKey)
		web.ErrorFrom(w, r, errUnsupportedType(detected.MIME))
		return
	}

	// 5. Decompression-bomb guard, on the header only.
	if pw, ph, err := GuardDimensions(head); err != nil {
		h.discard(ctx, in.StorageKey)
		web.ErrorFrom(w, r, errImageTooLarge(pw, ph))
		return
	}

	// 6. Promote with a SERVER-SET content type, then drop the pending copy.
	token, err := NewToken()
	if err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	dst := ImageKey(ident.OrgID, token, detected.Ext)
	if err := h.storage.Copy(ctx, in.StorageKey, dst, blob.CopyOptions{ContentType: detected.MIME}); err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	h.discard(ctx, in.StorageKey)

	img, err := h.store.Register(ctx, RegisterRow{
		ProductID:  in.ProductID,
		StorageKey: dst,
		URL:        h.storage.PublicURL(dst),
		AltText:    trimAlt(in.AltText),
	})
	if err != nil {
		// The row lost; the promoted object would otherwise be orphaned.
		h.discard(ctx, dst)
		web.ErrorFrom(w, r, err)
		return
	}

	h.enqueueThumbnail(ctx, ident, img.ID)
	web.JSON(w, http.StatusCreated, img)
}

// discard removes an object we are not going to keep. Best effort by design:
// the bucket's pending lifecycle rule expires anything left behind after a day,
// so a failure here costs a day of storage, not correctness.
func (h *Handler) discard(ctx context.Context, key string) {
	if err := h.storage.Delete(ctx, key); err != nil {
		slog.WarnContext(ctx, "media: discard object", "key", key, "error", err)
	}
}

// enqueueThumbnail runs AFTER the transaction has committed. A task that starts
// before commit reads a row that does not exist yet.
func (h *Handler) enqueueThumbnail(ctx context.Context, ident web.Identity, imageID uuid.UUID) {
	if h.client == nil {
		return
	}
	task, err := NewThumbnailTask(ThumbnailPayload{
		TenantRef: auth.TenantRef{
			OrganizationID: ident.OrgID, UserID: ident.UserID, Role: ident.Role,
		},
		ImageID:   imageID,
		RequestID: web.RequestIDOf(ctx),
	})
	if err == nil {
		_, err = h.client.EnqueueContext(ctx, task)
	}
	if err != nil && !errors.Is(err, asynq.ErrTaskIDConflict) {
		// thumb_url simply stays null and the UI falls back to the original.
		slog.WarnContext(ctx, "media: enqueue thumbnail", "image_id", imageID, "error", err)
	}
}

func trimAlt(s *string) *string {
	if s == nil {
		return nil
	}
	if *s == "" {
		return nil
	}
	return s
}

// ---------------------------------------------------------------------------
// DELETE /media/images/{id}
// ---------------------------------------------------------------------------

// Delete removes the row, compacts the remaining slots, and hands the storage
// objects to the durable purge path.
func (h *Handler) Delete(w http.ResponseWriter, r *http.Request) {
	id, err := parseUUIDParam(r, "id")
	if err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	res, err := h.store.Delete(r.Context(), id)
	if err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	h.enqueuePurge(r.Context(), res.DeletionIDs)
	web.NoContent(w)
}

// enqueuePurge is best effort on purpose: the outbox rows are already durable,
// so the five-minute sweeper re-enqueues anything lost here.
func (h *Handler) enqueuePurge(ctx context.Context, ids []int64) {
	if h.client == nil || len(ids) == 0 {
		return
	}
	task, err := NewPurgeTask(ids)
	if err == nil {
		_, err = h.client.EnqueueContext(ctx, task)
	}
	if err != nil {
		slog.WarnContext(ctx, "media: enqueue purge", "error", err, "rows", len(ids))
	}
}

// ---------------------------------------------------------------------------
// PUT /products/{id}/images/reorder
// ---------------------------------------------------------------------------

type reorderBody struct {
	ImageIDs []uuid.UUID `json:"image_ids" validate:"required,min=1,max=10"`
}

// Reorder applies a complete permutation.
func (h *Handler) Reorder(w http.ResponseWriter, r *http.Request) {
	productID, err := parseUUIDParam(r, "id")
	if err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	var in reorderBody
	if err := web.Decode(r, &in); err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	images, err := h.store.Reorder(r.Context(), productID, in.ImageIDs)
	if err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	web.JSON(w, http.StatusOK, ReorderOutput{Images: images})
}

// parseUUIDParam mirrors the products contract: a malformed uuid is a client
// bug and answers 400, not 404. Answering 404 would hide it.
func parseUUIDParam(r *http.Request, name string) (uuid.UUID, error) {
	raw := chi.URLParam(r, name)
	id, err := uuid.Parse(raw)
	if err != nil {
		return uuid.Nil, web.Validation("The id in the path is not a valid uuid.",
			web.FieldIssue{Field: name, Issue: "invalid_uuid"})
	}
	return id, nil
}
