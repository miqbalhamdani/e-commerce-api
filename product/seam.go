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

	"github.com/escape/e-commerce-api/curation"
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

	// BrandID carries a uuid OR the literal "none" (unbranded only), exactly the
	// two forms ?brand_id= accepts.
	BrandID string `json:"brand_id,omitempty"`
	// HasVariants and Featured are "true", "false" or "" (absent) — STRINGS, so
	// they survive the jsonb round trip and Values() -> ParseListFilters with one
	// representation rather than two.
	HasVariants string `json:"has_variants,omitempty"`
	Featured    string `json:"featured,omitempty"`

	// query is the validated form. Unexported so nothing outside this package
	// can hand StreamExport a filter set that skipped the parser.
	query ListQuery
}

// FilterKeys is the closed set of accepted keys. Anything else is
// `unknown_field` — including page and limit, which an export rejects by
// definition: an export is the whole filtered set.
//
// A KEY ENTERS THIS LIST ONLY TOGETHER WITH ITS PARSER. ParseListFilters rejects
// unknown keys but silently accepts a DECLARED key it cannot parse — which is
// exactly an export covering a different set than the list view that launched it
// (the divergence EXP-T01 exists to catch). All three v3 keys gain their parser,
// their predicate, their ListFilters field and their Normalized() entry in the
// same change.
var FilterKeys = []string{
	"q", "category_id", "status", "price_min", "price_max", "tags", "sort",
	"brand_id", "has_variants", "featured",
}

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
		Q:           q.Q,
		Status:      deref(q.Status),
		PriceMin:    derefStr(q.PriceMin),
		PriceMax:    derefStr(q.PriceMax),
		Tags:        q.Tags,
		Sort:        strings.TrimSpace(v.Get("sort")),
		HasVariants: derefBool(q.HasVariants),
		Featured:    derefBool(q.Featured),
		query:       q,
	}
	if q.CategoryID != nil {
		out.CategoryID = q.CategoryID.String()
	}
	switch {
	case q.BrandNone:
		out.BrandID = "none"
	case q.BrandID != nil:
		out.BrandID = q.BrandID.String()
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
	if f.BrandID != "" {
		out["brand_id"] = f.BrandID
	}
	// An absent tri-state key is omitted; a present one renders as "true"/"false",
	// so two requests meaning the same thing produce the same jsonb.
	if f.HasVariants != "" {
		out["has_variants"] = f.HasVariants
	}
	if f.Featured != "" {
		out["featured"] = f.Featured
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

// Cursor is an export page boundary. Zero value means "start at the beginning".
//
// Two resumption modes, because one sort key cannot use the first: Valid means
// "resume by keyset from (SortValue, ID)", and Offset is the running product count
// for the sort keys that cannot be keyset-paged (today only `featured`, whose
// column is NULL for most rows). Exactly one is consulted per page, chosen by
// ListQuery.usesKeyset, never by the caller.
type Cursor struct {
	SortValue string
	ID        uuid.UUID
	Valid     bool
	Offset    int
}

// ExportRow is one CSV LINE. Everything is already a string or a []string: no
// float ever touches money on the way out.
//
// A product with no variants yields exactly ONE row with Variant == nil — byte
// for byte what v2 produced. A product with k variants yields k rows sharing
// identical parent columns and differing only in Variant. The parent columns are
// REPEATED, not blanked (VAR-10): the file's primary reader is a spreadsheet, and
// a blank SKU column breaks every pivot table.
type ExportRow struct {
	SKU            string
	Name           string
	Description    *string
	Price          string // the FROM price when Variant != nil
	CompareAtPrice *string
	Cost           *string
	Status         string
	Tags           []string
	CategoryPaths  []string
	Brand          *string // brands (0010). nil renders as ""
	ImageURLs      []string
	CreatedAt      string
	UpdatedAt      string

	ProductID   uuid.UUID      // lets the writer count products as well as rows
	OptionNames []string       // the product's declared axes
	Variant     *ExportVariant // nil for a product without variants
}

// ExportVariant is the variant half of one CSV line.
//
// THE JSON TAGS ARE LOAD-BEARING, not decoration: this struct is scanned directly
// out of the lateral's json_agg, and encoding/json matches names
// case-insensitively but does NOT ignore underscores. Without them `option_values`
// and `image_url` silently arrive as their zero values while `price` and
// `position` — which happen to be single words — look fine, so the omission reads
// as "the image URL does not resolve" rather than as a mapping bug.
type ExportVariant struct {
	OptionValues   []string `json:"option_values"`
	SKU            *string  `json:"sku"`
	Price          string   `json:"price"`
	CompareAtPrice *string  `json:"compare_at_price"`
	WeightGrams    *int     `json:"weight_grams"`
	ImageURL       *string  `json:"image_url"`
	IsActive       bool     `json:"is_active"`
	Position       int      `json:"position"`
}

// Page is what one keyset page of the export produced.
//
// PRODUCTS — NOT ROWS — is what drives the cursor and the "more" heuristic, so a
// variant fan-out cannot perturb paging. The three-value tuple this replaced
// could not express the distinction, which is exactly why the signature changed
// rather than gaining a fourth return: every call site has to be revisited.
type Page struct {
	Next     Cursor
	More     bool
	Products int
	Rows     int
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
// THE HAZARD THIS SHAPE AVOIDS. Widening the SQL to a join over product_variants
// breaks three things at once: the `n == pageSize` "more" heuristic starts
// counting CSV lines instead of products; a page boundary can fall INSIDE one
// product's variants and the (sortcol, p.id) cursor cannot express "resume at
// variant 37", so the next page repeats or skips them; and cw.Rows() feeds
// Complete(…, row_count, …) with a silently different meaning.
//
// THE FIX. Paging stays strictly per-product. The variants arrive as an aggregate
// ON the product row and the fan-out happens inside the loop that already exists:
// `last` and page.Products advance once per rows.Next(), OUTSIDE the fan-out, and
// they are the only values the cursor and page.More read.
//
// withVariants is a DIVERGENCE (ADR 0046; variants-contract.md §7.2) from the
// run's design scaffolding, which gave StreamExport five parameters and resolved
// the flag only in the writer. The row
// SHAPE has to know: a variants-disabled tenant must get one row per product, not
// one row per variant with the columns dropped. The exporter resolves it once per
// job from feature.Resolve and passes it here.
func StreamExport(ctx context.Context, tx pgx.Tx, f ListFilters, after Cursor, pageSize int,
	withVariants bool, fn func(ExportRow) error) (Page, error) {

	if pageSize <= 0 || pageSize > MaxExportPageSize {
		pageSize = MaxExportPageSize
	}
	q := f.query
	if q.SortKey == "" {
		// A ListFilters that never went through ParseListFilters. Refuse rather
		// than silently defaulting: it would mean unvalidated input reached SQL.
		return Page{}, fmt.Errorf("product: StreamExport: filters were not parsed")
	}
	col := q.sortCol()

	imagesPresent, err := hasProductImages(ctx, tx)
	if err != nil {
		return Page{}, err
	}
	imageAgg := `'{}'::text[]`
	if imagesPresent {
		imageAgg = `COALESCE((SELECT array_agg(i.url ORDER BY i.sort_order, i.id)
		                        FROM product_images i WHERE i.product_id = p.id), '{}'::text[])`
	}

	// The variants aggregate is guarded by a to_regclass probe exactly as the
	// image aggregate is, so StreamExport is correct before 0011 and needs no edit
	// after. variant_image_url resolves through product_images inside the lateral,
	// so it is a URL the tenant already has, never a fresh signature.
	variantsPresent := false
	if withVariants {
		if variantsPresent, err = hasProductVariants(ctx, tx); err != nil {
			return Page{}, err
		}
	}
	variantAgg := `NULL::json`
	if variantsPresent {
		variantAgg = `(SELECT json_agg(json_build_object(
		                   'option_values', v.option_values, 'sku', v.sku::text,
		                   'price', v.price::text,
		                   'compare_at_price', v.compare_at_price::text,
		                   'weight_grams', v.weight_grams, 'image_url', vi.url,
		                   'is_active', v.is_active, 'position', v.position)
		                 ORDER BY v.position)
		            FROM product_variants v
		            LEFT JOIN product_images vi ON vi.id = v.image_id
		           WHERE v.product_id = p.id)`
	}
	optionNames := `'{}'::text[]`
	if variantsPresent {
		optionNames = `p.option_names`
	}

	// $1..$filterBinds are the shared filter predicate; the page size is always
	// filterBinds+1 and the keyset filterBinds+2/+3. Nothing here is a literal.
	args := append(filterArgs(q), pageSize)
	limitPlaceholder := fmt.Sprintf("$%d", filterBinds+1)

	keyset := ""
	offset := "0"
	switch {
	case !q.usesKeyset():
		// sort=featured cannot be keyset-paged, so the export pages by OFFSET and
		// the cursor carries the running count instead of a boundary value. Without
		// this branch an export sorted by featured would re-read page 1 forever:
		// StreamExport has no OFFSET of its own, so every page would start from the
		// beginning while More stayed true.
		args = append(args, after.Offset)
		offset = fmt.Sprintf("$%d", filterBinds+2)
	case after.Valid:
		cmp := ">"
		if q.Desc {
			cmp = "<"
		}
		args = append(args, after.SortValue, after.ID)
		keyset = fmt.Sprintf("  AND (%s, p.id) %s ($%d::%s, $%d::uuid)",
			col.expr, cmp, filterBinds+2, col.pgType, filterBinds+3)
	}

	join := ""
	if q.needsCurationJoin() {
		join = curation.SortJoin("p")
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
       b.name::text,
       %[5]s,
       to_char(p.created_at at time zone 'utc', 'YYYY-MM-DD"T"HH24:MI:SS"Z"'),
       to_char(p.updated_at at time zone 'utc', 'YYYY-MM-DD"T"HH24:MI:SS"Z"'),
       %[7]s,
       %[8]s,
       (%[1]s)::text AS sort_value,
       p.id
  FROM products p
  LEFT JOIN brands b ON b.id = p.brand_id
  %[6]s
 WHERE %[2]s
%[3]s
 ORDER BY %[4]s
 LIMIT %[9]s OFFSET %[10]s`,
		col.expr, filterSQL("p"), keyset, q.orderBy(), imageAgg, join,
		optionNames, variantAgg, limitPlaceholder, offset)

	rows, err := tx.Query(ctx, sql, args...)
	if err != nil {
		return Page{}, fmt.Errorf("product: stream export: %w", err)
	}
	defer rows.Close()

	var page Page
	for rows.Next() {
		var r ExportRow
		// NULLABLE for the same reason as in search.go: sort=featured's expression is
		// NULL for every uncurated product.
		var sortValue *string
		var variants []ExportVariant
		if err := rows.Scan(
			&r.SKU, &r.Name, &r.Description,
			&r.Price, &r.CompareAtPrice, &r.Cost,
			&r.Status, &r.Tags, &r.CategoryPaths, &r.Brand, &r.ImageURLs,
			&r.CreatedAt, &r.UpdatedAt, &r.OptionNames, &variants,
			&sortValue, &r.ProductID,
		); err != nil {
			return Page{}, err
		}
		if r.Tags == nil {
			r.Tags = []string{}
		}
		if r.OptionNames == nil {
			r.OptionNames = []string{}
		}

		// The fan-out. page.Rows counts CSV data lines; page.Products and `last`
		// advance exactly once, below, whatever k is.
		if len(variants) == 0 {
			if err := fn(r); err != nil {
				return Page{}, err
			}
			page.Rows++
		} else {
			for i := range variants {
				row := r
				row.Variant = &variants[i]
				if err := fn(row); err != nil {
					return Page{}, err
				}
				page.Rows++
			}
		}

		page.Next = Cursor{
			SortValue: derefStr(sortValue),
			ID:        r.ProductID,
			// Valid means "resume by keyset from this boundary". sort=featured
			// resumes by Offset instead, so the boundary must NOT be marked valid or
			// the next page compares (NULL, id) against (NULL, id).
			Valid:  q.usesKeyset(),
			Offset: after.Offset,
		}
		page.Products++
	}
	if err := rows.Err(); err != nil {
		return Page{}, err
	}
	// A short page is the end of the set. A full page MIGHT be the end; one
	// extra empty round trip is cheaper than an exact-count query per page.
	page.More = page.Products == pageSize
	page.Next.Offset = after.Offset + page.Products
	return page, nil
}

// hasProductVariants is the 0011 probe, the pattern hasProductImages uses for
// 0004: absent table means the feature's schema has not landed, and every caller
// degrades to v2 behaviour rather than erroring.
func hasProductVariants(ctx context.Context, tx pgx.Tx) (bool, error) {
	var present bool
	err := tx.QueryRow(ctx, `SELECT to_regclass('product_variants') IS NOT NULL`).Scan(&present)
	return present, err
}

// ---------------------------------------------------------------------------
// RecomputeFromPrice — the importer's obligation
// ---------------------------------------------------------------------------

// RecomputeFromPrice restores products.price to min(active variant price) for the
// given products, and rebuilds their variant_index.
//
// WHY IT EXISTS. The CSV importer's upsert writes products.price directly. On a
// product with has_variants that column is DERIVED, so an import would otherwise
// leave it disagreeing with min(active variant price) until the next variant save.
// The defect is invisible on a same-day re-import — the exported value IS the
// current from-price, so the same number is written back — and visible on a stale
// or hand-edited sheet, which is precisely why it is easy to miss in testing.
//
// This is the preferred of the two fixes in the design, because it keeps ONE owner
// for the derived column instead of teaching the importer a CASE expression about
// another feature's invariant.
//
// Runs inside the caller's transaction, so it commits and rolls back with the
// batch. Guarded by the to_regclass probe, so it is a no-op before 0011.
//
// A product WITHOUT variants is in the UPDATE's row set — the WHERE clause is
// `id = ANY($1)` and nothing else — but the statement cannot change its meaning:
// min() over zero active variants is NULL and the COALESCE keeps the authored
// price, and variant_index becomes the empty string, whose search_vector
// contribution is
// identical to NULL's (the generated expression coalesces it). The only real
// write is `updated_at = now()`, and every caller has just written these rows in
// the same transaction anyway.
func RecomputeFromPrice(ctx context.Context, tx pgx.Tx, productIDs []uuid.UUID) error {
	if len(productIDs) == 0 {
		return nil
	}
	present, err := hasProductVariants(ctx, tx)
	if err != nil || !present {
		return err
	}
	return recomputeFromPrice(ctx, tx, productIDs)
}
