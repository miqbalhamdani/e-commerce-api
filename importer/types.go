// Package importer owns bulk product CSV import: the presigned upload, the
// dry-run preview, the job row, and the streaming worker that upserts products
// 500 rows at a time.
//
// The single design constraint that shapes everything here is IMP-T05: 50 000
// rows in under 10 minutes with the worker under 512 MB RSS. That rules out
// io.ReadAll, csv.ReadAll, and accumulating error rows in memory. What is left
// is a strict stream — S3 body -> 64 KiB bufio -> csv.Reader with
// ReuseRecord=true -> a 500-row batch slice that is reset, never grown — and it
// is why the read path is written the way it is rather than the obvious way.
//
// Two layers, per the foundation contract: handler.go speaks HTTP and writes no
// SQL; store.go writes SQL and never touches an http.ResponseWriter. The worker
// task handlers live in task.go in the same folder.
package importer

import (
	"time"

	"github.com/google/uuid"

	"github.com/escape/e-commerce-api/web"
)

// Limits. Each closes a specific amplification, and each has a named failure
// mode in the error vocabulary below.
const (
	// MaxCSVBytes is pinned into the presigned POST policy as a
	// content-length-range, so object storage rejects an oversize body at the
	// edge and it never lands in our bucket (IMP-T06).
	MaxCSVBytes int64 = 25 << 20 // 26214400

	// MaxRows is counted over RFC-4180 records, not lines, so an embedded
	// newline inside a quoted field cannot inflate it (IMP-T06).
	MaxRows = 50_000

	// MaxFieldBytes closes the one way a 25 MB file can still cause an
	// unbounded allocation: an unterminated quote makes encoding/csv accumulate
	// the remainder of the file into a single field.
	MaxFieldBytes = 64 << 10
	// MaxRecordBytes bounds one whole record.
	MaxRecordBytes = 256 << 10
	// MaxColumns bounds the header.
	MaxColumns = 200
	// MaxJobErrors short-circuits a job whose every row is broken.
	MaxJobErrors = 100_000
	// MaxRowErrors caps one row; beyond it the row carries a final
	// too_many_field_errors entry.
	MaxRowErrors = 10

	// BatchSize is one transaction's worth of rows. 500 keeps the upsert
	// statement's array parameters around 1 MiB and a transaction around
	// 30-60 ms — short enough that it never holds locks long enough to matter.
	BatchSize = 500

	// PreviewRows is the dry run's sample size (docs/04 §6 step 3).
	PreviewRows = 100
	// ErrorPreviewLimit is how many errors GET /imports/{id} inlines.
	ErrorPreviewLimit = 10

	// MaxActiveJobs is shared by imports AND exports, per docs/03 §10
	// ("Import/export job creation — 5 concurrent jobs/org") (IMP-T09).
	MaxActiveJobs = 5

	// PresignTTL is 10 minutes: 25 MB on a slow line, against media's 5 for
	// 5 MB.
	PresignTTL = 10 * time.Minute
	// IntentTTL outlives the presign policy — the policy governs when the bytes
	// may be written, the intent governs when the write may be turned into a job.
	IntentTTL = 30 * time.Minute
	// ErrorReportTTL is short because the report is minted in direct response to
	// a user action and is re-mintable on demand, so a long-lived bearer URL
	// buys nothing.
	ErrorReportTTL = 15 * time.Minute

	// RateLimitPerMin bounds presign, preview and create, each on its own key.
	RateLimitPerMin = 10
)

// AcceptedContentTypes is what a client may declare at presign time. It is
// wider than "text/csv" because that is not what browsers actually send for a
// .csv file — Windows sends application/vnd.ms-excel and everything else falls
// back to application/octet-stream. CSV has no magic bytes, so the declared
// type was never a security control here; the content sniff (§scanner.go) is.
var AcceptedContentTypes = []string{
	"text/csv",
	"application/csv",
	"application/vnd.ms-excel",
	"application/octet-stream",
}

// JobStatus mirrors the job_status enum. Terminal states are absorbing: there
// is no transition out of completed, completed_with_errors or failed. Retry
// creates a NEW row rather than reopening one, which keeps the audit trail
// honest and makes the retry path identical to the create path.
type JobStatus string

