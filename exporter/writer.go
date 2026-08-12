package exporter

import (
	"encoding/csv"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/escape/e-commerce-api/importer"
	"github.com/escape/e-commerce-api/product"
)

// Columns is the round-trip contract (EXP-T02).
//
// Exporting an organization and re-importing the same file into the same
// organization with update_existing_by_sku = true and the identity column
// mapping leaves every product byte-identical in every field the importer owns:
// name, sku, description (after the idempotent sanitiser), all three prices,
// status, tags and category links. Images, created_at, created_by and activity
// history are untouched because the upsert does not write them.
//
// image_urls, created_at and updated_at are READ-ONLY and the importer ignores
// them. A URL is not an upload — attaching images by URL is a different feature
// with its own SSRF threat model, and it is deliberately not this one.
var Columns = []string{
	"sku", "name", "description", "price", "compare_at_price", "cost",
	"status", "tags", "category_paths", "image_urls", "created_at", "updated_at",
}

// utf8BOM is written first. Excel misreads UTF-8 without it; the import scanner
// strips it, so the round trip stays clean.
var utf8BOM = []byte{0xEF, 0xBB, 0xBF}

// Writer emits the export CSV.
//
// CRLF endings and a BOM because the file's primary reader is a spreadsheet on
// someone's laptop, not a program.
type Writer struct {
	cw   *csv.Writer
	rec  []string
	rows int
}

// NewWriter starts a CSV stream, writing the BOM and the header.
func NewWriter(w io.Writer) (*Writer, error) {
	if _, err := w.Write(utf8BOM); err != nil {
		return nil, err
	}
	cw := csv.NewWriter(w)
	cw.UseCRLF = true
	if err := cw.Write(Columns); err != nil {
		return nil, err
	}
	return &Writer{cw: cw, rec: make([]string, len(Columns))}, nil
}

// Write emits one product row.
//
// EVERY cell goes through importer.EscapeFormula. A product name is fully
// attacker-controlled — a tenant's user typed it — and this file is opened
// OUTSIDE the browser sandbox, so no CSP, no nosniff and no output encoding
// helps. The file has to be safe as a file.
//
// The escape is paired with importer.StripFormulaGuard on import, and the two
// are exact inverses. Prefixing an apostrophe without the paired strip — which
// is how most implementations do it — would corrupt data on every round trip.
func (w *Writer) Write(r product.ExportRow) error {
	w.rec[0] = importer.EscapeFormula(r.SKU)
	w.rec[1] = importer.EscapeFormula(r.Name)
	w.rec[2] = importer.EscapeFormula(deref(r.Description))
	w.rec[3] = importer.EscapeFormula(r.Price)
	w.rec[4] = importer.EscapeFormula(deref(r.CompareAtPrice))
	w.rec[5] = importer.EscapeFormula(deref(r.Cost))
	w.rec[6] = importer.EscapeFormula(r.Status)
	w.rec[7] = importer.EscapeFormula(strings.Join(r.Tags, ","))
	w.rec[8] = importer.EscapeFormula(strings.Join(r.CategoryPaths, "|"))
	w.rec[9] = importer.EscapeFormula(strings.Join(r.ImageURLs, "|"))
	w.rec[10] = r.CreatedAt
	w.rec[11] = r.UpdatedAt

	// NUL is not representable in a Postgres text value and is a classic
	// filter-evasion trick; it can only get here through a path that already
	// went wrong, and it must not reach the file.
	for i := range w.rec {
		if strings.IndexByte(w.rec[i], 0) >= 0 {
			w.rec[i] = strings.ReplaceAll(w.rec[i], "\x00", "")
		}
	}

	if err := w.cw.Write(w.rec); err != nil {
		return err
	}
	w.rows++
	return nil
}

// Rows is how many product rows have been written.
func (w *Writer) Rows() int { return w.rows }

// Close flushes the underlying csv.Writer. It does not close the sink.
func (w *Writer) Close() error {
	w.cw.Flush()
	if err := w.cw.Error(); err != nil {
		return fmt.Errorf("exporter: write csv: %w", err)
	}
	return nil
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// ---------------------------------------------------------------------------
// Keys
// ---------------------------------------------------------------------------

// Key layout: orgs/{org_id}/exports/{job_id}/{basename}.csv
//
// The basename is SERVER-GENERATED and never client input. The prefix is
// excluded from the CDN origin, so these objects are reachable only through a
// signed GET minted by the API after an RLS-scoped row lookup.
//
// Neither the API nor the worker role has s3:DeleteObject on exports/*: the
// bucket lifecycle rule is the only deletion path, so no handler bug can
// destroy a customer's export.

// Basename is products-YYYYMMDD-HHMMSS.
func Basename(at time.Time) string {
	return "products-" + at.UTC().Format("20060102-150405")
}

// Key is where the worker writes an export.
func Key(org, jobID uuid.UUID, basename string) string {
	return "orgs/" + org.String() + "/exports/" + jobID.String() + "/" + basename + ".csv"
}

// FilenameOf is the Content-Disposition filename for a stored key. It is
// re-derived from the key rather than stored, and it is reduced to the safe
// alphabet before it can reach a quoted header.
func FilenameOf(key string) string {
	base := key[strings.LastIndexByte(key, '/')+1:]
	return importer.SafeFilename(base, "products.csv")
}
