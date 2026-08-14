package importer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/hibiken/asynq"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/escape/e-commerce-api/auth"
	"github.com/escape/e-commerce-api/dashboard"
	"github.com/escape/e-commerce-api/db"
	"github.com/escape/e-commerce-api/internal/blob"
	"github.com/escape/e-commerce-api/plan"
	"github.com/escape/e-commerce-api/product"
	"github.com/escape/e-commerce-api/web"
)

// Task types follow media's convention verbatim: "<feature>:<verb>", lowercase,
// declared as exported consts here so cmd/worker/main.go hard-codes no strings.
const (
	TaskTypeProcess = "import:process"
	TaskTypeReap    = "csv:reap"
)

// ProcessPayload carries IDS ONLY — never file bytes, never presigned URLs.
// Redis is not a secure store and payloads are visible in the asynqmon UI.
//
// The embedded auth.TenantRef is the worker's only source of tenant context. A
// FORGED organization_id simply finds no job row under RLS, and the handler
// SkipRetries: it cannot reach another tenant's job, products or categories.
type ProcessPayload struct {
	auth.TenantRef
	JobID     uuid.UUID `json:"job_id"`
	RequestID string    `json:"request_id,omitempty"`
}

// NewProcessTask builds the task with its options.
//
// The deterministic TaskID collapses a retried enqueue or a double-submit into
// one task. The handler is idempotent regardless — asynq guarantees
// at-least-once, not exactly-once, and the status guard in Claim is what makes
// that safe.
//
// Timeout is 15 minutes against a 10-minute budget (IMP-T05) so a slow but
// healthy job is not killed on the boundary; the reaper's 5-minute heartbeat
// window is the real liveness signal.
func NewProcessTask(p ProcessPayload) (*asynq.Task, error) {
	raw, err := json.Marshal(p)
	if err != nil {
		return nil, err
	}
	return asynq.NewTask(TaskTypeProcess, raw,
		asynq.Queue("default"),
		asynq.TaskID(TaskTypeProcess+":"+p.JobID.String()),
		asynq.MaxRetry(3),
		asynq.Timeout(15*time.Minute),
		asynq.Retention(24*time.Hour),
	), nil
}

// NewReapTask builds the periodic sweeper task.
func NewReapTask() *asynq.Task {
	return asynq.NewTask(TaskTypeReap, nil,
		asynq.Queue("low"), asynq.MaxRetry(1), asynq.Timeout(60*time.Second),
		asynq.Retention(time.Hour))
}

// Deps is what the worker side needs.
type Deps struct {
	Pool    *pgxpool.Pool
	Store   *Store
	Objects blob.Store
	Client  *asynq.Client
	Slots   *Slots
	// Concurrency caps simultaneous imports. Each job holds ~10 MiB steady and
	// under 32 MiB peak, so four at a time is ~128 MiB — which is what leaves
	// room for media's image decodes on the same worker. Zero means four.
	Concurrency int
}

// Worker holds the task handlers.
type Worker struct {
	deps Deps
	sem  chan struct{}
	// reapExport is the exporter's re-enqueue callback, so ONE sweeper covers
	// both features. A function value rather than an import, so the dependency
	// direction stays exporter -> importer and never the reverse.
	reapExport ReapExportFunc
}

// RegisterTasks wires the importer's handlers into the shared mux.
func RegisterTasks(mux *asynq.ServeMux, d Deps) *Worker {
	if d.Concurrency <= 0 {
		d.Concurrency = 4
	}
	if d.Store == nil {
		d.Store = NewStore(d.Pool)
	}
	w := &Worker{deps: d, sem: make(chan struct{}, d.Concurrency)}
	mux.HandleFunc(TaskTypeProcess, w.HandleProcess)
	mux.HandleFunc(TaskTypeReap, w.HandleReap)
	return w
}

// StaleAfter is how long a job may go without a heartbeat before the reaper
// declares its worker lost.
const StaleAfter = 5 * time.Minute

// QueuedTooLong is how long a queued job may sit before the reaper re-enqueues
// it. This is what covers "the API committed and then Redis was down".
const QueuedTooLong = 15 * time.Minute

// ---------------------------------------------------------------------------
// import:process
// ---------------------------------------------------------------------------

