package importer

import (
	"context"
	"encoding/csv"
	"fmt"
	"strconv"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/escape/e-commerce-api/auth"
	"github.com/escape/e-commerce-api/internal/blob"
)

// The error report (IMP-T02): row number, field and reason, one line per
// problem.
//
// It is MATERIALISED BY STREAMING: one keyset-paged read of import_job_errors
// (1 000 rows at a time) feeding a csv.Writer that writes straight into an S3
// multipart upload. Nothing is buffered whole — which matters, because a job at
// the 100 000-error ceiling would otherwise be a 20 MB in-memory string on a
// worker with a 512 MB budget.
//
// Each page runs in its OWN tenant transaction rather than one long one: an S3
// multipart upload is network I/O, and holding a Postgres transaction open
// across it is how a slow bucket wedges a database connection.

// reportPageSize is one keyset page of error rows.
const reportPageSize = 1000

// ReportHeader is the error-report column set.
var ReportHeader = []string{"row_number", "column", "field", "value", "issue", "message", "sku"}

// MaterializeErrorReport writes the job's error report and returns its key.
//
// Every cell goes through EscapeFormula, exactly as the export writer does: the
// report contains the customer's own product names, and it will be opened in a
// spreadsheet on someone's laptop. UTF-8 with a BOM and CRLF endings, because
// that is what Excel needs to read it correctly.
func MaterializeErrorReport(ctx context.Context, pool *pgxpool.Pool, store blob.Store,
	ref auth.TenantRef, jobID uuid.UUID) (string, error) {

	key := ErrorReportKey(ref.OrganizationID, jobID)
	w, err := store.NewWriter(ctx, key, blob.PutOptions{ContentType: "text/csv; charset=utf-8"})
	if err != nil {
		return "", err
	}
	// Abort is a no-op after a successful Close, so this is safe unconditionally
	// and guarantees a failed run leaves no dangling multipart upload.
	defer w.Abort()

	// Excel misreads UTF-8 without a BOM; the import scanner strips one, so the
	// round trip stays clean.
	if _, err := w.Write(utf8BOM); err != nil {
		return "", err
	}

	cw := csv.NewWriter(w)
	cw.UseCRLF = true
	if err := cw.Write(ReportHeader); err != nil {
		return "", err
	}

	afterRow, afterID := 0, int64(0)
	rec := make([]string, len(ReportHeader))
	for {
		page, err := auth.RunAsTenant(ctx, pool, ref,
			func(ctx context.Context, tx pgx.Tx) ([]ImportRowError, error) {
				return ErrorPage(ctx, tx, jobID, afterRow, afterID, reportPageSize)
			})
		if err != nil {
			return "", err
		}
		if len(page) == 0 {
			break
		}
		for _, e := range page {
			rec[0] = strconv.Itoa(e.RowNumber)
			rec[1] = EscapeFormula(deref(e.Column))
			rec[2] = EscapeFormula(deref(e.Field))
			rec[3] = EscapeFormula(deref(e.Value))
			rec[4] = EscapeFormula(e.Issue)
			rec[5] = EscapeFormula(e.Message)
			rec[6] = EscapeFormula(deref(e.SKU))
			if err := cw.Write(rec); err != nil {
				return "", err
			}
		}
		last := page[len(page)-1]
		afterRow, afterID = last.RowNumber, last.seq
		if len(page) < reportPageSize {
			break
		}
	}

	cw.Flush()
	if err := cw.Error(); err != nil {
		return "", fmt.Errorf("importer: write error report: %w", err)
	}
	if err := w.Close(); err != nil {
		return "", err
	}
	return key, nil
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
