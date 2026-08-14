package product

import (
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"

	"github.com/escape/e-commerce-api/marketplacelink"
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

	if err := asError(issues); err != nil {
		return err
	}
	return checkMarketplaceLinks(in.MarketplaceLinks)
}

// checkMarketplaceLinks runs the link validator and returns its ready-made error.
//
// It runs AFTER the product's own field issues have been reported, not merged
// with them: marketplacelink.Validate owns a complete *web.APIError — either the
// 400 with dot-indexed `marketplace_links.N.field` paths, or the 422
// LIMIT_EXCEEDED for the 8-link ceiling — and a 422 cannot be merged into a 400's
// issue array. A body with both a bad `name` and a bad link therefore reports the
// name first; the form fixes it, resubmits, and gets every link issue at once.
//
// Validate normalises IN PLACE (trimming labels, collapsing "" to nil), so the
// value the store writes is the value that was checked. Nil and empty are both
// valid: clearing the set is always allowed.
func checkMarketplaceLinks(in Optional[[]marketplacelink.Input]) error {
	if !in.Set {
		return nil
	}
	if err := marketplacelink.Validate(in.Value); err != nil {
		return err
	}
	return nil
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

	// A body naming ONLY brand_id is a legitimate PATCH — assigning or clearing a
	// product's brand is one field and nothing else, which is exactly what the
	// product form sends when the brand is the only thing the user changed
	// (`buildPatch` diffs field by field). Omitting this made every
	// brand-only save a 400 {body, required}, including the inline-create path
	// docs/04 §5.2 specifies. `null` clears and must count too, so the test is
	// `.Set`, never `.Value != nil`.
	if in.BrandID.Set {
		any = true
	}

	// A body naming ONLY marketplace_links is a legitimate PATCH, so it counts
	// towards `any`. The links themselves are validated after the field issues —
	// see checkMarketplaceLinks.
	if in.MarketplaceLinks.Set {
		any = true
	}

	if !any {
		issues = append(issues, web.FieldIssue{Field: "body", Issue: "required"})
	}
	if err := asError(issues); err != nil {
		return err
	}
	return checkMarketplaceLinks(in.MarketplaceLinks)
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

// normalizeReplaceVariants validates and canonicalises a PUT
// /products/{id}/variants body.
//
// FIRST FAILURE WINS, one issue per response, in the order below. That differs
// from normalizeCreate, which collects every issue: a variant set is up to 100
// rows and returning 100 issues for one bad column helps nobody, while the client
// grid can only usefully surface one row at a time anyway.
//
// Option names and values are STORED AS TYPED. Both are compared
// case-insensitively — names for duplicate detection here, values for
// duplicate-combination detection in the store.
func normalizeReplaceVariants(in *ReplaceVariantsInput) error {
	// Absent is a missing field; present-but-empty is a legitimate clear-the-set.
	// This is exactly why both fields are *[]T — see ReplaceVariantsInput.
	if in.OptionNames == nil {
		return fieldIssue("option_names", "required")
	}
	if in.Variants == nil {
		return fieldIssue("variants", "required")
	}

	// 1. option_names.
	names := *in.OptionNames
	seen := map[string]struct{}{}
	for i := range names {
		names[i] = strings.TrimSpace(names[i])
		switch {
		case names[i] == "":
			return fieldIssue("option_names", "required")
		case len(names[i]) > MaxOptionNameChars:
			return fieldIssue("option_names", "too_long")
		}
		key := strings.ToLower(names[i])
		if _, dup := seen[key]; dup {
			return fieldIssue("option_names", "duplicate_value")
		}
		seen[key] = struct{}{}
	}
	// A FIXED CAP IS NOT A MALFORMED FIELD: 422 LIMIT_EXCEEDED, never 400 and
	// never the upgrade modal (VAR-T04).
	if len(names) > MaxOptionNames {
		return (&ErrVariantLimit{
			Field: "option_names", Limit: MaxOptionNames, Given: len(names),
		}).APIError()
	}
	*in.OptionNames = names

	// 2. variants — the count ceiling, before any per-row work.
	variants := *in.Variants
	if len(variants) > MaxVariants {
		return (&ErrVariantLimit{
			Field: "variants", Limit: MaxVariants, Given: len(variants),
		}).APIError()
	}

	for i := range variants {
		v := &variants[i]

		// 3. Arity. The store re-checks under the row lock; this is the fast fail.
		if len(v.OptionValues) != len(names) {
			return fieldIssue(fmt.Sprintf("variants.%d.option_values", i), "arity_mismatch")
		}

		// 4. Each option value.
		for j := range v.OptionValues {
			v.OptionValues[j] = strings.TrimSpace(v.OptionValues[j])
			switch {
			case v.OptionValues[j] == "":
				return fieldIssue(fmt.Sprintf("variants.%d.option_values", i), "required")
			case len(v.OptionValues[j]) > MaxOptionValueChars:
				return fieldIssue(fmt.Sprintf("variants.%d.option_values", i), "too_long")
			}
		}

		// 5. Money, through the SEAM's validator, so import, API and variants
		// agree on what a decimal is.
		price, err := ParseMoney(v.Price)
		if err != nil {
			return fieldIssue(fmt.Sprintf("variants.%d.price", i), issueOf(err))
		}
		v.Price = price
		if v.CompareAtPrice != nil {
			cap, err := ParseMoney(*v.CompareAtPrice)
			if err != nil {
				return fieldIssue(fmt.Sprintf("variants.%d.compare_at_price", i), issueOf(err))
			}
			v.CompareAtPrice = &cap
		}

		// 6. sku. nil and "" both normalise to nil; a non-empty value runs the
		// same alphabet and 64-char bound a PRODUCT sku does, because they share
		// one namespace (VAR-04).
		if v.SKU != nil {
			sku := strings.TrimSpace(*v.SKU)
			if sku == "" {
				v.SKU = nil
			} else {
				clean, err := ValidateSKU(sku)
				if err != nil {
					return fieldIssue(fmt.Sprintf("variants.%d.sku", i), issueOf(err))
				}
				v.SKU = &clean
			}
		}

		// 7. weight_grams and is_active.
		if v.WeightGrams != nil && *v.WeightGrams < 0 {
			return fieldIssue(fmt.Sprintf("variants.%d.weight_grams", i), "negative_value")
		}
		if v.IsActive == nil {
			t := true
			v.IsActive = &t
		}
	}
	*in.Variants = variants

	// 8. Empty option_names REQUIRES empty variants. Dropping the axes while
	// keeping rows is the one shape the arity rule cannot describe.
	if len(names) == 0 && len(variants) > 0 {
		return fieldIssue("variants", "arity_mismatch")
	}
	return nil
}

// issueOf pulls the machine issue code out of a seam *FieldError, so the API and
// the CSV report describe the same bad cell with the same word.
func issueOf(err error) string {
	var fe *FieldError
	if errors.As(err, &fe) {
		return fe.Issue
	}
	return "unsupported_value"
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
