// Package brand owns the per-tenant brand catalogue: a flat list of at most
// 1,000 brands per organization, its CRUD surface and the guarded delete flow
// that detaches products before removing a brand.
//
// Layering follows the foundation contract: handler.go is HTTP only, store.go is
// SQL and rules only, and every store method body runs inside db.WithTenantTx so
// RLS scopes every statement to the caller's organization.
//
// This package owns migration 0010 (the brands table, products.brand_id and its
// composite same-org FK). It owns no Go file under product/, importer/ or
// exporter/ — everything those packages must do on brands' behalf is enumerated
// in docs/design/brands-contract.md §7.
package brand

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/escape/e-commerce-api/feature"
	"github.com/escape/e-commerce-api/web"
)

// init registers the module's usage counter, mirroring plan.RegisterCount in
// product/model.go. feature.Brands is DECLARED in feature/features.go — this
// package only consumes it.
//
// BlocksDisable stays false and Reason nil: only variants blocks a disable
// (FEAT-T06). Setting it here would make disabling the module impossible for any
// tenant that ever created a brand.
func init() {
	feature.RegisterUsage(feature.Brands, feature.Counter{
		Label: "brands",
		Table: "brands",
		Query: `select count(*) from brands`,
	})
}

// Limits. The three length caps are enforced twice: here, and by the
// brands_name_len / brands_desc_len / brands_website_url_len CHECK constraints
// in migration 0010.
const (
	MaxNameLen        = 120  // brands_name_len
	MaxDescriptionLen = 2000 // brands_desc_len
	MaxWebsiteURLLen  = 2048 // brands_website_url_len
	MaxSearchLen      = 100

	// MaxBrandsPerOrg is BRA-08's sanity ceiling. It is a STORE CHECK, not a
	// constraint and not a trigger: docs/02 §3.6a is explicit that no
	// correctness depends on the number. See Store.Create for why the
	// READ COMMITTED race is deliberately left open.
	MaxBrandsPerOrg = 1000
)