// HandleProcess streams the CSV and upserts it in 500-row batches.
//
// Failure surfacing is the opposite of media's thumbnails: an import's failures
// are USER-FACING, so every terminal state carries a renderable message and,
// when there are row errors, a downloadable report. A job never sits ambiguous.
func (w *Worker) HandleProcess(ctx context.Context, t *asynq.Task) error {
	var p ProcessPayload
	if err := json.Unmarshal(t.Payload(), &p); err != nil {
		return fmt.Errorf("importer: bad process payload: %w: %w", err, asynq.SkipRetry)
	}
	if p.OrganizationID == uuid.Nil || p.JobID == uuid.Nil {
		return fmt.Errorf("importer: process payload missing ids: %w", asynq.SkipRetry)
	}

	select {
	case w.sem <- struct{}{}:
		defer func() { <-w.sem }()
	case <-ctx.Done():
		return ctx.Err()
	}

	item, err := auth.RunAsTenant(ctx, w.deps.Pool, p.TenantRef,
		func(ctx context.Context, tx pgx.Tx) (WorkItem, error) {
			return Claim(ctx, tx, p.JobID)
		})
	if err != nil {
		if errors.Is(err, ErrNotClaimable) {
			// Already terminal, already running elsewhere, or not visible under
			// this tenant. All three mean "do nothing, never retry" — this is
			// what makes asynq's at-least-once delivery safe.
			w.deps.Slots.Release(ctx, p.OrganizationID, ImportMember(p.JobID))
			return fmt.Errorf("importer: job %s is not claimable: %w", p.JobID, asynq.SkipRetry)
		}
		return err
	}
	// The slot may not exist yet (a reaper re-enqueue) or may have expired on a
	// long job. Renewing here makes the ZSET agree with reality either way.
	w.deps.Slots.Renew(ctx, p.OrganizationID, ImportMember(p.JobID))

	runErr := w.run(ctx, p, item)

	w.deps.Slots.Release(ctx, p.OrganizationID, ImportMember(p.JobID))
	// The import created or updated products, so the dashboard's cached catalog
	// counts are stale. AFTER the work, never inside a transaction.
	_ = dashboard.InvalidateCounts(ctx, p.OrganizationID)
	return runErr
}

// runState is the per-job mutable state. Everything in it is bounded: see the
// memory table in the design (§7.4).
type runState struct {
	jobID    uuid.UUID
	counters Counters
	// seen is the in-file SKU set. Bounded by the 50 000-row cap at roughly
	// 2.4 MiB. It serves two jobs at once: IMP-T03's in-file duplicate
	// detection, and the ON CONFLICT single-touch rule (a SKU that appears
	// twice in one batch makes Postgres raise "cannot affect row a second time").
	seen map[string]int
	// batch and batchErrors are pre-allocated and reset with [:0], never grown.
	batch      []rowInput
	batchErrs  []ImportRowError
	planHalted bool
}

