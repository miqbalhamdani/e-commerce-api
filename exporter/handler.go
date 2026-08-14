package exporter

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/hibiken/asynq"
	"github.com/jackc/pgx/v5"

	"github.com/escape/e-commerce-api/auth"
	"github.com/escape/e-commerce-api/importer"
	"github.com/escape/e-commerce-api/internal/blob"
	"github.com/escape/e-commerce-api/product"
	"github.com/escape/e-commerce-api/web"
)

// Handler is the HTTP layer. It writes no SQL.
type Handler struct {
	store   *Store
	objects blob.Store
	slots   *importer.Slots
	client  *asynq.Client
	limiter *web.Limiter
	now     func() time.Time
}

// NewHandler builds the handler.
func NewHandler(store *Store, objects blob.Store, slots *importer.Slots,
	client *asynq.Client, limiter *web.Limiter) *Handler {
	return &Handler{store: store, objects: objects, slots: slots,
		client: client, limiter: limiter, now: time.Now}
}

// Mount registers the three export routes.
//
// EXPORT IS VIEWER+ — the one place the RBAC matrix is asymmetric with imports
// (docs/05 §4.3). A viewer can get their organization's data out; they cannot
// put data in.
//
// POST /exports deliberately carries NO ReadOnlyGuard. An organization past its
// payment grace window is blocked from CREATING catalog data; blocking it from
// getting its own data out would be a data-portability failure and a GDPR one.
// An export writes no product row.
func (h *Handler) Mount(r chi.Router) {
	r.Group(func(r chi.Router) {
		r.Use(web.RequireRole(web.RoleAdmin, web.RoleManager, web.RoleViewer))

		r.Post("/exports", h.Create)
		r.Get("/exports", h.List)
		r.Get("/exports/{id}", h.Get)
	})
}

// Create admits an export job.
func (h *Handler) Create(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	ident := web.MustIdent(ctx)

	if h.limiter != nil {
		ok, _, err := h.limiter.Allow(ctx, "rl:csv:"+ident.OrgID.String()+":export",
			RateLimitPerMin, time.Minute)
		if err == nil && !ok {
			web.ErrorFrom(w, r, web.RateLimited(60))
			return
		}
	}

	var in CreateInput
	if err := web.Decode(r, &in); err != nil {
		web.ErrorFrom(w, r, err)
		return
	}

	// The IDENTICAL parser GET /v1/products uses, so an invalid `sort` or an
	// out-of-pattern `price_min` produces the identical 400 the list endpoint
	// produces — and an export can never cover a different set than the list
	// view the user was looking at.
	values := url.Values{}
	for k, v := range in.Filters {
		values.Set(k, v)
	}
	// BEFORE ParseListFilters, or an export carrying brand_id / has_variants /
	// featured from a tenant with that module off reaches SQL. Same map, same
	// helper, same 403 the list endpoint gives — product owns both.
	if err := product.RejectDisabledFilters(ident, values); err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	filters, err := product.ParseListFilters(values)
	if err != nil {
		web.ErrorFrom(w, r, err)
		return
	}

	member := "exp:pending:" + uuid.NewString()
	ok, active, _ := h.slots.Claim(ctx, ident.OrgID, member)
	if !ok {
		web.ErrorFrom(w, r, importer.ErrJobLimit(active))
		return
	}

	out, err := h.store.Create(ctx, filters)
	if err != nil {
		h.slots.Release(ctx, ident.OrgID, member)
		web.ErrorFrom(w, r, err)
		return
	}
	h.slots.Release(ctx, ident.OrgID, member)
	_, _, _ = h.slots.Claim(ctx, ident.OrgID, importer.ExportMember(out.ID))

	h.enqueue(ctx, ident, out.ID)
	web.JSON(w, http.StatusAccepted, out)
}

// enqueue runs AFTER commit. A failed enqueue leaves a queued row for the
// reaper.
func (h *Handler) enqueue(ctx context.Context, ident web.Identity, jobID uuid.UUID) {
	if h.client == nil {
		return
	}
	task, err := NewGenerateTask(GeneratePayload{
		TenantRef: auth.TenantRef{
			OrganizationID: ident.OrgID, UserID: ident.UserID, Role: ident.Role,
		},
		JobID:     jobID,
		RequestID: web.RequestIDOf(ctx),
	})
	if err == nil {
		_, err = h.client.EnqueueContext(ctx, task)
	}
	if err != nil && !errors.Is(err, asynq.ErrTaskIDConflict) {
		slog.WarnContext(ctx, "exporter: enqueue export", "job_id", jobID, "error", err)
	}
}

// List is the paginated export history.
func (h *Handler) List(w http.ResponseWriter, r *http.Request) {
	page, err := web.ParsePage(r)
	if err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	statuses, err := parseStatusFilter(r.URL.Query().Get("status"))
	if err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	rows, meta, err := h.store.List(r.Context(), page, statuses)
	if err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	items := make([]Job, 0, len(rows))
	for _, row := range rows {
		items = append(items, h.wire(r.Context(), row))
	}
	web.Page(w, items, meta)
}

// Get returns one job, with a freshly minted download URL when it is completed.
func (h *Handler) Get(w http.ResponseWriter, r *http.Request) {
	id, err := parseUUIDParam(r, "id")
	if err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	row, err := h.store.Get(r.Context(), id)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			web.ErrorFrom(w, r, web.NotFound("Export"))
			return
		}
		web.ErrorFrom(w, r, err)
		return
	}
	web.JSON(w, http.StatusOK, h.wire(r.Context(), row))
}

// wire mints the signed URL per request rather than storing it.
//
// A stored URL would expire in the database and be served stale; minting it
// after the RLS-scoped row lookup means the capability is issued only to a
// caller who has already proven visibility. expires_at is one hour from THIS
// response.
func (h *Handler) wire(ctx context.Context, row JobRow) Job {
	if row.Status != StatusCompleted || row.FileKey == nil || h.objects == nil {
		return row.Wire(nil, nil, nil)
	}
	filename := FilenameOf(*row.FileKey)
	url, err := h.objects.SignedGetURL(ctx, *row.FileKey, DownloadTTL,
		blob.DownloadOptions{Filename: filename, ContentType: "text/csv; charset=utf-8"})
	if err != nil {
		slog.WarnContext(ctx, "exporter: sign download url", "job_id", row.ID, "error", err)
		return row.Wire(nil, nil, &filename)
	}
	expires := h.now().UTC().Add(DownloadTTL)
	return row.Wire(&url, &expires, &filename)
}

func parseStatusFilter(raw string) ([]string, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	var out []string
	seen := map[string]struct{}{}
	for _, part := range strings.Split(raw, ",") {
		s := strings.TrimSpace(part)
		if s == "" {
			continue
		}
		if !importer.JobStatus(s).Valid() {
			return nil, web.Validation("Unknown export status.",
				web.FieldIssue{Field: "status", Issue: "unsupported_value"})
		}
		if _, dup := seen[s]; dup {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	return out, nil
}

func parseUUIDParam(r *http.Request, name string) (uuid.UUID, error) {
	id, err := uuid.Parse(chi.URLParam(r, name))
	if err != nil {
		return uuid.Nil, web.Validation("The id in the path is not a valid uuid.",
			web.FieldIssue{Field: name, Issue: "invalid_uuid"})
	}
	return id, nil
}
