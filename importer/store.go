package importer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/escape/e-commerce-api/activity"
	"github.com/escape/e-commerce-api/db"
	"github.com/escape/e-commerce-api/plan"
	"github.com/escape/e-commerce-api/web"
)

// Store is the data layer. Handler-facing methods open exactly one
// db.WithTenantTx; the worker-facing functions take a pgx.Tx because the
// worker's unit of work is a whole batch — the upsert, the counters, the resume
// pointer and the error rows are one transaction or they are a lie.
type Store struct{ pool *pgxpool.Pool }

// NewStore wires the store.
func NewStore(pool *pgxpool.Pool) *Store { return &Store{pool: pool} }

// jobColumns is the shared projection, aliased j, with the creator joined.
const jobColumns = `
    j.id, j.status::text, j.source_filename, j.options,
    j.total_rows, j.processed_rows, j.success_rows, j.created_rows, j.updated_rows,
    j.error_rows, j.error_count, j.error_report_key, j.error_code, j.error_message,
    u.id, u.full_name,
    j.created_at, j.started_at, j.finished_at`

// JobRow is the internal row shape. ErrorReportKey never leaves the package:
// handlers mint a signed URL from it and the raw key is not a client's business.
type JobRow struct {
	ID             uuid.UUID
	Status         JobStatus
	SourceFilename *string
	Options        Options

	TotalRows     *int
	ProcessedRows int
	SuccessRows   int
	CreatedRows   int
	UpdatedRows   int
	ErrorRows     int
	ErrorCount    int

	ErrorReportKey *string
	ErrorCode      *string
	ErrorMessage   *string

	CreatorID   *uuid.UUID
	CreatorName *string

	CreatedAt  time.Time
	StartedAt  *time.Time
	FinishedAt *time.Time
}

func scanJob(row pgx.Row) (JobRow, error) {
	var j JobRow
	var status string
	var options []byte
	if err := row.Scan(
		&j.ID, &status, &j.SourceFilename, &options,
		&j.TotalRows, &j.ProcessedRows, &j.SuccessRows, &j.CreatedRows, &j.UpdatedRows,
		&j.ErrorRows, &j.ErrorCount, &j.ErrorReportKey, &j.ErrorCode, &j.ErrorMessage,
		&j.CreatorID, &j.CreatorName,
		&j.CreatedAt, &j.StartedAt, &j.FinishedAt,
	); err != nil {
		return JobRow{}, err
	}
	j.Status = JobStatus(status)
	if len(options) > 0 {
		_ = json.Unmarshal(options, &j.Options)
	}
	return j, nil
}

// Wire converts a row to its API shape.
//
// progress is rounded to 4 dp and is EXACTLY 1 only in a terminal state: a
// progress bar sitting at 100% while the job is still running is the single
// most common "is it stuck?" support ticket, and rounding 49 999/50 000 up to
// 1.0 would produce it.
func (j JobRow) Wire(errorPreview []ImportRowError, reportURL *string) Job {
	out := Job{
		ID: j.ID, Status: j.Status, SourceFilename: j.SourceFilename, Options: j.Options,
		TotalRows: j.TotalRows, ProcessedRows: j.ProcessedRows, SuccessRows: j.SuccessRows,
		CreatedRows: j.CreatedRows, UpdatedRows: j.UpdatedRows,
		ErrorRows: j.ErrorRows, ErrorCount: j.ErrorCount,
		ErrorReportURL: reportURL,
		ErrorPreview:   errorPreview,
		ErrorCode:      j.ErrorCode, ErrorMessage: j.ErrorMessage,
		CreatedAt: j.CreatedAt, StartedAt: j.StartedAt, FinishedAt: j.FinishedAt,
	}
	if out.ErrorPreview == nil {
		out.ErrorPreview = []ImportRowError{}
	}
	if j.CreatorID != nil {
		name := ""
		if j.CreatorName != nil {
			name = *j.CreatorName
		}
		out.CreatedBy = &Actor{ID: *j.CreatorID, FullName: name}
	}
	switch {
	case j.Status.Terminal():
		out.Progress = 1
	case j.TotalRows == nil || *j.TotalRows <= 0:
		out.Progress = 0
	default:
		p := float64(j.ProcessedRows) / float64(*j.TotalRows)
		p = math.Round(p*10000) / 10000
		if p >= 1 {
			p = 0.9999
		}
		out.Progress = p
	}
	return out
}

