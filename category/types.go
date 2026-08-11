// Package category owns hierarchical product categories: a per-tenant tree at
// most three levels deep (depth 0..2), its CRUD surface, sibling reordering and
// the guarded delete flow.
//
// Layering follows the foundation contract: handler.go is HTTP only, store.go
// is SQL and rules only, and every store method body runs inside
// db.WithTenantTx so RLS scopes every statement to the caller's organization.
package category

import (
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/escape/e-commerce-api/web"
)

// Limits. MaxDepth is enforced twice: here in the store, and by the
// `categories_depth_ck` CHECK constraint in migration 0002.
const (
	MaxDepth          = 2
	MaxNameLen        = 120
	MaxDescriptionLen = 2000
	MaxImageURLLen    = 2048
	MaxSearchLen      = 100
	MaxReorderIDs     = 500
)

// AllowedImageHosts, when non-empty, restricts image_url to these hosts. It is
// a package-level allowlist rather than a constructor argument because the
// media feature (which owns the bucket host) has not landed yet; wiring it is a
// one-line assignment at start-up. Empty means "any https host".
var AllowedImageHosts []string

// Status is the lifecycle of a category. Archived nodes stay in the tree.
type Status string

const (
	StatusActive   Status = "active"
	StatusArchived Status = "archived"
)

// Valid reports whether s is a known status.
func (s Status) Valid() bool { return s == StatusActive || s == StatusArchived }

// Category is one node, as rendered by the API.
type Category struct {
	ID        uuid.UUID  `json:"id"`
	Name      string     `json:"name"`
	Slug      string     `json:"slug"`
	ParentID  *uuid.UUID `json:"parent_id"`
	Depth     int        `json:"depth"`
	SortOrder int        `json:"sort_order"`
	Status    Status     `json:"status"`

	Description *string `json:"description"`
	ImageURL    *string `json:"image_url"`

	// ProductCount counts products linked DIRECTLY to this node. It drives the
	// delete guard and the "this category contains N products" modal.
	ProductCount int `json:"product_count"`
	// TotalProductCount counts DISTINCT products across this node and all of
	// its descendants. A product in both Men and T-Shirts counts once under
	// Apparel.
	TotalProductCount int `json:"total_product_count"`

	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// Node is a Category with its children, returned by ?view=tree.
type Node struct {
	Category
	Children []*Node `json:"children"`

	// Matched is false on an ancestor kept only so a ?search hit stays
	// reachable. Omitted when no search filter is active.
	Matched *bool `json:"matched,omitempty"`
	// Filtered is true on a node kept only to host a surviving descendant
	// under ?status. Omitted when no status filter is active.
	Filtered *bool `json:"filtered,omitempty"`
}

// FlatItem is a Category with its breadcrumb, returned by ?view=flat.
type FlatItem struct {
	Category
	Path []string `json:"path"`
}

// Detail is the GET /categories/:id shape.
type Detail struct {
	Category
	Path       []string `json:"path"`
	ChildCount int      `json:"child_count"`
}

// ---------------------------------------------------------------------------
// Inputs
// ---------------------------------------------------------------------------

// Optional distinguishes an absent JSON key from an explicit null. PATCH needs
// the difference: absent means "leave unchanged", null means "clear".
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

// CreateInput is POST /categories. slug, depth, sort_order and status are not
// accepted — web.Decode rejects unknown fields, so a client cannot smuggle
// depth: 0 under a level-2 parent.
type CreateInput struct {
	Name        string     `json:"name"`
	Description *string    `json:"description"`
	ParentID    *uuid.UUID `json:"parent_id"`
	ImageURL    *string    `json:"image_url"`
}

// Normalize trims and validates. It returns a ready 400 on failure.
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
	if u, issue, ok := checkImageURL(in.ImageURL); !ok {
		issues = append(issues, issue)
	} else {
		in.ImageURL = u
	}

	if len(issues) > 0 {
		return web.Validation("The category could not be saved.", issues...)
	}
	return nil
}

// UpdateInput is PATCH /categories/:id.
type UpdateInput struct {
	Name        Optional[string]    `json:"name"`
	Description Optional[string]    `json:"description"`
	ParentID    Optional[uuid.UUID] `json:"parent_id"`
	ImageURL    Optional[string]    `json:"image_url"`
	Status      Optional[Status]    `json:"status"`
}

// Empty reports whether the body changed nothing.
func (in UpdateInput) Empty() bool {
	return !in.Name.Set && !in.Description.Set && !in.ParentID.Set &&
		!in.ImageURL.Set && !in.Status.Set
}

// Normalize trims and validates the fields that were actually supplied.
func (in *UpdateInput) Normalize() error {
	var issues []web.FieldIssue

	if in.Empty() {
		return web.Validation("No fields to update.",
			web.FieldIssue{Field: "body", Issue: "required"})
	}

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
	if in.ImageURL.Set {
		if u, issue, ok := checkImageURL(in.ImageURL.Value); !ok {
			issues = append(issues, issue)
		} else {
			in.ImageURL.Value = u
		}
	}
	if in.Status.Set {
		if in.Status.Value == nil || !in.Status.Value.Valid() {
			issues = append(issues, web.FieldIssue{Field: "status", Issue: "unsupported_value"})
		}
	}

	if len(issues) > 0 {
		return web.Validation("The category could not be saved.", issues...)
	}
	return nil
}

// ReorderInput is PUT /categories/reorder.
type ReorderInput struct {
	ParentID   *uuid.UUID  `json:"parent_id"`
	OrderedIDs []uuid.UUID `json:"ordered_ids"`
}

