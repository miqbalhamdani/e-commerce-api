package product

import (
	"errors"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"

	"github.com/escape/e-commerce-api/web"
)

// parse is the shared subject: build a GET /products request from a raw query
// string and run it through the real parser.
func parse(t *testing.T, rawQuery string) (ListQuery, error) {
	t.Helper()
	r := httptest.NewRequest("GET", "/v1/products?"+rawQuery, nil)
	return ParseListQuery(r)
}

// apiErr unwraps the *web.APIError the parser is contractually required to
// return, and fails the test when the error is anything else.
func apiErr(t *testing.T, err error) *web.APIError {
	t.Helper()
	if err == nil {
		t.Fatal("want an error, got nil")
	}
	var e *web.APIError
	if !errors.As(err, &e) {
		t.Fatalf("error %v is not a *web.APIError", err)
	}
	return e
}

// firstIssue pulls the single {field, issue} out of a VALIDATION_ERROR details
// array. The array form is normative (foundation contract §7).
func firstIssue(t *testing.T, e *web.APIError) web.FieldIssue {
	t.Helper()
	issues, ok := e.Details.([]web.FieldIssue)
	if !ok {
		t.Fatalf("details %#v is not a []web.FieldIssue; VALIDATION_ERROR details must be an ARRAY", e.Details)
	}
	if len(issues) == 0 {
		t.Fatal("details array is empty")
	}
	return issues[0]
}

// ---------------------------------------------------------------------------
// The sort whitelist — the only non-parameterizable input in the feature.
// ---------------------------------------------------------------------------

// The closed set must not silently grow. If someone adds a key they must also
// add it to the contract doc, and this test is the tripwire that makes them.
func TestSortWhitelistIsClosed(t *testing.T) {
	got := SortKeys()
	sort.Strings(got)
	want := []string{"created_at", "name", "price", "relevance", "updated_at"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("sort whitelist = %v, want %v (update docs/design/products-contract.md too)", got, want)
	}
}

// Every fragment that can ever reach ORDER BY is assembled from map values and
// the two direction constants. Nothing derived from a request may appear.
func TestOrderByIsBuiltOnlyFromConstants(t *testing.T) {
	for _, key := range SortKeys() {
		for _, desc := range []bool{false, true} {
			dir := dirASC
			if desc {
				dir = dirDESC
			}
			q := ListQuery{SortKey: key, SortDir: dir, Desc: desc}
			frag := q.orderBy()
			if !strings.HasSuffix(frag, ", p.id "+dir) {
				t.Errorf("%s %s: %q has no id tiebreaker in the same direction", key, dir, frag)
			}
			if !strings.HasPrefix(frag, sortable[key].expr) {
				t.Errorf("%s: fragment %q does not start with the whitelisted expression", key, frag)
			}
		}
	}
}

