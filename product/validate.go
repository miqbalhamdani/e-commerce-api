package product

import (
	"strings"

	"github.com/google/uuid"

	"github.com/escape/e-commerce-api/web"
)

// normalizeCreate validates and canonicalises a create body.
//
// Every failure is collected before returning, so a form gets all its field
// errors in one round trip instead of one per save.
func normalizeCreate(in *CreateInput) error {
	var issues []web.FieldIssue

	in.Name = strings.TrimSpace(in.Name)
	issues = append(issues, checkName(in.Name)...)

	in.SKU = strings.TrimSpace(in.SKU)
	issues = append(issues, checkSKU(in.SKU)...)

	if in.Description != nil {
		clean, ok := SanitizeDescription(*in.Description)
		if !ok {
			issues = append(issues, web.FieldIssue{Field: "description", Issue: "too_large"})
		}
		in.Description = clean
	}

	if in.Price == "" {
		in.Price = "0"
	}
	issues = append(issues, checkMoney("price", &in.Price)...)
	issues = append(issues, checkOptionalMoney("compare_at_price", in.CompareAtPrice)...)
	issues = append(issues, checkOptionalMoney("cost", in.Cost)...)

	if in.Status == "" {
		in.Status = StatusDraft
	}
	if !in.Status.Valid() {
		issues = append(issues, web.FieldIssue{Field: "status", Issue: "unsupported_value"})
	}

	in.Tags = normalizeTags(in.Tags)
	issues = append(issues, checkTags(in.Tags)...)

	in.CategoryIDs = dedupeIDs(in.CategoryIDs)
	if len(in.CategoryIDs) > MaxCategoryID {
		issues = append(issues, web.FieldIssue{Field: "category_ids", Issue: "too_long"})
	}
	in.ImageIDs = dedupeIDs(in.ImageIDs)
	if len(in.ImageIDs) > MaxImageIDs {
		issues = append(issues, web.FieldIssue{Field: "image_ids", Issue: "too_long"})
	}

	return asError(issues)
}

// normalizeUpdate validates the fields that are actually present. A field the
// client did not send is not validated, because it is not being written.
func normalizeUpdate(in *UpdateInput) error {
	var issues []web.FieldIssue
	any := false

	if in.Name.Set {
		any = true
		in.Name.Value = strings.TrimSpace(in.Name.Value)
		issues = append(issues, checkName(in.Name.Value)...)
	}
	if in.SKU.Set {
		any = true
		in.SKU.Value = strings.TrimSpace(in.SKU.Value)
		issues = append(issues, checkSKU(in.SKU.Value)...)
	}
	if in.Description.Set {
		any = true
		if in.Description.Value != nil {
			clean, ok := SanitizeDescription(*in.Description.Value)
			if !ok {
				issues = append(issues, web.FieldIssue{Field: "description", Issue: "too_large"})
			}
			in.Description.Value = clean
		}
	}
	if in.Price.Set {
		any = true
		issues = append(issues, checkMoney("price", &in.Price.Value)...)
	}
	if in.CompareAtPrice.Set {
		any = true
		issues = append(issues, checkOptionalMoney("compare_at_price", in.CompareAtPrice.Value)...)
	}
	if in.Cost.Set {
		any = true
		issues = append(issues, checkOptionalMoney("cost", in.Cost.Value)...)
	}
	if in.Status.Set {
		any = true
		if !in.Status.Value.Valid() {
			issues = append(issues, web.FieldIssue{Field: "status", Issue: "unsupported_value"})
		}
	}
	if in.Tags.Set {
		any = true
		in.Tags.Value = normalizeTags(in.Tags.Value)
		issues = append(issues, checkTags(in.Tags.Value)...)
	}
	if in.CategoryIDs.Set {
		any = true
		in.CategoryIDs.Value = dedupeIDs(in.CategoryIDs.Value)
		if len(in.CategoryIDs.Value) > MaxCategoryID {
			issues = append(issues, web.FieldIssue{Field: "category_ids", Issue: "too_long"})
		}
	}
	if in.ImageIDs.Set {
		any = true
		in.ImageIDs.Value = dedupeIDs(in.ImageIDs.Value)
		if len(in.ImageIDs.Value) > MaxImageIDs {
			issues = append(issues, web.FieldIssue{Field: "image_ids", Issue: "too_long"})
		}
	}

	if !any {
		issues = append(issues, web.FieldIssue{Field: "body", Issue: "required"})
	}
	return asError(issues)
}

