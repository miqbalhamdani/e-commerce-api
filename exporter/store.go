package exporter

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/escape/e-commerce-api/activity"
	"github.com/escape/e-commerce-api/db"
	"github.com/escape/e-commerce-api/importer"
	"github.com/escape/e-commerce-api/product"
	"github.com/escape/e-commerce-api/web"
)

// Store is the data layer. Same two-layer rule as everywhere else: it writes
// SQL and never touches an http.ResponseWriter.
type Store struct{ pool *pgxpool.Pool }

// NewStore wires the store.
func NewStore(pool *pgxpool.Pool) *Store { return &Store{pool: pool} }

const jobColumns = `
    j.id, j.status::text, j.filters, j.row_count, j.file_bytes, j.file_key,
    j.error_code, j.error_message, u.id, u.full_name,
    j.created_at, j.finished_at`

// JobRow is the internal row shape. FileKey never leaves the package: handlers
// mint a signed URL from it.
type JobRow struct {
	ID        uuid.UUID
	Status    Status
	Filters   map[string]string
	RowCount  *int
	FileBytes *int64
	FileKey   *string

	ErrorCode    *string
	ErrorMessage *string

	CreatorID   *uuid.UUID
	CreatorName *string

	CreatedAt  time.Time
	FinishedAt *time.Time
}

func scanJob(row pgx.Row) (JobRow, error) {
	var j JobRow
	var status string
	var filters []byte
	if err := row.Scan(&j.ID, &status, &filters, &j.RowCount, &j.FileBytes, &j.FileKey,
		&j.ErrorCode, &j.ErrorMessage, &j.CreatorID, &j.CreatorName,
		&j.CreatedAt, &j.FinishedAt); err != nil {
		return JobRow{}, err
	}
	j.Status = Status(status)
	j.Filters = map[string]string{}
	if len(filters) > 0 {
		_ = json.Unmarshal(filters, &j.Filters)
	}
	return j, nil
}

// Wire converts a row to its API shape. downloadURL and expiresAt are passed in
// because minting a signed URL is the handler's job, not the store's.
func (j JobRow) Wire(downloadURL *string, expiresAt *time.Time, filename *string) Job {
	out := Job{
		ID: j.ID, Status: j.Status, Filters: j.Filters,
		RowCount: j.RowCount, FileBytes: j.FileBytes,
		DownloadURL: downloadURL, ExpiresAt: expiresAt, Filename: filename,
		ErrorCode: j.ErrorCode, ErrorMessage: j.ErrorMessage,
		CreatedAt: j.CreatedAt, FinishedAt: j.FinishedAt,
	}
	if out.Filters == nil {
		out.Filters = map[string]string{}
	}
	if j.CreatorID != nil {
		name := ""
		if j.CreatorName != nil {
			name = *j.CreatorName
		}
		out.CreatedBy = &importer.Actor{ID: *j.CreatorID, FullName: name}
	}
	return out
}

// ---------------------------------------------------------------------------
// Create
// ---------------------------------------------------------------------------

const insertJobSQL = `
insert into export_jobs (organization_id, created_by, filters, status)
values ((select app_current_org()), $1, $2, 'queued')
returning id, created_at`

// Create admits an export job.
//
// The concurrency check and the insert share ONE transaction, and the budget is
// shared with imports (docs/03 §10). There is deliberately NO plan check: an
// export creates no catalog row and consumes no quota.
func (s *Store) Create(ctx context.Context, filters product.ListFilters) (CreateOutput, error) {
	ident := web.MustIdent(ctx)

	return db.WithTenantTx(ctx, s.pool, func(tx pgx.Tx) (CreateOutput, error) {
		active, err := importer.CountActive(ctx, tx)
		if err != nil {
			return CreateOutput{}, err
		}
		if active >= importer.MaxActiveJobs {
			return CreateOutput{}, importer.ErrJobLimit(active)
		}

		raw, err := json.Marshal(filters.Normalized())
		if err != nil {
			return CreateOutput{}, err
		}

		var id uuid.UUID
		var createdAt time.Time
		if err := tx.QueryRow(ctx, insertJobSQL, ident.UserID, raw).
			Scan(&id, &createdAt); err != nil {
			return CreateOutput{}, fmt.Errorf("exporter: insert job: %w", err)
		}
		return CreateOutput{ID: id, Status: StatusQueued, CreatedAt: createdAt}, nil
	})
}

// ---------------------------------------------------------------------------
// Reads
// ---------------------------------------------------------------------------

// Get returns one job. A cross-tenant id is invisible under RLS and surfaces as
// pgx.ErrNoRows, which the handler maps to 404.
func (s *Store) Get(ctx context.Context, id uuid.UUID) (JobRow, error) {
	return db.WithTenantTx(ctx, s.pool, func(tx pgx.Tx) (JobRow, error) {
		return scanJob(tx.QueryRow(ctx, `
			select `+jobColumns+`
			  from export_jobs j
			  left join users u on u.id = j.created_by
			 where j.id = $1`, id))
	})
}

