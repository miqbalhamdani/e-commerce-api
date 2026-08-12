package product

import (
	"net/http"
	"net/url"
	"regexp"
	"strings"

	"github.com/google/uuid"

	"github.com/escape/e-commerce-api/web"
)

// Limits on the list surface. Each exists to bound a specific amplification.
const (
	MaxQueryChars = 200 // q DoS
	MaxTags       = 20  // tag array bomb
	MaxTagChars   = 50
	MaxCategoryID = 50 // category_ids per write
	MaxImageIDs   = 10
	MaxNameChars  = 200
	MaxSKUChars   = 64
)

// skuPattern is the accepted SKU alphabet. Deliberately narrow: a SKU is an
// identifier, not free text.
var skuPattern = regexp.MustCompile(`^[A-Za-z0-9._\-]+$`)

// decimalPattern accepts an unsigned decimal with at most two fractional
// digits, which is exactly what numeric(12,2) stores without rounding.
var decimalPattern = regexp.MustCompile(`^(0|[1-9][0-9]{0,9})(\.[0-9]{1,2})?$`)

// sortColumn is one entry of the closed sort whitelist.
//
// pgType is needed by the keyset predicate: the cursor value arrives from
// Redis as text and has to be bound back at the column's real type, or the
// comparison would be lexicographic and "100" would sort before "20".
type sortColumn struct {
	expr   string // SQL fragment. A compile-time constant.
	pgType string // the cast applied to the keyset bind. Also a constant.
}

// sortable is a closed map. Every value here is a compile-time constant; not
// one byte of it is derived from a request.
//
// ORDER BY cannot be parameterised, which makes `sort` the only genuine
// injection surface in this feature. The map plus the two direction constants
// below are the entire defence, and they are sufficient because the assembled
// fragment can only ever be built from values that appear literally in this
// file.
var sortable = map[string]sortColumn{
	"name":       {expr: "p.name", pgType: "text"},
	"price":      {expr: "p.price", pgType: "numeric"},
	"created_at": {expr: "p.created_at", pgType: "timestamptz"},
	"updated_at": {expr: "p.updated_at", pgType: "timestamptz"},
	"relevance":  {expr: "ts_rank_cd(p.search_vector, (SELECT tsq FROM q))", pgType: "real"},
}

// The only two direction values that can ever reach SQL. Note these are
// constants selected by a boolean, never a string taken from input.
const (
	dirASC  = "ASC"
	dirDESC = "DESC"
)

// SortKeys returns the whitelist keys, for the contract doc and for tests that
// assert the closed set has not silently grown.
func SortKeys() []string {
	out := make([]string, 0, len(sortable))
	for k := range sortable {
		out = append(out, k)
	}
	return out
}

// ListQuery is the validated, engine-neutral description of a list request.
//
// It is the contract between the handler and the Searcher seam. pgSearcher
// compiles it to SQL; a future meiliSearcher would compile it to a Meili
// filter expression. Neither the handler nor the hydration path knows which.
type ListQuery struct {
	Q          string
	CategoryID *uuid.UUID
	Status     *Status
	PriceMin   *string
	PriceMax   *string
	Tags       []string

	SortKey string // whitelist key, for the cache key and for tests
	SortDir string // dirASC or dirDESC
	Desc    bool

	Page  int
	Limit int
}

// sortCol returns the whitelist entry for the parsed key. Parsing guarantees
// the lookup hits.
func (q ListQuery) sortCol() sortColumn { return sortable[q.SortKey] }

// orderBy assembles the ORDER BY fragment.
//
// id is appended as a tiebreaker on every sort, in the same direction. Without
// it, keyset paging over a non-unique column like price or status silently
// skips and repeats rows across page boundaries.
func (q ListQuery) orderBy() string {
	return q.sortCol().expr + " " + q.SortDir + ", p.id " + q.SortDir
}

// ParseListQuery validates every query parameter of GET /products.
//
// It returns a ready 400 on the first structural problem. Nothing downstream
// re-validates, and nothing downstream needs to: after this function every
// field is either a bound parameter or a whitelist key.
func ParseListQuery(r *http.Request) (ListQuery, error) {
	v := r.URL.Query()
	out := ListQuery{Page: web.DefaultPage, Limit: web.DefaultLimit}

	page, err := web.ParsePage(r)
	if err != nil {
		return out, err
	}
	out.Page, out.Limit = page.Page, page.Limit

	return out, parseFilterValues(v, &out)
}

