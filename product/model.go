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
	"fmt"
	"net/http"
	"strings"

	"github.com/google/uuid"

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
	Images         []Image       `json:"images"`
	CreatedAt      string        `json:"created_at"`
	UpdatedAt      string        `json:"updated_at"`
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
