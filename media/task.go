package media

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"image/png"
	"log/slog"
	"time"

	"github.com/disintegration/imaging"
	"github.com/google/uuid"
	"github.com/hibiken/asynq"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/escape/e-commerce-api/auth"
	"github.com/escape/e-commerce-api/internal/blob"
)

// Task types. The convention — "<feature>:<verb>", lowercase, colon-separated,
// declared as an exported const in the owning feature's package so the worker
// main never hard-codes a string — is fixed here because media is the first
// feature to enqueue. Later features copy it: import:process, export:generate.
const (
	TaskTypeThumbnail = "media:thumbnail"
	TaskTypePurge     = "media:purge"
	TaskTypeSweep     = "media:sweep"
)

// ThumbnailPayload carries IDs only — never file bytes, never presigned URLs,
// never secrets. Redis is not a secure store and payloads are visible in the
// asynqmon UI.
//
// The embedded auth.TenantRef is the worker's ONLY source of tenant context: a
// task has no HTTP request and therefore no tenant middleware. The handler's
// first act is auth.RunAsTenant, so RLS applies in the worker exactly as it
// does in the API and a forged org_id simply finds nothing.
type ThumbnailPayload struct {
	auth.TenantRef
	ImageID   uuid.UUID `json:"image_id"`
	RequestID string    `json:"request_id,omitempty"`
}

// PurgePayload is a bounded batch of outbox row ids. No tenant ref: the outbox
// is deliberately not tenant-scoped and the keys are opaque.
type PurgePayload struct {
	DeletionIDs []int64 `json:"deletion_ids"`
}

// MaxPurgeBatch bounds one purge task.
const MaxPurgeBatch = 100

// NewThumbnailTask builds the task with its options.
//
// The deterministic TaskID collapses a retried enqueue or a double-submit into
// one task. Handlers must be idempotent regardless — asynq guarantees
// at-least-once, not exactly-once.
func NewThumbnailTask(p ThumbnailPayload) (*asynq.Task, error) {
	raw, err := json.Marshal(p)
	if err != nil {
		return nil, err
	}
	return asynq.NewTask(TaskTypeThumbnail, raw,
		asynq.Queue("default"),
		asynq.TaskID(TaskTypeThumbnail+":"+p.ImageID.String()),
		asynq.MaxRetry(5),
		asynq.Timeout(60*time.Second),
		asynq.Retention(24*time.Hour),
	), nil
}

// NewPurgeTask builds a purge for a batch of outbox rows.
func NewPurgeTask(ids []int64) (*asynq.Task, error) {
	if len(ids) > MaxPurgeBatch {
		ids = ids[:MaxPurgeBatch]
	}
	raw, err := json.Marshal(PurgePayload{DeletionIDs: ids})
	if err != nil {
		return nil, err
	}
	return asynq.NewTask(TaskTypePurge, raw,
		asynq.Queue("low"),
		asynq.MaxRetry(10),
		asynq.Timeout(30*time.Second),
		asynq.Retention(24*time.Hour),
	), nil
}

// Deps is what the worker side needs. Features expose RegisterTasks so
// cmd/worker/main.go holds one line per feature and no task logic.
type Deps struct {
	Pool    *pgxpool.Pool
	Store   *Store
	Storage blob.Store
	Client  *asynq.Client
	// Concurrency caps simultaneous decodes. imaging decodes to image.NRGBA at
	// 4 bytes/pixel, so a 24 MP JPEG costs ~96 MB RSS. Four at a time bounds
	// worst-case image memory at roughly 400 MB, inside the 512 MB worker
	// target. Zero means four.
	Concurrency int
}

// Worker holds the task handlers.
type Worker struct {
	deps Deps
	sem  chan struct{}
}

// RegisterTasks wires media's handlers into the shared mux.
func RegisterTasks(mux *asynq.ServeMux, d Deps) *Worker {
	if d.Concurrency <= 0 {
		d.Concurrency = 4
	}
	w := &Worker{deps: d, sem: make(chan struct{}, d.Concurrency)}
	mux.HandleFunc(TaskTypeThumbnail, w.HandleThumbnail)
	mux.HandleFunc(TaskTypePurge, w.HandlePurge)
	mux.HandleFunc(TaskTypeSweep, w.HandleSweep)
	return w
}

