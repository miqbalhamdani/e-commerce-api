// Package product implements the product catalogue: CRUD, full-text search,
// filters, bulk actions and the per-product activity log.
//
// Two layers, one folder, per the foundation contract's rules:
//   - handler.go is HTTP only. It decodes, validates shape, calls the store and
//     writes JSON. It never writes SQL.
//   - store.go owns SQL and business rules. It never touches an
//     http.ResponseWriter and never returns an HTTP status.
//
// Everything the store does runs inside exactly one db.WithTenantTx, so RLS is
// the single source of tenant truth.
package product

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"

	"github.com/google/uuid"

	"github.com/escape/e-commerce-api/feature"
	"github.com/escape/e-commerce-api/marketplacelink"
	"github.com/escape/e-commerce-api/plan"
	"github.com/escape/e-commerce-api/web"
)

func init() {
	// Mandated by the foundation contract §5. products has no deleted_at — the
	// DELETE endpoint is a hard delete — but `archived` is this feature's
	// soft-delete equivalent: an archived product is out of the catalogue and
	// must not consume a Free-tier tenant's 50-product quota. Without this
	// override a tenant that archived its way down to 10 live products would
	// still be refused a create, and the bug only ever surfaces on a tenant
	// sitting at their limit.
	plan.RegisterCount(plan.ResourceProducts, "products",
		`select count(*) from products where status <> 'archived'`)
}

// Status is the product lifecycle enum, mirroring the product_status type.
type Status string

// The complete set. Anything else is a validation error before it reaches SQL.
const (
	StatusDraft    Status = "draft"
	StatusActive   Status = "active"
	StatusArchived Status = "archived"
)

// Valid reports whether s is one of the three enum members.
func (s Status) Valid() bool {
	switch s {
	case StatusDraft, StatusActive, StatusArchived:
		return true
	}
	return false
}

// CategoryRef is a category as it appears embedded in a product.
type CategoryRef struct {
	ID   uuid.UUID `json:"id"`
	Name string    `json:"name"`
}

// BrandRef is a brand as it appears embedded in a product. The brands feature
// (migration 0010) owns the table; this package only reads it.
type BrandRef struct {
	ID   uuid.UUID `json:"id"`
	Name string    `json:"name"`
}

// FeaturedRef is the curation position of a product, as it appears embedded in a
// product. The featured-curation feature (migration 0012) owns the table; this
// package only reads it, through curation.Positions.
type FeaturedRef struct {
	Position int `json:"position"`
}

// FeaturedField renders the THREE distinct states of the `featured` key
// (featured-curation-contract.md §7.3), which `omitempty` alone cannot express:
//
//	module off              -> the key is ABSENT     (*FeaturedField == nil)
//	module on, uncurated    -> "featured": null      (Ref == nil)
//	module on, curated      -> "featured": {"position": 2}
//
// A plain *FeaturedRef with omitempty collapses the first two into "absent", and
// without omitempty it collapses them into "null". Neither is the contract.
type FeaturedField struct{ Ref *FeaturedRef }

// MarshalJSON renders nil Ref as an explicit null.
func (f FeaturedField) MarshalJSON() ([]byte, error) {
	if f.Ref == nil {
		return []byte("null"), nil
	}
	return json.Marshal(f.Ref)
}

// UnmarshalJSON exists so tests and clients can round-trip a product payload.
func (f *FeaturedField) UnmarshalJSON(b []byte) error {
	if string(b) == "null" {
		f.Ref = nil
		return nil
	}
	var ref FeaturedRef
	if err := json.Unmarshal(b, &ref); err != nil {
		return err
	}
	f.Ref = &ref
	return nil
}

// Image is a product image as it appears embedded in a product. The media
// feature (migration 0004) owns the table; this package only reads it.
type Image struct {
	ID        uuid.UUID `json:"id"`
	URL       string    `json:"url"`
	ThumbURL  *string   `json:"thumb_url"`
	AltText   *string   `json:"alt_text"`
	SortOrder int       `json:"sort_order"`
}