func (w *Worker) run(ctx context.Context, p ProcessPayload, item WorkItem) error {
	body, err := w.deps.Objects.Get(ctx, item.FileKey)
	if err != nil {
		if errors.Is(err, blob.ErrNotFound) {
			return w.fail(ctx, p, item, FailSourceUnreadable,
				"The uploaded file is no longer available. Upload it again.", true)
		}
		return err
	}

	sc, err := NewScanner(body)
	if err != nil {
		_ = body.Close()
		return w.fail(ctx, p, item, FailSourceUnreadable,
			"The uploaded file could not be read as a CSV.", true)
	}
	defer sc.Close()

	ix, err := BuildIndex(sc.Header(), item.ColumnMapping)
	if err != nil {
		return w.fail(ctx, p, item, FailSourceUnreadable,
			"The saved column mapping does not match this file.", true)
	}

	st := &runState{
		jobID: item.ID,
		counters: Counters{
			ProcessedRows: item.ProcessedRows, SuccessRows: item.SuccessRows,
			CreatedRows: item.CreatedRows, UpdatedRows: item.UpdatedRows,
			ErrorRows: item.ErrorRows, ErrorCount: item.ErrorCount,
			ResumeAfterRow: item.ResumeAfterRow,
		},
		seen:      make(map[string]int, 1024),
		batch:     make([]rowInput, 0, BatchSize),
		batchErrs: make([]ImportRowError, 0, BatchSize),
	}

	// IMP-T08: fast-forward past what a previous attempt already committed.
	// resume_after_row was written inside the same transaction as the batch it
	// describes, so it can never point past data that is not there.
	if st.counters.ResumeAfterRow > 1 {
		if err := sc.SkipTo(st.counters.ResumeAfterRow); err != nil && !errors.Is(err, io.EOF) {
			return err
		}
	}

	resolver := NewResolver(item.Options.CreateMissingCategories, false)

	for {
		rec, err := sc.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			var rerr *RecordError
			if errors.As(err, &rerr) {
				st.recordRowError(ImportRowError{
					RowNumber: rerr.RowNumber, Issue: rerr.Issue, Message: rerr.Message,
				})
				st.counters.ProcessedRows++
				if st.counters.ErrorCount > MaxJobErrors {
					return w.fail(ctx, p, item, FailTooManyErrors,
						"This file has too many problems to import.", true)
				}
				continue
			}
			return w.fail(ctx, p, item, FailSourceUnreadable,
				"The file could not be read past row "+fmt.Sprint(sc.Row())+".", true)
		}

		res := validateRow(sc.Row(), rec, ix)

		// In-file duplicate SKU. Checked BEFORE the batch so a repeated SKU can
		// never reach one ON CONFLICT statement twice.
		if res.Input.SKUKey != "" {
			if first, dup := st.seen[res.Input.SKUKey]; dup {
				res.addError(res.Input.Row, ix.ColumnOf(FieldSKU), strPtr(FieldSKU),
					res.Input.SKU, IssueDuplicateSKUInFile,
					fmt.Sprintf("This SKU already appeared on row %d.", first))
			} else {
				st.seen[res.Input.SKUKey] = res.Input.Row
			}
		}

		if res.OK() {
			st.batch = append(st.batch, res.Input)
		} else {
			sku := res.Input.SKU
			for i := range res.Errors {
				if res.Errors[i].SKU == nil && sku != "" {
					s := sku
					res.Errors[i].SKU = &s
				}
			}
			st.recordRowError(res.Errors...)
			st.counters.ProcessedRows++
			st.counters.ResumeAfterRow = res.Input.Row
		}

		if st.counters.ErrorCount > MaxJobErrors {
			return w.fail(ctx, p, item, FailTooManyErrors,
				"This file has too many problems to import.", true)
		}

		if len(st.batch) >= BatchSize {
			if err := w.flush(ctx, p, item, st, resolver, ix); err != nil {
				return err
			}
			if st.planHalted {
				break
			}
		}
	}

	if !st.planHalted && len(st.batch) > 0 {
		if err := w.flush(ctx, p, item, st, resolver, ix); err != nil {
			return err
		}
	}
	// Anything left over from a rows-with-errors-only tail.
	if len(st.batchErrs) > 0 {
		if err := w.flushErrorsOnly(ctx, p, st); err != nil {
			return err
		}
	}

	return w.finish(ctx, p, item, st)
}

// recordRowError adds errors and keeps error_rows / error_count in step.
// error_rows counts SOURCE ROWS with at least one problem — the number the UI
// shows ("4,950 imported, 50 failed") — while error_count counts individual
// (row, field) errors.
func (st *runState) recordRowError(errs ...ImportRowError) {
	if len(errs) == 0 {
		return
	}
	st.counters.ErrorRows++
	st.counters.ErrorCount += len(errs)
	st.batchErrs = append(st.batchErrs, errs...)
}