// ---------------------------------------------------------------------------
// Create
// ---------------------------------------------------------------------------

// CreateParams is everything the create path resolved before opening the
// transaction: the object was headed, sniffed and counted outside it, because a
// sequential read of up to 25 MB has no business holding a database connection.
type CreateParams struct {
	FileKey       string
	Filename      string
	SizeBytes     int64
	ColumnMapping ColumnMapping
	Options       Options
	TotalRows     int
	// SKUs is the lowercased SKU set from the counting pass, used for the exact
	// up-front quota number (IMP-T07).
	SKUs []string
	// RetryOf links a retry to the job it re-runs. Nil for a first attempt.
	RetryOf *uuid.UUID
}

const insertJobSQL = `
insert into import_jobs
    (organization_id, created_by, source_file_key, source_filename, source_bytes,
     column_mapping, options, status, total_rows, new_row_count, retry_of)
values ((select app_current_org()), $1, $2, $3, $4, $5, $6, 'queued', $7, $8, $9)
returning id, created_at`

// Create runs the whole admission sequence in ONE transaction: the SKU probe,
// the plan check, the concurrency check and the insert. All four in one
// transaction is what makes the concurrency limit actually a limit — a check in
// its own transaction is a race with the next request.
func (s *Store) Create(ctx context.Context, p CreateParams) (CreateOutput, error) {
	ident := web.MustIdent(ctx)

	return db.WithTenantTx(ctx, s.pool, func(tx pgx.Tx) (CreateOutput, error) {
		newRows, err := countNewSKUs(ctx, tx, p.SKUs)
		if err != nil {
			return CreateOutput{}, err
		}

		// IMP-T07, up-front half. The exact number of rows that will become new
		// products, not the row count — an import that only updates existing
		// products consumes no quota at all.
		if newRows > 0 {
			if err := plan.CheckLimitN(ctx, tx, plan.ResourceProducts, newRows); err != nil {
				return CreateOutput{}, err
			}
		}

		active, err := CountActive(ctx, tx)
		if err != nil {
			return CreateOutput{}, err
		}
		if active >= MaxActiveJobs {
			return CreateOutput{}, ErrJobLimit(active)
		}

		mapping, err := json.Marshal(p.ColumnMapping)
		if err != nil {
			return CreateOutput{}, err
		}
		options, err := json.Marshal(p.Options)
		if err != nil {
			return CreateOutput{}, err
		}

		var id uuid.UUID
		var createdAt time.Time
		if err := tx.QueryRow(ctx, insertJobSQL,
			ident.UserID, p.FileKey, nullString(p.Filename), nullInt64(p.SizeBytes),
			mapping, options, p.TotalRows, newRows, p.RetryOf,
		).Scan(&id, &createdAt); err != nil {
			return CreateOutput{}, fmt.Errorf("importer: insert job: %w", err)
		}

		if err := activity.Record(ctx, tx, activity.EntityImport, id, activity.ActionImported,
			activity.Diff{
				"rows":     activity.Change{New: p.TotalRows},
				"filename": activity.Change{New: p.Filename},
			}); err != nil {
			return CreateOutput{}, err
		}

		return CreateOutput{
			ID: id, Status: StatusQueued, TotalRows: p.TotalRows,
			NewRowCount: newRows, CreatedAt: createdAt,
		}, nil
	})
}

// withPreviewTx runs a read-only preview body in one tenant transaction.
//
// The preview resolves categories in DRY-RUN mode, so nothing in here writes —
// but it still runs under RLS, because a "read-only" query that skipped the
// tenant boundary would be exactly the cross-tenant read the boundary exists to
// prevent.
func (s *Store) withPreviewTx(ctx context.Context, fn func(context.Context, pgx.Tx) error) error {
	_, err := db.WithTenantTx(ctx, s.pool, func(tx pgx.Tx) (struct{}, error) {
		return struct{}{}, fn(ctx, tx)
	})
	return err
}

// skuProbeChunk bounds one `sku = ANY($1)` probe. 5 000 keeps the parameter
// under a megabyte and the index probe planner-friendly.
const skuProbeChunk = 5000