// Product is the response shape for every endpoint that returns a product.
//
// Money is a JSON string, never a number: numeric(12,2) round-tripped through
// float64 in Go or JS loses cents. Price is always present; the other two are
// nullable.
type Product struct {
	ID             uuid.UUID     `json:"id"`
	Name           string        `json:"name"`
	SKU            string        `json:"sku"`
	Description    *string       `json:"description"`
	Price          string        `json:"price"`
	CompareAtPrice *string       `json:"compare_at_price"`
	Cost           *string       `json:"cost"`
	Status         Status        `json:"status"`
	Tags           []string      `json:"tags"`
	Categories     []CategoryRef `json:"categories"`

	// Brand is a POINTER with omitempty, load-bearing twice: an unbranded product
	// omits the key rather than sending "brand": null, and a tenant with the
	// brands module off gets it omitted too (BRA-T10).
	Brand *BrandRef `json:"brand,omitempty"`

	// Featured carries the three-state `featured` key. See FeaturedField.
	Featured *FeaturedField `json:"featured,omitempty"`

	Images []Image `json:"images"`

	// The three variant fields. All THREE are omitted entirely when the caller
	// has the variants module off (VAR-T20), so a disabled tenant's payload is
	// byte-identical to v2. PriceIsFrom carries the same bit as HasVariants under
	// a presentation name, so the form's read-only price rule is a one-field
	// check.
	OptionNames []string `json:"option_names,omitempty"`
	HasVariants *bool    `json:"has_variants,omitempty"`
	PriceIsFrom *bool    `json:"price_is_from,omitempty"`

	// MarketplaceLinks is a POINTER TO A SLICE, and that is load-bearing:
	// `omitempty` on a pointer omits only nil, not an empty slice behind it, which
	// is the only way to render the three states the frontend needs —
	//
	//	module off        -> key ABSENT       (nil)
	//	module on, none   -> "[]"             (&[]Link{})
	//	module on, some   -> "[ … ]", ascending position
	//
	// A plain []marketplacelink.Link with omitempty would drop `[]` too, and the
	// frontend could not tell "module off" from "no links" (MKT-T08). Same rule as
	// HasVariants/PriceIsFrom above and brands' Brand.
	MarketplaceLinks *[]marketplacelink.Link `json:"marketplace_links,omitempty"`

	CreatedAt string `json:"created_at"`
	UpdatedAt string `json:"updated_at"`
}

// ---------------------------------------------------------------------------
// Variants — the wire shapes (docs/03 §4.1)
// ---------------------------------------------------------------------------

// Variant is one row of a product's variant set, as it appears on the wire.
//
// Money is a decimal string everywhere, never a number.
type Variant struct {
	ID             uuid.UUID  `json:"id"`
	OptionValues   []string   `json:"option_values"`
	SKU            *string    `json:"sku"`
	Price          string     `json:"price"`
	CompareAtPrice *string    `json:"compare_at_price"`
	WeightGrams    *int       `json:"weight_grams"`
	ImageID        *uuid.UUID `json:"image_id"`
	IsActive       bool       `json:"is_active"`
	Position       int        `json:"position"`
}

// VariantSet is the 200 body of GET /products/{id}/variants.
//
// Data and OptionNames never serialise as null. Both are non-paginated
// collections, so neither carries meta — the 100-variant cap is what makes
// pagination unnecessary.
type VariantSet struct {
	OptionNames []string  `json:"option_names"`
	Data        []Variant `json:"data"`
}

// ReplaceResult is the 200 body of PUT /products/{id}/variants: the same two
// fields plus the product's recomputed price.
type ReplaceResult struct {
	VariantSet
	Product ReplaceResultProduct `json:"product"`
}

// ReplaceResultProduct is the parent-price echo of a replace.
type ReplaceResultProduct struct {
	ID          uuid.UUID `json:"id"`
	Price       string    `json:"price"`
	PriceIsFrom bool      `json:"price_is_from"`
}

// ReplaceVariantsInput is the PUT /products/{id}/variants body.
//
// BOTH FIELDS ARE POINTERS TO SLICES, deliberately. A field where "absent" and
// "present but empty" mean different things cannot use `[]T` with a `required`
// validate tag: `required` fails on a zero-length slice, so `"variants": []` —
// which MEANS "delete every variant" — would be rejected as a missing field. The
// curation run hit exactly this and replaced the tag; the variant set has the
// same shape, so it uses the same fix. Absent is a 400 `required`; empty is a
// legitimate clear-the-set.
type ReplaceVariantsInput struct {
	OptionNames *[]string       `json:"option_names"`
	Variants    *[]VariantInput `json:"variants"`
}