// flush writes one batch: category resolution, the per-batch quota check, the
// upsert, the category links, the error rows and the counters — ALL in one
// transaction. Either the whole batch happened or none of it did, and the
// resume pointer agrees with whichever it was.
func (w *Worker) flush(ctx context.Context, p ProcessPayload, item WorkItem,
	st *runState, resolver *Resolver, ix Index) error {

	skuColumn := ix.ColumnOf(FieldSKU)
	catColumn := ix.ColumnOf(FieldCategoryPath)
	batch := st.batch
	if len(batch) == 0 && len(st.batchErrs) == 0 {
		return nil
	}

	committed, err := auth.RunAsTenant(ctx, w.deps.Pool, p.TenantRef,
		func(ctx context.Context, tx pgx.Tx) (Counters, error) {
			next := st.counters
			extraErrs := make([]ImportRowError, 0, 16)

			// --- categories -------------------------------------------------
			links := make(map[uuid.UUID][]uuid.UUID, len(batch))
			catByRow := make(map[int][]uuid.UUID, len(batch))
			// A fresh slice, NOT batch[:0]: the transaction can fail and be
			// re-entered by the plan-limit path, which reads st.batch again.
			// Aliasing the backing array would corrupt it.
			writable := make([]rowInput, 0, len(batch))
			for _, r := range batch {
				var ids []uuid.UUID
				failed := false
				for _, path := range r.CategoryPaths {
					id, issue, msg := resolver.Resolve(ctx, tx, path)
					if issue != "" {
						f := FieldCategoryPath
						sku := r.SKU
						extraErrs = append(extraErrs, ImportRowError{
							RowNumber: r.Row, Column: catColumn, Field: &f,
							Value: strPtr(truncateValue(path)),
							Issue: issue, Message: msg, SKU: &sku,
						})
						failed = true
						continue
					}
					ids = append(ids, id)
				}
				if failed {
					next.ErrorRows++
					next.ProcessedRows++
					if r.Row > next.ResumeAfterRow {
						next.ResumeAfterRow = r.Row
					}
					continue
				}
				catByRow[r.Row] = ids
				writable = append(writable, r)
			}
			next.ErrorCount += len(extraErrs)

			if len(writable) > 0 {
				// --- per-batch quota (IMP-T07, second half) -----------------
				// Catches the case where another user created products while
				// this import was running.
				keys := make([]string, 0, len(writable))
				for _, r := range writable {
					keys = append(keys, r.SKUKey)
				}
				existing, err := ExistingSKUs(ctx, tx, keys)
				if err != nil {
					return Counters{}, err
				}
				inserts := 0
				for _, r := range writable {
					if _, ok := existing[r.SKUKey]; !ok {
						inserts++
					}
				}
				if inserts > 0 {
					if err := plan.CheckLimitN(ctx, tx, plan.ResourceProducts, inserts); err != nil {
						var apiErr *web.APIError
						if errors.As(err, &apiErr) {
							return Counters{}, errPlanExhausted
						}
						return Counters{}, err
					}
				}

				// --- upsert -------------------------------------------------
				res, err := upsertBatch(ctx, tx, writable, p.UserID, item.Options.UpdateExistingBySKU)
				if err != nil {
					return Counters{}, err
				}

				missing := make(map[string]struct{}, len(res.Missing))
				for _, s := range res.Missing {
					missing[s] = struct{}{}
				}

				productIDs := make([]uuid.UUID, 0, len(writable))
				// Every id the batch actually wrote, category column or not: the
				// from-price recompute below needs all of them, while productIDs
				// carries only the rows whose category links are being replaced.
				upserted := make([]uuid.UUID, 0, len(writable))
				for _, r := range writable {
					if _, dup := missing[r.SKUKey]; dup {
						// IMP-T03: update_existing_by_sku = false and the SKU is
						// already a product. DO NOTHING did not return it, and
						// that absence IS the detection — no pre-SELECT, no
						// TOCTOU window.
						f := FieldSKU
						sku := r.SKU
						extraErrs = append(extraErrs, ImportRowError{
							RowNumber: r.Row, Column: skuColumn, Field: &f,
							Value: strPtr(r.SKU), Issue: IssueDuplicateSKUExists,
							Message: "A product with this SKU already exists. " +
								"Enable \"update existing products\" to overwrite it.",
							SKU: &sku,
						})
						next.ErrorRows++
						next.ErrorCount++
						next.ProcessedRows++
						if r.Row > next.ResumeAfterRow {
							next.ResumeAfterRow = r.Row
						}
						continue
					}

					id, created := res.Created[r.SKUKey]
					if !created {
						var ok bool
						id, ok = res.Updated[r.SKUKey]
						if !ok {
							continue
						}
						next.UpdatedRows++
					} else {
						next.CreatedRows++
					}
					next.SuccessRows++
					next.ProcessedRows++
					if r.Row > next.ResumeAfterRow {
						next.ResumeAfterRow = r.Row
					}
					upserted = append(upserted, id)
					if r.HasCategoryColumn {
						productIDs = append(productIDs, id)
						links[id] = catByRow[r.Row]
					}
				}

				if err := replaceCategoryLinks(ctx, tx, productIDs, links); err != nil {
					return Counters{}, err
				}

				// THE UPSERT WRITES products.price DIRECTLY, and on a product with
				// has_variants that column is DERIVED from min(active variant price).
				// Without this call an import leaves the two disagreeing until the
				// next variant save. The defect is INVISIBLE on a same-day re-import
				// — the exported value IS the current from-price, so the same number
				// is written back — and visible on a stale or hand-edited sheet,
				// which is exactly why it is easy to miss in testing.
				//
				// product.RecomputeFromPrice, not a CASE expression here: one owner
				// for the derived column (variants-contract.md §7). It runs in THIS
				// batch transaction, so it commits and rolls back with the batch, and
				// it is a probe-guarded no-op before migration 0011 and for every
				// product without variants.
				if err := product.RecomputeFromPrice(ctx, tx, upserted); err != nil {
					return Counters{}, err
				}
			}

			allErrs := append(st.batchErrs, extraErrs...)
			if err := InsertErrors(ctx, tx, item.ID, allErrs); err != nil {
				return Counters{}, err
			}
			if err := SaveProgress(ctx, tx, item.ID, next); err != nil {
				return Counters{}, err
			}
			return next, nil
		})

	if errors.Is(err, errPlanExhausted) {
		// The batch rolled back. Report every row in it against the quota in a
		// SEPARATE transaction and stop — thrashing through 90 more batches that
		// will all fail helps nobody.
		return w.haltOnPlanLimit(ctx, p, item, st)
	}
	if err != nil {
		return err
	}

	st.counters = committed
	st.batch = st.batch[:0]
	st.batchErrs = st.batchErrs[:0]
	return nil
}

