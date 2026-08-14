package media

import (
	"bytes"
	"context"
	"errors"
	"image"
	"log/slog"
	"strings"

	"github.com/google/uuid"

	"github.com/escape/e-commerce-api/internal/blob"
	"github.com/escape/e-commerce-api/web"
)

// ---------------------------------------------------------------------------
// The generic verify-and-promote seam.
//
// POST /media/images is product-specific: it writes a product_images row,
// enforces MAX_IMAGES_PER_PRODUCT and schedules a thumbnail job. None of that
// applies to an organization logo. But the valuable half of that endpoint is
// not the row — it is the verification sequence: consume the single-use upload
// intent, re-read the object size at the source, sniff the magic bytes and
// require them to match what was declared at presign, apply the
// decompression-bomb guard, copy into the CDN-served prefix with a SERVER-SET
// Content-Type, and delete the unverified copy.
//
// Promote is exactly that sequence with the product knowledge removed. It is
// the one export the team-settings feature needs so that the logo upload
// reuses this code instead of re-implementing byte sniffing in another
// package. media learns nothing about organizations in return: the caller
// names its own served-prefix segment and its own limits.
// ---------------------------------------------------------------------------

// PromoteOptions are the caller's limits for one promotion.
type PromoteOptions struct {
	// Prefix is the served-prefix segment, e.g. "logos". The promoted object
	// lands at orgs/{org}/{Prefix}/{token}/orig.{ext}.
	Prefix string
	// MaxBytes caps the stored object. Must be <= MaxImageBytes, which the
	// presign policy already pins at the edge.
	MaxBytes int64
	// Accept is the closed set of content types, sniffed not declared. Anything
	// outside AcceptedTypes is refused regardless of what is listed here.
	Accept []string
	// MaxPixels caps width*height. Zero means the global MaxPixels guard only.
	MaxPixels int
	// MaxDimension caps either edge. Zero means the global MaxDimension guard.
	MaxDimension int
}

// Promoted is the outcome of a successful promotion.
type Promoted struct {
	StorageKey  string
	URL         string
	ContentType string
	Width       int
	Height      int
	Bytes       int64
}

// Promote verifies the bytes behind a pending upload key and copies them into
// the CDN-served prefix. It writes no database row and knows nothing about the
// caller's resource.
//
// Failures return the same ready-made *web.APIError values POST /media/images
// returns, so a caller renders them with web.ErrorFrom and the frontend sees
// one media error vocabulary rather than two.
//
// orgID must come from the verified identity, never from request input: it is
// what pins the key to the caller's own pending prefix.
func (h *Handler) Promote(ctx context.Context, orgID uuid.UUID, key string, opt PromoteOptions) (Promoted, error) {
	if opt.MaxBytes <= 0 || opt.MaxBytes > MaxImageBytes {
		opt.MaxBytes = MaxImageBytes
	}
	if len(opt.Accept) == 0 {
		opt.Accept = AcceptedTypes
	}
	if opt.Prefix == "" {
		return Promoted{}, web.Internal(errors.New("media: Promote needs a prefix"))
	}

	// 1. Structural check, independent of Redis: the key must be a pending key
	// under THIS org's prefix.
	if !IsPendingKeyOf(key, orgID) {
		return Promoted{}, errUploadNotFound()
	}

	// 2. Consume the single-use intent. Absent, expired, replayed and
	// never-issued are indistinguishable on purpose.
	intent, err := h.intents.Consume(ctx, orgID, key)
	if err != nil {
		if errors.Is(err, ErrNoIntent) {
			return Promoted{}, errUploadNotFound()
		}
		return Promoted{}, err
	}
	if intent.OrgID != orgID {
		return Promoted{}, errUploadNotFound()
	}

	// 3. Re-verify size at the source.
	info, err := h.storage.Head(ctx, key)
	if err != nil {
		if errors.Is(err, blob.ErrNotFound) {
			return Promoted{}, errUploadNotFound()
		}
		return Promoted{}, err
	}
	if info.Size > opt.MaxBytes {
		h.discard(ctx, key)
		return Promoted{}, errPromoteTooLarge(info.Size, opt.MaxBytes)
	}

	// 4. Sniff the actual bytes, and require them to match the declaration.
	head, err := h.storage.GetRange(ctx, key, 0, SniffHeadBytes-1)
	if err != nil {
		return Promoted{}, err
	}
	detected, ok := Sniff(head)
	if !ok || !accepts(opt.Accept, detected.MIME) {
		h.discard(ctx, key)
		return Promoted{}, errPromoteUnsupported(detected.MIME, opt.Accept)
	}
	if detected.MIME != intent.ContentType {
		h.discard(ctx, key)
		return Promoted{}, errPromoteUnsupported(detected.MIME, opt.Accept)
	}

	// 5. Decompression-bomb guard, on the header only — first the global one,
	// then the caller's tighter budget.
	pw, ph, err := GuardDimensions(head)
	if err != nil {
		h.discard(ctx, key)
		return Promoted{}, errImageTooLarge(pw, ph)
	}
	if w, hgt, ok := decodeSize(head); ok {
		pw, ph = w, hgt
		if err := guardCallerDimensions(w, hgt, opt); err != nil {
			h.discard(ctx, key)
			return Promoted{}, err
		}
	}

	// 6. Promote with a SERVER-SET content type, then drop the pending copy.
	token, err := NewToken()
	if err != nil {
		return Promoted{}, err
	}
	dst := "orgs/" + orgID.String() + "/" + opt.Prefix + "/" + token + "/orig." + detected.Ext
	if err := h.storage.Copy(ctx, key, dst, blob.CopyOptions{ContentType: detected.MIME}); err != nil {
		return Promoted{}, err
	}
	h.discard(ctx, key)

	return Promoted{
		StorageKey:  dst,
		URL:         h.storage.PublicURL(dst),
		ContentType: detected.MIME,
		Width:       pw,
		Height:      ph,
		Bytes:       info.Size,
	}, nil
}