// VariantInput is one submitted variant.
//
// `id` and `position` are NOT accepted. Position is the array index; an `id` in
// the body would be silently discarded on the delete-and-reinsert path, and
// accepting a field that is thrown away is how a client comes to believe variant
// ids are stable.
type VariantInput struct {
	OptionValues []string `json:"option_values"`
	SKU          *string  `json:"sku"`
	Price        string   `json:"price"`
	// CompareAtPrice, WeightGrams and ImageID are nullable, not optional: a PUT
	// is a whole set, not a patch.
	CompareAtPrice *string    `json:"compare_at_price"`
	WeightGrams    *int       `json:"weight_grams"`
	ImageID        *uuid.UUID `json:"image_id"`
	IsActive       *bool      `json:"is_active"` // absent => true
}

// ---------------------------------------------------------------------------
// Inputs
//
// None of these structs has an organization_id, created_by, id or created_at
// field. Mass assignment is not filtered after decoding — it is unmappable,
// and web.Decode rejects unknown fields outright.
// ---------------------------------------------------------------------------

// CreateInput is the POST /products body.
type CreateInput struct {
	Name           string      `json:"name"`
	SKU            string      `json:"sku"`
	Description    *string     `json:"description"`
	Price          string      `json:"price"`
	CompareAtPrice *string     `json:"compare_at_price"`
	Cost           *string     `json:"cost"`
	Status         Status      `json:"status"`
	Tags           []string    `json:"tags"`
	CategoryIDs    []uuid.UUID `json:"category_ids"`
	ImageIDs       []uuid.UUID `json:"image_ids"`
	// BrandID is one optional scalar. Existence is NOT pre-checked; the composite
	// FK products_brand_same_org_fkey is the arbiter, so a nonexistent id and
	// another tenant's id produce the same error and the endpoint is not a
	// tenant-membership oracle (brands-contract.md §7.1e).
	BrandID *uuid.UUID `json:"brand_id"`
	// MarketplaceLinks is an Optional EVEN ON CREATE. The Set flag is how the
	// replace-set distinguishes "key omitted" (no links) from `[]` and from `null`
	// (both of which are an explicit empty set), and a plain slice cannot express
	// that. The 403 gate on create reads the RAW body keys (bodyFieldNames), so it
	// does not depend on this flag — but the store does.
	MarketplaceLinks Optional[[]marketplacelink.Input] `json:"marketplace_links"`
}

// UpdateInput is the PATCH /products/{id} body.
//
// Every field is a double pointer or an explicit Optional so that omitted is
// distinguishable from null: omitting compare_at_price leaves it alone,
// sending null clears it. Without that distinction a form that does not render
// a field silently wipes it.
type UpdateInput struct {
	Name           Optional[string]      `json:"name"`
	SKU            Optional[string]      `json:"sku"`
	Description    Optional[*string]     `json:"description"`
	Price          Optional[string]      `json:"price"`
	CompareAtPrice Optional[*string]     `json:"compare_at_price"`
	Cost           Optional[*string]     `json:"cost"`
	Status         Optional[Status]      `json:"status"`
	Tags           Optional[[]string]    `json:"tags"`
	CategoryIDs    Optional[[]uuid.UUID] `json:"category_ids"`
	ImageIDs       Optional[[]uuid.UUID] `json:"image_ids"`
	// BrandID in Optional form, so "brand_id": null clears it and an omitted key
	// leaves it. Absent is not null.
	BrandID Optional[*uuid.UUID] `json:"brand_id"`
	// MarketplaceLinks is a REPLACE-SET: an omitted key leaves the links
	// untouched, `[]` deletes them all, `null` is identical to `[]`, and a list
	// replaces the whole set at positions 0..n-1. Exactly the shape category_ids
	// and image_ids already have.
	MarketplaceLinks Optional[[]marketplacelink.Input] `json:"marketplace_links"`
}

// presentFields returns the body field names the caller actually sent, derived
// from the Optional bits rather than by reflecting over the struct.
//
// It is what web.RejectDisabledFields consumes: an omitted brand_id must pass and
// `"brand_id": null` must be rejected, so presence — not value — is the signal.
// It is a HAND-MAINTAINED switch, not reflection: every gated key added to
// gatedProductFields that also has a field on this struct must be listed here or
// the gate cannot see it.
func (in UpdateInput) presentFields() []string {
	var out []string
	if in.BrandID.Set {
		out = append(out, "brand_id")
	}
	// Present with ANY value is a write, including `null` — links must not be
	// clearable through a disabled module (MKT-T08).
	if in.MarketplaceLinks.Set {
		out = append(out, "marketplace_links")
	}
	return out
}