// errPlanExhausted signals that the batch must roll back because the products
// quota was reached mid-import.
var errPlanExhausted = errors.New("importer: product quota exhausted")

func (w *Worker) haltOnPlanLimit(ctx context.Context, p ProcessPayload, item WorkItem, st *runState) error {
	errs := make([]ImportRowError, 0, len(st.batch)+len(st.batchErrs))
	errs = append(errs, st.batchErrs...)
	for _, r := range st.batch {
		sku := r.SKU
		f := FieldSKU
		errs = append(errs, ImportRowError{
			RowNumber: r.Row, Field: &f, Issue: IssuePlanLimitReached,
			Message: "Your plan's product limit was reached before this row could be imported.",
			SKU:     &sku,
		})
	}
	st.counters.ErrorRows += len(st.batch)
	st.counters.ErrorCount += len(st.batch)
	st.counters.ProcessedRows += len(st.batch)

	_, err := auth.RunAsTenant(ctx, w.deps.Pool, p.TenantRef,
		func(ctx context.Context, tx pgx.Tx) (struct{}, error) {
			if err := InsertErrors(ctx, tx, item.ID, errs); err != nil {
				return struct{}{}, err
			}
			return struct{}{}, SaveProgress(ctx, tx, item.ID, st.counters)
		})
	if err != nil {
		return err
	}
	st.batch = st.batch[:0]
	st.batchErrs = st.batchErrs[:0]
	st.planHalted = true
	return nil
}

// flushErrorsOnly persists a tail of rows that all failed validation.
func (w *Worker) flushErrorsOnly(ctx context.Context, p ProcessPayload, st *runState) error {
	errs := st.batchErrs
	if len(errs) == 0 {
		return nil
	}
	jobErrs := errs
	_, err := auth.RunAsTenant(ctx, w.deps.Pool, p.TenantRef,
		func(ctx context.Context, tx pgx.Tx) (struct{}, error) {
			return struct{}{}, InsertErrors(ctx, tx, st.jobID, jobErrs)
		})
	if err != nil {
		return err
	}
	st.batchErrs = st.batchErrs[:0]
	return nil
}

// finish materialises the report (when there is one) and writes the terminal
// state.
func (w *Worker) finish(ctx context.Context, p ProcessPayload, item WorkItem, st *runState) error {
	status := StatusCompleted
	var errCode, errMsg *string
	if st.counters.ErrorRows > 0 {
		status = StatusCompletedWithErrors
	}
	if st.planHalted {
		status = StatusCompletedWithErrors
		c, m := IssuePlanLimitReached, "Your plan's product limit was reached during this import."
		errCode, errMsg = &c, &m
	}

	var reportKey *string
	if st.counters.ErrorRows > 0 && w.deps.Objects != nil {
		key, err := MaterializeErrorReport(ctx, w.deps.Pool, w.deps.Objects, p.TenantRef, item.ID)
		if err != nil {
			// The job still reaches its terminal state with a NULL report key;
			// the UI falls back to error_preview and hides the download. The
			// data is not lost — it is in import_job_errors and a retry of the
			// task re-materialises it.
			slog.WarnContext(ctx, "importer: materialise error report",
				"job_id", item.ID, "error", err)
		} else {
			reportKey = &key
		}
	}

	_, err := auth.RunAsTenant(ctx, w.deps.Pool, p.TenantRef,
		func(ctx context.Context, tx pgx.Tx) (struct{}, error) {
			return struct{}{}, Finish(ctx, tx, item.ID, status, st.counters, reportKey, errCode, errMsg)
		})
	if errors.Is(err, ErrNotClaimable) {
		return nil // someone else already finished it
	}
	return err
}

