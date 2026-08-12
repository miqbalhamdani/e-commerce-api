package importer

import (
	"bytes"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
)

// nopCloser turns a Reader into the ReadCloser NewScanner wants.
type nopCloser struct{ io.Reader }

func (nopCloser) Close() error { return nil }

func scannerOver(t *testing.T, body string) *Scanner {
	t.Helper()
	sc, err := NewScanner(nopCloser{strings.NewReader(body)})
	if err != nil {
		t.Fatalf("NewScanner: %v", err)
	}
	return sc
}

// ---------------------------------------------------------------------------
// Formula injection — the pair that makes EXP-T02 possible
// ---------------------------------------------------------------------------

func TestEscapeFormula(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{"plain", "Blue T-Shirt", "Blue T-Shirt"},
		{"empty", "", ""},
		{"equals", `=cmd|'/c calc'!A1`, `'=cmd|'/c calc'!A1`},
		{"plus", "+1234", "'+1234"},
		{"minus", "-Sale item", "'-Sale item"},
		{"at", "@SUM(A1)", "'@SUM(A1)"},
		{"tab", "\tindented", "'\tindented"},
		{"cr", "\rreturn", "'\rreturn"},
		{"hyphen inside is safe", "Blue-Shirt", "Blue-Shirt"},
		{"apostrophe then letter is untouched", "'tis", "'tis"},
		{"apostrophe then danger is doubled", "'-Sale", "''-Sale"},
		{"apostrophe then apostrophe is doubled", "''-Sale", "'''-Sale"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := EscapeFormula(tc.in); got != tc.want {
				t.Fatalf("EscapeFormula(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

// TestFormulaEscapeIsExactlyInvertible is the property EXP-T02 rests on.
//
// Escaping without the paired strip is how most CSV exporters get this wrong:
// it silently corrupts every value beginning with -, +, = or @ on every round
// trip. This test is what stops that regression.
func TestFormulaEscapeIsExactlyInvertible(t *testing.T) {
	values := []string{
		"", "a", "Blue T-Shirt", "-Sale item", "+1", "=1+1", "@here", "\tx", "\rx",
		"'", "'a", "'-x", "''-x", "'''-x", "'=x", "'@x", "'+x", "'\tx",
		"--double", "price: -2", "Ünïcödé", "a,b", `quote"inside`,
	}
	for _, v := range values {
		if got := StripFormulaGuard(EscapeFormula(v)); got != v {
			t.Fatalf("round trip of %q produced %q", v, got)
		}
	}
}

func TestStripFormulaGuardLeavesInnocentApostrophes(t *testing.T) {
	for _, v := range []string{"'tis", "'", "O'Brien", "don't"} {
		if got := StripFormulaGuard(v); got != v {
			t.Fatalf("StripFormulaGuard(%q) = %q, want unchanged", v, got)
		}
	}
}

// ---------------------------------------------------------------------------
// Content sniffing (IMP-T06's "not a CSV" half, §10.4)
// ---------------------------------------------------------------------------

func TestSniffCSVRejectsBinaryAndArchives(t *testing.T) {
	tests := []struct {
		name string
		head []byte
		want string
	}{
		{"gzip", []byte{0x1F, 0x8B, 0x08, 0x00, 0, 0, 0, 0}, "gzip"},
		{"zip", []byte("PK\x03\x04rest"), "zip"},
		{"pdf", []byte("%PDF-1.7"), "pdf"},
		{"elf", []byte{0x7F, 'E', 'L', 'F', 2, 1}, "elf"},
		{"pe", []byte("MZ\x90\x00"), "pe"},
		{"utf16le", []byte{0xFF, 0xFE, 's', 0}, "utf-16le"},
		{"utf16be", []byte{0xFE, 0xFF, 0, 's'}, "utf-16be"},
		{"legacy xls", []byte{0xD0, 0xCF, 0x11, 0xE0}, "ole2"},
		{"nul bytes", []byte("sku,name\x00\x00\x00"), "binary"},
		{"empty", nil, "empty"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			detected, err := SniffCSV(tc.head)
			if !errors.Is(err, ErrNotText) {
				t.Fatalf("SniffCSV(%s) err = %v, want ErrNotText", tc.name, err)
			}
			if detected != tc.want {
				t.Fatalf("detected = %q, want %q", detected, tc.want)
			}
		})
	}
}

func TestSniffCSVAcceptsPlainAndBOMedText(t *testing.T) {
	for _, body := range []string{
		"sku,name\nA,B\n",
		"\ufeffsku,name\r\nA,B\r\n",
		"sku;name\nÜ,ö\n",
	} {
		if _, err := SniffCSV([]byte(body)); err != nil {
			t.Fatalf("SniffCSV(%q) = %v, want nil", body, err)
		}
	}
}

// A gzip payload must be REFUSED, never decompressed with a limit.
func TestScannerRefusesCompressedPayload(t *testing.T) {
	_, err := NewScanner(nopCloser{bytes.NewReader([]byte{0x1F, 0x8B, 0x08, 0, 0, 0, 0, 0, 0, 0})})
	if !errors.Is(err, ErrNotText) {
		t.Fatalf("NewScanner over gzip = %v, want ErrNotText", err)
	}
}

// ---------------------------------------------------------------------------
// Delimiter detection
// ---------------------------------------------------------------------------

func TestSniffDelimiter(t *testing.T) {
	tests := []struct {
		name string
		head string
		want rune
	}{
		{"comma", "sku,name,price\n", ','},
		{"semicolon", "sku;name;price\n", ';'},
		{"tab", "sku\tname\tprice\n", '\t'},
		{"pipe", "sku|name|price\n", '|'},
		{"comma wins a tie", "sku,name\n", ','},
		{"quoted commas do not count", `sku;"a,b,c,d,e";name` + "\n", ';'},
		{"single column defaults to comma", "sku\n", ','},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := SniffDelimiter([]byte(tc.head)); got != tc.want {
				t.Fatalf("SniffDelimiter = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestScannerDetectsSemicolonFile(t *testing.T) {
	sc := scannerOver(t, "sku;name;price\nA-1;Widget;9.99\n")
	if got := sc.Delimiter(); got != ';' {
		t.Fatalf("delimiter = %q", got)
	}
	if got := strings.Join(sc.Header(), "|"); got != "sku|name|price" {
		t.Fatalf("header = %q", got)
	}
	rec, err := sc.Next()
	if err != nil {
		t.Fatalf("Next: %v", err)
	}
	if rec[1] != "Widget" {
		t.Fatalf("rec = %v", rec)
	}
}

// ---------------------------------------------------------------------------
// Row numbering — the off-by-one everybody ships
// ---------------------------------------------------------------------------

// The header is row 1 and the first data row is row 2, counted as RECORDS so a
// quoted embedded newline does not shift every subsequent number.
func TestScannerRowNumbersAreSpreadsheetRows(t *testing.T) {
	body := "sku,name\r\n" +
		"A-1,First\r\n" +
		"A-2,\"Multi\nline\nname\"\r\n" +
		"A-3,Third\r\n"
	sc := scannerOver(t, body)
	if sc.Row() != 1 {
		t.Fatalf("header row = %d, want 1", sc.Row())
	}

	want := []struct {
		row int
		sku string
	}{{2, "A-1"}, {3, "A-2"}, {4, "A-3"}}
	for _, w := range want {
		rec, err := sc.Next()
		if err != nil {
			t.Fatalf("Next: %v", err)
		}
		if sc.Row() != w.row || rec[0] != w.sku {
			t.Fatalf("got row %d sku %q, want row %d sku %q", sc.Row(), rec[0], w.row, w.sku)
		}
	}
	if _, err := sc.Next(); !errors.Is(err, io.EOF) {
		t.Fatalf("expected EOF, got %v", err)
	}
}

func TestScannerStripsBOMAndPreservesEmbeddedNewlines(t *testing.T) {
	sc := scannerOver(t, "\ufeffsku,name\r\nA-1,\"two\nlines\"\r\n")
	if sc.Header()[0] != "sku" {
		t.Fatalf("BOM not stripped: header[0] = %q", sc.Header()[0])
	}
	rec, err := sc.Next()
	if err != nil {
		t.Fatalf("Next: %v", err)
	}
	if rec[1] != "two\nlines" {
		t.Fatalf("embedded newline lost: %q", rec[1])
	}
}

func TestScannerReportsWrongFieldCountAsARowError(t *testing.T) {
	sc := scannerOver(t, "sku,name,price\nA-1,Widget\nA-2,Widget,1.00\n")
	_, err := sc.Next()
	var rerr *RecordError
	if !errors.As(err, &rerr) || rerr.Issue != IssueWrongFieldCount {
		t.Fatalf("err = %v, want wrong_field_count", err)
	}
	if rerr.RowNumber != 2 {
		t.Fatalf("row = %d, want 2", rerr.RowNumber)
	}
	// The scan continues: one bad row does not end the import.
	rec, err := sc.Next()
	if err != nil {
		t.Fatalf("Next after bad row: %v", err)
	}
	if rec[0] != "A-2" {
		t.Fatalf("rec = %v", rec)
	}
}

func TestScannerReportsUnbalancedQuote(t *testing.T) {
	sc := scannerOver(t, "sku,name\nA-1,\"never closed\n,,,\n")
	_, err := sc.Next()
	var rerr *RecordError
	if !errors.As(err, &rerr) {
		// encoding/csv may surface this at EOF; either way it must not be a
		// silent success.
		if err == nil {
			t.Fatal("unbalanced quote accepted")
		}
		return
	}
	if rerr.Issue != IssueUnsupportedValue && rerr.Issue != IssueWrongFieldCount {
		t.Fatalf("issue = %q", rerr.Issue)
	}
}

func TestScannerRejectsEmptyFileAndTooManyColumns(t *testing.T) {
	if _, err := NewScanner(nopCloser{strings.NewReader("")}); err == nil {
		t.Fatal("empty file accepted")
	}
	wide := make([]string, MaxColumns+1)
	for i := range wide {
		wide[i] = fmt.Sprintf("c%d", i)
	}
	_, err := NewScanner(nopCloser{strings.NewReader(strings.Join(wide, ",") + "\n")})
	var rerr *RecordError
	if !errors.As(err, &rerr) || rerr.Issue != IssueTooLong {
		t.Fatalf("err = %v, want too_long", err)
	}
}

// ---------------------------------------------------------------------------
// Resume (IMP-T08's scanner half)
// ---------------------------------------------------------------------------

func TestScannerSkipToResumesAtTheRightRow(t *testing.T) {
	var b strings.Builder
	b.WriteString("sku,name\n")
	for i := 1; i <= 20; i++ {
		fmt.Fprintf(&b, "SKU-%d,Name %d\n", i, i)
	}
	sc := scannerOver(t, b.String())
	// resume_after_row = 12 means rows 2..12 are committed; the next row is 13.
	if err := sc.SkipTo(12); err != nil {
		t.Fatalf("SkipTo: %v", err)
	}
	rec, err := sc.Next()
	if err != nil {
		t.Fatalf("Next: %v", err)
	}
	if sc.Row() != 13 || rec[0] != "SKU-12" {
		t.Fatalf("resumed at row %d sku %q, want row 13 sku SKU-12", sc.Row(), rec[0])
	}
}

// ---------------------------------------------------------------------------
// Counting (IMP-T06)
// ---------------------------------------------------------------------------

func TestCountCountsRecordsNotLines(t *testing.T) {
	body := "sku,name\nA-1,\"a\nb\nc\"\nA-2,plain\n"
	res, err := Count(nopCloser{strings.NewReader(body)}, "sku")
	if err != nil {
		t.Fatalf("Count: %v", err)
	}
	if res.TotalRows != 2 {
		t.Fatalf("TotalRows = %d, want 2", res.TotalRows)
	}
	if strings.Join(res.SKUs, ",") != "a-1,a-2" {
		t.Fatalf("SKUs = %v", res.SKUs)
	}
}

// IMP-T06: a file over the row cap is rejected, and the scan ABORTS at the cap
// rather than counting to the end of a five-million-row file.
func TestCountAbortsOverTheRowCap(t *testing.T) {
	var b strings.Builder
	b.WriteString("sku,name\n")
	for i := 0; i < MaxRows+10; i++ {
		fmt.Fprintf(&b, "SKU-%d,Name\n", i)
	}
	res, err := Count(nopCloser{strings.NewReader(b.String())}, "sku")
	if !errors.Is(err, ErrTooManyRowsScan) {
		t.Fatalf("err = %v, want ErrTooManyRowsScan", err)
	}
	if res.TotalRows != MaxRows+1 {
		t.Fatalf("aborted at %d rows, want %d", res.TotalRows, MaxRows+1)
	}
}

// IMP-T05's memory argument, unit half: the scanner must not retain the file.
// A 50 000-row stream is read end to end while the only growing structure is
// the caller's own SKU slice.
func TestScannerHoldsBoundedMemoryOver50kRows(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping 50k-row scan in -short mode")
	}
	const rows = MaxRows
	body := generateCSV(rows)
	if len(body) < 1<<20 {
		t.Fatalf("fixture is suspiciously small: %d bytes", len(body))
	}

	sc, err := NewScanner(nopCloser{strings.NewReader(body)})
	if err != nil {
		t.Fatalf("NewScanner: %v", err)
	}
	n := 0
	var lastPtr *string
	for {
		rec, err := sc.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("row %d: %v", n, err)
		}
		// ReuseRecord must genuinely reuse the slice: a fresh []string per row
		// is exactly the allocation pattern that turns this into a whole-file
		// buffer.
		if lastPtr != nil && &rec[0] != lastPtr {
			t.Fatal("csv.Reader allocated a new record: ReuseRecord is not in effect")
		}
		lastPtr = &rec[0]
		n++
	}
	if n != rows {
		t.Fatalf("read %d rows, want %d", n, rows)
	}
}

// generateCSV builds an n-row fixture with the export column set.
func generateCSV(n int) string {
	var b strings.Builder
	b.Grow(n * 80)
	b.WriteString("sku,name,description,price,status,tags,category_paths\n")
	for i := 0; i < n; i++ {
		fmt.Fprintf(&b, "SKU-%06d,Product %d,A description for product %d,%d.99,active,\"bulk,generated\",\n",
			i, i, i, i%900+1)
	}
	return b.String()
}

// The scanner and encoding/csv must agree on what a record is, so the row
// numbers in the error report match what a spreadsheet shows.
func TestScannerAgreesWithEncodingCSVOnRecordCount(t *testing.T) {
	body := "sku,name\nA,\"x\ny\"\nB,\"q\"\"q\"\nC,z\n"
	r := csv.NewReader(strings.NewReader(body))
	all, err := r.ReadAll()
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	res, err := Count(nopCloser{strings.NewReader(body)}, "")
	if err != nil {
		t.Fatalf("Count: %v", err)
	}
	if res.TotalRows != len(all)-1 {
		t.Fatalf("Count = %d, encoding/csv = %d", res.TotalRows, len(all)-1)
	}
}