// DiscardURL best-effort deletes the object behind a public URL this Handler
// produced. Callers use it to drop a replaced asset AFTER their own transaction
// has committed; a failure costs storage, never correctness, so it is logged
// and swallowed. A URL that is not one of ours is ignored rather than turned
// into an arbitrary-delete primitive.
func (h *Handler) DiscardURL(ctx context.Context, url string) {
	if url == "" {
		return
	}
	base := h.storage.PublicURL("")
	if !strings.HasPrefix(url, base) {
		return
	}
	key := strings.TrimPrefix(url, base)
	if !strings.HasPrefix(key, "orgs/") || strings.Contains(key, "..") {
		return
	}
	if err := h.storage.DeletePrefix(ctx, DirOf(key)); err != nil {
		slog.WarnContext(ctx, "media: discard url", "url", url, "error", err)
	}
}

func accepts(list []string, mime string) bool {
	for _, t := range list {
		if t == mime {
			return true
		}
	}
	return false
}

func decodeSize(head []byte) (int, int, bool) {
	cfg, _, err := image.DecodeConfig(bytes.NewReader(head))
	if err != nil {
		return 0, 0, false
	}
	return cfg.Width, cfg.Height, true
}

func guardCallerDimensions(w, h int, opt PromoteOptions) error {
	if opt.MaxDimension > 0 && (w > opt.MaxDimension || h > opt.MaxDimension) {
		return errImageTooLarge(w, h)
	}
	if opt.MaxPixels > 0 && w*h > opt.MaxPixels {
		return errImageTooLarge(w, h)
	}
	return nil
}

func errPromoteTooLarge(size, max int64) *web.APIError {
	return &web.APIError{
		Status:  400,
		Code:    CodeFileTooLarge,
		Message: "That file is too large.",
		Details: map[string]any{"size_bytes": size, "max_bytes": max},
	}
}

func errPromoteUnsupported(detected string, accept []string) *web.APIError {
	return &web.APIError{
		Status:  400,
		Code:    CodeUnsupportedType,
		Message: "That file is not an accepted image type.",
		Details: map[string]any{"detected": detected, "accepted": accept},
	}
}