// HandleThumbnail generates the 200px and 800px variants and records the thumb
// URL.
//
// Failure surfacing: if this fails permanently, thumb_url stays NULL. That is
// not a broken state — url (the original) is always present and renderable, so
// the UI falls back to it, CSS-sized. A thumb_status column would put a value
// in the schema whose only consumer is a spinner. Operators see the failure
// through the asynq archive and the global error handler, which is where a
// background-job failure belongs. Later features should NOT copy this: the
// transferable rule is "surface failure where the user can act on it, nowhere
// else", and an import's failures are user-facing.
func (w *Worker) HandleThumbnail(ctx context.Context, t *asynq.Task) error {
	var p ThumbnailPayload
	if err := json.Unmarshal(t.Payload(), &p); err != nil {
		return fmt.Errorf("media: bad thumbnail payload: %w: %w", err, asynq.SkipRetry)
	}
	if p.OrganizationID == uuid.Nil || p.ImageID == uuid.Nil {
		return fmt.Errorf("media: thumbnail payload missing ids: %w", asynq.SkipRetry)
	}

	select {
	case w.sem <- struct{}{}:
		defer func() { <-w.sem }()
	case <-ctx.Done():
		return ctx.Err()
	}

	target, err := auth.RunAsTenant(ctx, w.deps.Pool, p.TenantRef,
		func(ctx context.Context, tx pgx.Tx) (ThumbTarget, error) {
			return LoadForThumbnail(ctx, tx, p.ImageID)
		})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			// The product was deleted mid-flight. Retrying will never help.
			return fmt.Errorf("media: image %s is gone: %w", p.ImageID, asynq.SkipRetry)
		}
		return err
	}

	original, err := blob.ReadAll(ctx, w.deps.Storage, target.StorageKey, MaxImageBytes)
	if err != nil {
		if errors.Is(err, blob.ErrNotFound) {
			return fmt.Errorf("media: object %s is gone: %w", target.StorageKey, asynq.SkipRetry)
		}
		return err
	}

	// Bomb guard before decode, not after: image.DecodeConfig reads the header
	// only, so a 3 KB PNG declaring 60000x60000 is rejected before anything
	// allocates 14 GB.
	if _, _, err := GuardDimensions(original); err != nil {
		return fmt.Errorf("media: %w: %w", err, asynq.SkipRetry)
	}

	variants, err := RenderVariants(original)
	if err != nil {
		return fmt.Errorf("media: decode %s: %w: %w", target.StorageKey, err, asynq.SkipRetry)
	}

	thumbKey := VariantKey(target.StorageKey, ThumbSize, variants.Ext)
	displayKey := VariantKey(target.StorageKey, DisplaySize, variants.Ext)

	if err := w.deps.Storage.Put(ctx, thumbKey, bytes.NewReader(variants.Thumb),
		blob.PutOptions{ContentType: variants.MIME}); err != nil {
		return err
	}
	if err := w.deps.Storage.Put(ctx, displayKey, bytes.NewReader(variants.Display),
		blob.PutOptions{ContentType: variants.MIME}); err != nil {
		return err
	}

	thumbURL := w.deps.Storage.PublicURL(thumbKey)
	_, err = auth.RunAsTenant(ctx, w.deps.Pool, p.TenantRef,
		func(ctx context.Context, tx pgx.Tx) (struct{}, error) {
			return struct{}{}, SetThumbURL(ctx, tx, p.ImageID, thumbURL)
		})
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("media: image %s vanished before update: %w", p.ImageID, asynq.SkipRetry)
	}
	return err
}

// Variants is the output of one render pass.
type Variants struct {
	Thumb   []byte
	Display []byte
	Ext     string
	MIME    string
}