// presentFields is the CreateInput equivalent. A pointer field is present exactly
// when it is non-nil; `"brand_id": null` on a CREATE is indistinguishable from an
// omitted key at the struct level, which is why creates re-read the raw body —
// see createPresentFields in handler.go.
func (in CreateInput) presentFields() []string {
	var out []string
	if in.BrandID != nil {
		out = append(out, "brand_id")
	}
	if in.MarketplaceLinks.Set {
		out = append(out, "marketplace_links")
	}
	return out
}

// ---------------------------------------------------------------------------
// Feature gating of product fields and query parameters
//
// NEITHER MAP EXISTED before this run: web/feature.go:98 showed the shape in a
// doc comment only. Both are created here, next to the DTOs they guard, with all
// three modules' entries at once (brands-contract.md §7.1f).
//
// The FIRST gated name in sorted order is reported, so the response is
// deterministic and a client fixing one field at a time terminates. That
// behaviour lives in web.firstDisabled; this comment is the record of why it
// matters, carried over from the doc comment these maps replace.
// ---------------------------------------------------------------------------

// gatedProductFields maps a WRITE BODY field name to the module that owns it.
//
// "variants" and "option_names" have no corresponding field on CreateInput or
// UpdateInput today and are listed anyway: they reserve the names, so a future
// agent that adds a variants key to the product body cannot ship it ungated.
var gatedProductFields = map[string]feature.Key{
	"brand_id":          feature.Brands,
	"variants":          feature.Variants,
	"option_names":      feature.Variants,
	"marketplace_links": feature.MarketplaceLinks,
}

// gatedProductQuery maps a LIST QUERY parameter name to the module that owns it.
// A gated param present with ANY value — including empty — is a 403 (FEAT-T09).
var gatedProductQuery = map[string]feature.Key{
	"brand_id":     feature.Brands,
	"has_variants": feature.Variants,
	"featured":     feature.Featured,
}