// countNewSKUs returns how many DISTINCT skus in the file are not yet products
// in this organization.
func countNewSKUs(ctx context.Context, tx pgx.Tx, skus []string) (int, error) {
	distinct := make(map[string]struct{}, len(skus))
	for _, s := range skus {
		distinct[s] = struct{}{}
	}
	if len(distinct) == 0 {
		return 0, nil
	}
	keys := make([]string, 0, len(distinct))
	for s := range distinct {
		keys = append(keys, s)
	}

	existing := 0
	for start := 0; start < len(keys); start += skuProbeChunk {
		end := min(start+skuProbeChunk, len(keys))
		var n int
		// A JOIN against unnest(), not `sku = ANY(...)`.
		//
		// ANY over a 5 000-element citext array makes the planner scan products
		// once and compare every row against every element — 250 million citext
		// comparisons on a 50 000-product catalogue, which blows straight through
		// the 15 s statement_timeout. The join lets it do 5 000 index probes on
		// (organization_id, sku) instead. Found by the 50 000-row scale test.
		if err := tx.QueryRow(ctx, `
			select count(*)
			  from products p
			  join unnest($1::citext[]) as k(sku) on p.sku = k.sku`,
			keys[start:end]).Scan(&n); err != nil {
			return 0, fmt.Errorf("importer: probe skus: %w", err)
		}
		existing += n
	}
	return len(keys) - existing, nil
}

// ExistingSKUs returns the subset of skus that already exist, lowercased.
func ExistingSKUs(ctx context.Context, tx pgx.Tx, skus []string) (map[string]struct{}, error) {
	out := make(map[string]struct{}, len(skus))
	if len(skus) == 0 {
		return out, nil
	}
	// Same join-against-unnest reasoning as countNewSKUs above.
	rows, err := tx.Query(ctx, `
		select lower(p.sku::text)
		  from products p
		  join unnest($1::citext[]) as k(sku) on p.sku = k.sku`, skus)
	if err != nil {
		return nil, fmt.Errorf("importer: existing skus: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, err
		}
		out[s] = struct{}{}
	}
	return out, rows.Err()
}

// ---------------------------------------------------------------------------
// Reads
// ---------------------------------------------------------------------------

// Get returns one job. A cross-tenant id is invisible under RLS and surfaces as
// pgx.ErrNoRows, which the handler maps to 404 — never 403, because a 403 would
// confirm the id exists somewhere.
func (s *Store) Get(ctx context.Context, id uuid.UUID) (JobRow, []ImportRowError, error) {
	type result struct {
		job    JobRow
		errors []ImportRowError
	}
	out, err := db.WithTenantTx(ctx, s.pool, func(tx pgx.Tx) (result, error) {
		job, err := scanJob(tx.QueryRow(ctx, `
			select `+jobColumns+`
			  from import_jobs j
			  left join users u on u.id = j.created_by
			 where j.id = $1`, id))
		if err != nil {
			return result{}, err
		}
		errs, err := ErrorPage(ctx, tx, id, 0, 0, ErrorPreviewLimit)
		if err != nil {
			return result{}, err
		}
		return result{job: job, errors: errs}, nil
	})
	return out.job, out.errors, err
}

// List is the paginated job history, newest first.
func (s *Store) List(ctx context.Context, page web.PageParams, statuses []JobStatus) ([]JobRow, web.Meta, error) {
	type result struct {
		items []JobRow
		total int
	}
	var filter []string
	for _, st := range statuses {
		filter = append(filter, string(st))
	}

	out, err := db.WithTenantTx(ctx, s.pool, func(tx pgx.Tx) (result, error) {
		var total int
		if err := tx.QueryRow(ctx, `
			select count(*) from import_jobs
			 where ($1::text[] is null or status::text = any($1))`,
			nullTextArray(filter)).Scan(&total); err != nil {
			return result{}, err
		}

		rows, err := tx.Query(ctx, `
			select `+jobColumns+`
			  from import_jobs j
			  left join users u on u.id = j.created_by
			 where ($1::text[] is null or j.status::text = any($1))
			 order by j.created_at desc, j.id desc
			 limit $2 offset $3`,
			nullTextArray(filter), page.Limit, page.Offset())
		if err != nil {
			return result{}, err
		}
		defer rows.Close()

		items := make([]JobRow, 0, page.Limit)
		for rows.Next() {
			j, err := scanJob(rows)
			if err != nil {
				return result{}, err
			}
			items = append(items, j)
		}
		return result{items: items, total: total}, rows.Err()
	})
	if err != nil {
		return nil, web.Meta{}, err
	}
	return out.items, web.NewMeta(page, out.total), nil
}

