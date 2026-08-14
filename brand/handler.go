package brand

import (
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/escape/e-commerce-api/feature"
	"github.com/escape/e-commerce-api/web"
)

// handler.go is HTTP only: parse, Normalize, call the store, respond. No SQL, and
// no status codes for domain errors — the store returns *web.APIError values and
// web.ErrorFrom renders them.

// Handler serves the brand endpoints.
type Handler struct{ store *Store }

// NewHandler returns a Handler over store.
func NewHandler(store *Store) *Handler { return &Handler{store: store} }

// Mount registers the five routes on r, which must already carry the
// authenticated tenant chain (Authenticate → RateLimitUser → CSRF → Tenant).
//
// Gate order is fixed: ReadOnlyGuard → RequireFeature → RequireRole
// (web/feature.go).
//
//   - ReadOnlyGuard first, so a past-due organization is refused on writes
//     regardless of module state. It is a no-op on safe methods
//     (web/middleware.go), so mounting it at ROUTE level rather than per-group
//     costs reads nothing and keeps the order identical for reads and writes.
//   - RequireFeature at route level, NOT inside the mutating group: it must cover
//     reads too, because BRA-T10 asserts GET /brands is 403 when the module is
//     off. This is the one deliberate departure from category/handler.go, which
//     mounts ReadOnlyGuard inside the mutating group and has no feature gate.
//   - RequireFeature before RequireRole is the security-relevant half: every role
//     then gets the SAME answer for a disabled module. Reversed, a viewer would
//     get 403 FORBIDDEN and a manager 403 FEATURE_DISABLED on the same route,
//     making the role gate a discriminating oracle for provisioning state
//     (RBAC-T10).
//
// Do not move either middleware into a sub-group.
func (h *Handler) Mount(r chi.Router) {
	r.Route("/brands", func(r chi.Router) {
		r.Use(web.ReadOnlyGuard)
		r.Use(web.RequireFeature(feature.Brands))

		r.Group(func(r chi.Router) {
			r.Use(web.RequireRole(web.RoleAdmin, web.RoleManager, web.RoleViewer))
			r.Get("/", h.List)
			r.Get("/{id}", h.Get)
		})
		r.Group(func(r chi.Router) {
			r.Use(web.RequireRole(web.RoleAdmin, web.RoleManager))
			r.Post("/", h.Create)
			r.Patch("/{id}", h.Update)
			r.Delete("/{id}", h.Delete)
		})
	})
}

// List handles GET /brands?search=&sort=.
//
// UNPAGINATED: web.Collection, {"data":[…]} with no meta, per docs/03 §4.2. The
// 1,000-brand ceiling is what makes that safe. `page` and `limit` are not
// accepted and fall through as unrecognised params — the existing behaviour on
// every list endpoint. Do not add web.ParsePage here.
func (h *Handler) List(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	opts := ListOptions{Sort: defaultSort}

	if s := strings.TrimSpace(q.Get("search")); s != "" {
		if len([]rune(s)) > MaxSearchLen {
			web.ErrorFrom(w, r, web.Validation("Search term is too long.",
				web.FieldIssue{Field: "search", Issue: "too_long"}))
			return
		}
		opts.Search = s
	}

	key, desc, err := parseSort(strings.TrimSpace(q.Get("sort")))
	if err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	opts.Sort, opts.Desc = key, desc

	items, err := h.store.List(r.Context(), opts)
	if err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	// web.Collection guarantees `data` never serialises as null.
	web.Collection(w, items)
}

// Get handles GET /brands/{id}.
func (h *Handler) Get(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	detail, err := h.store.Get(r.Context(), id)
	if err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	web.JSON(w, http.StatusOK, detail)
}

// Create handles POST /brands.
func (h *Handler) Create(w http.ResponseWriter, r *http.Request) {
	var in CreateInput
	if err := web.Decode(r, &in); err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	if err := in.Normalize(); err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	b, err := h.store.Create(r.Context(), in)
	if err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	web.JSON(w, http.StatusCreated, b)
}

// Update handles PATCH /brands/{id}.
func (h *Handler) Update(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	var in UpdateInput
	if err := web.Decode(r, &in); err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	if err := in.Normalize(); err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	b, err := h.store.Update(r.Context(), id, in)
	if err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	web.JSON(w, http.StatusOK, b)
}

// Delete handles DELETE /brands/{id}?detach=true.
//
// `detach` is the ONLY option — there is no ?reassign_to. Any value other than
// the literal "true" means "do not detach", which surfaces as the 409 rather than
// as a validation error, so a typo can never silently detach products.
func (h *Handler) Delete(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	strategy := DeleteStrategy{Detach: r.URL.Query().Get("detach") == "true"}
	if err := h.store.Delete(r.Context(), id, strategy); err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	web.NoContent(w)
}

func pathID(r *http.Request) (uuid.UUID, error) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		// A malformed id is not a lookup failure, but the response must still not
		// distinguish "bad id" from "another tenant's id".
		return uuid.Nil, web.Validation("id must be a UUID.",
			web.FieldIssue{Field: "id", Issue: "invalid_uuid"})
	}
	return id, nil
}
