// Package curation implements the featured-products list: a single ordered,
// capped, per-organization collection of active products.
//
// Two layers, one folder, per the foundation contract's rules:
//   - handler.go is HTTP only. It decodes, checks shape, calls the store and
//     writes JSON. It never writes SQL.
//   - store.go owns SQL and business rules. It never touches an
//     http.ResponseWriter and never returns an HTTP status.
//   - seam.go is the cross-feature exported surface. Every function there takes
//     the CALLER's pgx.Tx and opens no transaction of its own, exactly like
//     plan.CheckLimit and dashboard.CountCatalog.
//
// Dependency direction: curation -> db, feature, web, activity. It imports NO
// feature package, so product -> curation and dashboard -> curation are both
// acyclic.
//
// curation deliberately never calls dashboard.InvalidateCounts: curating a
// product changes no product, category or membership count, so the counts cache
// is untouched by this feature. The dashboard STRIP is read uncached.
package curation

import (
	"net/http"

	"github.com/google/uuid"

	"github.com/escape/e-commerce-api/feature"
	"github.com/escape/e-commerce-api/web"
)

func init() {
	// Registered from an init() in the package that OWNS the table, mirroring
	// plan.RegisterCount at product/model.go:26-36.
	//
	// BlocksDisable is deliberately unset: disabling `featured` with data present
	// is allowed (FEAT-T06, docs/02 §566 — it "only adds a menu item"). Only
	// variants blocks.
	//
	// Table is probed with to_regclass by feature.UsageFor, so the counter
	// reports 0 rather than erroring on a database where 0012 is not applied.
	// The query takes no arguments and is RLS-scoped by the caller's transaction.
	feature.RegisterUsage(feature.Featured, feature.Counter{
		Label: "featured",
		Table: "product_curations",
		Query: `select count(*) from product_curations`,
	})
}

// ---------------------------------------------------------------------------
// Wire types
// ---------------------------------------------------------------------------

// ImageRef is the product's sort_order = 0 image, projected down to the one
// field the screen renders. A full image object would invite it to render an
// original.
type ImageRef struct {
	ThumbURL string `json:"thumb_url"`
}

// ProductRef is the minimal product projection the featured list exposes. No
// cost, no compare_at_price, no created_by name, no email.
//
// Status is projected even though the invariant says every entry is `active`,
// because the invariant has one narrow window in which it can briefly be false
// and a silently wrong badge is worse than a visible one.
type ProductRef struct {
	ID     uuid.UUID `json:"id"`
	Name   string    `json:"name"`
	SKU    string    `json:"sku"`
	Price  string    `json:"price"`
	Status string    `json:"status"`
	Image  *ImageRef `json:"image"`
}

// Entry is one row of the featured list. Position is the DENSE rank,
// 0 … count-1, always contiguous — not necessarily the stored column value.
type Entry struct {
	Position int        `json:"position"`
	Product  ProductRef `json:"product"`
}

// ListMeta is a FEATURE-SPECIFIC meta, not web.Meta: this collection is not
// paginated (it is capped at 50, so a page is meaningless).
//
// Max is on the wire so the client renders the cap message from the server's
// number rather than a second hardcoded 50. It is not a plan limit and never
// appears in plans.json.
type ListMeta struct {
	Count int `json:"count"`
	Max   int `json:"max"`
}

// ListResponse is the body of both GET /featured and PUT /featured. The two are
// byte-identical in shape: the client has just replaced the list optimistically
// and needs the authoritative order back to reconcile without a second round
// trip.
type ListResponse struct {
	Data []Entry  `json:"data"`
	Meta ListMeta `json:"meta"`
}

func newListResponse(entries []Entry) ListResponse {
	if entries == nil {
		entries = make([]Entry, 0)
	}
	return ListResponse{Data: entries, Meta: ListMeta{Count: len(entries), Max: MaxFeatured}}
}

// ReplaceInput is the PUT /featured body: the complete list, in the desired
// order.
//
// The field is a POINTER to a slice, which diverges from the design's
// `[]uuid.UUID` with `validate:"required,max=50,dive,required"`, for two
// reasons the tag cannot express:
//
//   - go-playground's `required` fails on a slice of length zero, but an EMPTY
//     ARRAY IS LEGAL here and clears the list. A pointer distinguishes absent
//     (nil -> 400 required) from present-and-empty (non-nil, len 0 -> 200).
//   - `max=50` would render 51 ids as a 400, and the 50-entry ceiling is a
//     422 LIMIT_EXCEEDED. The handler checks length itself, first.
type ReplaceInput struct {
	OrderedProductIDs *[]uuid.UUID `json:"ordered_product_ids" validate:"required"`
}

// IDs returns the decoded ids, or nil when the field was absent.
func (in ReplaceInput) IDs() []uuid.UUID {
	if in.OrderedProductIDs == nil {
		return nil
	}
	return *in.OrderedProductIDs
}

// ---------------------------------------------------------------------------
// Errors
// ---------------------------------------------------------------------------

// CodeLimitExceeded is the canonical code for a FIXED ceiling no plan raises
// (CHEATSHEET-api-conventions.md). It is NOT a plan limit: 402
// PLAN_LIMIT_REACHED means "your plan won't allow more, talk to us", while 422
// LIMIT_EXCEEDED means "no plan raises this ceiling". It must never render the
// upgrade modal.
//
// Declared here rather than in web/ following the precedent of
// product.CodeInvalidCategory: a feature-specific semantic 422 lives with the
// feature that raises it.
const CodeLimitExceeded web.ErrorCode = "LIMIT_EXCEEDED"

// errLimitExceeded builds the 422 for a list longer than MaxFeatured. details is
// a free-form object, which the api-conventions cheatsheet permits for 422.
func errLimitExceeded(used int) *web.APIError {
	return &web.APIError{
		Status:  http.StatusUnprocessableEntity,
		Code:    CodeLimitExceeded,
		Message: "You can feature at most 50 products. Remove one to add another.",
		Details: map[string]any{"resource": "featured", "limit": MaxFeatured, "used": used},
	}
}

// errDuplicateIDs builds the 400 for a body naming the same product twice.
//
// Without this check the id appears twice in the WITH ORDINALITY source, the
// upsert assigns it two positions, and the (organization_id, product_id) primary
// key raises 23505 — which web.ErrorFrom maps to a generic 409, "conflict" for
// what is a malformed request.
func errDuplicateIDs() *web.APIError {
	return web.Validation("Each product may appear only once.",
		web.FieldIssue{Field: "ordered_product_ids", Issue: "duplicate"})
}

// errNotActive builds the 409 for listed products that are not `active`.
//
// Echoing the ids is safe here — unlike on the 404 — precisely because tenant
// scope has already been resolved, so every id in this list has been proven to
// exist inside the caller's own organization. Sorted, so the response is
// deterministic.
func errNotActive(ids []string) *web.APIError {
	return web.Conflict("Only active products can be featured.",
		map[string]any{"issue": "not_active", "product_ids": ids})
}

// errUnknownProducts builds the 404 for an id that is absent OR in another
// tenant. details stays NULL: the cheatsheet is normative that a 404 carries
// null and that a cross-tenant row is indistinguishable from an absent one, so a
// cross-tenant id is byte-identical to a random uuid here.
func errUnknownProducts() *web.APIError {
	return web.NotFound("Product")
}
