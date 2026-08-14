package product

import (
	"errors"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

func issue(t *testing.T, err error) string {
	t.Helper()
	var fe *FieldError
	if !errors.As(err, &fe) {
		t.Fatalf("err = %v, want *FieldError", err)
	}
	return fe.Issue
}

func TestValidateNameAndSKU(t *testing.T) {
	if got, err := ValidateName("  Blue T-Shirt  "); err != nil || got != "Blue T-Shirt" {
		t.Fatalf("ValidateName = %q, %v", got, err)
	}
	if _, err := ValidateName("   "); issue(t, err) != "required" {
		t.Fatalf("blank name issue = %q", issue(t, err))
	}
	if _, err := ValidateName(strings.Repeat("a", MaxNameChars+1)); issue(t, err) != "too_long" {
		t.Fatal("over-long name accepted")
	}

	if got, err := ValidateSKU(" TSHIRT-BLU-M "); err != nil || got != "TSHIRT-BLU-M" {
		t.Fatalf("ValidateSKU = %q, %v", got, err)
	}
	for _, bad := range []string{"has space", "semi;colon", "slash/es", "quote\"", "unicode✓"} {
		if _, err := ValidateSKU(bad); err == nil {
			t.Fatalf("SKU %q accepted", bad)
		} else if issue(t, err) != "sku_pattern" {
			t.Fatalf("SKU %q issue = %q", bad, issue(t, err))
		}
	}
}

// The importer's validators must agree with the API's, byte for byte. If they
// diverge, a value the API rejects becomes a value the import accepts.
func TestSeamValidatorsAgreeWithTheAPIValidators(t *testing.T) {
	names := []string{"", "  ", "ok", strings.Repeat("x", MaxNameChars), strings.Repeat("x", MaxNameChars+1)}
	for _, n := range names {
		_, seamErr := ValidateName(n)
		apiIssues := checkName(strings.TrimSpace(n))
		if (seamErr != nil) != (len(apiIssues) > 0) {
			t.Fatalf("name %q: seam err = %v, api issues = %v", n, seamErr, apiIssues)
		}
	}
	skus := []string{"", "ok-1", "bad sku", strings.Repeat("s", MaxSKUChars+1)}
	for _, s := range skus {
		_, seamErr := ValidateSKU(s)
		apiIssues := checkSKU(strings.TrimSpace(s))
		if (seamErr != nil) != (len(apiIssues) > 0) {
			t.Fatalf("sku %q: seam err = %v, api issues = %v", s, seamErr, apiIssues)
		}
	}
}

func TestParseMoney(t *testing.T) {
	for _, ok := range []string{"0", "19.99", "1", "9999999999.99", " 5.50 "} {
		if got, err := ParseMoney(ok); err != nil {
			t.Fatalf("ParseMoney(%q) = %v", ok, err)
		} else if got != strings.TrimSpace(ok) {
			t.Fatalf("ParseMoney(%q) = %q", ok, got)
		}
	}
	// A negative value is reported as negative_value rather than the generic
	// invalid_number, because a leading '-' is the most common bad cell in a
	// real catalogue export and the user needs to be told why.
	if _, err := ParseMoney("-2"); issue(t, err) != "negative_value" {
		t.Fatalf("issue = %q", issue(t, err))
	}
	for _, bad := range []string{"1.234", "abc", "1,99", "1e3", "", "  "} {
		if _, err := ParseMoney(bad); err == nil {
			t.Fatalf("ParseMoney(%q) accepted", bad)
		}
	}
}

func TestNormalizeTagsAndParseStatus(t *testing.T) {
	got, err := NormalizeTags([]string{" a ", "b", "a", "", "c"})
	if err != nil {
		t.Fatalf("NormalizeTags: %v", err)
	}
	if strings.Join(got, ",") != "a,b,c" {
		t.Fatalf("tags = %v", got)
	}
	many := make([]string, MaxTags+1)
	for i := range many {
		many[i] = string(rune('a' + i%26))
	}
	// 21 distinct tags is over the cap; build them distinctly.
	many = nil
	for i := 0; i <= MaxTags; i++ {
		many = append(many, "t"+string(rune('a'+i)))
	}
	if _, err := NormalizeTags(many); err == nil {
		t.Fatal("over-long tag list accepted")
	}
	if _, err := NormalizeTags([]string{strings.Repeat("x", MaxTagChars+1)}); err == nil {
		t.Fatal("over-long tag accepted")
	}

	for raw, want := range map[string]Status{
		"draft": StatusDraft, "ACTIVE": StatusActive, " Archived ": StatusArchived,
	} {
		got, err := ParseStatus(raw)
		if err != nil || got != want {
			t.Fatalf("ParseStatus(%q) = %q, %v", raw, got, err)
		}
	}
	if _, err := ParseStatus("published"); issue(t, err) != "unsupported_value" {
		t.Fatal("unknown status accepted")
	}
}

// ParseListFilters must be the SAME parser GET /v1/products uses, so an export
// can never cover a different set than the list view that launched it.
func TestParseListFiltersMatchesParseListQuery(t *testing.T) {
	cases := []url.Values{
		{},
		{"q": {"tee"}},
		{"status": {"active"}, "price_min": {"10"}, "price_max": {"50"}},
		{"tags": {"summer,sale,summer"}},
		{"sort": {"-updated_at"}},
		{"q": {"tee"}, "sort": {"relevance"}},
	}
	for _, v := range cases {
		f, ferr := ParseListFilters(v)

		r, _ := http.NewRequest(http.MethodGet, "/v1/products?"+v.Encode(), nil)
		q, qerr := ParseListQuery(r)

		if (ferr != nil) != (qerr != nil) {
			t.Fatalf("%v: filters err = %v, query err = %v", v, ferr, qerr)
		}
		if ferr != nil {
			continue
		}
		if f.query.SortKey != q.SortKey || f.query.SortDir != q.SortDir {
			t.Fatalf("%v: sort %s/%s vs %s/%s", v,
				f.query.SortKey, f.query.SortDir, q.SortKey, q.SortDir)
		}
		if f.query.Q != q.Q || strings.Join(f.query.Tags, ",") != strings.Join(q.Tags, ",") {
			t.Fatalf("%v: filters diverged", v)
		}
	}
}

func TestParseListFiltersRejectsTheSameValuesTheListDoes(t *testing.T) {
	bad := []url.Values{
		{"status": {"published"}},
		{"price_min": {"1.234"}},
		{"price_max": {"-1"}},
		{"sort": {"organization_id"}},
		{"sort": {"relevance"}}, // relevance without q has nothing to rank
		{"category_id": {"not-a-uuid"}},
		{"price_min": {"50"}, "price_max": {"10"}},
		{"page": {"2"}},   // rejected, not clamped
		{"limit": {"25"}}, // an export is the whole set by definition
	}
	for _, v := range bad {
		if _, err := ParseListFilters(v); err == nil {
			t.Fatalf("accepted %v", v)
		}
	}
}

func TestListFiltersNormalizedAndValuesRoundTrip(t *testing.T) {
	v := url.Values{
		"q": {"tee"}, "status": {"active"}, "tags": {"summer,sale"},
		"price_min": {"10"}, "sort": {"-updated_at"},
	}
	f, err := ParseListFilters(v)
	if err != nil {
		t.Fatalf("ParseListFilters: %v", err)
	}
	norm := f.Normalized()
	if norm["q"] != "tee" || norm["status"] != "active" || norm["tags"] != "summer,sale" {
		t.Fatalf("Normalized = %v", norm)
	}
	if _, present := norm["price_max"]; present {
		t.Fatal("absent filters must be omitted, not stored as empty")
	}

	// The worker rebuilds filters from the stored jsonb by running them through
	// the parser again, so a hand-edited column cannot reach the SQL builder.
	again, err := ParseListFilters(f.Values())
	if err != nil {
		t.Fatalf("re-parse: %v", err)
	}
	if again.query.SortKey != f.query.SortKey || again.Q != f.Q {
		t.Fatalf("round trip changed the filters: %+v vs %+v", again, f)
	}
}

// StreamExport must refuse a ListFilters that never went through the parser:
// accepting one would mean unvalidated input reaching the ORDER BY builder.
func TestStreamExportRefusesUnparsedFilters(t *testing.T) {
	_, err := StreamExport(nil, nil, ListFilters{Q: "x"}, Cursor{}, 10, false, nil)
	if err == nil || !strings.Contains(err.Error(), "not parsed") {
		t.Fatalf("err = %v, want a refusal", err)
	}
}