// Normalize applies the caps and the duplicate check. Sibling membership and
// completeness are checked in the store, under the sibling lock.
func (in *ReorderInput) Normalize() error {
	if len(in.OrderedIDs) == 0 || len(in.OrderedIDs) > MaxReorderIDs {
		return ErrInvalidLength
	}
	seen := make(map[uuid.UUID]struct{}, len(in.OrderedIDs))
	for _, id := range in.OrderedIDs {
		if _, dup := seen[id]; dup {
			return ErrDuplicateIDs
		}
		seen[id] = struct{}{}
	}
	return nil
}

// DeleteStrategy is how a delete resolves directly-linked products.
type DeleteStrategy struct {
	// ReassignTo moves the links to another category before deleting.
	ReassignTo *uuid.UUID
	// Detach drops the links explicitly before deleting.
	Detach bool
}

func (s DeleteStrategy) none() bool { return s.ReassignTo == nil && !s.Detach }

// ListOptions is GET /categories.
type ListOptions struct {
	View   string // "tree" (default) or "flat"
	Status Status // "" = no filter
	Search string
	Page   web.PageParams
}

// ---------------------------------------------------------------------------
// Field checks
// ---------------------------------------------------------------------------

func checkName(name string) (web.FieldIssue, bool) {
	switch {
	case name == "":
		return web.FieldIssue{Field: "name", Issue: "required"}, false
	case len([]rune(name)) > MaxNameLen:
		return web.FieldIssue{Field: "name", Issue: "too_long"}, false
	}
	return web.FieldIssue{}, true
}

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

// checkImageURL enforces an absolute https URL, optionally on an allowlisted
// host. This is what keeps `javascript:` and `data:` out of stored content
// (threat T7) and stops the media bucket becoming an open-redirect surface.
func checkImageURL(raw *string) (*string, web.FieldIssue, bool) {
	if raw == nil {
		return nil, web.FieldIssue{}, true
	}
	trimmed := strings.TrimSpace(*raw)
	if trimmed == "" {
		return nil, web.FieldIssue{}, true
	}
	bad := web.FieldIssue{Field: "image_url", Issue: "invalid_url"}
	if len(trimmed) > MaxImageURLLen {
		return nil, web.FieldIssue{Field: "image_url", Issue: "too_long"}, false
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return nil, bad, false
	}
	if len(AllowedImageHosts) > 0 {
		host := strings.ToLower(u.Hostname())
		allowed := false
		for _, h := range AllowedImageHosts {
			if strings.EqualFold(h, host) {
				allowed = true
				break
			}
		}
		if !allowed {
			return nil, web.FieldIssue{Field: "image_url", Issue: "unsupported_value"}, false
		}
	}
	return &trimmed, web.FieldIssue{}, true
}

// ---------------------------------------------------------------------------
// Sentinel errors
//
// Every one of these is a *web.APIError, so a handler only ever calls
// web.ErrorFrom and never constructs a status code for a domain error. They are
// package-level singletons, so errors.Is works by pointer identity.
// ---------------------------------------------------------------------------

func validationErr(msg, field, issue string) *web.APIError {
	return web.Validation(msg, web.FieldIssue{Field: field, Issue: issue})
}

var (
	// ErrNotFound covers both "no such id" and "belongs to another tenant" —
	// RLS returns zero rows either way, and so must the API.
	ErrNotFound = web.NotFound("category")

	ErrParentNotFound = validationErr("Parent category not found.", "parent_id", "not_found")
	ErrMaxDepth       = validationErr("Categories can be nested at most three levels deep.", "parent_id", "max_depth_exceeded")
	ErrSelfParent     = validationErr("A category cannot be its own parent.", "parent_id", "self_parent")
	ErrCycle          = validationErr("A category cannot be moved beneath one of its own descendants.", "parent_id", "cycle")

	ErrInvalidLength = validationErr("ordered_ids must contain between 1 and 500 ids.", "ordered_ids", "invalid_length")
	ErrDuplicateIDs  = validationErr("ordered_ids contains duplicates.", "ordered_ids", "duplicate_ids")
	ErrNotSiblings   = validationErr("Every id must be a child of parent_id.", "ordered_ids", "not_siblings")
	ErrIncompleteSet = validationErr("ordered_ids must list every sibling exactly once.", "ordered_ids", "incomplete_sibling_set")

	ErrConflictingOptions    = validationErr("Use reassign_to or detach, not both.", "detach", "conflicting_options")
	ErrInvalidReassignTarget = validationErr("The reassignment target is not an active category.", "reassign_to", "invalid_reassign_target")

	ErrDuplicateName = web.Conflict("A category with this name already exists.",
		[]web.FieldIssue{{Field: "name", Issue: "already_exists"}})
)

// HasChildrenDetails is the 409 payload when a category still has children.
type HasChildrenDetails struct {
	Issue      string `json:"issue"`
	ChildCount int    `json:"child_count"`
}

// HasProductsDetails is the 409 payload when a category still has directly
// linked products. `options` tells the client how to resolve it.
type HasProductsDetails struct {
	Issue        string   `json:"issue"`
	ProductCount int      `json:"product_count"`
	Options      []string `json:"options"`
}

// ErrHasChildren is not resolvable by any query parameter: the caller must move
// or delete the subcategories first.
func ErrHasChildren(n int) *web.APIError {
	return web.Conflict(
		fmt.Sprintf("Category has %d subcategories.", n),
		HasChildrenDetails{Issue: "has_children", ChildCount: n},
	)
}

// ErrHasProducts is resolvable: re-call the delete with ?reassign_to=<id> or
// ?detach=true.
func ErrHasProducts(n int) *web.APIError {
	return web.Conflict(
		fmt.Sprintf("Category has %d products.", n),
		HasProductsDetails{
			Issue:        "has_products",
			ProductCount: n,
			Options:      []string{"reassign_to", "detach"},
		},
	)
}