// normalizeBulk validates the bulk envelope.
//
// The 500 ceiling is checked on the RAW list before de-duplication, and 501 ids
// rejects the entire request: not truncated, not partially applied (PRD-T09).
func normalizeBulk(in *BulkInput) error {
	var issues []web.FieldIssue

	if len(in.IDs) == 0 {
		issues = append(issues, web.FieldIssue{Field: "ids", Issue: "required"})
	}
	if len(in.IDs) > MaxBulkIDs {
		issues = append(issues, web.FieldIssue{Field: "ids", Issue: "too_long"})
	}
	in.IDs = dedupeIDs(in.IDs)

	switch in.Action {
	case BulkSetStatus:
		if in.Params.Status == nil {
			issues = append(issues, web.FieldIssue{Field: "params.status", Issue: "required"})
		} else if !in.Params.Status.Valid() {
			issues = append(issues, web.FieldIssue{Field: "params.status", Issue: "unsupported_value"})
		}
	case BulkAssignCategory, BulkRemoveCategory:
		if in.Params.CategoryID == nil {
			issues = append(issues, web.FieldIssue{Field: "params.category_id", Issue: "required"})
		}
	case BulkDelete:
		// No params.
	default:
		issues = append(issues, web.FieldIssue{Field: "action", Issue: "unsupported_value"})
	}

	return asError(issues)
}

func checkName(name string) []web.FieldIssue {
	switch {
	case name == "":
		return []web.FieldIssue{{Field: "name", Issue: "required"}}
	case len(name) > MaxNameChars:
		return []web.FieldIssue{{Field: "name", Issue: "too_long"}}
	}
	return nil
}

func checkSKU(sku string) []web.FieldIssue {
	switch {
	case sku == "":
		return []web.FieldIssue{{Field: "sku", Issue: "required"}}
	case len(sku) > MaxSKUChars:
		return []web.FieldIssue{{Field: "sku", Issue: "too_long"}}
	case !skuPattern.MatchString(sku):
		return []web.FieldIssue{{Field: "sku", Issue: "unsupported_value"}}
	}
	return nil
}

// checkMoney enforces the decimal shape. A negative value fails the pattern
// (which has no sign), so PRD-T02's "negative price rejected" is covered by the
// same rule that covers "three decimal places rejected".
func checkMoney(field string, value *string) []web.FieldIssue {
	v := strings.TrimSpace(*value)
	*value = v
	if !decimalPattern.MatchString(v) {
		return []web.FieldIssue{{Field: field, Issue: "unsupported_value"}}
	}
	return nil
}

func checkOptionalMoney(field string, value *string) []web.FieldIssue {
	if value == nil {
		return nil
	}
	v := *value
	return checkMoney(field, &v)
}

func checkTags(tags []string) []web.FieldIssue {
	if len(tags) > MaxTags {
		return []web.FieldIssue{{Field: "tags", Issue: "too_long"}}
	}
	for _, t := range tags {
		if len(t) > MaxTagChars {
			return []web.FieldIssue{{Field: "tags", Issue: "too_long"}}
		}
	}
	return nil
}

func normalizeTags(tags []string) []string {
	out := make([]string, 0, len(tags))
	seen := map[string]struct{}{}
	for _, t := range tags {
		t = strings.TrimSpace(t)
		if t == "" {
			continue
		}
		if _, dup := seen[t]; dup {
			continue
		}
		seen[t] = struct{}{}
		out = append(out, t)
	}
	return out
}

func dedupeIDs(ids []uuid.UUID) []uuid.UUID {
	out := make([]uuid.UUID, 0, len(ids))
	seen := map[uuid.UUID]struct{}{}
	for _, id := range ids {
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	return out
}

func asError(issues []web.FieldIssue) error {
	if len(issues) == 0 {
		return nil
	}
	return web.Validation("The request could not be validated.", issues...)
}