// fail moves the job to failed with a renderable message. permanent=true means
// retrying cannot help.
func (w *Worker) fail(ctx context.Context, p ProcessPayload, item WorkItem,
	code, message string, permanent bool) error {

	_, err := auth.RunAsTenant(ctx, w.deps.Pool, p.TenantRef,
		func(ctx context.Context, tx pgx.Tx) (struct{}, error) {
			return struct{}{}, FailFromAnyState(ctx, tx, item.ID, code, message)
		})
	if err != nil {
		return err
	}
	if permanent {
		return fmt.Errorf("importer: job %s failed: %s: %w", item.ID, code, asynq.SkipRetry)
	}
	return fmt.Errorf("importer: job %s failed: %s", item.ID, code)
}

// ---------------------------------------------------------------------------
// csv:reap
// ---------------------------------------------------------------------------

// HandleReap is the periodic backstop that guarantees a job always reaches a
// terminal state.
//
// Two sweeps. Stale 'processing' jobs whose worker stopped heartbeating become
// failed/worker_lost. 'queued' jobs older than 15 minutes are re-enqueued,
// which covers the one case the enqueue-after-commit rule cannot: the API
// committed the row and then Redis was unreachable.
//
// It runs UNTENANTED through two SECURITY DEFINER functions, because both
// tables are FORCE ROW LEVEL SECURITY and app_rw is NOBYPASSRLS. Those
// functions read ids only; see migration 0005 §7 for the security review.
func (w *Worker) HandleReap(ctx context.Context, _ *asynq.Task) error {
	reaped, err := db.WithTx(ctx, w.deps.Pool, func(tx pgx.Tx) (int, error) {
		var n int
		err := tx.QueryRow(ctx, `select csv_reap_stale($1::interval)`,
			fmt.Sprintf("%d seconds", int(StaleAfter.Seconds()))).Scan(&n)
		return n, err
	})
	if err != nil {
		return err
	}
	if reaped > 0 {
		slog.InfoContext(ctx, "importer: reaped stale jobs", "rows", reaped)
	}

	if w.deps.Client == nil {
		return nil
	}

	type due struct {
		Kind   string
		JobID  uuid.UUID
		OrgID  uuid.UUID
		UserID uuid.UUID
	}
	stuck, err := db.WithTx(ctx, w.deps.Pool, func(tx pgx.Tx) ([]due, error) {
		rows, err := tx.Query(ctx, `select kind, job_id, organization_id, created_by
		                              from csv_due_queued($1::interval, $2)`,
			fmt.Sprintf("%d seconds", int(QueuedTooLong.Seconds())), 100)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var out []due
		for rows.Next() {
			var d due
			if err := rows.Scan(&d.Kind, &d.JobID, &d.OrgID, &d.UserID); err != nil {
				return nil, err
			}
			out = append(out, d)
		}
		return out, rows.Err()
	})
	if err != nil {
		return err
	}

	for _, d := range stuck {
		if d.Kind != "import" {
			// Exports are re-enqueued by the exporter's own registration, which
			// shares this sweeper's output through ReapExportHook.
			if w.reapExport != nil {
				w.reapExport(ctx, d.OrgID, d.UserID, d.JobID)
			}
			continue
		}
		task, err := NewProcessTask(ProcessPayload{
			TenantRef: auth.TenantRef{OrganizationID: d.OrgID, UserID: d.UserID},
			JobID:     d.JobID,
		})
		if err != nil {
			continue
		}
		if _, err := w.deps.Client.EnqueueContext(ctx, task); err != nil &&
			!errors.Is(err, asynq.ErrTaskIDConflict) {
			slog.WarnContext(ctx, "importer: re-enqueue queued import",
				"job_id", d.JobID, "error", err)
		}
	}
	return nil
}

// reapExport is set by the exporter so one sweeper covers both features. It is
// a function value rather than an import so the dependency stays
// exporter -> importer, never the reverse.
type ReapExportFunc func(ctx context.Context, orgID, userID, jobID uuid.UUID)

// OnStuckExport registers the exporter's re-enqueue callback.
func (w *Worker) OnStuckExport(fn ReapExportFunc) { w.reapExport = fn }
