package product

import (
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/escape/e-commerce-api/web"
)

// Handler is the HTTP layer. It decodes, validates shape, calls the store and
// writes JSON. It never writes SQL and never sees a pgx.Tx.
type Handler struct{ store *Store }

// NewHandler wires the handler.
func NewHandler(store *Store) *Handler { return &Handler{store: store} }

// Mount registers the product routes on the authenticated group.
//
// The mutations sit inside one Group with ReadOnlyGuard and
// RequireRole(admin, manager) applied once. That is deliberate: a route added
// inside the group is protected by default, and adding one OUTSIDE the group is
// a visible, reviewable act rather than a silent omission.
func (h *Handler) Mount(r chi.Router) {
	r.Route("/products", func(r chi.Router) {
		// Read side: any authenticated member.
		r.Group(func(r chi.Router) {
			r.Use(web.RequireRole(web.RoleAdmin, web.RoleManager, web.RoleViewer))
			r.Get("/", h.List)
			r.Get("/{id}", h.Get)
			r.Get("/{id}/activity", h.Activity)
		})

		// Write side: manager and above, and blocked entirely while the
		// organization is past its payment grace window.
		r.Group(func(r chi.Router) {
			r.Use(web.ReadOnlyGuard)
			r.Use(web.RequireRole(web.RoleAdmin, web.RoleManager))
			r.Post("/", h.Create)
			r.Post("/bulk", h.Bulk)
			r.Patch("/{id}", h.Update)
			r.Delete("/{id}", h.Delete)
			r.Post("/{id}/duplicate", h.Duplicate)
		})
	})
}

// List serves GET /products.
func (h *Handler) List(w http.ResponseWriter, r *http.Request) {
	q, err := ParseListQuery(r)
	if err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	items, meta, err := h.store.List(r.Context(), q)
	if err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	web.Page(w, items, meta)
}

// Get serves GET /products/{id}.
func (h *Handler) Get(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	p, err := h.store.Get(r.Context(), id)
	if err != nil {
		web.ErrorFrom(w, r, mapErr(err))
		return
	}
	web.JSON(w, http.StatusOK, p)
}

// Create serves POST /products.
func (h *Handler) Create(w http.ResponseWriter, r *http.Request) {
	var in CreateInput
	if err := web.Decode(r, &in); err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	if err := normalizeCreate(&in); err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	p, err := h.store.Create(r.Context(), in)
	if err != nil {
		web.ErrorFrom(w, r, mapErr(err))
		return
	}
	web.JSON(w, http.StatusCreated, p)
}

// Update serves PATCH /products/{id}.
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
	if err := normalizeUpdate(&in); err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	p, err := h.store.Update(r.Context(), id, in)
	if err != nil {
		web.ErrorFrom(w, r, mapErr(err))
		return
	}
	web.JSON(w, http.StatusOK, p)
}

// Delete serves DELETE /products/{id}.
func (h *Handler) Delete(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	if err := h.store.Delete(r.Context(), id); err != nil {
		web.ErrorFrom(w, r, mapErr(err))
		return
	}
	web.NoContent(w)
}

// Duplicate serves POST /products/{id}/duplicate.
func (h *Handler) Duplicate(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	p, err := h.store.Duplicate(r.Context(), id)
	if err != nil {
		web.ErrorFrom(w, r, mapErr(err))
		return
	}
	web.JSON(w, http.StatusCreated, p)
}

// Bulk serves POST /products/bulk.
func (h *Handler) Bulk(w http.ResponseWriter, r *http.Request) {
	var in BulkInput
	if err := web.Decode(r, &in); err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	if err := normalizeBulk(&in); err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	res, err := h.store.Bulk(r.Context(), in)
	if err != nil {
		web.ErrorFrom(w, r, mapErr(err))
		return
	}
	web.JSON(w, http.StatusOK, res)
}

// Activity serves GET /products/{id}/activity.
func (h *Handler) Activity(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	page, err := web.ParsePage(r)
	if err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	items, meta, err := h.store.Activity(r.Context(), id, page)
	if err != nil {
		web.ErrorFrom(w, r, mapErr(err))
		return
	}
	web.Page(w, items, meta)
}

// pathID parses the {id} segment. A malformed uuid is a validation error, not a
// 404: it is a client bug, and answering 404 would hide it.
func pathID(r *http.Request) (uuid.UUID, error) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		return uuid.Nil, fieldIssue("id", "invalid_uuid")
	}
	return id, nil
}

// mapErr converts the store's typed sentinels into API errors. The store never
// knows about status codes; this is the only place the mapping exists.
func mapErr(err error) error {
	var conflict *ErrSKUConflict
	if errors.As(err, &conflict) {
		return conflict.APIError()
	}
	var invalid *ErrInvalidCategory
	if errors.As(err, &invalid) {
		return invalid.APIError()
	}
	// Everything else — pgx.ErrNoRows -> 404, plan limits -> 402,
	// db.ErrNoTenant -> 401 — is already handled by web.ErrorFrom.
	return err
}