// Brand is one brand, as rendered by the API.
type Brand struct {
	ID          uuid.UUID `json:"id"`
	Name        string    `json:"name"`
	Slug        string    `json:"slug"`
	Description *string   `json:"description"`
	WebsiteURL  *string   `json:"website_url"`

	// ProductCount counts EVERY product carrying this brand regardless of
	// status, archived included. It is the same measure the delete guard uses,
	// so the number in the 409 always equals the number in the badge. It lives
	// on Brand rather than on a detail type so list, detail and write responses
	// all carry it: 0 on create, the current count on update.
	ProductCount int `json:"product_count"`

	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// Detail is GET /brands/{id}. Embedding leaves room for per-detail fields
// without changing the list shape. Brands are flat, so there is no
// total_product_count.
type Detail struct{ Brand }

// ---------------------------------------------------------------------------
// Inputs
// ---------------------------------------------------------------------------

// Optional distinguishes an absent JSON key from an explicit null. PATCH needs
// the difference: absent means "leave unchanged", null means "clear".
//
// Copied from category/types.go rather than shared: neither package may import
// the other, and web/ is not the place for a JSON shape primitive.
type Optional[T any] struct {
	Set   bool // the key was present in the request body
	Value *T   // nil when the key was present and explicitly null
}

// UnmarshalJSON records presence. web.Decode's DisallowUnknownFields still
// applies: only the value of a known key reaches this method.
func (o *Optional[T]) UnmarshalJSON(b []byte) error {
	o.Set = true
	if string(b) == "null" {
		o.Value = nil
		return nil
	}
	var v T
	if err := json.Unmarshal(b, &v); err != nil {
		return err
	}
	o.Value = &v
	return nil
}

// MarshalJSON keeps Optional round-trippable in tests.
func (o Optional[T]) MarshalJSON() ([]byte, error) { return json.Marshal(o.Value) }

// CreateInput is POST /brands.
//
// slug is absent on purpose: server-generated, immutable after create, and
// web.Decode rejects unknown fields so a client cannot smuggle one. There is no
// id, organization_id, created_at or product_count field either — mass
// assignment is unmappable rather than filtered.
type CreateInput struct {
	Name        string  `json:"name"`
	Description *string `json:"description"`
	WebsiteURL  *string `json:"website_url"`
}

// Normalize trims and validates, accumulating every issue into one 400.
func (in *CreateInput) Normalize() error {
	var issues []web.FieldIssue

	in.Name = strings.TrimSpace(in.Name)
	if issue, ok := checkName(in.Name); !ok {
		issues = append(issues, issue)
	}
	if d, issue, ok := checkDescription(in.Description); !ok {
		issues = append(issues, issue)
	} else {
		in.Description = d
	}
	if u, issue, ok := checkWebsiteURL(in.WebsiteURL); !ok {
		issues = append(issues, issue)
	} else {
		in.WebsiteURL = u
	}

	if len(issues) > 0 {
		return web.Validation(saveFailed, issues...)
	}
	return nil
}

// UpdateInput is PATCH /brands/{id}. slug is never accepted: renaming does NOT
// re-slug.
type UpdateInput struct {
	Name        Optional[string] `json:"name"`
	Description Optional[string] `json:"description"`
	WebsiteURL  Optional[string] `json:"website_url"`
}

// Empty reports whether the body named no field at all.
func (in UpdateInput) Empty() bool {
	return !in.Name.Set && !in.Description.Set && !in.WebsiteURL.Set
}

// Normalize validates the fields that were actually supplied. `"name": null` is
// a required-field error — a name cannot be cleared; description and
// website_url can.
func (in *UpdateInput) Normalize() error {
	if in.Empty() {
		return web.Validation("No fields to update.",
			web.FieldIssue{Field: "body", Issue: "required"})
	}

	var issues []web.FieldIssue

	if in.Name.Set {
		if in.Name.Value == nil {
			issues = append(issues, web.FieldIssue{Field: "name", Issue: "required"})
		} else {
			trimmed := strings.TrimSpace(*in.Name.Value)
			in.Name.Value = &trimmed
			if issue, ok := checkName(trimmed); !ok {
				issues = append(issues, issue)
			}
		}
	}
	if in.Description.Set {
		if d, issue, ok := checkDescription(in.Description.Value); !ok {
			issues = append(issues, issue)
		} else {
			in.Description.Value = d
		}
	}
	if in.WebsiteURL.Set {
		if u, issue, ok := checkWebsiteURL(in.WebsiteURL.Value); !ok {
			issues = append(issues, issue)
		} else {
			in.WebsiteURL.Value = u
		}
	}

	if len(issues) > 0 {
		return web.Validation(saveFailed, issues...)
	}
	return nil
}

// ListOptions is GET /brands. There is no page or limit: the endpoint is
// unpaginated (docs/03 §4.2) and the 1,000-brand ceiling is what makes that
// safe. The two are one decision, not two.
type ListOptions struct {
	Search string // "" = no filter
	Sort   string // a key of the closed `sortable` map in store.go
	Desc   bool   // true when the client sent a "-" prefix
}

// DeleteStrategy is how a delete resolves attached products. There is no
// ReassignTo: docs/03 §4.2 lists detach as the only option, and the 409's
// options:["detach"] says so on the wire.
type DeleteStrategy struct{ Detach bool }

// ---------------------------------------------------------------------------
// Field checks — the (value, issue, ok) triple idiom
// ---------------------------------------------------------------------------

const saveFailed = "The brand could not be saved."

func checkName(name string) (web.FieldIssue, bool) {
	switch {
	case name == "":
		return web.FieldIssue{Field: "name", Issue: "required"}, false
	case len([]rune(name)) > MaxNameLen:
		return web.FieldIssue{Field: "name", Issue: "too_long"}, false
	}
	return web.FieldIssue{}, true
}

// checkDescription turns an empty-after-trim description into nil rather than
// "", so "clear this field" and "set it to the empty string" cannot diverge in
// storage.
func checkDescription(d *string) (*string, web.FieldIssue, bool) {
	if d == nil {
		return nil, web.FieldIssue{}, true
	}
	trimmed := strings.TrimSpace(*d)
	if trimmed == "" {
		return nil, web.FieldIssue{}, true
	}
	if len([]rune(trimmed)) > MaxDescriptionLen {
		return nil, web.FieldIssue{Field: "description", Issue: "too_long"}, false
	}
	return &trimmed, web.FieldIssue{}, true
}

// checkWebsiteURL enforces an absolute https URL.
//
// There is deliberately NO host allowlist, unlike category.AllowedImageHosts: a
// brand's own website is arbitrary, and the server NEVER dereferences the value
// — no favicon fetch, no reachability check, no OG scraping. An allowlist only
// earns its complexity when something dereferences the value.
//
// The scheme check is what keeps javascript:, data:, vbscript:, file: and
// scheme-relative //evil.example out of stored content; brands_website_url_ck
// in migration 0010 is the backstop for any second write path.
func checkWebsiteURL(raw *string) (*string, web.FieldIssue, bool) {
	if raw == nil {
		return nil, web.FieldIssue{}, true
	}
	trimmed := strings.TrimSpace(*raw)
	if trimmed == "" {
		return nil, web.FieldIssue{}, true
	}
	if len(trimmed) > MaxWebsiteURLLen {
		return nil, web.FieldIssue{Field: "website_url", Issue: "too_long"}, false
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return nil, web.FieldIssue{Field: "website_url", Issue: "invalid_url"}, false
	}
	return &trimmed, web.FieldIssue{}, true
}

// ---------------------------------------------------------------------------
// Sentinel errors
//
// Every one of these is a *web.APIError, so a handler only ever calls
// web.ErrorFrom and never constructs a status code for a domain error. The
// plain ones are package-level singletons, so errors.Is works by pointer
// identity; the two that carry a count are functions.
// ---------------------------------------------------------------------------

var (
	// ErrNotFound covers both "no such id" and "belongs to another tenant" —
	// RLS returns zero rows either way, and so must the API.
	ErrNotFound = web.NotFound("brand")

	// ErrDuplicateName is a 409 whose details is an ARRAY of field issues.
	// Because name is citext, "Nike" and "nike" collide inside a tenant
	// (BRA-T01) and coexist across tenants (ISO-T10).
	ErrDuplicateName = web.Conflict("A brand with this name already exists.",
		[]web.FieldIssue{{Field: "name", Issue: "already_exists"}})
)

// HasProductsDetails is the 409 payload when a brand still has products. It is
// an OBJECT, not an array. `options` tells the client how to resolve it, and
// detach is the only entry there will ever be unless docs/03 §4.2 changes.
type HasProductsDetails struct {
	Issue        string   `json:"issue"`
	ProductCount int      `json:"product_count"`
	Options      []string `json:"options"`
}

// ErrHasProducts is resolvable: re-call the delete with ?detach=true.
func ErrHasProducts(n int) *web.APIError {
	return web.Conflict(
		fmt.Sprintf("Brand is used by %d products.", n),
		HasProductsDetails{Issue: "in_use", ProductCount: n, Options: []string{"detach"}},
	)
}

// CodeLimitExceeded is this feature's own error code, declared here exactly as
// product declares CodeInvalidCategory. It is NOT added to web's ErrorCode set:
// nothing else raises it.
const CodeLimitExceeded web.ErrorCode = "LIMIT_EXCEEDED"

// LimitDetails is the 422 LIMIT_EXCEEDED details object. It deliberately does
// NOT carry `used` or `plan`: those are 402 PLAN_LIMIT_REACHED fields, and a
// client that saw them might route this into its upgrade path.
type LimitDetails struct {
	Resource string `json:"resource"`
	Limit    int    `json:"limit"`
}

// ErrBrandLimit is a 422, not a 402.
//
// plans.json has no maxBrands, so this is NOT a plan limit and must never open
// the upgrade modal (BRA-T08). Not a 400 either: the body was well-formed and
// every field value valid — it is the tenant's stored state that refuses it.
// Fourth feature-specific 422 alongside INVALID_CATEGORY, INVALID_IMAGE_SET and
// INVALID_MAPPING (CHEATSHEET-api-conventions.md).
func ErrBrandLimit(limit int) *web.APIError {
	return &web.APIError{
		Status:  http.StatusUnprocessableEntity,
		Code:    CodeLimitExceeded,
		Message: fmt.Sprintf("An organization can have at most %d brands.", limit),
		Details: LimitDetails{Resource: "brands", Limit: limit},
	}
}
