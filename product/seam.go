package product

// seam.go is the ENTIRE public surface the CSV importer and exporter are
// allowed to use. Nothing else in this package is exported for them, and
// `product` imports neither of them: the dependency runs one way only, and
// TestSeamDependencyDirection in importer/ asserts it.
//
// Why a seam at all, rather than copies in importer/:
//
//   - SanitizeDescription is the XSS control. A second sanitiser means that the
//     first time the allowlist is tightened for a CVE, the import path keeps the
//     hole — and the import path is the one that ingests 50 000 attacker-supplied
//     descriptions at a time.
//   - ParseListFilters is what decides which rows an export contains. A second
//     parser means an export silently covering a different set than the list view
//     the user was looking at when they clicked Export.
//
// Both are product semantics and are authoritative here. Putting them in web/
// would invert the foundation's dependency direction; copying them would give
// us two answers to one question. The seam is the smaller evil, and it is named
// so a reviewer sees the whole coupling on one screen.

import (
	"context"
	"fmt"
	"net/url"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// ---------------------------------------------------------------------------
// Field validators — shared with the importer
//
// Each returns the canonical value plus a machine `issue` code from the CSV
// error vocabulary, NOT a *web.APIError: a bad cell is a row error in a report,
// not an HTTP response. The importer turns the issue into a report line.
// ---------------------------------------------------------------------------

// FieldError is a validation failure on one cell.
type FieldError struct {
	Issue   string
	Message string
}

func (e *FieldError) Error() string { return e.Issue + ": " + e.Message }

func fieldErr(issue, msg string) error { return &FieldError{Issue: issue, Message: msg} }

// ValidateName trims and bounds a product name. 1..200, the products_name_len
// CHECK.
func ValidateName(raw string) (string, error) {
	name := strings.TrimSpace(raw)
	switch {
	case name == "":
		return "", fieldErr("required", "Name is required.")
	case len(name) > MaxNameChars:
		return "", fieldErr("too_long",
			fmt.Sprintf("Name must be at most %d characters.", MaxNameChars))
	}
	return name, nil
}

// ValidateSKU trims and bounds a SKU against the same narrow alphabet the API
// enforces. A SKU is an identifier, not free text.
func ValidateSKU(raw string) (string, error) {
	sku := strings.TrimSpace(raw)
	switch {
	case sku == "":
		return "", fieldErr("required", "SKU is required.")
	case len(sku) > MaxSKUChars:
		return "", fieldErr("too_long",
			fmt.Sprintf("SKU must be at most %d characters.", MaxSKUChars))
	case !skuPattern.MatchString(sku):
		return "", fieldErr("sku_pattern",
			"SKU may contain only letters, digits, dot, underscore and hyphen.")
	}
	return sku, nil
}

// ParseMoney validates a decimal string against the same
// ^(0|[1-9]\d{0,9})(\.\d{1,2})?$ rule numeric(12,2) stores without rounding.
//
// The pattern has no sign, so a negative value fails it. That is deliberate and
// is why `negative_value` is reported separately: a leading '-' is the single
// most common bad cell in a real catalogue export, and "unsupported_value"
// would not tell the user why.
func ParseMoney(raw string) (string, error) {
	v := strings.TrimSpace(raw)
	if v == "" {
		return "", fieldErr("required", "A price is required.")
	}
	if strings.HasPrefix(v, "-") {
		return "", fieldErr("negative_value", "Value must not be negative.")
	}
	if !decimalPattern.MatchString(v) {
		return "", fieldErr("invalid_number",
			"Value must be a number with at most 2 decimal places.")
	}
	return v, nil
}

// NormalizeTags trims, drops empties, de-duplicates and bounds a tag list.
func NormalizeTags(raw []string) ([]string, error) {
	out := normalizeTags(raw)
	if len(out) > MaxTags {
		return nil, fieldErr("too_long",
			fmt.Sprintf("At most %d tags are allowed.", MaxTags))
	}
	for _, t := range out {
		if len(t) > MaxTagChars {
			return nil, fieldErr("too_long",
				fmt.Sprintf("Each tag must be at most %d characters.", MaxTagChars))
		}
	}
	return out, nil
}

// ParseStatus resolves a status cell. Case-insensitive because a spreadsheet
// round trip routinely title-cases it.
func ParseStatus(raw string) (Status, error) {
	s := Status(strings.ToLower(strings.TrimSpace(raw)))
	if !s.Valid() {
		return "", fieldErr("unsupported_value",
			"Status must be draft, active or archived.")
	}
	return s, nil
}

// ---------------------------------------------------------------------------
// List filters — shared with the exporter
// ---------------------------------------------------------------------------

// ListFilters is the export's filter set: exactly the GET /v1/products
// vocabulary, minus pagination.
type ListFilters struct {
	Q          string   `json:"q,omitempty"`
	CategoryID string   `json:"category_id,omitempty"`
	Status     string   `json:"status,omitempty"`
	PriceMin   string   `json:"price_min,omitempty"`
	PriceMax   string   `json:"price_max,omitempty"`
	Tags       []string `json:"tags,omitempty"`
	Sort       string   `json:"sort,omitempty"`

	// query is the validated form. Unexported so nothing outside this package
	// can hand StreamExport a filter set that skipped the parser.
	query ListQuery
}

// FilterKeys is the closed set of accepted keys. Anything else is
// `unknown_field` — including page and limit, which an export rejects by
// definition: an export is the whole filtered set.
var FilterKeys = []string{"q", "category_id", "status", "price_min", "price_max", "tags", "sort"}

// ParseListFilters validates a filter set with the SAME parser GET /v1/products
// uses, so an invalid `sort` or an out-of-pattern `price_min` produces the
// identical 400.
func ParseListFilters(v url.Values) (ListFilters, error) {
	allowed := make(map[string]struct{}, len(FilterKeys))
	for _, k := range FilterKeys {
		allowed[k] = struct{}{}
	}
	for k := range v {
		if _, ok := allowed[k]; !ok {
			return ListFilters{}, fieldIssue(k, "unknown_field")
		}
	}

	q := ListQuery{Page: 1, Limit: 1000}
	if err := parseFilterValues(v, &q); err != nil {
		return ListFilters{}, err
	}

	out := ListFilters{
		Q:        q.Q,
		Status:   deref(q.Status),
		PriceMin: derefStr(q.PriceMin),
		PriceMax: derefStr(q.PriceMax),
		Tags:     q.Tags,
		Sort:     strings.TrimSpace(v.Get("sort")),
		query:    q,
	}
	if q.CategoryID != nil {
		out.CategoryID = q.CategoryID.String()
	}
	return out, nil
}

// Normalized is the canonical form stored in export_jobs.filters. Absent keys
// are omitted rather than stored as "", so two requests that mean the same
// thing produce the same jsonb.
func (f ListFilters) Normalized() map[string]any {
	out := map[string]any{}
	if f.Q != "" {
		out["q"] = f.Q
	}
	if f.CategoryID != "" {
		out["category_id"] = f.CategoryID
	}
	if f.Status != "" {
		out["status"] = f.Status
	}
	if f.PriceMin != "" {
		out["price_min"] = f.PriceMin
	}
	if f.PriceMax != "" {
		out["price_max"] = f.PriceMax
	}
	if len(f.Tags) > 0 {
		out["tags"] = strings.Join(f.Tags, ",")
	}
	if f.Sort != "" {
		out["sort"] = f.Sort
	}
	return out
}

// Values renders the filters back to url.Values, so the worker can rebuild a
// ListFilters from the stored jsonb through the same parser that validated it.
// Round-tripping through the parser rather than trusting the stored blob means
// a hand-edited filters column cannot reach the SQL builder unvalidated.
func (f ListFilters) Values() url.Values {
	v := url.Values{}
	for k, raw := range f.Normalized() {
		if s, ok := raw.(string); ok && s != "" {
			v.Set(k, s)
		}
	}
	return v
}

// ---------------------------------------------------------------------------
// StreamExport
// ---------------------------------------------------------------------------

// Cursor is a keyset page boundary. Zero value means "start at the beginning".
type Cursor struct {
	SortValue string
	ID        uuid.UUID
	Valid     bool
}

// ExportRow is one CSV line's worth of product, in the column order of the
// export contract. Everything is already a string or a []string: no float ever
// touches money on the way out.
type ExportRow struct {
	SKU            string
	Name           string
	Description    *string
	Price          string
	CompareAtPrice *string
	Cost           *string
	Status         string
	Tags           []string
	CategoryPaths  []string
	ImageURLs      []string
	CreatedAt      string
	UpdatedAt      string
}

// MaxExportPageSize bounds one page of the export stream.
const MaxExportPageSize = 1000

// StreamExport reads one keyset page of the filtered set and calls fn once per
// row, in order. It never materialises more than pageSize rows.
//
// Keyset rather than OFFSET: an export walks the entire filtered set, and
// OFFSET paging over 10 000 rows is quadratic. The (sortcol, id) tiebreaker is
// the same one the list view uses, so page boundaries cannot skip or repeat.
//
// This is deliberately NOT wrapped in a transaction of its own: the caller owns
// the tenant transaction, and each page gets its own so an S3 upload can never
// hold a Postgres connection open across network I/O.
func StreamExport(ctx context.Context, tx pgx.Tx, f ListFilters, after Cursor, pageSize int,
	fn func(ExportRow) error) (next Cursor, more bool, err error) {

	if pageSize <= 0 || pageSize > MaxExportPageSize {
		pageSize = MaxExportPageSize
	}
	q := f.query
	if q.SortKey == "" {
		// A ListFilters that never went through ParseListFilters. Refuse rather
		// than silently defaulting: it would mean unvalidated input reached SQL.
		return Cursor{}, false, fmt.Errorf("product: StreamExport: filters were not parsed")
	}
	col := q.sortCol()

	imagesPresent, err := hasProductImages(ctx, tx)
	if err != nil {
		return Cursor{}, false, err
	}
	imageAgg := `'{}'::text[]`
	if imagesPresent {
		imageAgg = `COALESCE((SELECT array_agg(i.url ORDER BY i.sort_order, i.id)
		                        FROM product_images i WHERE i.product_id = p.id), '{}'::text[])`
	}

	// $1..$6 are the shared filter predicate, $7 the page size, $8/$9 the keyset.
	args := []any{
		q.Q,
		nullStatus(q.Status),
		q.PriceMin,
		q.PriceMax,
		nullTags(q.Tags),
		q.CategoryID,
		pageSize,
	}
	keyset := ""
	if after.Valid {
		cmp := ">"
		if q.Desc {
			cmp = "<"
		}
		args = append(args, after.SortValue, after.ID)
		keyset = fmt.Sprintf("  AND (%s, p.id) %s ($8::%s, $9::uuid)", col.expr, cmp, col.pgType)
	}

	// Category paths are assembled with two LEFT JOINs rather than a recursive
	// CTE because categories are depth-capped at 2 by a CHECK constraint, so
	// three levels is the whole tree. concat_ws skips NULL segments, which makes
	// a root category render as just its own name.
	sql := fmt.Sprintf(`
WITH q AS (
    SELECT websearch_to_tsquery('simple', $1) || websearch_to_tsquery('english', $1) AS tsq
)
SELECT p.sku::text, p.name, p.description,
       p.price::text, p.compare_at_price::text, p.cost::text,
       p.status::text, p.tags,
       COALESCE((SELECT array_agg(concat_ws(' > ', g.name, pa.name, c.name) ORDER BY 1)
                   FROM product_categories pc
                   JOIN categories c  ON c.id  = pc.category_id
              LEFT JOIN categories pa ON pa.id = c.parent_id
              LEFT JOIN categories g  ON g.id  = pa.parent_id
                  WHERE pc.product_id = p.id), '{}'::text[]),
       %[5]s,
       to_char(p.created_at at time zone 'utc', 'YYYY-MM-DD"T"HH24:MI:SS"Z"'),
       to_char(p.updated_at at time zone 'utc', 'YYYY-MM-DD"T"HH24:MI:SS"Z"'),
       (%[1]s)::text AS sort_value,
       p.id
  FROM products p
 WHERE %[2]s
%[3]s
 ORDER BY %[4]s
 LIMIT $7`,
		col.expr, fmt.Sprintf(filterSQL, "p"), keyset, q.orderBy(), imageAgg)

	rows, err := tx.Query(ctx, sql, args...)
	if err != nil {
		return Cursor{}, false, fmt.Errorf("product: stream export: %w", err)
	}
	defer rows.Close()

	n := 0
	var last Cursor
	for rows.Next() {
		var r ExportRow
		var sortValue string
		var id uuid.UUID
		if err := rows.Scan(
			&r.SKU, &r.Name, &r.Description,
			&r.Price, &r.CompareAtPrice, &r.Cost,
			&r.Status, &r.Tags, &r.CategoryPaths, &r.ImageURLs,
			&r.CreatedAt, &r.UpdatedAt, &sortValue, &id,
		); err != nil {
			return Cursor{}, false, err
		}
		if r.Tags == nil {
			r.Tags = []string{}
		}
		if err := fn(r); err != nil {
			return Cursor{}, false, err
		}
		last = Cursor{SortValue: sortValue, ID: id, Valid: true}
		n++
	}
	if err := rows.Err(); err != nil {
		return Cursor{}, false, err
	}
	// A short page is the end of the set. A full page MIGHT be the end; one
	// extra empty round trip is cheaper than an exact-count query per page.
	return last, n == pageSize, nil
}