// GatedQueryKeys returns the gated list-parameter names, for the contract doc and
// for the test that asserts the map has not silently shrunk.
func GatedQueryKeys() []string {
	out := make([]string, 0, len(gatedProductQuery))
	for k := range gatedProductQuery {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// RejectDisabledFilters is the gated check for a filter set, covering BOTH the
// parameter names in gatedProductQuery and the one gated SORT VALUE.
//
// Exported because two callers need it and neither may own a second copy of the
// map: the list handler (over r.URL.Query()) and the CSV export handler (over the
// request body's filter object, BEFORE ParseListFilters — otherwise an export
// carrying brand_id from a brands-disabled tenant reaches SQL).
//
// `sort=featured` needs the same treatment but is a VALUE of an ungated param, so
// web.RejectDisabledQuery cannot see it. It is rejected explicitly here (CUR-T10).
func RejectDisabledFilters(ident web.Identity, v url.Values) error {
	if err := web.RejectDisabledQuery(ident, v, gatedProductQuery); err != nil {
		return err
	}
	switch strings.TrimSpace(v.Get("sort")) {
	case SortFeatured, "-" + SortFeatured:
		if !ident.Features.Enabled(feature.Featured) {
			return web.FeatureDisabledField(feature.Featured, "sort")
		}
	}
	return nil
}

// Optional distinguishes "key absent" from "key present with value null".
// encoding/json only calls UnmarshalJSON when the key is present, which is
// exactly the signal Set records.
type Optional[T any] struct {
	Set   bool
	Value T
}

// UnmarshalJSON records that the key was present, then decodes into Value.
func (o *Optional[T]) UnmarshalJSON(b []byte) error {
	o.Set = true
	if string(b) == "null" {
		var zero T
		o.Value = zero
		return nil
	}
	return json.Unmarshal(b, &o.Value)
}

// BulkAction is the discriminator of POST /products/bulk.
type BulkAction string

// The complete set of bulk actions.
const (
	BulkSetStatus      BulkAction = "set_status"
	BulkAssignCategory BulkAction = "assign_category"
	BulkRemoveCategory BulkAction = "remove_category"
	BulkDelete         BulkAction = "delete"
)

// MaxBulkIDs is a hard ceiling, not a truncation point: 501 ids rejects the
// whole request before any work happens (PRD-T09).
const MaxBulkIDs = 500

// BulkParams are the per-action parameters.
type BulkParams struct {
	Status     *Status    `json:"status"`
	CategoryID *uuid.UUID `json:"category_id"`
}

// BulkInput is the POST /products/bulk body.
type BulkInput struct {
	IDs    []uuid.UUID `json:"ids"`
	Action BulkAction  `json:"action"`
	Params BulkParams  `json:"params"`
}

// BulkItemError is one entry of the partial-failure report.
type BulkItemError struct {
	ID      uuid.UUID `json:"id"`
	Code    string    `json:"code"`
	Message string    `json:"message"`
}

// BulkResult is the 200 body of POST /products/bulk.
type BulkResult struct {
	Succeeded int             `json:"succeeded"`
	Failed    int             `json:"failed"`
	Errors    []BulkItemError `json:"errors"`
	// Unfeatured is how many curation rows a set_status action removed, for the
	// toast "42 updated · 3 removed from Featured" (docs/04 §212-213). ALWAYS
	// present, 0 when nothing was removed, so the client can branch on > 0
	// without an existence check.
	Unfeatured int `json:"unfeatured"`
}

// FieldChange is one field of an activity diff, rendered exactly as the API
// renders the field itself (money as a decimal string).
type FieldChange struct {
	Old any `json:"old"`
	New any `json:"new"`
}

// ActivityActor is the attributed user, or null for a system action.
type ActivityActor struct {
	ID       uuid.UUID `json:"id"`
	FullName string    `json:"full_name"`
}

// ActivityEntry is one row of GET /products/{id}/activity.
type ActivityEntry struct {
	ID        uuid.UUID              `json:"id"`
	Action    string                 `json:"action"`
	User      *ActivityActor         `json:"user"`
	Diff      map[string]FieldChange `json:"diff"`
	CreatedAt string                 `json:"created_at"`
}

// ---------------------------------------------------------------------------
// Store sentinels
//
// The store returns these; the handler maps them to status codes. The store
// never knows what an HTTP status is.
// ---------------------------------------------------------------------------

// CodeInvalidCategory is this feature's own error code. It is not in the
// foundation's ErrorCode set because no other feature raises it.
const CodeInvalidCategory web.ErrorCode = "INVALID_CATEGORY"

// ErrSKUConflict is a duplicate SKU within the tenant. ExistingID lets the
// create form link straight to the product that already owns the SKU.
type ErrSKUConflict struct {
	SKU        string
	ExistingID uuid.UUID
}

func (e *ErrSKUConflict) Error() string { return "sku already exists: " + e.SKU }

// APIError renders the 409.
func (e *ErrSKUConflict) APIError() *web.APIError {
	return web.Conflict("A product with this SKU already exists.", map[string]any{
		"issue":               "already_exists",
		"field":               "sku",
		"existing_product_id": e.ExistingID,
	})
}

// ErrInvalidCategory is raised by linkCategories when at least one requested
// category id was not visible in the tenant. It carries the offending ids so
// the form can clear stale selections.
//
// The message is deliberately identical for "belongs to another organization"
// and "does not exist": distinguishing them would make the endpoint a
// tenant-membership oracle.
type ErrInvalidCategory struct {
	IDs []uuid.UUID
}

func (e *ErrInvalidCategory) Error() string {
	parts := make([]string, 0, len(e.IDs))
	for _, id := range e.IDs {
		parts = append(parts, id.String())
	}
	return "invalid category ids: " + strings.Join(parts, ",")
}

// APIError renders the 422.
func (e *ErrInvalidCategory) APIError() *web.APIError {
	ids := make([]string, 0, len(e.IDs))
	for _, id := range e.IDs {
		ids = append(ids, id.String())
	}
	return &web.APIError{
		Status:  http.StatusUnprocessableEntity,
		Code:    CodeInvalidCategory,
		Message: "One or more categories could not be found.",
		Details: map[string]any{"field": "category_ids", "category_ids": ids},
	}
}

// invalidCategoryFor builds the same 422 for a single id, used by bulk
// assign_category where the offending id came from params.
func invalidCategoryFor(id uuid.UUID) *web.APIError {
	return (&ErrInvalidCategory{IDs: []uuid.UUID{id}}).APIError()
}

func fieldIssue(field, issue string) *web.APIError {
	return web.Validation(fmt.Sprintf("%s is invalid.", field), web.FieldIssue{Field: field, Issue: issue})
}

// brandNotFound is the answer to both "no such brand" and "another tenant's
// brand" — deliberately one error, or the endpoint becomes a membership oracle.
//
// A 400 field issue, matching ErrParentNotFound in categories: not a 404 (the
// product request itself is fine) and not a 422 (INVALID_CATEGORY exists because
// categories are a SET whose offending members must be listed back; brand_id is
// one scalar).
func brandNotFound() *web.APIError { return fieldIssue("brand_id", "not_found") }

// ---------------------------------------------------------------------------
// Variant sentinels
// ---------------------------------------------------------------------------

// CodeLimitExceeded is the canonical code for a FIXED ceiling that no plan
// raises: 100 variants per product, 3 option names per product.
//
// 402 PLAN_LIMIT_REACHED means "your plan won't allow more, talk to us"; 422
// LIMIT_EXCEEDED means "no plan raises this ceiling". IT MUST NEVER RENDER THE
// UPGRADE MODAL (VAR-T04, FEAT-T12). Declared here exactly as brand and curation
// declare their own copies; it is not in web's ErrorCode set because it carries no
// shared construction.
const CodeLimitExceeded web.ErrorCode = "LIMIT_EXCEEDED"

// ErrVariantCombo is a duplicate option-value combination within one product.
//
// Detected case-insensitively at the chokepoint, which makes the stricter rule
// effective while uq_variants_combo (over text[], so case-sensitive) stays the
// backstop.
type ErrVariantCombo struct{ OptionValues []string }

func (e *ErrVariantCombo) Error() string {
	return "duplicate variant combination: " + strings.Join(e.OptionValues, "/")
}

// APIError renders the 409.
func (e *ErrVariantCombo) APIError() *web.APIError {
	return web.Conflict("Two variants have the same option values.", map[string]any{
		"issue":         "duplicate_combination",
		"field":         "variants",
		"option_values": e.OptionValues,
	})
}

// ErrVariantSKU is a variant SKU already used by a product or another variant in
// this tenant (VAR-04).
//
// It deliberately does NOT carry an existing_product_id. ErrSKUConflict does,
// because a product SKU collision is with a product the user can open; a variant
// SKU collision may be with a variant, which has no page and no stable id.
type ErrVariantSKU struct{ SKU string }

func (e *ErrVariantSKU) Error() string { return "variant sku already exists: " + e.SKU }

// APIError renders the 409.
func (e *ErrVariantSKU) APIError() *web.APIError {
	return web.Conflict("This SKU is already in use.", map[string]any{
		"issue": "sku_already_exists",
		"field": "sku",
		"sku":   e.SKU,
	})
}

// ErrVariantLimit is one of the two fixed variant ceilings.
type ErrVariantLimit struct {
	Field string
	Limit int
	Given int
}

func (e *ErrVariantLimit) Error() string {
	return fmt.Sprintf("%s exceeds the fixed limit of %d (given %d)", e.Field, e.Limit, e.Given)
}

// APIError renders the 422. `details` carries neither `used` nor `plan`: those are
// 402 fields, and a client that saw them might route this into its upgrade path.
func (e *ErrVariantLimit) APIError() *web.APIError {
	return &web.APIError{
		Status:  http.StatusUnprocessableEntity,
		Code:    CodeLimitExceeded,
		Message: fmt.Sprintf("At most %d %s are allowed.", e.Limit, limitNoun(e.Field)),
		Details: map[string]any{"field": e.Field, "limit": e.Limit, "given": e.Given},
	}
}

func limitNoun(field string) string {
	if field == "option_names" {
		return "options per product"
	}
	return "variants per product"
}

// ErrVariantImage is an image_id that is not an image of THIS product.
//
// The message and the (absent) details are byte-identical whether the id belongs
// to another product in this tenant, to another tenant, or to nothing. Only the
// cross-tenant case MUST be indistinguishable; the other two are folded in rather
// than maintaining two messages one of which is a membership oracle.
type ErrVariantImage struct{}

func (e *ErrVariantImage) Error() string { return "variant image is not an image of this product" }

// APIError renders the 404 with details: null.
func (e *ErrVariantImage) APIError() *web.APIError {
	return &web.APIError{
		Status:  http.StatusNotFound,
		Code:    web.CodeNotFound,
		Message: "One or more images could not be found.",
	}
}

// ErrPriceDerived is a PATCH naming `price` on a product whose price is derived
// from its variants.
//
// Silently ignoring the field would let a form believe a write landed; accepting
// it would put an authored value in a column the next variant save overwrites.
var ErrPriceDerived = errors.New("product: price is derived from variants")

func priceDerivedError() *web.APIError {
	return web.Validation("This product's price is derived from its variants.",
		web.FieldIssue{Field: "price", Issue: "derived_from_variants"})
}
