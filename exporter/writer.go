package exporter

import (
	"encoding/csv"
	"fmt"
	"io"
	"strconv"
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
// ColumnSet says which optional blocks a job's header carries. Resolved ONCE per
// job from feature.Resolve inside the worker's first tenant transaction, so it
// cannot vary mid-file.
type ColumnSet struct {
	// Brands appends `brand` after `category_paths`. A WRITABLE round-trip column.
	Brands bool
	// Variants appends the nine-column variant block. A tenant with the module off
	// must not see the module's vocabulary at all (VAR-T20's spirit), and must get
	// exactly one row per product.
	Variants bool
}

// baseColumns is the v2 set, unchanged.
var baseColumns = []string{
	"sku", "name", "description", "price", "compare_at_price", "cost",
	"status", "tags", "category_paths",
}

// tailColumns close the v2 set. image_urls, created_at and updated_at are
// READ-ONLY and the importer ignores them.
var tailColumns = []string{"image_urls", "created_at", "updated_at"}

// variantColumns are appended for a variants-enabled tenant, in this order.
// option_names and variant_option_values are `|`-joined, matching category_paths
// and image_urls. variant_is_active is `true`/`false`.
//
// NONE OF THESE NINE NAMES MAY EVER BE ADDED TO importer.TargetFields (VAR-T17).
// importer.TestVariantColumnsAreNotImportable asserts it.
var variantColumns = []string{
	"option_names", "variant_option_values", "variant_sku", "variant_price",
	"variant_compare_at_price", "variant_weight_grams", "variant_image_url",
	"variant_is_active", "variant_position",
}

// Columns is the header for one job.
//
// DIVERGENCE from the v2 shape: this was a package-level var. It is a function
// now because the header depends on the tenant's modules, and that is the first
// place in the product where a response SHAPE depends on a flag rather than only
// omitting a field (design open question 7, resolved: module invisibility beats a
// stable header — an always-present, always-empty variant block would advertise a
// disabled module's vocabulary to every tenant).
func Columns(cs ColumnSet) []string {
	out := append([]string(nil), baseColumns...)
	if cs.Brands {
		out = append(out, "brand")
	}
	out = append(out, tailColumns...)
	if cs.Variants {
		out = append(out, variantColumns...)
	}
	return out
}

// VariantColumns returns the nine variant column names, for the importer's
// negative assertion and for the contract doc.
func VariantColumns() []string { return append([]string(nil), variantColumns...) }

// utf8BOM is written first. Excel misreads UTF-8 without it; the import scanner
// strips it, so the round trip stays clean.
var utf8BOM = []byte{0xEF, 0xBB, 0xBF}

// Writer emits the export CSV.
//
// CRLF endings and a BOM because the file's primary reader is a spreadsheet on
// someone's laptop, not a program.
type Writer struct {
	cw   *csv.Writer
	cols ColumnSet
	rec  []string
	rows int
}

// NewWriter starts a CSV stream, writing the BOM and the header for cs.
func NewWriter(w io.Writer, cs ColumnSet) (*Writer, error) {
	if _, err := w.Write(utf8BOM); err != nil {
		return nil, err
	}
	cw := csv.NewWriter(w)
	cw.UseCRLF = true
	header := Columns(cs)
	if err := cw.Write(header); err != nil {
		return nil, err
	}
	return &Writer{cw: cw, cols: cs, rec: make([]string, 0, len(header))}, nil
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
	w.rec = w.rec[:0]
	add := func(v string) { w.rec = append(w.rec, importer.EscapeFormula(v)) }

	add(r.SKU)
	add(r.Name)
	add(deref(r.Description))
	add(r.Price)
	add(deref(r.CompareAtPrice))
	add(deref(r.Cost))
	add(r.Status)
	add(strings.Join(r.Tags, ","))
	add(strings.Join(r.CategoryPaths, "|"))
	if w.cols.Brands {
		add(deref(r.Brand))
	}
	add(strings.Join(r.ImageURLs, "|"))
	// Timestamps are server-generated ISO-8601 and cannot begin with a formula
	// trigger, so they are the two cells that skip the escape — as in v2.
	w.rec = append(w.rec, r.CreatedAt, r.UpdatedAt)

	if w.cols.Variants {
		// EVERY new cell goes through EscapeFormula. Option names and values are
		// fully attacker-controlled tenant text and the file opens OUTSIDE the
		// browser sandbox, so no CSP, nosniff or output encoding helps.
		add(strings.Join(r.OptionNames, "|"))
		v := r.Variant
		if v == nil {
			// A product with no variants emits exactly one row whose variant cells
			// are empty (VAR-10), so row_count is unchanged for any tenant with
			// variants off or unused.
			add("")
			add("")
			add("")
			add("")
			add("")
			add("")
			add("")
			add("")
		} else {
			add(strings.Join(v.OptionValues, "|"))
			add(deref(v.SKU))
			add(v.Price)
			add(deref(v.CompareAtPrice))
			add(intOrEmpty(v.WeightGrams))
			add(deref(v.ImageURL))
			add(strconv.FormatBool(v.IsActive))
			add(strconv.Itoa(v.Position))
		}
	}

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

// Rows is how many CSV DATA LINES have been written, excluding the header.
//
// That is what export_jobs.row_count means — before this change and after it. For
// every tenant with variants off or unused it is unchanged, because a product
// without variants emits exactly one line. For a tenant using variants it is
// larger than the product count, and that is the honest number for a file the user
// is about to download. The PRODUCT count is not lost: the worker accumulates
// Page.Products across pages and records it as the `product_count` activity diff
// key.
func (w *Writer) Rows() int { return w.rows }

func intOrEmpty(n *int) string {
	if n == nil {
		return ""
	}
	return strconv.Itoa(*n)
}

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