// RenderVariants decodes once and resizes twice, longest edge, aspect
// preserved.
//
// Encoding: JPEG q82 when the source is fully opaque, PNG when it carries an
// alpha channel, so PNG and WebP transparency survives. WebP is accepted and
// decoded but never emitted — there is no pure-Go WebP encoder worth the
// dependency risk today, and taking one would cost the cgo-free build that
// justified pure Go in the first place. If WebP output later proves worth it,
// the swap is contained in this function plus the variant-key rule.
func RenderVariants(original []byte) (Variants, error) {
	src, _, err := image.Decode(bytes.NewReader(original))
	if err != nil {
		return Variants{}, err
	}
	b := src.Bounds()
	if b.Dx() > MaxDimension || b.Dy() > MaxDimension ||
		int64(b.Dx())*int64(b.Dy()) > MaxPixels {
		return Variants{}, ErrImageDimensions
	}

	opaque := true
	if o, ok := src.(interface{ Opaque() bool }); ok {
		opaque = o.Opaque()
	}

	out := Variants{Ext: "png", MIME: "image/png"}
	if opaque {
		out.Ext, out.MIME = "jpg", "image/jpeg"
	}

	encode := func(img image.Image) ([]byte, error) {
		var buf bytes.Buffer
		if opaque {
			if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 82}); err != nil {
				return nil, err
			}
		} else if err := png.Encode(&buf, img); err != nil {
			return nil, err
		}
		return buf.Bytes(), nil
	}

	if out.Thumb, err = encode(fitLongestEdge(src, ThumbSize)); err != nil {
		return Variants{}, err
	}
	if out.Display, err = encode(fitLongestEdge(src, DisplaySize)); err != nil {
		return Variants{}, err
	}
	return out, nil
}

// fitLongestEdge scales so the longest edge is at most size, never upscaling.
func fitLongestEdge(src image.Image, size int) image.Image {
	b := src.Bounds()
	if b.Dx() <= size && b.Dy() <= size {
		return src
	}
	return imaging.Fit(src, size, size, imaging.Lanczos)
}

// HandlePurge deletes the storage objects an outbox row stands for.
//
// It deletes everything under the original key's directory, so the orig and
// both variants go without SQL ever having to reproduce the variant extension
// rule. Object deletion is idempotent — removing a missing key succeeds — so a
// replay is safe, and the outbox row is dropped only after the delete returned
// success.
func (w *Worker) HandlePurge(ctx context.Context, t *asynq.Task) error {
	var p PurgePayload
	if err := json.Unmarshal(t.Payload(), &p); err != nil {
		return fmt.Errorf("media: bad purge payload: %w: %w", err, asynq.SkipRetry)
	}
	if len(p.DeletionIDs) == 0 {
		return nil
	}

	rows, err := w.deps.Store.LoadDeletions(ctx, p.DeletionIDs)
	if err != nil {
		return err
	}

	var done []int64
	var firstErr error
	for _, d := range rows {
		if err := w.deps.Storage.DeletePrefix(ctx, DirOf(d.StorageKey)); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			if ferr := w.deps.Store.FailDeletion(ctx, d.ID, err.Error()); ferr != nil {
				slog.ErrorContext(ctx, "media: record purge failure", "error", ferr, "deletion_id", d.ID)
			}
			continue
		}
		done = append(done, d.ID)
	}
	if len(done) > 0 {
		if err := w.deps.Store.ClearDeletions(ctx, done); err != nil {
			return err
		}
	}
	return firstErr
}

// HandleSweep re-enqueues outbox rows whose purge never happened. This is the
// backstop that makes the delete path lossless: it does not matter whether the
// enqueue failed, the API crashed between commit and enqueue, or storage was
// down for an hour.
func (w *Worker) HandleSweep(ctx context.Context, _ *asynq.Task) error {
	ids, err := w.deps.Store.DueDeletions(ctx, "5 minutes", MaxPurgeBatch)
	if err != nil {
		return err
	}
	if len(ids) == 0 {
		return nil
	}
	task, err := NewPurgeTask(ids)
	if err != nil {
		return err
	}
	if _, err := w.deps.Client.EnqueueContext(ctx, task); err != nil {
		return err
	}
	slog.InfoContext(ctx, "media: swept pending deletions", "rows", len(ids))
	return nil
}
