package product

import (
	"net/http"
	"net/url"
	"regexp"
	"strings"

	"github.com/google/uuid"

	"github.com/escape/e-commerce-api/curation"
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

	// Variant limits. MaxOptionNames and MaxVariants are FIXED ceilings that no
	// plan raises, so exceeding either is 422 LIMIT_EXCEEDED, never 402.
	MaxOptionNames       = 3
	MaxOptionNameChars   = 40
	MaxOptionValueChars  = 60
	MaxVariants          = 100
	MaxVariantIndexChars = 65536 // mirrors the products_variant_index_len CHECK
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
	// Built from curation's exported constants rather than a second copy of the
	// strings, so the alias, the expression and the cast can never drift from the
	// join that introduces them (featured-curation-contract.md §7.2).
	SortFeatured: {expr: curation.SortExpr, pgType: curation.SortPgType},
}

// SortFeatured is the one sort key that needs a join, a bespoke ORDER BY and the
// cold path. Named so the three special cases are greppable.
const SortFeatured = "featured"

// needsCurationJoin reports whether the assembled statement must carry
// curation.SortJoin. BOTH statement builders ask — search.go for the list and
// seam.go for the CSV export, or an export sorted by featured silently falls back
// to the default order.
func (q ListQuery) needsCurationJoin() bool { return q.SortKey == SortFeatured }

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

	// BrandID is ?brand_id=<uuid>. BrandNone is ?brand_id=none — "unbranded
	// only", a DIFFERENT predicate from BrandID == nil, which means "no brand
	// filter at all".
	BrandID   *uuid.UUID
	BrandNone bool

	// HasVariants and Featured are tri-state: nil = no filter, else the value.
	HasVariants *bool
	Featured    *bool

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
	// featured has a documented secondary key (docs/02 §934) and NULLS LAST in
	// both directions, which the generic form cannot express. curation owns the
	// fragment; this package must not write a second copy.
	if q.SortKey == SortFeatured {
		return curation.SortOrderBy(q.SortDir)
	}
	return q.sortCol().expr + " " + q.SortDir + ", p.id " + q.SortDir
}

// usesKeyset reports whether this sort can be paged by keyset.
//
// featured CANNOT: the cursor column is NULL for the majority of rows and
// (NULL, id) > (NULL, id) is not a usable comparison, so the cold OFFSET path is
// forced. Bounded by design — limit <= 100 against a 10k-product target of
// p95 < 400ms (featured-curation-contract.md §7.2).
func (q ListQuery) usesKeyset() bool { return q.SortKey != SortFeatured }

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

	// brand_id parses like category_id, plus the one non-UUID value `none`
	// (matched case-insensitively). Existence is NOT pre-checked, for the same
	// reason: a pre-check would tell the caller whether a uuid exists in some
	// other tenant. An unknown id yields an empty page.
	if raw := strings.TrimSpace(v.Get("brand_id")); raw != "" {
		if strings.EqualFold(raw, "none") {
			out.BrandNone = true
		} else {
			id, err := uuid.Parse(raw)
			if err != nil {
				return fieldIssue("brand_id", "invalid_uuid")
			}
			out.BrandID = &id
		}
	}

	if err := parseTriBool(v, "has_variants", &out.HasVariants); err != nil {
		return err
	}
	if err := parseTriBool(v, "featured", &out.Featured); err != nil {
		return err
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

// parseTriBool accepts EXACTLY "true" and "false". Absent or "" means nil, i.e.
// no filter.
//
// Anything else — including "1", "yes" and "TRUE" — is
// {field, "must_be_boolean"}, never a silent default: a silent default would turn
// a client typo into "you are looking at the whole catalogue".
//
// DIVERGENCE, recorded in variants-contract.md §11, from the run's design
// scaffolding, which specified the issue code
// `unsupported_value`. featured-curation-contract.md §7.1 fixes `must_be_boolean`
// for ?featured=, and the contract wins; the same code is used for ?has_variants=
// so one grammar has one error.
func parseTriBool(v url.Values, name string, dst **bool) error {
	raw := strings.TrimSpace(v.Get(name))
	if raw == "" {
		return nil
	}
	switch raw {
	case "true":
		t := true
		*dst = &t
	case "false":
		f := false
		*dst = &f
	default:
		return fieldIssue(name, "must_be_boolean")
	}
	return nil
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
