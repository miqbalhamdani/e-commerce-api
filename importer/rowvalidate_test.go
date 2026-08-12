package importer

import (
	"strings"
	"testing"
)

func indexFor(t *testing.T, headers []string, pairs ...string) Index {
	t.Helper()
	ix, err := BuildIndex(headers, mapping(pairs...))
	if err != nil {
		t.Fatalf("BuildIndex: %v", err)
	}
	return ix
}

func fullIndex(t *testing.T) Index {
	t.Helper()
	return indexFor(t,
		[]string{"Name", "SKU", "Description", "Price", "Compare", "Cost", "Status", "Tags", "Category"},
		"Name", FieldName, "SKU", FieldSKU, "Description", FieldDescription,
		"Price", FieldPrice, "Compare", FieldCompareAtPrice, "Cost", FieldCost,
		"Status", FieldStatus, "Tags", FieldTags, "Category", FieldCategoryPath)
}

func TestValidateRowHappyPath(t *testing.T) {
	ix := fullIndex(t)
	rec := []string{"Blue T-Shirt", "TSHIRT-BLU-M", "<p>Soft</p>", "19.99", "24.99", "8.00",
		"Active", "summer, sale, summer", "Apparel > Men > T-Shirts|Sale"}

	res := validateRow(2, rec, ix)
	if !res.OK() {
		t.Fatalf("unexpected errors: %+v", res.Errors)
	}
	in := res.Input
	if in.Name != "Blue T-Shirt" || in.SKU != "TSHIRT-BLU-M" || in.SKUKey != "tshirt-blu-m" {
		t.Fatalf("identity fields wrong: %+v", in)
	}
	if in.Price != "19.99" || in.CompareAtPrice == nil || *in.CompareAtPrice != "24.99" {
		t.Fatalf("money wrong: %+v", in)
	}
	// Status is case-insensitive: a spreadsheet round trip routinely title-cases it.
	if in.Status != "active" {
		t.Fatalf("status = %q", in.Status)
	}
	if strings.Join(in.Tags, "|") != "summer|sale" {
		t.Fatalf("tags = %v (want trimmed and de-duplicated)", in.Tags)
	}
	if strings.Join(in.CategoryPaths, "||") != "Apparel > Men > T-Shirts||Sale" {
		t.Fatalf("category paths = %v", in.CategoryPaths)
	}
	// Description is sanitised by the products feature's own sanitiser through
	// the seam, not by a second copy.
	if in.Description == nil || *in.Description != "<p>Soft</p>" {
		t.Fatalf("description = %v", in.Description)
	}
}

func TestValidateRowSanitizesDescriptionThroughTheSeam(t *testing.T) {
	ix := fullIndex(t)
	rec := []string{"N", "A-1", `<img src=x onerror=alert(1)><script>alert(2)</script><p>ok</p>`,
		"1.00", "", "", "", "", ""}
	res := validateRow(2, rec, ix)
	if !res.OK() {
		t.Fatalf("errors: %+v", res.Errors)
	}
	got := ""
	if res.Input.Description != nil {
		got = *res.Input.Description
	}
	for _, forbidden := range []string{"<script", "onerror", "<img"} {
		if strings.Contains(strings.ToLower(got), forbidden) {
			t.Fatalf("sanitiser let %q through: %q", forbidden, got)
		}
	}
	if !strings.Contains(got, "<p>ok</p>") {
		t.Fatalf("sanitiser dropped safe markup: %q", got)
	}
}