// ErrorPage reads one keyset page of a job's errors, in report order.
//
// Keyset on (row_number, id) rather than OFFSET because the report materialiser
// walks up to 100 000 rows and OFFSET paging over that is quadratic. The index
// idx_import_job_errors_job is exactly this order.
func ErrorPage(ctx context.Context, tx pgx.Tx, jobID uuid.UUID, afterRow int, afterID int64, limit int) ([]ImportRowError, error) {
	rows, err := tx.Query(ctx, `
		select row_number, column_name, field, value, issue, message, sku, id
		  from import_job_errors
		 where import_job_id = $1
		   and (row_number, id) > ($2::int, $3::bigint)
		 order by row_number, id
		 limit $4`, jobID, afterRow, afterID, limit)
	if err != nil {
		return nil, fmt.Errorf("importer: read errors: %w", err)
	}
	defer rows.Close()

	out := make([]ImportRowError, 0, limit)
	for rows.Next() {
		var e ImportRowError
		var id int64
		if err := rows.Scan(&e.RowNumber, &e.Column, &e.Field, &e.Value,
			&e.Issue, &e.Message, &e.SKU, &id); err != nil {
			return nil, err
		}
		e.seq = id
		out = append(out, e)
	}
	return out, rows.Err()
}

// RetrySource is what POST /imports/{id}/retry needs from the job it re-runs.
type RetrySource struct {
	ID            uuid.UUID
	Status        JobStatus
	FileKey       string
	Filename      *string
	SizeBytes     *int64
	ColumnMapping ColumnMapping
	Options       Options
}

// LoadForRetry reads the source job under RLS. A cross-tenant id is 404.
func (s *Store) LoadForRetry(ctx context.Context, id uuid.UUID) (RetrySource, error) {
	return db.WithTenantTx(ctx, s.pool, func(tx pgx.Tx) (RetrySource, error) {
		var out RetrySource
		var status string
		var mapping, options []byte
		if err := tx.QueryRow(ctx, `
			select id, status::text, source_file_key, source_filename, source_bytes,
			       column_mapping, options
			  from import_jobs where id = $1`, id).
			Scan(&out.ID, &status, &out.FileKey, &out.Filename, &out.SizeBytes,
				&mapping, &options); err != nil {
			return RetrySource{}, err
		}
		out.Status = JobStatus(status)
		if err := json.Unmarshal(mapping, &out.ColumnMapping); err != nil {
			return RetrySource{}, fmt.Errorf("importer: decode column mapping: %w", err)
		}
		if len(options) > 0 {
			_ = json.Unmarshal(options, &out.Options)
		}
		return out, nil
	})
}

// ---------------------------------------------------------------------------
// Worker-facing state machine
// ---------------------------------------------------------------------------

// WorkItem is what the worker needs to run a job.
type WorkItem struct {
	ID             uuid.UUID
	FileKey        string
	SourceFilename *string
	ColumnMapping  ColumnMapping
	Options        Options
	TotalRows      *int
	ResumeAfterRow int
	ProcessedRows  int
	SuccessRows    int
	CreatedRows    int
	UpdatedRows    int
	ErrorRows      int
	ErrorCount     int
}

// ErrNotClaimable means the guard clause matched zero rows: the job is already
// terminal, already running, or not visible under this tenant. All three mean
// "do nothing and do not retry".
var ErrNotClaimable = errors.New("importer: job is not claimable")

const claimSQL = `
update import_jobs
   set status = 'processing', started_at = coalesce(started_at, now()), heartbeat_at = now()
 where id = $1 and status in ('queued', 'processing')
returning id, source_file_key, source_filename, column_mapping, options, total_rows,
          resume_after_row, processed_rows, success_rows, created_rows, updated_rows,
          error_rows, error_count`

