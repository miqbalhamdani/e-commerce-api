// Package media owns product image uploads, thumbnails and ordering.
//
// The upload never transits the API: the browser POSTs directly to object
// storage with a tightly scoped presigned policy, into a prefix the CDN cannot
// reach. POST /media/images then verifies the bytes server-side (magic-byte
// sniff plus a decode-config bomb guard) and only then promotes the object into
// the CDN-served prefix and creates the row. Unverified bytes are never
// servable.
//
// Two layers, per the foundation contract: handler.go speaks HTTP and never
// writes SQL; store.go writes SQL and never touches an http.ResponseWriter.
package media

import (
	"time"

	"github.com/google/uuid"

	"github.com/escape/e-commerce-api/web"
)

// Limits shared by the API, the worker and the presign policy.
const (
	// MaxImagesPerProduct is a database invariant, not just a store rule:
	// sort_order is CHECKed to 0..9 and UNIQUE per product.
	MaxImagesPerProduct = 10

	// MaxImageBytes is pinned into the presigned POST policy as a
	// content-length-range, so object storage rejects an oversize body at the
	// edge and it never lands in our bucket.
	MaxImageBytes int64 = 5 << 20 // 5 MiB

	MaxAltTextLen = 300

	// Decompression-bomb guard. A 3 KB PNG can declare 60000x60000.
	MaxDimension = 12000
	MaxPixels    = 50_000_000

	// ThumbWidth/DisplayWidth are longest-edge targets for the two variants.
	ThumbSize   = 200
	DisplaySize = 800

	// PresignRateLimit is per organization per minute, on top of the global
	// per-user limiter. Presigning is cheap for us and expensive for the bucket.
	PresignRateLimit = 60
)

// AcceptedTypes is the closed set of content types a client may declare at
// presign time and the closed set the server will accept after sniffing.
// SVG is never allowed at any step: it is an XSS vector and no Content-Type
// discipline makes user-supplied SVG safe to serve from a domain we care about.
var AcceptedTypes = []string{"image/jpeg", "image/png", "image/webp"}

// Error codes beyond the shared foundation set.
const (
	CodeUploadNotFound  web.ErrorCode = "UPLOAD_NOT_FOUND"
	CodeUnsupportedType web.ErrorCode = "UNSUPPORTED_MEDIA_TYPE"
	CodeFileTooLarge    web.ErrorCode = "FILE_TOO_LARGE"
	CodeImageTooLarge   web.ErrorCode = "IMAGE_TOO_LARGE"
	CodeImageLimit      web.ErrorCode = "IMAGE_LIMIT_REACHED"
	CodeInvalidImageSet web.ErrorCode = "INVALID_IMAGE_SET"
)

// Image is the wire shape of a product image. It is also the shape the products
// feature embeds in ProductDetail.images[], minus product_id.
type Image struct {
	ID        uuid.UUID  `json:"id"`
	ProductID *uuid.UUID `json:"product_id"`
	URL       string     `json:"url"`
	ThumbURL  *string    `json:"thumb_url"`
	AltText   *string    `json:"alt_text"`
	SortOrder int        `json:"sort_order"`
	CreatedAt time.Time  `json:"created_at"`
}

// PresignInput is the POST /media/uploads body.
type PresignInput struct {
	Filename    string `json:"filename"`
	ContentType string `json:"content_type"`
	SizeBytes   int64  `json:"size_bytes"`
}

// PresignOutput is the POST /media/uploads response. Fields must be posted to
// upload_url verbatim as multipart form fields, with the file part LAST.
type PresignOutput struct {
	UploadURL  string            `json:"upload_url"`
	Fields     map[string]string `json:"fields"`
	StorageKey string            `json:"storage_key"`
	ExpiresAt  time.Time         `json:"expires_at"`
	MaxBytes   int64             `json:"max_bytes"`
}

// RegisterInput is the POST /media/images body.
type RegisterInput struct {
	StorageKey string     `json:"storage_key"`
	ProductID  *uuid.UUID `json:"product_id"`
	AltText    *string    `json:"alt_text"`
}

// ReorderInput is the PUT /products/{id}/images/reorder body. The list is the
// COMPLETE ordered set: a permutation is atomic by definition, and accepting a
// subset would make the result depend on unspecified tie-breaks.
type ReorderInput struct {
	ImageIDs []uuid.UUID `json:"image_ids"`
}

// ReorderOutput is the PUT /products/{id}/images/reorder response.
type ReorderOutput struct {
	Images []Image `json:"images"`
}

// ---------------------------------------------------------------------------
// Ready-made API errors. Stores return these; handlers pass them to
// web.ErrorFrom, which renders *web.APIError as-is.
// ---------------------------------------------------------------------------

func errUploadNotFound() *web.APIError {
	return &web.APIError{
		Status:  400,
		Code:    CodeUploadNotFound,
		Message: "This upload is not recognised. Start the upload again.",
		Details: []web.FieldIssue{{Field: "storage_key", Issue: "invalid_or_expired"}},
	}
}

func errUnsupportedType(detected string) *web.APIError {
	return &web.APIError{
		Status:  400,
		Code:    CodeUnsupportedType,
		Message: "That file is not a JPEG, PNG or WebP image.",
		Details: map[string]any{"detected": detected, "accepted": AcceptedTypes},
	}
}

func errFileTooLarge(size int64) *web.APIError {
	return &web.APIError{
		Status:  400,
		Code:    CodeFileTooLarge,
		Message: "Images must be 5 MB or smaller.",
		Details: map[string]any{"size_bytes": size, "max_bytes": MaxImageBytes},
	}
}

func errImageTooLarge(w, h int) *web.APIError {
	return &web.APIError{
		Status:  400,
		Code:    CodeImageTooLarge,
		Message: "That image's dimensions are too large to process.",
		Details: map[string]any{
			"width": w, "height": h,
			"max_width": MaxDimension, "max_height": MaxDimension, "max_pixels": MaxPixels,
		},
	}
}

// ErrImageLimit is the 409 for MED-T03. It carries an object details payload,
// which the shared envelope permits for CONFLICT-class errors.
func ErrImageLimit() *web.APIError {
	return &web.APIError{
		Status:  409,
		Code:    CodeImageLimit,
		Message: "A product can have at most 10 images.",
		Details: map[string]any{"limit": MaxImagesPerProduct},
	}
}

// ErrInvalidImageSet is the 422 for a reorder body that is not exactly the
// product's current image set — missing, extra, duplicated or foreign ids.
func ErrInvalidImageSet(expected int) *web.APIError {
	return &web.APIError{
		Status:  422,
		Code:    CodeInvalidImageSet,
		Message: "image_ids must list exactly the product's current images, once each.",
		Details: map[string]any{"field": "image_ids", "expected_count": expected},
	}
}
