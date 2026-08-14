package exporter

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"time"

	"github.com/google/uuid"
	"github.com/hibiken/asynq"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/escape/e-commerce-api/auth"
	"github.com/escape/e-commerce-api/feature"
	"github.com/escape/e-commerce-api/importer"
	"github.com/escape/e-commerce-api/internal/blob"
	"github.com/escape/e-commerce-api/product"
)

// TaskTypeGenerate follows media's naming convention.
const TaskTypeGenerate = "export:generate"

// GeneratePayload carries ids only.
type GeneratePayload struct {
	auth.TenantRef
	JobID     uuid.UUID `json:"job_id"`
	RequestID string    `json:"request_id,omitempty"`
}

// NewGenerateTask builds the task.
//
// The `low` queue, because an export is something a user asked for and then
// walked away from, while an import is something they are watching a progress
// bar for.
func NewGenerateTask(p GeneratePayload) (*asynq.Task, error) {
	raw, err := json.Marshal(p)
	if err != nil {
		return nil, err
	}
	return asynq.NewTask(TaskTypeGenerate, raw,
		asynq.Queue("low"),
		asynq.TaskID(TaskTypeGenerate+":"+p.JobID.String()),
		asynq.MaxRetry(3),
		asynq.Timeout(10*time.Minute),
		asynq.Retention(24*time.Hour),
	), nil
}

// Deps is what the worker side needs.
type Deps struct {
	Pool    *pgxpool.Pool
	Store   *Store
	Objects blob.Store
	Client  *asynq.Client
	Slots   *importer.Slots
	// Concurrency caps simultaneous exports. Each holds one page of rows plus
	// one 5 MiB multipart part, about 6 MiB. Zero means two.
	Concurrency int
}

// Worker holds the task handler.
type Worker struct {
	deps Deps
	sem  chan struct{}
}

// RegisterTasks wires the exporter's handler into the shared mux.
func RegisterTasks(mux *asynq.ServeMux, d Deps) *Worker {
	if d.Concurrency <= 0 {
		d.Concurrency = 2
	}
	if d.Store == nil {
		d.Store = NewStore(d.Pool)
	}
	w := &Worker{deps: d, sem: make(chan struct{}, d.Concurrency)}
	mux.HandleFunc(TaskTypeGenerate, w.HandleGenerate)
	return w
}

// ReapHook is the callback the importer's csv:reap sweeper calls for a stuck
// export. Registering it is what makes ONE sweeper cover both features while
// keeping the dependency direction exporter -> importer.
func (w *Worker) ReapHook() importer.ReapExportFunc {
	return func(ctx context.Context, orgID, userID, jobID uuid.UUID) {
		if w.deps.Client == nil {
			return
		}
		task, err := NewGenerateTask(GeneratePayload{
			TenantRef: auth.TenantRef{OrganizationID: orgID, UserID: userID},
			JobID:     jobID,
		})
		if err != nil {
			return
		}
		_, _ = w.deps.Client.EnqueueContext(ctx, task)
	}
}

// HandleGenerate streams the filtered product set into an S3 multipart upload.
func (w *Worker) HandleGenerate(ctx context.Context, t *asynq.Task) error {
	var p GeneratePayload
	if err := json.Unmarshal(t.Payload(), &p); err != nil {
		return fmt.Errorf("exporter: bad generate payload: %w: %w", err, asynq.SkipRetry)
	}
	if p.OrganizationID == uuid.Nil || p.JobID == uuid.Nil {
		return fmt.Errorf("exporter: generate payload missing ids: %w", asynq.SkipRetry)
	}

	select {
	case w.sem <- struct{}{}:
		defer func() { <-w.sem }()
	case <-ctx.Done():
		return ctx.Err()
	}

	item, err := auth.RunAsTenant(ctx, w.deps.Pool, p.TenantRef,
		func(ctx context.Context, tx pgx.Tx) (WorkItem, error) {
			it, err := Claim(ctx, tx, p.JobID)
			if err != nil {
				return WorkItem{}, err
			}
			// The FIRST tenant transaction resolves the module flags, once. The
			// header, the row shape and the page size all come from this one answer,
			// so none of the three can disagree with the others mid-file.
			set, err := feature.Resolve(ctx, tx)
			if err != nil {
				return WorkItem{}, err
			}
			it.Columns = ColumnSet{
				Brands:   set.Enabled(feature.Brands),
				Variants: set.Enabled(feature.Variants),
			}
			return it, nil
		})
	if err != nil {
		if errors.Is(err, ErrNotClaimable) {
			w.deps.Slots.Release(ctx, p.OrganizationID, importer.ExportMember(p.JobID))
			return fmt.Errorf("exporter: job %s is not claimable: %w", p.JobID, asynq.SkipRetry)
		}
		return err
	}
	w.deps.Slots.Renew(ctx, p.OrganizationID, importer.ExportMember(p.JobID))
	defer w.deps.Slots.Release(ctx, p.OrganizationID, importer.ExportMember(p.JobID))

	return w.run(ctx, p, item)
}

