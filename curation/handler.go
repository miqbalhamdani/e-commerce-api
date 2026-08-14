package curation

import (
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/escape/e-commerce-api/feature"
	"github.com/escape/e-commerce-api/web"
)

// handler.go is HTTP only: decode, check shape, call the store, respond. No SQL,
// and no status codes for domain errors — the store returns *web.APIError values
// and web.ErrorFrom renders them.

// Handler serves the two featured-curation endpoints.
type Handler struct{ store *Store }

// NewHandler returns a Handler over store.
func NewHandler(store *Store) *Handler { return &Handler{store: store} }

// Mount registers GET and PUT /featured on r, which must already carry the
// authenticated chain (Authenticate -> RateLimitUser -> CSRF -> Tenant).
//
// Middleware order is the fixed one from web/feature.go:45-49:
// ReadOnlyGuard -> RequireFeature -> RequireRole.
//
//   - ReadOnlyGuard on the whole subtree is safe and is the documented placement:
//     it short-circuits on safe methods, so the viewer GET is unaffected and only
//     the PUT is refused for a past-due organization.
//   - RequireFeature sits ABOVE the role split so every role gets the identical
//     403 FEATURE_DISABLED for a disabled module (RBAC-T10). A viewer must not be
//     able to distinguish "module off" from "role too low".
//   - Roles are a flat allowlist with no hierarchy. The viewer role is named
//     explicitly on the GET: viewers see featured lists read-only.
//
// NOTHING is mounted on the public group. There is no MountPublic here and there
// must never be one — see the CUR-T09 assertions in handler_test.go and the
// chi.Walk assertion the wiring agent adds to internal/server/router_test.go.
func (h *Handler) Mount(r chi.Router) {
	r.Route("/featured", func(r chi.Router) {
		r.Use(web.ReadOnlyGuard)
		r.Use(web.RequireFeature(feature.Featured))
		r.With(web.RequireRole(web.RoleAdmin, web.RoleManager, web.RoleViewer)).
			Get("/", h.List)
		r.With(web.RequireRole(web.RoleAdmin, web.RoleManager)).
			Put("/", h.Replace)
	})
}

// List handles GET /featured.
//
// Written with web.JSON and a feature-specific ListResponse, not web.Page (the
// collection is not paginated) and not web.Collection (which emits no meta).
func (h *Handler) List(w http.ResponseWriter, r *http.Request) {
	entries, err := h.store.List(r.Context())
	if err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	web.JSON(w, http.StatusOK, newListResponse(entries))
}

// Replace handles PUT /featured: the complete list, in the desired order.
//
// Replace-the-whole-list is add, remove and reorder in one shape. There is no
// POST /featured, no DELETE /featured/{id} and no partial-order endpoint.
//
// Check order — length, THEN duplicates. web.Decode has already rejected an extra
// key, a non-array value, a non-uuid element and a missing field as a
// 400 VALIDATION_ERROR before any of this runs.
func (h *Handler) Replace(w http.ResponseWriter, r *http.Request) {
	var in ReplaceInput
	if err := web.Decode(r, &in); err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	ids := in.IDs()

	// Length FIRST. The 50 cap is a fixed ceiling no plan raises, so it is a 422
	// LIMIT_EXCEEDED and never a 402 — the client renders a plain inline message
	// and must never open the upgrade modal.
	if len(ids) > MaxFeatured {
		web.ErrorFrom(w, r, errLimitExceeded(len(ids)))
		return
	}
	if hasDuplicates(ids) {
		web.ErrorFrom(w, r, errDuplicateIDs())
		return
	}
	// A zero uuid can never name a row; reject it as malformed rather than letting
	// it fall through to a 404 that says "not found" about a value that is not an
	// identifier at all.
	for _, id := range ids {
		if id == uuid.Nil {
			web.ErrorFrom(w, r, web.Validation("A product id is required.",
				web.FieldIssue{Field: "ordered_product_ids", Issue: "invalid_uuid"}))
			return
		}
	}

	entries, err := h.store.Replace(r.Context(), ids)
	if err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	web.JSON(w, http.StatusOK, newListResponse(entries))
}

// hasDuplicates reports whether ids names the same product twice.
func hasDuplicates(ids []uuid.UUID) bool {
	seen := make(map[uuid.UUID]struct{}, len(ids))
	for _, id := range ids {
		if _, dup := seen[id]; dup {
			return true
		}
		seen[id] = struct{}{}
	}
	return false
}