// parseFilterValues validates everything except page/limit.
//
// Split out of ParseListQuery so the CSV exporter can run the IDENTICAL parser
// over a request body's filter object (product/seam.go). Two parsers would mean
// an export silently covering a different set of rows than the list view that
// launched it — exactly the divergence EXP-T01 exists to catch.
func parseFilterValues(v url.Values, out *ListQuery) error {
	out.Q = strings.TrimSpace(v.Get("q"))
	if len(out.Q) > MaxQueryChars {
		return fieldIssue("q", "too_long")
	}

	if raw := strings.TrimSpace(v.Get("category_id")); raw != "" {
		id, err := uuid.Parse(raw)
		if err != nil {
			return fieldIssue("category_id", "invalid_uuid")
		}
		// Existence is enforced by the RLS-scoped EXISTS join, not by a
		// pre-check: a pre-check would tell the caller whether a uuid exists
		// in some other tenant.
		out.CategoryID = &id
	}

	if raw := strings.TrimSpace(v.Get("status")); raw != "" {
		s := Status(raw)
		if !s.Valid() {
			return fieldIssue("status", "unsupported_value")
		}
		out.Status = &s
	}

	for _, f := range []struct {
		name string
		dst  **string
	}{{"price_min", &out.PriceMin}, {"price_max", &out.PriceMax}} {
		raw := strings.TrimSpace(v.Get(f.name))
		if raw == "" {
			continue
		}
		if !decimalPattern.MatchString(raw) {
			return fieldIssue(f.name, "unsupported_value")
		}
		value := raw
		*f.dst = &value
	}
	if out.PriceMin != nil && out.PriceMax != nil && decimalGreater(*out.PriceMin, *out.PriceMax) {
		return fieldIssue("price_min", "too_large")
	}

	if raw := strings.TrimSpace(v.Get("tags")); raw != "" {
		seen := map[string]struct{}{}
		for _, t := range strings.Split(raw, ",") {
			t = strings.TrimSpace(t)
			if t == "" {
				continue
			}
			if len(t) > MaxTagChars {
				return fieldIssue("tags", "too_long")
			}
			if _, dup := seen[t]; dup {
				continue
			}
			seen[t] = struct{}{}
			out.Tags = append(out.Tags, t)
		}
		if len(out.Tags) > MaxTags {
			return fieldIssue("tags", "too_long")
		}
	}

	return parseSort(strings.TrimSpace(v.Get("sort")), out)
}

// parseSort resolves the sort parameter against the closed whitelist.
//
// An unknown key is a 400, never a silently applied default: a silent default
// hides a client typo forever, and a rejection is what proves in a test that
// the whitelist is actually doing its job.
func parseSort(raw string, out *ListQuery) error {
	if raw == "" {
		// Default is -updated_at, EXCEPT when the caller is searching and did
		// not ask for an order. A search that ignores relevance is not a
		// search.
		if out.Q != "" {
			out.SortKey, out.Desc = "relevance", true
		} else {
			out.SortKey, out.Desc = "updated_at", true
		}
		out.SortDir = dirDESC
		return nil
	}

	key := raw
	desc := false
	if strings.HasPrefix(key, "-") {
		key, desc = key[1:], true
	}
	if _, ok := sortable[key]; !ok {
		return fieldIssue("sort", "unsupported_value")
	}
	// relevance has no meaning without a tsquery: the CTE would have nothing
	// to rank against.
	if key == "relevance" && out.Q == "" {
		return fieldIssue("sort", "unsupported_value")
	}

	out.SortKey, out.Desc = key, desc
	// Two constants selected by a bool. The direction never comes from input.
	if desc {
		out.SortDir = dirDESC
	} else {
		out.SortDir = dirASC
	}
	return nil
}

// decimalGreater compares two strings already known to match decimalPattern.
// Comparing as fixed-point cents avoids float entirely.
func decimalGreater(a, b string) bool { return centsOf(a) > centsOf(b) }

// centsOf folds a validated decimal string into an integer number of cents.
// decimalPattern has already guaranteed the shape, so no error path is needed.
func centsOf(s string) int64 {
	whole, frac, _ := strings.Cut(s, ".")
	var n int64
	for _, c := range whole {
		n = n*10 + int64(c-'0')
	}
	frac = (frac + "00")[:2]
	return n*100 + int64(frac[0]-'0')*10 + int64(frac[1]-'0')
}