func (w *Worker) run(ctx context.Context, p GeneratePayload, item WorkItem) error {
	// Round-trip the stored filters through the SAME parser that validated them
	// at create time. Trusting the stored blob would let a hand-edited jsonb
	// column reach the SQL builder unvalidated.
	values := url.Values{}
	for k, v := range item.Filters {
		if v != "" {
			values.Set(k, v)
		}
	}
	filters, err := product.ParseListFilters(values)
	if err != nil {
		return w.fail(ctx, p, item, FailInternal,
			"The saved filters for this export are no longer valid.", true)
	}

	basename := Basename(time.Now())
	key := Key(p.OrganizationID, item.ID, basename)

	mw, err := w.deps.Objects.NewWriter(ctx, key, blob.PutOptions{ContentType: "text/csv; charset=utf-8"})
	if err != nil {
		return err
	}
	defer mw.Abort()

	cw, err := NewWriter(mw, item.Columns)
	if err != nil {
		return err
	}

	pageSize := PageSize
	if item.Columns.Variants {
		pageSize = PageSizeWithVariants
	}

	// One page per transaction, NOT one transaction for the whole export.
	//
	// Holding a snapshot across an S3 multipart upload means blocking on network
	// I/O with an open transaction, against idle_in_transaction_session_timeout
	// = 30s and statement_timeout = 15s. The cost is that a product edited
	// mid-export may appear twice or not at all: an export is not a
	// point-in-time snapshot, and that is documented rather than paid for with a
	// class of production incidents where a slow bucket wedges a connection.
	var cursor product.Cursor
	products := 0
	for {
		page, err := auth.RunAsTenant(ctx, w.deps.Pool, p.TenantRef,
			func(ctx context.Context, tx pgx.Tx) (product.Page, error) {
				if err := Heartbeat(ctx, tx, item.ID); err != nil {
					return product.Page{}, err
				}
				return product.StreamExport(ctx, tx, filters, cursor, pageSize,
					item.Columns.Variants,
					func(row product.ExportRow) error { return cw.Write(row) })
			})
		if err != nil {
			return err
		}
		// Products — NOT rows — drives the cursor and the "more" heuristic, so a
		// variant fan-out cannot perturb paging.
		products += page.Products
		cursor = page.Next
		if !page.More {
			break
		}
	}

	if err := cw.Close(); err != nil {
		return err
	}
	bytesWritten := mw.Written()
	if err := mw.Close(); err != nil {
		return err
	}

	// An export of zero rows is completed with row_count 0 and a header-only
	// file. Not an error: "no products match this filter" is a legitimate
	// answer, and returning a failure for it would send the user hunting for a
	// bug that is not there.
	_, err = auth.RunAsTenant(ctx, w.deps.Pool, p.TenantRef,
		func(ctx context.Context, tx pgx.Tx) (struct{}, error) {
			if err := Complete(ctx, tx, item.ID, key, cw.Rows(), bytesWritten); err != nil {
				return struct{}{}, err
			}
			return struct{}{}, RecordActivity(ctx, tx, item.ID, cw.Rows(), products, item.Filters)
		})
	if errors.Is(err, ErrNotClaimable) {
		return nil
	}
	return err
}

func (w *Worker) fail(ctx context.Context, p GeneratePayload, item WorkItem,
	code, message string, permanent bool) error {

	_, err := auth.RunAsTenant(ctx, w.deps.Pool, p.TenantRef,
		func(ctx context.Context, tx pgx.Tx) (struct{}, error) {
			return struct{}{}, Fail(ctx, tx, item.ID, code, message)
		})
	if err != nil {
		return err
	}
	if permanent {
		return fmt.Errorf("exporter: job %s failed: %s: %w", item.ID, code, asynq.SkipRetry)
	}
	return fmt.Errorf("exporter: job %s failed: %s", item.ID, code)
}