const (
	StatusQueued              JobStatus = "queued"
	StatusProcessing          JobStatus = "processing"
	StatusCompleted           JobStatus = "completed"
	StatusCompletedWithErrors JobStatus = "completed_with_errors"
	StatusFailed              JobStatus = "failed"
)

// Terminal reports whether s admits no further transition.
func (s JobStatus) Terminal() bool {
	switch s {
	case StatusCompleted, StatusCompletedWithErrors, StatusFailed:
		return true
	}
	return false
}

// Valid reports whether s is a known status.
func (s JobStatus) Valid() bool {
	switch s {
	case StatusQueued, StatusProcessing, StatusCompleted, StatusCompletedWithErrors, StatusFailed:
		return true
	}
	return false
}

// Job-level error codes, set only when status = 'failed'.
const (
	FailWorkerLost         = "worker_lost"
	FailSourceUnreadable   = "source_unreadable"
	FailTooManyErrors      = "too_many_errors"
	FailStorageUnavailable = "storage_unavailable"
	FailInternal           = "internal"
)

// Row-level issue codes. These appear in the error report, in error_preview and
// in the preview response. They are a closed vocabulary so the frontend can map
// each to a translated sentence.
const (
	IssueRequired             = "required"
	IssueTooLong              = "too_long"
	IssueTooLarge             = "too_large"
	IssueUnsupportedValue     = "unsupported_value"
	IssueInvalidNumber        = "invalid_number"
	IssueNegativeValue        = "negative_value"
	IssueSKUPattern           = "sku_pattern"
	IssueDuplicateSKUInFile   = "duplicate_sku_in_file"
	IssueDuplicateSKUExists   = "duplicate_sku_existing"
	IssueCategoryNotFound     = "category_not_found"
	IssueCategoryDepth        = "category_depth_exceeded"
	IssueCategoryNameConflict = "category_name_conflict"
	IssueCategoryPathMismatch = "category_path_mismatch"
	IssueCategoryPlanLimit    = "category_plan_limit"
	IssueCategoryWouldCreate  = "category_would_be_created"
	IssuePlanLimitReached     = "plan_limit_reached"
	IssueFieldTooLarge        = "field_too_large"
	IssueRecordTooLarge       = "record_too_large"
	IssueWrongFieldCount      = "wrong_field_count"
	IssueTooManyFieldErrors   = "too_many_field_errors"
	IssueInternal             = "internal"
)

// Error codes beyond the shared foundation set.
const (
	CodeUploadNotFound  web.ErrorCode = "UPLOAD_NOT_FOUND"
	CodeUnsupportedType web.ErrorCode = "UNSUPPORTED_MEDIA_TYPE"
	CodeFileTooLarge    web.ErrorCode = "FILE_TOO_LARGE"
	CodeTooManyRows     web.ErrorCode = "TOO_MANY_ROWS"
	CodeInvalidMapping  web.ErrorCode = "INVALID_MAPPING"
	CodeJobLimit        web.ErrorCode = "JOB_LIMIT_REACHED"
)

// ---------------------------------------------------------------------------
// Wire types
// ---------------------------------------------------------------------------

// Options are the two import switches. Both default to false, which is the
// conservative reading: an unmapped decision should never silently create rows
// the user did not ask for.
type Options struct {
	UpdateExistingBySKU     bool `json:"update_existing_by_sku"`
	CreateMissingCategories bool `json:"create_missing_categories"`
}

// ColumnMapping is keyed by CSV header text, valued by a target field or null.
// A null (or absent) header is IGNORED, which is what lets a user import a
// spreadsheet full of columns we know nothing about.
type ColumnMapping map[string]*string

// PresignInput is the POST /imports/uploads body.
type PresignInput struct {
	Filename    string `json:"filename"     validate:"required,max=255"`
	ContentType string `json:"content_type" validate:"required,max=64"`
	SizeBytes   int64  `json:"size_bytes"`
}