// Claim moves queued -> processing.
//
// THE WHERE CLAUSE IS THE GUARD. asynq guarantees at-least-once delivery, so a
// second copy of the same task can and will arrive; it finds a terminal status,
// matches zero rows, and the handler returns SkipRetry having done nothing. A
// status check in Go instead of in the UPDATE would be a race.
//
// 'processing' is accepted as well as 'queued' because an asynq RETRY of the
// same job id must be allowed to resume its own work — it fast-forwards to
// resume_after_row rather than starting over.
func Claim(ctx context.Context, tx pgx.Tx, id uuid.UUID) (WorkItem, error) {
	var w WorkItem
	var mapping, options []byte
	err := tx.QueryRow(ctx, claimSQL, id).Scan(
		&w.ID, &w.FileKey, &w.SourceFilename, &mapping, &options, &w.TotalRows,
		&w.ResumeAfterRow, &w.ProcessedRows, &w.SuccessRows, &w.CreatedRows,
		&w.UpdatedRows, &w.ErrorRows, &w.ErrorCount)
	if errors.Is(err, pgx.ErrNoRows) {
		return WorkItem{}, ErrNotClaimable
	}
	if err != nil {
		return WorkItem{}, fmt.Errorf("importer: claim job: %w", err)
	}
	if err := json.Unmarshal(mapping, &w.ColumnMapping); err != nil {
		return WorkItem{}, fmt.Errorf("importer: decode column mapping: %w", err)
	}
	if len(options) > 0 {
		_ = json.Unmarshal(options, &w.Options)
	}
	return w, nil
}

// Counters is the running tally written with every batch.
type Counters struct {
	ProcessedRows  int
	SuccessRows    int
	CreatedRows    int
	UpdatedRows    int
	ErrorRows      int
	ErrorCount     int
	ResumeAfterRow int
}

const progressSQL = `
update import_jobs
   set processed_rows = $2, success_rows = $3, created_rows = $4, updated_rows = $5,
       error_rows = $6, error_count = $7, resume_after_row = $8, heartbeat_at = now()
 where id = $1 and status = 'processing'`

