// Package exporter owns filtered product CSV export: the job row, the worker
// that streams products out of Postgres into an S3 multipart upload, and the
// signed download URL.
//
// It is deliberately the smaller half of the CSV feature — there is no upload,
// no mapping and no per-row error vocabulary — but it carries the round-trip
// contract (EXP-T02): an export re-imported into the same organization with
// update_existing_by_sku leaves every product byte-identical in every field the
// importer owns. That is why the column set, the escaping and the BOM live in
// writer.go next to each other and are tested together.
//
// Two feature dependencies, both narrow, named and one-directional:
// exporter -> product for the filter parser and the row stream (the seam), and
// exporter -> importer for the shared job-concurrency guard and the shared
// formula escape. Never the reverse.
package exporter

import (
	"time"

	"github.com/google/uuid"

	"github.com/escape/e-commerce-api/importer"
)

// Status is the shared job_status vocabulary. Aliased rather than redeclared so
// there is exactly one set of state names in the product.
type Status = importer.JobStatus

// Job status values, re-exported for readability at the call sites here.
const (
	StatusQueued     = importer.StatusQueued
	StatusProcessing = importer.StatusProcessing
	StatusCompleted  = importer.StatusCompleted
	StatusFailed     = importer.StatusFailed
)

// Job-level error codes.
const (
	FailWorkerLost         = importer.FailWorkerLost
	FailStorageUnavailable = importer.FailStorageUnavailable
	FailInternal           = importer.FailInternal
)

const (
	// DownloadTTL is one hour (EXP-T01). Longer than the error report's 15
	// minutes because an export is something a user asks for and then walks
	// away from, and re-minting it costs them a round trip through the UI.
	DownloadTTL = time.Hour

	// PageSize is PRODUCTS per page, not CSV rows.
	PageSize = 1000

	// PageSizeWithVariants is the same page for a variants-enabled tenant.
	//
	// The fan-out multiplies the materialised set by up to 100: one page at
	// PageSize could hold 1000 products x 100 variants = 100 000 ExportVariant
	// structs, against a documented per-page budget of "one page of rows plus one
	// 5 MiB multipart part, about 6 MiB". 200 puts the worst case back inside that
	// budget at <=20 000 variant structs. Selected from the same feature.Resolve
	// result that picked the header.
	PageSizeWithVariants = 200

	// RateLimitPerMin bounds export creation per organization.
	RateLimitPerMin = 10
)

// CreateInput is the POST /exports body.
//
// Filters use the SAME vocabulary as GET /v1/products. `page` and `limit` are
// rejected as unknown fields: an export is the whole filtered set by definition,
// and silently ignoring a page parameter would hand back a truncated file that
// looks complete.
type CreateInput struct {
	Filters map[string]string `json:"filters"`
}

// CreateOutput is the 202 body.
type CreateOutput struct {
	ID        uuid.UUID `json:"id"`
	Status    Status    `json:"status"`
	CreatedAt time.Time `json:"created_at"`
}

// Job is the wire shape of an export job.
type Job struct {
	ID        uuid.UUID         `json:"id"`
	Status    Status            `json:"status"`
	Filters   map[string]string `json:"filters"`
	RowCount  *int              `json:"row_count"`
	FileBytes *int64            `json:"file_bytes"`

	// DownloadURL is minted per request and is non-null ONLY when status is
	// completed. ExpiresAt is one hour from THIS response, not from job
	// completion.
	DownloadURL *string    `json:"download_url"`
	ExpiresAt   *time.Time `json:"expires_at"`
	Filename    *string    `json:"filename"`

	ErrorCode    *string `json:"error_code"`
	ErrorMessage *string `json:"error_message"`

	CreatedBy  *importer.Actor `json:"created_by"`
	CreatedAt  time.Time       `json:"created_at"`
	FinishedAt *time.Time      `json:"finished_at"`
}