// PresignOutput is the POST /imports/uploads response. `fields` is opaque:
// append ALL of it first and the file part LAST.
type PresignOutput struct {
	UploadURL  string            `json:"upload_url"`
	Fields     map[string]string `json:"fields"`
	StorageKey string            `json:"storage_key"`
	ExpiresAt  time.Time         `json:"expires_at"`
	MaxBytes   int64             `json:"max_bytes"`
	MaxRows    int               `json:"max_rows"`
}

// PreviewInput is the POST /imports/preview body, and also the POST /imports
// body — they are identical by design, so the wizard's Confirm step submits
// exactly what it previewed.
type PreviewInput struct {
	FileKey       string        `json:"file_key"       validate:"required,max=512"`
	ColumnMapping ColumnMapping `json:"column_mapping"`
	Options       Options       `json:"options"`
}

// RowError is one problem with one cell.
type RowError struct {
	Column  *string `json:"column"`
	Field   *string `json:"field"`
	Issue   string  `json:"issue"`
	Message string  `json:"message"`
}

// PreviewRow is one row of the dry run.
type PreviewRow struct {
	RowNumber int               `json:"row_number"`
	Status    string            `json:"status"` // ok | warning | error
	Values    map[string]string `json:"values"`
	Errors    []RowError        `json:"errors"`
}

// PlanProjection is the quota answer the Confirm step renders.
type PlanProjection struct {
	Resource    string `json:"resource"`
	Used        int    `json:"used"`
	Limit       *int   `json:"limit"`
	Plan        string `json:"plan"`
	AfterImport int    `json:"after_import"`
	WouldExceed bool   `json:"would_exceed"`
}

// PreviewOutput is the POST /imports/preview response.
type PreviewOutput struct {
	Headers          []string       `json:"headers"`
	SuggestedMapping ColumnMapping  `json:"suggested_mapping"`
	Delimiter        string         `json:"delimiter"`
	TotalRows        int            `json:"total_rows"`
	NewRowCount      int            `json:"new_row_count"`
	ExistingRowCount int            `json:"existing_row_count"`
	Sample           []PreviewRow   `json:"sample"`
	SampleErrorRows  int            `json:"sample_error_rows"`
	Plan             PlanProjection `json:"plan"`
}

// ImportRowError is one row of the error report / preview.
type ImportRowError struct {
	RowNumber int     `json:"row_number"`
	Column    *string `json:"column"`
	Field     *string `json:"field"`
	Value     *string `json:"value"`
	Issue     string  `json:"issue"`
	Message   string  `json:"message"`
	SKU       *string `json:"sku"`

	// seq is the import_job_errors primary key, carried so the report
	// materialiser can keyset-page without a second projection. Unexported, so
	// encoding/json never emits it.
	seq int64
}

// Actor is the attributed user, or null.
type Actor struct {
	ID       uuid.UUID `json:"id"`
	FullName string    `json:"full_name"`
}

// Job is the wire shape of an import job.
type Job struct {
	ID             uuid.UUID `json:"id"`
	Status         JobStatus `json:"status"`
	SourceFilename *string   `json:"source_filename"`
	Options        Options   `json:"options"`

	TotalRows     *int `json:"total_rows"`
	ProcessedRows int  `json:"processed_rows"`
	SuccessRows   int  `json:"success_rows"`
	CreatedRows   int  `json:"created_rows"`
	UpdatedRows   int  `json:"updated_rows"`
	ErrorRows     int  `json:"error_rows"`
	ErrorCount    int  `json:"error_count"`

	Progress float64 `json:"progress"`

	ErrorReportURL *string          `json:"error_report_url"`
	ErrorPreview   []ImportRowError `json:"error_preview"`

	ErrorCode    *string `json:"error_code"`
	ErrorMessage *string `json:"error_message"`

	CreatedBy  *Actor     `json:"created_by"`
	CreatedAt  time.Time  `json:"created_at"`
	StartedAt  *time.Time `json:"started_at"`
	FinishedAt *time.Time `json:"finished_at"`
}

// CreateOutput is the 202 body of POST /imports and POST /imports/{id}/retry.
type CreateOutput struct {
	ID          uuid.UUID `json:"id"`
	Status      JobStatus `json:"status"`
	TotalRows   int       `json:"total_rows"`
	NewRowCount int       `json:"new_row_count"`
	CreatedAt   time.Time `json:"created_at"`
}