// List is the paginated export history, newest first.
func (s *Store) List(ctx context.Context, page web.PageParams, statuses []string) ([]JobRow, web.Meta, error) {
	type result struct {
		items []JobRow
		total int
	}
	var filter any
	if len(statuses) > 0 {
		filter = statuses
	}

	out, err := db.WithTenantTx(ctx, s.pool, func(tx pgx.Tx) (result, error) {
		var total int
		if err := tx.QueryRow(ctx, `
			select count(*) from export_jobs
			 where ($1::text[] is null or status::text = any($1))`, filter).Scan(&total); err != nil {
			return result{}, err
		}
		rows, err := tx.Query(ctx, `
			select `+jobColumns+`
			  from export_jobs j
			  left join users u on u.id = j.created_by
			 where ($1::text[] is null or j.status::text = any($1))
			 order by j.created_at desc, j.id desc
			 limit $2 offset $3`, filter, page.Limit, page.Offset())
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

// ---------------------------------------------------------------------------
// Worker-facing state machine
// ---------------------------------------------------------------------------

// WorkItem is what the worker needs.
type WorkItem struct {
	ID      uuid.UUID
	Filters map[string]string
	// Columns is the module-dependent header shape, resolved ONCE per job inside
	// the same tenant transaction that claimed it, so it cannot vary mid-file.
	// The worker has no request and therefore no middleware: feature.Resolve is
	// the only way it can know, and feature.Set fails closed, so a resolution bug
	// yields a v2 file rather than a file exposing a disabled module.
	Columns ColumnSet
}

// ErrNotClaimable means the guard clause matched zero rows: terminal, already
// running, or not visible under this tenant.
var ErrNotClaimable = errors.New("exporter: job is not claimable")

// Claim moves queued -> processing. THE WHERE CLAUSE IS THE GUARD: a duplicate
// delivery of the same task finds a terminal status and does nothing.
func Claim(ctx context.Context, tx pgx.Tx, id uuid.UUID) (WorkItem, error) {
	var w WorkItem
	var filters []byte
	err := tx.QueryRow(ctx, `
		update export_jobs
		   set status = 'processing', started_at = coalesce(started_at, now()), heartbeat_at = now()
		 where id = $1 and status in ('queued', 'processing')
		returning id, filters`, id).Scan(&w.ID, &filters)
	if errors.Is(err, pgx.ErrNoRows) {
		return WorkItem{}, ErrNotClaimable
	}
	if err != nil {
		return WorkItem{}, fmt.Errorf("exporter: claim job: %w", err)
	}
	w.Filters = map[string]string{}
	if len(filters) > 0 {
		_ = json.Unmarshal(filters, &w.Filters)
	}
	return w, nil
}

// Heartbeat proves liveness to the reaper. Called between pages, because a
// 10 000-product export is many pages and a silent one looks lost.
func Heartbeat(ctx context.Context, tx pgx.Tx, id uuid.UUID) error {
	_, err := tx.Exec(ctx,
		`update export_jobs set heartbeat_at = now() where id = $1 and status = 'processing'`, id)
	return err
}

// Complete is the terminal transition for a successful export.
func Complete(ctx context.Context, tx pgx.Tx, id uuid.UUID, key string, rows int, bytes int64) error {
	tag, err := tx.Exec(ctx, `
		update export_jobs
		   set status = 'completed', finished_at = now(), heartbeat_at = now(),
		       file_key = $2, row_count = $3, file_bytes = $4
		 where id = $1 and status = 'processing'`, id, key, rows, bytes)
	if err != nil {
		return fmt.Errorf("exporter: complete job: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotClaimable
	}
	return nil
}

// Fail moves a job to failed from any non-terminal state.
func Fail(ctx context.Context, tx pgx.Tx, id uuid.UUID, code, message string) error {
	_, err := tx.Exec(ctx, `
		update export_jobs
		   set status = 'failed', finished_at = now(),
		       error_code = $2, error_message = $3
		 where id = $1 and status in ('queued', 'processing')`, id, code, message)
	return err
}

// RecordActivity writes the audit entry. One per job.
//
// row_count means CSV DATA LINES. product_count is the number of PRODUCTS the
// stream covered, which for a variants-enabled tenant is smaller — the download
// screen quotes "1,204 rows · 342 products" when the two differ and "342 products"
// when they do not. Keeping both is what stops the fan-out from silently redefining
// row_count with no code acknowledging it.
func RecordActivity(ctx context.Context, tx pgx.Tx, id uuid.UUID, rows, products int,
	filters map[string]string) error {

	return activity.Record(ctx, tx, activity.EntityExport, id, activity.ActionExported,
		activity.Diff{
			"row_count":     activity.Change{New: rows},
			"product_count": activity.Change{New: products},
			"filters":       activity.Change{New: filters},
		})
}