func TestParseSort(t *testing.T) {
	tests := []struct {
		name    string
		query   string
		wantKey string
		wantDir string
		wantErr string // "" == no error, else the expected issue
	}{
		{"default with no q is -updated_at", "", "updated_at", dirDESC, ""},
		{"default with q is relevance", "q=shirt", "relevance", dirDESC, ""},
		{"ascending name", "sort=name", "name", dirASC, ""},
		{"descending name", "sort=-name", "name", dirDESC, ""},
		{"price asc", "sort=price", "price", dirASC, ""},
		{"created_at desc", "sort=-created_at", "created_at", dirDESC, ""},
		{"updated_at asc", "sort=updated_at", "updated_at", dirASC, ""},
		{"relevance with q", "q=shirt&sort=-relevance", "relevance", dirDESC, ""},
		{"relevance without q is rejected", "sort=relevance", "", "", "unsupported_value"},
		{"unknown key is rejected, never defaulted", "sort=sku", "", "", "unsupported_value"},
		{"injection attempt is rejected", "sort=name%3BDROP%20TABLE%20products", "", "", "unsupported_value"},
		{"injection attempt via desc prefix", "sort=-price)%20UNION%20SELECT", "", "", "unsupported_value"},
		{"case is significant", "sort=NAME", "", "", "unsupported_value"},
		{"empty desc marker alone", "sort=-", "", "", "unsupported_value"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			q, err := parse(t, tt.query)
			if tt.wantErr != "" {
				e := apiErr(t, err)
				if e.Code != web.CodeValidation {
					t.Fatalf("code = %s, want %s", e.Code, web.CodeValidation)
				}
				issue := firstIssue(t, e)
				if issue.Field != "sort" || issue.Issue != tt.wantErr {
					t.Fatalf("issue = %+v, want {sort %s}", issue, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if q.SortKey != tt.wantKey || q.SortDir != tt.wantDir {
				t.Fatalf("sort = %s %s, want %s %s", q.SortKey, q.SortDir, tt.wantKey, tt.wantDir)
			}
			// Whatever the parser produced must resolve in the closed map.
			if _, ok := sortable[q.SortKey]; !ok {
				t.Fatalf("parser produced sort key %q that is not in the whitelist", q.SortKey)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// Filters
// ---------------------------------------------------------------------------

func TestParseListQueryFilters(t *testing.T) {
	tests := []struct {
		name  string
		query string
		check func(*testing.T, ListQuery)
	}{
		{"defaults", "", func(t *testing.T, q ListQuery) {
			if q.Page != 1 || q.Limit != 25 {
				t.Errorf("page/limit = %d/%d, want 1/25", q.Page, q.Limit)
			}
			if q.Q != "" || q.Status != nil || q.CategoryID != nil ||
				q.PriceMin != nil || q.PriceMax != nil || len(q.Tags) != 0 {
				t.Errorf("unfiltered query is not empty: %+v", q)
			}
		}},
		{"q is trimmed", "q=%20%20shirt%20%20", func(t *testing.T, q ListQuery) {
			if q.Q != "shirt" {
				t.Errorf("q = %q, want %q", q.Q, "shirt")
			}
		}},
		{"status filter", "status=archived", func(t *testing.T, q ListQuery) {
			if q.Status == nil || *q.Status != StatusArchived {
				t.Errorf("status = %v", q.Status)
			}
		}},
		{"price range", "price_min=10&price_max=99.99", func(t *testing.T, q ListQuery) {
			if q.PriceMin == nil || *q.PriceMin != "10" {
				t.Errorf("price_min = %v", q.PriceMin)
			}
			if q.PriceMax == nil || *q.PriceMax != "99.99" {
				t.Errorf("price_max = %v", q.PriceMax)
			}
		}},
		{"tags are split, trimmed and de-duplicated", "tags=summer,%20cotton%20,summer", func(t *testing.T, q ListQuery) {
			if len(q.Tags) != 2 || q.Tags[0] != "summer" || q.Tags[1] != "cotton" {
				t.Errorf("tags = %v, want [summer cotton]", q.Tags)
			}
		}},
		{"empty tag segments are dropped", "tags=a,,,b", func(t *testing.T, q ListQuery) {
			if len(q.Tags) != 2 {
				t.Errorf("tags = %v, want 2 entries", q.Tags)
			}
		}},
		{"category_id parses", "category_id=6ba7b810-9dad-11d1-80b4-00c04fd430c8", func(t *testing.T, q ListQuery) {
			if q.CategoryID == nil || q.CategoryID.String() != "6ba7b810-9dad-11d1-80b4-00c04fd430c8" {
				t.Errorf("category_id = %v", q.CategoryID)
			}
		}},
		{"limit 100 is allowed", "limit=100", func(t *testing.T, q ListQuery) {
			if q.Limit != 100 {
				t.Errorf("limit = %d", q.Limit)
			}
		}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			q, err := parse(t, tt.query)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			tt.check(t, q)
		})
	}
}

func TestParseListQueryRejections(t *testing.T) {
	tests := []struct {
		name      string
		query     string
		wantField string
		wantIssue string
	}{
		{"q too long", "q=" + strings.Repeat("a", MaxQueryChars+1), "q", "too_long"},
		{"category_id not a uuid", "category_id=not-a-uuid", "category_id", "invalid_uuid"},
		{"unknown status", "status=deleted", "status", "unsupported_value"},
		{"status is case sensitive", "status=Active", "status", "unsupported_value"},
		{"negative price_min", "price_min=-1", "price_min", "unsupported_value"},
		{"three decimal places", "price_max=1.234", "price_max", "unsupported_value"},
		{"non numeric price", "price_min=abc", "price_min", "unsupported_value"},
		{"leading zero price", "price_min=01.00", "price_min", "unsupported_value"},
		{"min greater than max", "price_min=20&price_max=10", "price_min", "too_large"},
		{"tag too long", "tags=" + strings.Repeat("t", MaxTagChars+1), "tags", "too_long"},
		{"limit not in the closed set", "limit=26", "limit", "unsupported_value"},
		{"limit zero", "limit=0", "limit", "unsupported_value"},
		{"page zero", "page=0", "page", "must_be_positive_integer"},
		{"page negative", "page=-3", "page", "must_be_positive_integer"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := parse(t, tt.query)
			e := apiErr(t, err)
			if e.Status != 400 || e.Code != web.CodeValidation {
				t.Fatalf("status/code = %d/%s, want 400/VALIDATION_ERROR", e.Status, e.Code)
			}
			issue := firstIssue(t, e)
			if issue.Field != tt.wantField || issue.Issue != tt.wantIssue {
				t.Fatalf("issue = %+v, want {%s %s}", issue, tt.wantField, tt.wantIssue)
			}
		})
	}
}

// price_min == price_max is a legitimate exact-price filter, not an error.
func TestEqualPriceBoundsAreAccepted(t *testing.T) {
	q, err := parse(t, "price_min=19.99&price_max=19.99")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if *q.PriceMin != *q.PriceMax {
		t.Fatal("bounds diverged")
	}
}

func TestCentsOf(t *testing.T) {
	tests := []struct {
		in   string
		want int64
	}{
		{"0", 0},
		{"1", 100},
		{"19.99", 1999},
		{"19.9", 1990},
		{"100", 10000},
		{"20", 2000},
		{"9999999999.99", 999999999999},
	}
	for _, tt := range tests {
		if got := centsOf(tt.in); got != tt.want {
			t.Errorf("centsOf(%q) = %d, want %d", tt.in, got, tt.want)
		}
	}
	// The comparison must be numeric, not lexicographic: "100" > "20".
	if !decimalGreater("100", "20") {
		t.Error("decimalGreater(100, 20) = false; the comparison is lexicographic")
	}
	if decimalGreater("19.99", "19.99") {
		t.Error("equal values compared as greater")
	}
}