// ErrorReportLink is the GET /imports/{id}/error-report response.
type ErrorReportLink struct {
	DownloadURL string    `json:"download_url"`
	ExpiresAt   time.Time `json:"expires_at"`
	Filename    string    `json:"filename"`
	ErrorRows   int       `json:"error_rows"`
	ErrorCount  int       `json:"error_count"`
}

// ---------------------------------------------------------------------------
// Ready-made API errors
// ---------------------------------------------------------------------------

// ErrUploadNotFound covers expired, replayed, never-issued and another org's
// key, indistinguishably. Distinguishing them would make the endpoint an
// existence oracle for other tenants' uploads.
func ErrUploadNotFound() *web.APIError {
	return &web.APIError{
		Status:  400,
		Code:    CodeUploadNotFound,
		Message: "This upload is not recognised. Upload the file again.",
		Details: []web.FieldIssue{{Field: "file_key", Issue: "invalid_or_expired"}},
	}
}

// ErrFileTooLarge is the advisory 400. The policy's content-length-range is the
// real control.
func ErrFileTooLarge(size int64) *web.APIError {
	return &web.APIError{
		Status:  400,
		Code:    CodeFileTooLarge,
		Message: "CSV files must be 25 MB or smaller.",
		Details: map[string]any{"size_bytes": size, "max_bytes": MaxCSVBytes},
	}
}

// ErrUnsupportedType is raised both at presign (declared type outside the set)
// and after upload (the bytes sniffed as a compressed or binary format).
func ErrUnsupportedType(declared string) *web.APIError {
	return &web.APIError{
		Status:  400,
		Code:    CodeUnsupportedType,
		Message: "That file is not a CSV.",
		Details: map[string]any{"declared": declared, "accepted": AcceptedContentTypes},
	}
}

// ErrTooManyRows is IMP-T06's row half.
func ErrTooManyRows(rows int) *web.APIError {
	return &web.APIError{
		Status:  400,
		Code:    CodeTooManyRows,
		Message: "A CSV import may contain at most 50,000 rows.",
		Details: map[string]any{"rows": rows, "max_rows": MaxRows},
	}
}

// MappingProblem is the 422 INVALID_MAPPING details object.
type MappingProblem struct {
	Missing          []string `json:"missing"`
	UnknownHeaders   []string `json:"unknown_headers"`
	DuplicateTargets []string `json:"duplicate_targets"`
	UnknownTargets   []string `json:"unknown_targets"`
}

// ErrInvalidMapping is a semantic rejection of a well-formed request, hence
// 422 — the same reasoning products uses for INVALID_CATEGORY.
func ErrInvalidMapping(p MappingProblem) *web.APIError {
	if p.Missing == nil {
		p.Missing = []string{}
	}
	if p.UnknownHeaders == nil {
		p.UnknownHeaders = []string{}
	}
	if p.DuplicateTargets == nil {
		p.DuplicateTargets = []string{}
	}
	if p.UnknownTargets == nil {
		p.UnknownTargets = []string{}
	}
	return &web.APIError{
		Status:  422,
		Code:    CodeInvalidMapping,
		Message: "The column mapping is not usable for this file.",
		Details: p,
	}
}

// ErrJobLimit is IMP-T09's 429. web.ErrorFrom sets Retry-After from the
// map[string]int details shape, so useApiMutation gets a ticking cooldown for
// free.
func ErrJobLimit(active int) *web.APIError {
	return &web.APIError{
		Status:  429,
		Code:    CodeJobLimit,
		Message: "You already have 5 import or export jobs running.",
		Details: map[string]int{"active": active, "limit": MaxActiveJobs, "retry_after": 30},
	}
}

// ErrNotRetryable is the 409 for retrying a job that is not failed or
// completed_with_errors.
func ErrNotRetryable(status JobStatus) *web.APIError {
	return web.Conflict("This import cannot be retried.",
		map[string]any{"issue": "not_retryable", "status": string(status)})
}
