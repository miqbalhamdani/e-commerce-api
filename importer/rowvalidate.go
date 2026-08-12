package importer

import (
	"errors"
	"strings"

	"github.com/escape/e-commerce-api/product"
)

// rowInput is one validated CSV row, ready for the batch upsert. Every string
// here is a fresh allocation produced by a validator, so it survives the
// scanner's ReuseRecord buffer being overwritten.
type rowInput struct {
	Row  int
	Name string
	SKU  string
	// SKUKey is the lowercased SKU, used for in-file duplicate detection and
	// for the existing-SKU probe. citext gives Postgres the same semantics.
	SKUKey         string
	Description    *string
	Price          string
	CompareAtPrice *string
	Cost           *string
	Status         string
	Tags           []string
	CategoryPaths  []string
	// HasCategoryColumn records whether category_path was mapped at all. A
	// mapped-but-empty cell CLEARS a product's categories; an unmapped column
	// leaves them alone. Conflating the two would make a partial import silently
	// destroy category links.
	HasCategoryColumn bool
}

// rowResult carries the validated row and everything wrong with it.
type rowResult struct {
	Input  rowInput
	Errors []ImportRowError
}

// OK reports whether the row can be written.
func (r rowResult) OK() bool { return len(r.Errors) == 0 }

// addError appends one error, capped at MaxRowErrors with a final marker.
//
// The cap exists because a row mapped against the wrong file produces one error
// per column, and 200 columns x 50 000 rows is 10 million report lines nobody
// will read.
func (r *rowResult) addError(row int, column *string, field *string, value, issue, message string) {
	if len(r.Errors) >= MaxRowErrors {
		return
	}
	if len(r.Errors) == MaxRowErrors-1 {
		r.Errors = append(r.Errors, ImportRowError{
			RowNumber: row, Issue: IssueTooManyFieldErrors,
			Message: "This row has too many problems to list.",
		})
		return
	}
	var v *string
	if value != "" {
		v = &value
	}
	r.Errors = append(r.Errors, ImportRowError{
		RowNumber: row, Column: column, Field: field, Value: v,
		Issue: issue, Message: message,
	})
}

// truncateValue bounds what goes into the report. 200 characters is enough to
// recognise the cell and short enough that a 64 KiB field does not become a
// 64 KiB report line.
func truncateValue(s string) string {
	const max = 200
	if len(s) <= max {
		return s
	}
	// Cut on a rune boundary so the report stays valid UTF-8.
	cut := max
	for cut > 0 && !isRuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "…"
}

func isRuneStart(b byte) bool { return b&0xC0 != 0x80 }

// validateRow maps one record onto a product input and collects every problem.
//
// It never stops at the first error: the point of the error report is that a
// user fixes a whole file in one pass.
func validateRow(row int, rec []string, ix Index) rowResult {
	out := rowResult{Input: rowInput{Row: row, Status: string(product.StatusDraft)}}

	take := func(field string) (string, *string) {
		return ix.At(rec, field), ix.ColumnOf(field)
	}

	// --- name (required, mapped) --------------------------------------------
	rawName, nameCol := take(FieldName)
	if name, err := product.ValidateName(rawName); err != nil {
		out.addError(row, nameCol, strPtr(FieldName), truncateValue(rawName), issueOf(err), messageOf(err))
	} else {
		out.Input.Name = name
	}

	// --- sku (required, mapped) ---------------------------------------------
	rawSKU, skuCol := take(FieldSKU)
	if sku, err := product.ValidateSKU(rawSKU); err != nil {
		out.addError(row, skuCol, strPtr(FieldSKU), truncateValue(rawSKU), issueOf(err), messageOf(err))
	} else {
		out.Input.SKU = sku
		out.Input.SKUKey = strings.ToLower(sku)
	}

	// --- description --------------------------------------------------------
	if ix.Has(FieldDescription) {
		raw, col := take(FieldDescription)
		if strings.TrimSpace(raw) == "" {
			out.Input.Description = nil
		} else if clean, ok := product.SanitizeDescription(raw); !ok {
			out.addError(row, col, strPtr(FieldDescription), truncateValue(raw),
				IssueTooLarge, "Description must be at most 100 KB.")
		} else {
			out.Input.Description = clean
		}
	}

	// --- price (default "0" when the cell is empty) -------------------------
	out.Input.Price = "0"
	if ix.Has(FieldPrice) {
		raw, col := take(FieldPrice)
		if strings.TrimSpace(raw) != "" {
			if v, err := product.ParseMoney(raw); err != nil {
				out.addError(row, col, strPtr(FieldPrice), truncateValue(raw), issueOf(err), messageOf(err))
			} else {
				out.Input.Price = v
			}
		}
	}

	// --- optional money -----------------------------------------------------
	for _, f := range []struct {
		field string
		dst   **string
	}{
		{FieldCompareAtPrice, &out.Input.CompareAtPrice},
		{FieldCost, &out.Input.Cost},
	} {
		if !ix.Has(f.field) {
			continue
		}
		raw, col := take(f.field)
		if strings.TrimSpace(raw) == "" {
			continue // empty means NULL, not zero
		}
		v, err := product.ParseMoney(raw)
		if err != nil {
			out.addError(row, col, strPtr(f.field), truncateValue(raw), issueOf(err), messageOf(err))
			continue
		}
		value := v
		*f.dst = &value
	}

	// --- status (default draft) ---------------------------------------------
	if ix.Has(FieldStatus) {
		raw, col := take(FieldStatus)
		if strings.TrimSpace(raw) != "" {
			s, err := product.ParseStatus(raw)
			if err != nil {
				out.addError(row, col, strPtr(FieldStatus), truncateValue(raw), issueOf(err), messageOf(err))
			} else {
				out.Input.Status = string(s)
			}
		}
	}

	// --- tags ---------------------------------------------------------------
	out.Input.Tags = []string{}
	if ix.Has(FieldTags) {
		raw, col := take(FieldTags)
		if strings.TrimSpace(raw) != "" {
			parts := strings.Split(raw, ",")
			cleaned := make([]string, 0, len(parts))
			for _, p := range parts {
				cleaned = append(cleaned, strings.Clone(strings.TrimSpace(p)))
			}
			tags, err := product.NormalizeTags(cleaned)
			if err != nil {
				out.addError(row, col, strPtr(FieldTags), truncateValue(raw), issueOf(err), messageOf(err))
			} else {
				out.Input.Tags = tags
			}
		}
	}

	// --- category paths -----------------------------------------------------
	if ix.Has(FieldCategoryPath) {
		out.Input.HasCategoryColumn = true
		raw, _ := take(FieldCategoryPath)
		out.Input.CategoryPaths = SplitCategoryCell(raw)
	}

	return out
}

// SplitCategoryCell splits "A > B|C" into ["A > B", "C"], dropping empties.
// Multiple paths in one cell are separated by '|'; segments within a path by
// '>'. Both are normalised in ParseCategoryPath.
func SplitCategoryCell(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	parts := strings.Split(raw, "|")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, strings.Clone(p))
		}
	}
	return out
}

func strPtr(s string) *string { return &s }

// issueOf / messageOf unwrap the seam's *product.FieldError. Anything else is
// an internal fault and is reported as such rather than leaking a Go error
// string into a customer-facing report.
func issueOf(err error) string {
	var fe *product.FieldError
	if errors.As(err, &fe) {
		return fe.Issue
	}
	return IssueInternal
}

func messageOf(err error) string {
	var fe *product.FieldError
	if errors.As(err, &fe) {
		return fe.Message
	}
	return "This value could not be processed."
}
