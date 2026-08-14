package product

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/escape/e-commerce-api/feature"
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
			// Duplicate is deliberately NOT gated on `variants`. A tenant whose
			// module was switched off still owns its variant rows, and a duplicate
			// that silently dropped them would be data loss performed by a flag.
			r.Post("/{id}/duplicate", h.Duplicate)
		})

		// Variants. ONE read route, ONE write route, and no POST/PATCH/DELETE on
		// an individual variant. That is not an omission for later — it is the
		// invariant: product_variants has exactly one write path, which is what
		// lets the arity rule live in Go instead of in a constraint trigger.
		//
		// Middleware order is the fixed one: ReadOnlyGuard -> RequireFeature ->
		// RequireRole. A past-due organization is refused before the module state
		// is consulted, and every role then gets the identical answer for a
		// disabled module (RBAC-T10).
		r.Group(func(r chi.Router) {
			r.Use(web.RequireFeature(feature.Variants))
			r.Use(web.RequireRole(web.RoleAdmin, web.RoleManager, web.RoleViewer))
			r.Get("/{id}/variants", h.GetVariants)
		})
		r.Group(func(r chi.Router) {
			r.Use(web.ReadOnlyGuard)
			r.Use(web.RequireFeature(feature.Variants))
			r.Use(web.RequireRole(web.RoleAdmin, web.RoleManager))
			r.Put("/{id}/variants", h.ReplaceVariants)
		})
	})
}

// GetVariants serves GET /products/{id}/variants.
func (h *Handler) GetVariants(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	set, err := h.store.GetVariants(r.Context(), id)
	if err != nil {
		web.ErrorFrom(w, r, mapErr(err))
		return
	}
	web.JSON(w, http.StatusOK, set)
}

// ReplaceVariants serves PUT /products/{id}/variants.
func (h *Handler) ReplaceVariants(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	var in ReplaceVariantsInput
	if err := web.Decode(r, &in); err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	if err := normalizeReplaceVariants(&in); err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	out, err := h.store.ReplaceVariants(r.Context(), id, in)
	if err != nil {
		web.ErrorFrom(w, r, mapErr(err))
		return
	}
	web.JSON(w, http.StatusOK, out)
}

// List serves GET /products.
func (h *Handler) List(w http.ResponseWriter, r *http.Request) {
	// BEFORE the store, and rejected rather than ignored: a gated param present
	// with ANY value — including empty — is a 403 FEATURE_DISABLED (FEAT-T09), and
	// so is sort=featured for a tenant with the module off (CUR-T10).
	if err := RejectDisabledFilters(web.MustIdent(r.Context()), r.URL.Query()); err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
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
	// The body is read once and kept, because RejectDisabledFields needs the names
	// ACTUALLY PRESENT and a CreateInput pointer field cannot distinguish
	// `"brand_id": null` from an omitted key. web.Decode already caps the body at
	// 1 MiB, so the retained copy is bounded.
	body, err := readBody(r)
	if err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	var in CreateInput
	if err := web.Decode(r, &in); err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	if err := web.RejectDisabledFields(web.MustIdent(r.Context()),
		bodyFieldNames(body), gatedProductFields); err != nil {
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
	// PATCH needs no second body pass: every UpdateInput field is an Optional, so
	// presence is already recorded and `"brand_id": null` IS a write to that field.
	if err := web.RejectDisabledFields(web.MustIdent(r.Context()),
		in.presentFields(), gatedProductFields); err != nil {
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

// readBody drains the request body under the shared 1 MiB cap and puts it back,
// so web.Decode still sees a readable stream.
func readBody(r *http.Request) ([]byte, error) {
	if r.Body == nil {
		return nil, nil
	}
	raw, err := io.ReadAll(http.MaxBytesReader(nil, r.Body, web.MaxBodyBytes))
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			return nil, web.Validation("Request body is too large.",
				web.FieldIssue{Field: "body", Issue: "too_large"})
		}
		return nil, web.Validation("Request body could not be read.",
			web.FieldIssue{Field: "body", Issue: "malformed_json"})
	}
	r.Body = io.NopCloser(bytes.NewReader(raw))
	return raw, nil
}

// bodyFieldNames returns the top-level keys of a JSON object body.
//
// A malformed body yields no names: web.Decode is about to reject it with the
// proper 400, and reporting a feature gate for a body we could not parse would be
// the wrong error.
func bodyFieldNames(raw []byte) []string {
	if len(raw) == 0 {
		return nil
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil
	}
	out := make([]string, 0, len(fields))
	for name := range fields {
		out = append(out, name)
	}
	return out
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
	var combo *ErrVariantCombo
	if errors.As(err, &combo) {
		return combo.APIError()
	}
	var variantSKU *ErrVariantSKU
	if errors.As(err, &variantSKU) {
		return variantSKU.APIError()
	}
	var limit *ErrVariantLimit
	if errors.As(err, &limit) {
		return limit.APIError()
	}
	var image *ErrVariantImage
	if errors.As(err, &image) {
		return image.APIError()
	}
	// Everything else — pgx.ErrNoRows -> 404, plan limits -> 402,
	// db.ErrNoTenant -> 401 — is already handled by web.ErrorFrom.
	return err
}
