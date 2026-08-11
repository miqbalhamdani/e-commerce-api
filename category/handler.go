package category

import (
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/escape/e-commerce-api/web"
)

// handler.go is HTTP only: decode, call the store, respond. No SQL, and no
// status codes for domain errors — the store returns *web.APIError values and
// web.ErrorFrom renders them.

const (
	viewTree = "tree"
	viewFlat = "flat"
)

// Handler serves the category endpoints.
type Handler struct{ store *Store }

// NewHandler returns a Handler over store.
func NewHandler(store *Store) *Handler { return &Handler{store: store} }

// Mount registers the six routes on r, which must already carry the
// authenticated chain (Authenticate → RateLimitUser → CSRF → Tenant).
//
// Reads are viewer+, mutations are manager+ and additionally pass
// ReadOnlyGuard. RequireRole is a flat allowlist with no hierarchy, so every
// route names its roles and the RBAC matrix stays greppable.
func (h *Handler) Mount(r chi.Router) {
	r.Route("/categories", func(r chi.Router) {
		r.Group(func(r chi.Router) {
			r.Use(web.RequireRole(web.RoleAdmin, web.RoleManager, web.RoleViewer))
			r.Get("/", h.List)
			r.Get("/{id}", h.Get)
		})
		r.Group(func(r chi.Router) {
			r.Use(web.ReadOnlyGuard)
			r.Use(web.RequireRole(web.RoleAdmin, web.RoleManager))
			// Literal segment first: `reorder` must never be parsed as an id.
			r.Put("/reorder", h.Reorder)
			r.Post("/", h.Create)
			r.Patch("/{id}", h.Update)
			r.Delete("/{id}", h.Delete)
		})
	})
}

// List handles GET /categories?view=tree|flat&status=&search=&page=&limit=.
func (h *Handler) List(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()

	opts := ListOptions{View: viewTree}
	if v := q.Get("view"); v != "" {
		if v != viewTree && v != viewFlat {
			web.ErrorFrom(w, r, web.Validation("Unknown view.",
				web.FieldIssue{Field: "view", Issue: "unsupported_value"}))
			return
		}
		opts.View = v
	}
	if s := q.Get("status"); s != "" {
		if !Status(s).Valid() {
			web.ErrorFrom(w, r, web.Validation("Unknown status.",
				web.FieldIssue{Field: "status", Issue: "unsupported_value"}))
			return
		}
		opts.Status = Status(s)
	}
	if s := strings.TrimSpace(q.Get("search")); s != "" {
		if len([]rune(s)) > MaxSearchLen {
			web.ErrorFrom(w, r, web.Validation("Search term is too long.",
				web.FieldIssue{Field: "search", Issue: "too_long"}))
			return
		}
		opts.Search = s
	}
	if opts.View == viewFlat {
		page, err := web.ParsePage(r)
		if err != nil {
			web.ErrorFrom(w, r, err)
			return
		}
		opts.Page = page
	}

	res, err := h.store.List(r.Context(), opts)
	if err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	if opts.View == viewFlat {
		web.Page(w, res.Flat, res.Meta)
		return
	}
	if res.Tree == nil {
		res.Tree = []*Node{}
	}
	web.Collection(w, res.Tree)
}

// Get handles GET /categories/:id.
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

// Create handles POST /categories.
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
	c, err := h.store.Create(r.Context(), in)
	if err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	web.JSON(w, http.StatusCreated, c)
}

// Update handles PATCH /categories/:id.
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
	c, err := h.store.Update(r.Context(), id, in)
	if err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	web.JSON(w, http.StatusOK, c)
}

// Delete handles DELETE /categories/:id?reassign_to=<uuid> | ?detach=true.
func (h *Handler) Delete(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		web.ErrorFrom(w, r, err)
		return
	}

	q := r.URL.Query()
	var strategy DeleteStrategy
	raw := strings.TrimSpace(q.Get("reassign_to"))
	detach := q.Get("detach") == "true"
	if raw != "" {
		target, err := uuid.Parse(raw)
		if err != nil {
			web.ErrorFrom(w, r, web.Validation("reassign_to must be a UUID.",
				web.FieldIssue{Field: "reassign_to", Issue: "invalid_uuid"}))
			return
		}
		strategy.ReassignTo = &target
	}
	strategy.Detach = detach
	if strategy.ReassignTo != nil && strategy.Detach {
		web.ErrorFrom(w, r, ErrConflictingOptions)
		return
	}

	if err := h.store.Delete(r.Context(), id, strategy); err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	web.NoContent(w)
}

// ReorderResult is the PUT /categories/reorder response.
type ReorderResult struct {
	Updated int `json:"updated"`
}

// Reorder handles PUT /categories/reorder.
func (h *Handler) Reorder(w http.ResponseWriter, r *http.Request) {
	var in ReorderInput
	if err := web.Decode(r, &in); err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	if err := in.Normalize(); err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	n, err := h.store.Reorder(r.Context(), in)
	if err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	web.JSON(w, http.StatusOK, ReorderResult{Updated: n})
}

func pathID(r *http.Request) (uuid.UUID, error) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		// A malformed id is not a lookup failure, but the response must still
		// not distinguish "bad id" from "another tenant's id".
		return uuid.Nil, web.Validation("id must be a UUID.",
			web.FieldIssue{Field: "id", Issue: "invalid_uuid"})
	}
	return id, nil
}
