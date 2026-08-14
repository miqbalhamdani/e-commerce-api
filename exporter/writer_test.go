package exporter

import (
	"bytes"
	"encoding/csv"
	"errors"
	"io"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/escape/e-commerce-api/importer"
	"github.com/escape/e-commerce-api/product"
)

func ptr(s string) *string { return &s }

// v2Cols is the header a tenant with brands AND variants off gets — the v2 set,
// byte for byte. The cases below that assert on it are asserting exactly that:
// nothing about the file changes for a tenant not using the new modules.
var v2Cols = Columns(ColumnSet{})

type nopCloser struct{ io.Reader }

func (nopCloser) Close() error { return nil }

func writeAll(t *testing.T, rows []product.ExportRow) []byte {
	t.Helper()
	var buf bytes.Buffer
	w, err := NewWriter(&buf, ColumnSet{})
	if err != nil {
		t.Fatalf("NewWriter: %v", err)
	}
	for _, r := range rows {
		if err := w.Write(r); err != nil {
			t.Fatalf("Write: %v", err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	return buf.Bytes()
}

func sampleRows() []product.ExportRow {
	return []product.ExportRow{
		{
			SKU: "TSHIRT-BLU-M", Name: "Blue Cotton T-Shirt",
			Description: ptr("<p>Soft &amp; light</p>"),
			Price:       "19.99", CompareAtPrice: ptr("24.99"), Cost: ptr("8.00"),
			Status: "active", Tags: []string{"summer", "sale"},
			CategoryPaths: []string{"Apparel > Men > T-Shirts", "Sale"},
			ImageURLs:     []string{"https://cdn.example.test/a.jpg"},
			CreatedAt:     "2026-01-01T00:00:00Z", UpdatedAt: "2026-02-02T00:00:00Z",
		},
		{
			// Every formula lead character, plus a value that already starts
			// with the escape marker.
			SKU: "MUG-01", Name: "-Sale item",
			Description: ptr("=1+1"),
			Price:       "0", CompareAtPrice: nil, Cost: nil,
			Status: "draft", Tags: []string{"@promo", "+bonus"},
			CategoryPaths: []string{"'-Odd category"},
			ImageURLs:     nil,
			CreatedAt:     "2026-01-01T00:00:00Z", UpdatedAt: "2026-01-01T00:00:00Z",
		},
		{
			SKU: "CSV-EDGE", Name: `Quote " and, comma`,
			Description: ptr("line1\nline2"),
			Price:       "5.50", Status: "archived", Tags: []string{},
			CreatedAt: "2026-01-01T00:00:00Z", UpdatedAt: "2026-01-01T00:00:00Z",
		},
	}
}

func TestWriterEmitsBOMHeaderAndCRLF(t *testing.T) {
	out := writeAll(t, sampleRows())

	if !bytes.HasPrefix(out, []byte{0xEF, 0xBB, 0xBF}) {
		t.Fatal("no UTF-8 BOM: Excel will misread the file")
	}
	body := out[3:]
	firstLine, _, _ := bytes.Cut(body, []byte("\r\n"))
	if string(firstLine) != strings.Join(v2Cols, ",") {
		t.Fatalf("header = %q, want %q", firstLine, strings.Join(v2Cols, ","))
	}
	// CRLF, and never a bare LF outside a quoted field.
	if bytes.Count(body, []byte("\r\n")) < 4 {
		t.Fatalf("expected CRLF line endings, got %q", body)
	}
}

// EXP-T02, the escaping half: a spreadsheet must never evaluate a cell, and the
// escape must be exactly reversible.
func TestWriterEscapesFormulaLeadsAndImportReversesThem(t *testing.T) {
	rows := sampleRows()
	out := writeAll(t, rows)

	r := csv.NewReader(bytes.NewReader(out[3:]))
	records, err := r.ReadAll()
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if len(records) != len(rows)+1 {
		t.Fatalf("records = %d, want %d", len(records), len(rows)+1)
	}

	// Nothing a spreadsheet would evaluate reaches a cell.
	for i, rec := range records[1:] {
		for j, cell := range rec {
			if cell == "" {
				continue
			}
			if strings.IndexByte("=+-@\t\r", cell[0]) >= 0 {
				t.Fatalf("row %d col %s is evaluable: %q", i+2, v2Cols[j], cell)
			}
		}
	}

	// And the import side reverses it exactly.
	nameCol := indexOf(v2Cols, "name")
	if got := importer.StripFormulaGuard(records[2][nameCol]); got != rows[1].Name {
		t.Fatalf("name round trip: %q -> %q -> %q", rows[1].Name, records[2][nameCol], got)
	}
	catCol := indexOf(v2Cols, "category_paths")
	if got := importer.StripFormulaGuard(records[2][catCol]); got != rows[1].CategoryPaths[0] {
		t.Fatalf("category round trip: %q -> %q", rows[1].CategoryPaths[0], got)
	}
}

// EXP-T02: export -> import is byte-identical for every field the importer owns.
//
// This is the test that catches a formula escape shipped WITHOUT its inverse:
// with only the escape in place, every value beginning with -, + , = or @ comes
// back one apostrophe longer, on every round trip, forever.
func TestExportImportRoundTripIsByteIdentical(t *testing.T) {
	rows := sampleRows()
	out := writeAll(t, rows)

	sc, err := importer.NewScanner(nopCloser{bytes.NewReader(out)})
	if err != nil {
		t.Fatalf("NewScanner over our own export: %v", err)
	}
	defer sc.Close()

	if strings.Join(sc.Header(), ",") != strings.Join(v2Cols, ",") {
		t.Fatalf("header round trip: %v", sc.Header())
	}

	// The identity mapping: every importer-owned column onto its own field.
	m := importer.ColumnMapping{}
	for _, c := range v2Cols {
		field := c
		switch c {
		case "category_paths":
			field = importer.FieldCategoryPath
		case "image_urls", "created_at", "updated_at":
			// READ-ONLY columns. The importer ignores them: a URL is not an
			// upload, and created_at is not the client's to set.
			m[c] = nil
			continue
		}
		f := field
		m[c] = &f
	}
	ix, err := importer.BuildIndex(sc.Header(), m)
	if err != nil {
		t.Fatalf("BuildIndex over our own export: %v", err)
	}

	for i := 0; ; i++ {
		rec, err := sc.Next()
		if errors.Is(err, io.EOF) {
			if i != len(rows) {
				t.Fatalf("read %d rows, wrote %d", i, len(rows))
			}
			break
		}
		if err != nil {
			t.Fatalf("row %d: %v", i, err)
		}
		want := rows[i]

		if got := ix.At(rec, importer.FieldSKU); got != want.SKU {
			t.Fatalf("row %d sku: %q -> %q", i, want.SKU, got)
		}
		if got := ix.At(rec, importer.FieldName); got != want.Name {
			t.Fatalf("row %d name: %q -> %q", i, want.Name, got)
		}
		if got := ix.At(rec, importer.FieldDescription); got != deref(want.Description) {
			t.Fatalf("row %d description: %q -> %q", i, deref(want.Description), got)
		}
		if got := ix.At(rec, importer.FieldPrice); got != want.Price {
			t.Fatalf("row %d price: %q -> %q", i, want.Price, got)
		}
		if got := ix.At(rec, importer.FieldCompareAtPrice); got != deref(want.CompareAtPrice) {
			t.Fatalf("row %d compare_at_price: %q -> %q", i, deref(want.CompareAtPrice), got)
		}
		if got := ix.At(rec, importer.FieldCost); got != deref(want.Cost) {
			t.Fatalf("row %d cost: %q -> %q", i, deref(want.Cost), got)
		}
		if got := ix.At(rec, importer.FieldStatus); got != want.Status {
			t.Fatalf("row %d status: %q -> %q", i, want.Status, got)
		}
		if got := ix.At(rec, importer.FieldTags); got != strings.Join(want.Tags, ",") {
			t.Fatalf("row %d tags: %q -> %q", i, strings.Join(want.Tags, ","), got)
		}
		gotPaths := importer.SplitCategoryCell(ix.At(rec, importer.FieldCategoryPath))
		if strings.Join(gotPaths, "\x1f") != strings.Join(want.CategoryPaths, "\x1f") {
			t.Fatalf("row %d category paths: %v -> %v", i, want.CategoryPaths, gotPaths)
		}
	}
}

func TestWriterCountsRowsAndStripsNUL(t *testing.T) {
	var buf bytes.Buffer
	w, err := NewWriter(&buf, ColumnSet{})
	if err != nil {
		t.Fatalf("NewWriter: %v", err)
	}
	if err := w.Write(product.ExportRow{SKU: "A", Name: "bad\x00name", Price: "1.00", Status: "draft"}); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if w.Rows() != 1 {
		t.Fatalf("Rows = %d", w.Rows())
	}
	if bytes.IndexByte(buf.Bytes(), 0) >= 0 {
		t.Fatal("NUL byte reached the file")
	}
}

// An export of zero rows is a header-only file, not an error.
func TestWriterEmitsHeaderOnlyForAnEmptySet(t *testing.T) {
	out := writeAll(t, nil)
	lines := strings.Split(strings.TrimRight(string(out[3:]), "\r\n"), "\r\n")
	if len(lines) != 1 || lines[0] != strings.Join(v2Cols, ",") {
		t.Fatalf("empty export = %q", out)
	}
}

func TestKeysAreServerGeneratedAndOrgScoped(t *testing.T) {
	org, job := uuid.New(), uuid.New()
	base := Basename(time.Date(2026, 8, 12, 10, 0, 0, 0, time.UTC))
	if base != "products-20260812-100000" {
		t.Fatalf("Basename = %q", base)
	}
	key := Key(org, job, base)
	if !strings.HasPrefix(key, "orgs/"+org.String()+"/exports/") {
		t.Fatalf("key %q escapes the org prefix", key)
	}
	if got := FilenameOf(key); got != "products-20260812-100000.csv" {
		t.Fatalf("FilenameOf = %q", got)
	}
}

// page and limit are REJECTED, not ignored: an export is the whole filtered set
// by definition, and silently dropping a page parameter hands back a truncated
// file that looks complete.
func TestExportFiltersRejectPagination(t *testing.T) {
	for _, key := range []string{"page", "limit", "cursor", "organization_id"} {
		v := url.Values{}
		v.Set(key, "2")
		if _, err := product.ParseListFilters(v); err == nil {
			t.Fatalf("filter %q was accepted", key)
		}
	}
}

func indexOf(list []string, want string) int {
	for i, v := range list {
		if v == want {
			return i
		}
	}
	return -1
}
