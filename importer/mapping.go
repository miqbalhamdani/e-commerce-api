package importer

import (
	"sort"
	"strings"
)

// Target fields a CSV column may be mapped onto. Anything else is
// 422 INVALID_MAPPING; a column mapped to null (or simply absent from the
// mapping) is IGNORED, which is what lets a user import a spreadsheet full of
// columns we know nothing about.
const (
	FieldName           = "name"
	FieldSKU            = "sku"
	FieldDescription    = "description"
	FieldPrice          = "price"
	FieldCompareAtPrice = "compare_at_price"
	FieldCost           = "cost"
	FieldStatus         = "status"
	FieldTags           = "tags"
	FieldCategoryPath   = "category_path"
)

// TargetFields is the closed set, in the order the wizard renders them.
var TargetFields = []string{
	FieldName, FieldSKU, FieldDescription, FieldPrice,
	FieldCompareAtPrice, FieldCost, FieldStatus, FieldTags, FieldCategoryPath,
}

// RequiredFields must both be mapped. A product without a name has nothing to
// show and a product without a SKU has no identity, so neither has a defensible
// default.
var RequiredFields = []string{FieldName, FieldSKU}

func isTargetField(s string) bool {
	for _, f := range TargetFields {
		if f == s {
			return true
		}
	}
	return false
}

// suggestions maps a normalised header to a target field. Matching is on the
// header reduced to lowercase alphanumerics, so "Product Name", "product_name"
// and "PRODUCTNAME" all land on the same entry.
//
// This is a convenience only: the user confirms every mapping on the wizard's
// step 2 and the server re-validates whatever comes back. A wrong guess costs a
// click, never a wrong import.
var suggestions = map[string]string{
	"name": FieldName, "productname": FieldName, "title": FieldName,
	"producttitle": FieldName, "product": FieldName, "item": FieldName,
	"itemname": FieldName,

	"sku": FieldSKU, "productsku": FieldSKU, "code": FieldSKU,
	"productcode": FieldSKU, "itemcode": FieldSKU, "itemnumber": FieldSKU,
	"articlenumber": FieldSKU, "barcode": FieldSKU,

	"description": FieldDescription, "productdescription": FieldDescription,
	"details": FieldDescription, "longdescription": FieldDescription,
	"body": FieldDescription, "bodyhtml": FieldDescription,

	"price": FieldPrice, "unitprice": FieldPrice, "sellingprice": FieldPrice,
	"retailprice": FieldPrice, "amount": FieldPrice,

	"compareatprice": FieldCompareAtPrice, "compareprice": FieldCompareAtPrice,
	"listprice": FieldCompareAtPrice, "msrp": FieldCompareAtPrice,
	"rrp": FieldCompareAtPrice, "wasprice": FieldCompareAtPrice,
	"originalprice": FieldCompareAtPrice,

	"cost": FieldCost, "costprice": FieldCost, "unitcost": FieldCost,
	"wholesaleprice": FieldCost, "buyprice": FieldCost,

	"status": FieldStatus, "productstatus": FieldStatus, "state": FieldStatus,
	"published": FieldStatus, "visibility": FieldStatus,

	"tags": FieldTags, "producttags": FieldTags, "labels": FieldTags,
	"keywords": FieldTags,

	"categorypath": FieldCategoryPath, "categorypaths": FieldCategoryPath,
	"category": FieldCategoryPath, "categories": FieldCategoryPath,
	"categoryname": FieldCategoryPath, "producttype": FieldCategoryPath,
	"collection": FieldCategoryPath, "collections": FieldCategoryPath,
}

// normalizeHeader reduces a header to lowercase alphanumerics.
func normalizeHeader(h string) string {
	var b strings.Builder
	b.Grow(len(h))
	for _, r := range strings.ToLower(h) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// SuggestMapping proposes a mapping for a header row. Every header appears in
// the result — unmatched ones with a null target — so the wizard can render one
// row per column without having to reconcile two lists.
//
// A target already claimed by an earlier column is not offered twice: two
// columns mapped to `sku` is a 422, and suggesting it would guarantee one.
func SuggestMapping(headers []string) ColumnMapping {
	out := make(ColumnMapping, len(headers))
	claimed := map[string]bool{}
	for _, h := range headers {
		if _, seen := out[h]; seen {
			continue // duplicate header text; the first occurrence wins
		}
		field, ok := suggestions[normalizeHeader(h)]
		if !ok || claimed[field] {
			out[h] = nil
			continue
		}
		claimed[field] = true
		f := field
		out[h] = &f
	}
	return out
}

// Index is the compiled mapping: for each target field, the position of its
// column in a record, or -1.
//
// Built ONCE per job. Resolving a field by looking its header up in a map for
// every one of 50 000 rows would be 600 000 map lookups; an int slice is one
// bounds check.
type Index struct {
	// Pos[field] is the record position, or -1.
	Pos map[string]int
	// Column[field] is the CSV header text, for the error report.
	Column map[string]string
	// Headers is the file's header row.
	Headers []string
}

// Has reports whether field is mapped.
func (ix Index) Has(field string) bool { return ix.Pos[field] >= 0 }

// At returns the cell for field, guard-stripped, or "" when unmapped.
func (ix Index) At(rec []string, field string) string {
	p := ix.Pos[field]
	if p < 0 || p >= len(rec) {
		return ""
	}
	return StripFormulaGuard(rec[p])
}

// ColumnOf returns the CSV header a field is mapped from, or nil.
func (ix Index) ColumnOf(field string) *string {
	if c, ok := ix.Column[field]; ok {
		return &c
	}
	return nil
}

// BuildIndex validates a mapping against a header row and compiles it.
//
// The four rejections it can produce are collected together rather than
// returned one at a time: the mapping screen is a form, and a form that reveals
// one problem per submit is a form users abandon.
func BuildIndex(headers []string, mapping ColumnMapping) (Index, error) {
	pos := map[string]int{}
	col := map[string]string{}
	for _, f := range TargetFields {
		pos[f] = -1
	}

	headerPos := make(map[string]int, len(headers))
	for i, h := range headers {
		if _, dup := headerPos[h]; !dup {
			headerPos[h] = i
		}
	}

	var problem MappingProblem
	seen := map[string]string{} // target -> first header that claimed it

	// Deterministic order so the 422 body is stable across requests. Go map
	// iteration order is randomised, and an error payload that reshuffles on
	// every retry is untestable and unreadable.
	keys := make([]string, 0, len(mapping))
	for h := range mapping {
		keys = append(keys, h)
	}
	sort.Strings(keys)

	for _, h := range keys {
		target := mapping[h]
		if target == nil || *target == "" {
			continue // explicitly ignored
		}
		idx, ok := headerPos[h]
		if !ok {
			problem.UnknownHeaders = append(problem.UnknownHeaders, h)
			continue
		}
		if !isTargetField(*target) {
			problem.UnknownTargets = append(problem.UnknownTargets, *target)
			continue
		}
		if first, dup := seen[*target]; dup {
			_ = first
			problem.DuplicateTargets = append(problem.DuplicateTargets, *target)
			continue
		}
		seen[*target] = h
		pos[*target] = idx
		col[*target] = h
	}

	for _, f := range RequiredFields {
		if pos[f] < 0 {
			problem.Missing = append(problem.Missing, f)
		}
	}

	if len(problem.Missing) > 0 || len(problem.UnknownHeaders) > 0 ||
		len(problem.DuplicateTargets) > 0 || len(problem.UnknownTargets) > 0 {
		return Index{}, ErrInvalidMapping(problem)
	}
	return Index{Pos: pos, Column: col, Headers: headers}, nil
}