func TestValidateRowCollectsEveryProblem(t *testing.T) {
	ix := fullIndex(t)
	rec := []string{"", "bad sku!", "", "-2", "1.234", "abc", "published", "", ""}
	res := validateRow(3, rec, ix)
	if res.OK() {
		t.Fatal("expected errors")
	}

	byField := map[string]string{}
	for _, e := range res.Errors {
		if e.Field != nil {
			byField[*e.Field] = e.Issue
		}
		if e.RowNumber != 3 {
			t.Fatalf("row number = %d, want 3", e.RowNumber)
		}
	}
	want := map[string]string{
		FieldName:           IssueRequired,
		FieldSKU:            IssueSKUPattern,
		FieldPrice:          IssueNegativeValue,
		FieldCompareAtPrice: IssueInvalidNumber,
		FieldCost:           IssueInvalidNumber,
		FieldStatus:         IssueUnsupportedValue,
	}
	for field, issue := range want {
		if byField[field] != issue {
			t.Fatalf("field %s: issue %q, want %q (all: %v)", field, byField[field], issue, byField)
		}
	}
}

func TestValidateRowDefaults(t *testing.T) {
	ix := indexFor(t, []string{"Name", "SKU", "Price"},
		"Name", FieldName, "SKU", FieldSKU, "Price", FieldPrice)

	res := validateRow(2, []string{"N", "A-1", ""}, ix)
	if !res.OK() {
		t.Fatalf("errors: %+v", res.Errors)
	}
	// An empty price cell means 0, an unmapped status means draft, and an
	// unmapped category column leaves the product's categories alone.
	if res.Input.Price != "0" {
		t.Fatalf("price = %q, want 0", res.Input.Price)
	}
	if res.Input.Status != "draft" {
		t.Fatalf("status = %q, want draft", res.Input.Status)
	}
	if res.Input.HasCategoryColumn {
		t.Fatal("unmapped category column must not clear categories")
	}
}

// A mapped-but-empty category cell CLEARS the product's categories; an unmapped
// column leaves them alone. Conflating the two would make a partial import
// silently destroy category links.
func TestMappedEmptyCategoryCellClearsCategories(t *testing.T) {
	ix := indexFor(t, []string{"Name", "SKU", "Category"},
		"Name", FieldName, "SKU", FieldSKU, "Category", FieldCategoryPath)
	res := validateRow(2, []string{"N", "A-1", ""}, ix)
	if !res.Input.HasCategoryColumn {
		t.Fatal("mapped category column not recorded")
	}
	if len(res.Input.CategoryPaths) != 0 {
		t.Fatalf("paths = %v, want none", res.Input.CategoryPaths)
	}
}

func TestRowErrorsAreCappedWithAMarker(t *testing.T) {
	var res rowResult
	for i := 0; i < 40; i++ {
		res.addError(7, nil, nil, "v", IssueRequired, "nope")
	}
	if len(res.Errors) != MaxRowErrors {
		t.Fatalf("errors = %d, want %d", len(res.Errors), MaxRowErrors)
	}
	last := res.Errors[len(res.Errors)-1]
	if last.Issue != IssueTooManyFieldErrors {
		t.Fatalf("last issue = %q, want %q", last.Issue, IssueTooManyFieldErrors)
	}
}

func TestTruncateValueStaysValidUTF8(t *testing.T) {
	long := strings.Repeat("é", 300)
	got := truncateValue(long)
	if len(got) > 210 {
		t.Fatalf("truncated to %d bytes", len(got))
	}
	for _, r := range got {
		if r == 0xFFFD {
			t.Fatal("truncation split a rune")
		}
	}
	if truncateValue("short") != "short" {
		t.Fatal("short value was altered")
	}
}

func TestSplitCategoryCellAndParsePath(t *testing.T) {
	got := SplitCategoryCell(" Apparel > Men | Sale | ")
	if strings.Join(got, ";") != "Apparel > Men;Sale" {
		t.Fatalf("SplitCategoryCell = %v", got)
	}
	if got := ParseCategoryPath("  Apparel >> Men  >  T-Shirts "); strings.Join(got, "|") != "Apparel|Men|T-Shirts" {
		t.Fatalf("ParseCategoryPath = %v", got)
	}
	if len(SplitCategoryCell("   ")) != 0 {
		t.Fatal("blank cell produced a path")
	}
}