// SaveProgress writes the counters and the resume pointer.
//
// Called INSIDE the batch transaction, so progress, the resume pointer and the
// data are one atomic unit. A crash can therefore never leave the pointer ahead
// of the data — which is the whole of IMP-T08's correctness argument.
func SaveProgress(ctx context.Context, tx pgx.Tx, id uuid.UUID, c Counters) error {
	tag, err := tx.Exec(ctx, progressSQL, id, c.ProcessedRows, c.SuccessRows,
		c.CreatedRows, c.UpdatedRows, c.ErrorRows, c.ErrorCount, c.ResumeAfterRow)
	if err != nil {
		return fmt.Errorf("importer: save progress: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotClaimable
	}
	return nil
}

// Heartbeat proves liveness to the reaper.
func Heartbeat(ctx context.Context, tx pgx.Tx, id uuid.UUID) error {
	_, err := tx.Exec(ctx,
		`update import_jobs set heartbeat_at = now() where id = $1 and status = 'processing'`, id)
	return err
}

// Finish is the terminal transition.
//
// The guard `status = 'processing'` makes terminal states absorbing: a late
// duplicate delivery cannot rewrite a completed job's counters.
func Finish(ctx context.Context, tx pgx.Tx, id uuid.UUID, status JobStatus,
	c Counters, reportKey *string, errCode, errMessage *string) error {

	tag, err := tx.Exec(ctx, `
		update import_jobs
		   set status = $2::job_status, finished_at = now(), heartbeat_at = now(),
		       processed_rows = $3, success_rows = $4, created_rows = $5, updated_rows = $6,
		       error_rows = $7, error_count = $8, resume_after_row = $9,
		       error_report_key = coalesce($10, error_report_key),
		       error_code = $11, error_message = $12
		 where id = $1 and status = 'processing'`,
		id, string(status), c.ProcessedRows, c.SuccessRows, c.CreatedRows, c.UpdatedRows,
		c.ErrorRows, c.ErrorCount, c.ResumeAfterRow, reportKey, errCode, errMessage)
	if err != nil {
		return fmt.Errorf("importer: finish job: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotClaimable
	}
	return nil
}

// FailFromAnyState is the reaper's and the ErrorHandler's transition: it moves a
// job to failed from ANY non-terminal state, including 'queued' (an enqueue
// that was lost) — the one transition Finish deliberately cannot make.
func FailFromAnyState(ctx context.Context, tx pgx.Tx, id uuid.UUID, code, message string) error {
	_, err := tx.Exec(ctx, `
		update import_jobs
		   set status = 'failed', finished_at = now(),
		       error_code = $2, error_message = $3
		 where id = $1 and status in ('queued', 'processing')`, id, code, message)
	return err
}

// SetReportKey records a materialised error report on an already-terminal job.
// Used by the retry of a report upload that failed after the job finished.
func SetReportKey(ctx context.Context, tx pgx.Tx, id uuid.UUID, key string) error {
	_, err := tx.Exec(ctx,
		`update import_jobs set error_report_key = $2 where id = $1`, id, key)
	return err
}

// ---------------------------------------------------------------------------
// Error rows
// ---------------------------------------------------------------------------

const insertErrorsSQL = `
insert into import_job_errors
    (organization_id, import_job_id, row_number, column_name, field, value, issue, message, sku)
select (select app_current_org()), $1, t.row_number, t.column_name, t.field,
       t.value, t.issue, t.message, t.sku
  from jsonb_to_recordset($2::jsonb) as t(
       row_number int, column_name text, field text, value text,
       issue text, message text, sku text)`

// InsertErrors writes one batch's error rows in a single statement.
//
// jsonb_to_recordset rather than 500 parameterised INSERTs: one round trip, one
// plan, and no parameter-count ceiling.
func InsertErrors(ctx context.Context, tx pgx.Tx, jobID uuid.UUID, errs []ImportRowError) error {
	if len(errs) == 0 {
		return nil
	}
	type wire struct {
		RowNumber int     `json:"row_number"`
		Column    *string `json:"column_name"`
		Field     *string `json:"field"`
		Value     *string `json:"value"`
		Issue     string  `json:"issue"`
		Message   string  `json:"message"`
		SKU       *string `json:"sku"`
	}
	rows := make([]wire, 0, len(errs))
	for _, e := range errs {
		rows = append(rows, wire{
			RowNumber: e.RowNumber, Column: e.Column, Field: e.Field, Value: e.Value,
			Issue: e.Issue, Message: e.Message, SKU: e.SKU,
		})
	}
	raw, err := json.Marshal(rows)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, insertErrorsSQL, jobID, raw); err != nil {
		return fmt.Errorf("importer: insert error rows: %w", err)
	}
	return nil
}

// ---------------------------------------------------------------------------
// Batch upsert
// ---------------------------------------------------------------------------

// upsertResult reports what one batch actually did.
type upsertResult struct {
	// Created and Updated are keyed by lowercased sku.
	Created map[string]uuid.UUID
	Updated map[string]uuid.UUID
	// Missing is every sku in the batch the statement did not touch. Only ever
	// non-empty in DO NOTHING mode, where it means "this SKU already exists".
	Missing []string
}

// upsertSQL is the batch write.
//
// `(xmax = 0) AS inserted` is what distinguishes an INSERT from an UPDATE within
// a single statement: xmax is zero on a freshly inserted tuple and non-zero on
// one produced by the DO UPDATE path. Without it there is no way to feed
// created_rows / updated_rows without a second query per batch.
//
// A SKU may appear at most ONCE per batch — Postgres raises "ON CONFLICT DO
// UPDATE command cannot affect row a second time" otherwise. The in-file
// seen-SKU map guarantees that by construction: a second occurrence never
// reaches a batch, it becomes duplicate_sku_in_file.
const upsertUpdateSQL = `
with input as (
  select * from jsonb_to_recordset($1::jsonb) as t(
      name text, sku text, description text, price numeric,
      compare_at_price numeric, cost numeric, status text, tags text[])
)
insert into products (organization_id, name, sku, description, price,
                      compare_at_price, cost, status, tags, created_by)
select (select app_current_org()), i.name, i.sku, i.description, i.price,
       i.compare_at_price, i.cost, i.status::product_status, i.tags, $2::uuid
  from input i
on conflict (organization_id, sku) do update
   set name = excluded.name, description = excluded.description, price = excluded.price,
       compare_at_price = excluded.compare_at_price, cost = excluded.cost,
       status = excluded.status, tags = excluded.tags, updated_at = now()
returning id, lower(sku::text), (xmax = 0) as inserted`

// upsertInsertSQL is the update_existing_by_sku = false form. DO NOTHING plus
// the same RETURNING, used NEGATIVELY: every SKU in the batch that does not come
// back already existed. No pre-SELECT, and therefore no TOCTOU window (IMP-T03).
const upsertInsertSQL = `
with input as (
  select * from jsonb_to_recordset($1::jsonb) as t(
      name text, sku text, description text, price numeric,
      compare_at_price numeric, cost numeric, status text, tags text[])
)
insert into products (organization_id, name, sku, description, price,
                      compare_at_price, cost, status, tags, created_by)
select (select app_current_org()), i.name, i.sku, i.description, i.price,
       i.compare_at_price, i.cost, i.status::product_status, i.tags, $2::uuid
  from input i
on conflict (organization_id, sku) do nothing
returning id, lower(sku::text), (xmax = 0) as inserted`

// upsertBatch writes one batch of validated rows.
func upsertBatch(ctx context.Context, tx pgx.Tx, rows []rowInput, createdBy uuid.UUID,
	updateExisting bool) (upsertResult, error) {

	out := upsertResult{
		Created: make(map[string]uuid.UUID, len(rows)),
		Updated: make(map[string]uuid.UUID, len(rows)),
	}
	if len(rows) == 0 {
		return out, nil
	}

	type wire struct {
		Name           string   `json:"name"`
		SKU            string   `json:"sku"`
		Description    *string  `json:"description"`
		Price          string   `json:"price"`
		CompareAtPrice *string  `json:"compare_at_price"`
		Cost           *string  `json:"cost"`
		Status         string   `json:"status"`
		Tags           []string `json:"tags"`
	}
	payload := make([]wire, 0, len(rows))
	for _, r := range rows {
		payload = append(payload, wire{
			Name: r.Name, SKU: r.SKU, Description: r.Description, Price: r.Price,
			CompareAtPrice: r.CompareAtPrice, Cost: r.Cost, Status: r.Status, Tags: r.Tags,
		})
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return out, err
	}

	sql := upsertInsertSQL
	if updateExisting {
		sql = upsertUpdateSQL
	}
	res, err := tx.Query(ctx, sql, raw, createdBy)
	if err != nil {
		return out, fmt.Errorf("importer: upsert batch: %w", err)
	}
	defer res.Close()

	for res.Next() {
		var id uuid.UUID
		var sku string
		var inserted bool
		if err := res.Scan(&id, &sku, &inserted); err != nil {
			return out, err
		}
		if inserted {
			out.Created[sku] = id
		} else {
			out.Updated[sku] = id
		}
	}
	if err := res.Err(); err != nil {
		return out, err
	}

	if !updateExisting {
		for _, r := range rows {
			if _, ok := out.Created[r.SKUKey]; !ok {
				out.Missing = append(out.Missing, r.SKUKey)
			}
		}
	}
	return out, nil
}

// replaceCategoryLinks makes the mapped cell the product's COMPLETE category
// set.
//
// Replace, not merge: it is what makes export -> import lossless (EXP-T02). A
// merge would make repeated imports accumulate categories forever and would
// make the round trip non-idempotent.
func replaceCategoryLinks(ctx context.Context, tx pgx.Tx,
	productIDs []uuid.UUID, links map[uuid.UUID][]uuid.UUID) error {

	if len(productIDs) == 0 {
		return nil
	}
	if _, err := tx.Exec(ctx,
		`delete from product_categories where product_id = any($1::uuid[])`,
		productIDs); err != nil {
		return fmt.Errorf("importer: clear category links: %w", err)
	}

	type pair struct {
		ProductID  uuid.UUID `json:"product_id"`
		CategoryID uuid.UUID `json:"category_id"`
	}
	var pairs []pair
	for pid, cats := range links {
		for _, cid := range cats {
			pairs = append(pairs, pair{ProductID: pid, CategoryID: cid})
		}
	}
	if len(pairs) == 0 {
		return nil
	}
	raw, err := json.Marshal(pairs)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `
		insert into product_categories (product_id, category_id, organization_id)
		select t.product_id, t.category_id, (select app_current_org())
		  from jsonb_to_recordset($1::jsonb) as t(product_id uuid, category_id uuid)
		on conflict do nothing`, raw); err != nil {
		return fmt.Errorf("importer: link categories: %w", err)
	}
	return nil
}

// ---------------------------------------------------------------------------
// Small helpers
// ---------------------------------------------------------------------------

func nullString(s string) any {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	return s
}

func nullInt64(n int64) any {
	if n <= 0 {
		return nil
	}
	return n
}

func nullTextArray(v []string) any {
	if len(v) == 0 {
		return nil
	}
	return v
}
