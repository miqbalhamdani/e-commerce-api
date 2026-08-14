package importer

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/hibiken/asynq"
	"github.com/jackc/pgx/v5"

	"github.com/escape/e-commerce-api/auth"
	"github.com/escape/e-commerce-api/internal/blob"
	"github.com/escape/e-commerce-api/plan"
	"github.com/escape/e-commerce-api/web"
)

// Handler is the HTTP layer. It writes no SQL.
type Handler struct {
	store   *Store
	objects blob.Store
	intents *Intents
	slots   *Slots
	client  *asynq.Client
	limiter *web.Limiter
	now     func() time.Time
}

// NewHandler builds the handler.
func NewHandler(store *Store, objects blob.Store, intents *Intents,
	slots *Slots, client *asynq.Client, limiter *web.Limiter) *Handler {
	return &Handler{
		store: store, objects: objects, intents: intents, slots: slots,
		client: client, limiter: limiter, now: time.Now,
	}
}

// Mount registers the seven import routes.
//
// RBAC, restated because it is the one asymmetry in the product: IMPORT IS
// MANAGER+, EXPORT IS VIEWER+ (docs/05 §4.3). A viewer gets 403 on every
// /imports route INCLUDING the reads — a viewer has no business seeing another
// user's import history.
//
// ReadOnlyGuard is mounted on the whole group; it is a no-op for safe methods,
// so the two GETs still work for an organization past its payment grace window
// while every mutation is blocked.
func (h *Handler) Mount(r chi.Router) {
	r.Group(func(r chi.Router) {
		r.Use(web.ReadOnlyGuard)
		r.Use(web.RequireRole(web.RoleAdmin, web.RoleManager))

		r.Post("/imports/uploads", h.Presign)
		r.Post("/imports/preview", h.Preview)
		r.Post("/imports", h.Create)
		r.Get("/imports", h.List)
		r.Get("/imports/{id}", h.Get)
		r.Get("/imports/{id}/error-report", h.ErrorReport)
		r.Post("/imports/{id}/retry", h.Retry)
	})
}

// allow applies a per-organization, per-action limit on top of the global
// per-user limiter. A presign is cheap for us and expensive for the bucket; a
// preview is a full 25 MB read.
func (h *Handler) allow(r *http.Request, org uuid.UUID, action string) bool {
	if h.limiter == nil {
		return true
	}
	ok, _, err := h.limiter.Allow(r.Context(),
		"rl:csv:"+org.String()+":"+action, RateLimitPerMin, time.Minute)
	return err != nil || ok
}

// ---------------------------------------------------------------------------
// POST /v1/imports/uploads
// ---------------------------------------------------------------------------

// Presign issues a single-key, single-use CSV upload grant.
//
// The signed policy pins content-length-range [1, 25 MiB], so the size cap is
// enforced AT THE STORAGE EDGE regardless of what the client declared
// (IMP-T06). size_bytes in the request is advisory UX only.
func (h *Handler) Presign(w http.ResponseWriter, r *http.Request) {
	ident := web.MustIdent(r.Context())
	if !h.allow(r, ident.OrgID, "presign") {
		web.ErrorFrom(w, r, web.RateLimited(60))
		return
	}

	var in PresignInput
	if err := web.Decode(r, &in); err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	if in.SizeBytes <= 0 {
		web.ErrorFrom(w, r, web.Validation("size_bytes must be a positive integer.",
			web.FieldIssue{Field: "size_bytes", Issue: "too_small"}))
		return
	}
	if in.SizeBytes > MaxCSVBytes {
		web.ErrorFrom(w, r, ErrFileTooLarge(in.SizeBytes))
		return
	}
	if !isAcceptedContentType(in.ContentType) {
		web.ErrorFrom(w, r, ErrUnsupportedType(in.ContentType))
		return
	}

	token, err := NewToken()
	if err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	key := UploadKey(ident.OrgID, token)

	grant, err := h.objects.PresignUpload(r.Context(), blob.UploadSpec{
		Key:         key,
		ContentType: in.ContentType,
		MinBytes:    1,
		MaxBytes:    MaxCSVBytes,
		TTL:         PresignTTL,
		Now:         h.now(),
	})
	if err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	if err := h.intents.Issue(r.Context(), token, Intent{
		OrgID: ident.OrgID, UserID: ident.UserID,
		ContentType: in.ContentType, DeclaredSize: in.SizeBytes,
		Filename: in.Filename, IssuedAt: h.now().UTC(),
	}); err != nil {
		web.ErrorFrom(w, r, err)
		return
	}

	web.JSON(w, http.StatusCreated, PresignOutput{
		UploadURL: grant.URL, Fields: grant.Fields, StorageKey: key,
		ExpiresAt: grant.ExpiresAt, MaxBytes: MaxCSVBytes, MaxRows: MaxRows,
	})
}

func isAcceptedContentType(ct string) bool {
	for _, t := range AcceptedContentTypes {
		if t == ct {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// POST /v1/imports/preview
// ---------------------------------------------------------------------------

// Preview is the wizard's Validate step: a dry run over the first 100 rows plus
// whole-file counts.
//
// It NEVER writes a products row and NEVER creates a category, even when
// create_missing_categories is true — a would-be-created category comes back as
// a warning. The scanner is byte-identical to the worker's, so a row that
// previews clean cannot fail differently later for a parsing reason.
func (h *Handler) Preview(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	ident := web.MustIdent(ctx)
	if !h.allow(r, ident.OrgID, "preview") {
		web.ErrorFrom(w, r, web.RateLimited(60))
		return
	}

	var in PreviewInput
	if err := web.Decode(r, &in); err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	token, err := h.checkKey(ctx, ident, in.FileKey, false)
	if err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	_ = token

	scan, err := h.scan(ctx, in.FileKey, in.ColumnMapping, PreviewRows, in.Options)
	if err != nil {
		web.ErrorFrom(w, r, err)
		return
	}

	out := PreviewOutput{
		Headers:          scan.Header,
		SuggestedMapping: SuggestMapping(scan.Header),
		Delimiter:        string(scan.Delimiter),
		TotalRows:        scan.TotalRows,
		Sample:           scan.Sample,
	}
	if out.Sample == nil {
		out.Sample = []PreviewRow{}
	}

	err = h.store.withPreviewTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		existing, err := ExistingSKUs(ctx, tx, scan.DistinctSKUs)
		if err != nil {
			return err
		}
		out.ExistingRowCount = len(existing)
		out.NewRowCount = len(scan.DistinctSKUs) - len(existing)

		// Dry-run category resolution for the sample only. Rows beyond the
		// sample are the worker's problem; resolving 50 000 paths synchronously
		// on the request path is not a preview, it is an import.
		resolver := NewResolver(in.Options.CreateMissingCategories, true)
		for i := range out.Sample {
			paths := scan.SamplePaths[out.Sample[i].RowNumber]
			for _, path := range paths {
				_, issue, msg := resolver.Resolve(ctx, tx, path)
				if issue == "" {
					continue
				}
				col := scan.Index.ColumnOf(FieldCategoryPath)
				f := FieldCategoryPath
				out.Sample[i].Errors = append(out.Sample[i].Errors,
					RowError{Column: col, Field: &f, Issue: issue, Message: msg})
				if issue == IssueCategoryWouldCreate {
					if out.Sample[i].Status == "ok" {
						out.Sample[i].Status = "warning"
					}
				} else {
					out.Sample[i].Status = "error"
				}
			}
		}
		for _, row := range out.Sample {
			if row.Status == "error" {
				out.SampleErrorRows++
			}
		}

		usage, err := plan.Usage(ctx, tx)
		if err != nil {
			return err
		}
		current, err := plan.Current(ctx, tx)
		if err != nil {
			return err
		}
		entry := usage[plan.ResourceProducts]
		out.Plan = PlanProjection{
			Resource: string(plan.ResourceProducts),
			Used:     entry.Used, Limit: entry.Limit, Plan: string(current.ID),
			AfterImport: entry.Used + out.NewRowCount,
		}
		out.Plan.WouldExceed = entry.Limit != nil && out.Plan.AfterImport > *entry.Limit
		return nil
	})
	if err != nil {
		web.ErrorFrom(w, r, err)
		return
	}

	web.JSON(w, http.StatusOK, out)
}

// ---------------------------------------------------------------------------
// POST /v1/imports
// ---------------------------------------------------------------------------

// Create admits a job.
//
// Order matters and is: head, consume the single-use intent, stream-count the
// whole object, THEN open the transaction for the quota check, the concurrency
// check and the insert. The 25 MB read happens OUTSIDE the transaction because
// it has no business holding a database connection for a second, and the quota
// and concurrency checks happen INSIDE one because a check in its own
// transaction is a race with the next request.
func (h *Handler) Create(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	ident := web.MustIdent(ctx)
	if !h.allow(r, ident.OrgID, "create") {
		web.ErrorFrom(w, r, web.RateLimited(60))
		return
	}

	var in PreviewInput
	if err := web.Decode(r, &in); err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	token, err := h.checkKey(ctx, ident, in.FileKey, true)
	if err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	intent, err := h.intents.Consume(ctx, ident.OrgID, token)
	if err != nil {
		if errors.Is(err, ErrNoIntent) {
			web.ErrorFrom(w, r, ErrUploadNotFound())
			return
		}
		web.ErrorFrom(w, r, err)
		return
	}
	if intent.OrgID != ident.OrgID {
		web.ErrorFrom(w, r, ErrUploadNotFound())
		return
	}

	h.admit(w, r, in, intent.Filename, nil)
}

// ---------------------------------------------------------------------------
// POST /v1/imports/{id}/retry
// ---------------------------------------------------------------------------

// Retry creates a NEW job reusing the source file, mapping and options.
//
// It does not reopen the old job: terminal states are absorbing, and a new row
// keeps the audit trail honest while making the retry path identical to the
// create path — same size check, same row count, same plan check (402
// possible), same concurrency check (429 possible).
//
// No intent is consumed: there is none left. The authorization is the
// org-prefix check plus the import_jobs row proving we issued that key.
func (h *Handler) Retry(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	ident := web.MustIdent(ctx)
	if !h.allow(r, ident.OrgID, "create") {
		web.ErrorFrom(w, r, web.RateLimited(60))
		return
	}

	id, err := parseUUIDParam(r, "id")
	if err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	src, err := h.store.LoadForRetry(ctx, id)
	if err != nil {
		web.ErrorFrom(w, r, notFoundOr(err))
		return
	}
	if src.Status != StatusFailed && src.Status != StatusCompletedWithErrors {
		web.ErrorFrom(w, r, ErrNotRetryable(src.Status))
		return
	}
	if !IsUploadKeyOf(src.FileKey, ident.OrgID) {
		web.ErrorFrom(w, r, ErrUploadNotFound())
		return
	}

	filename := ""
	if src.Filename != nil {
		filename = *src.Filename
	}
	h.admit(w, r, PreviewInput{
		FileKey:       src.FileKey,
		ColumnMapping: src.ColumnMapping,
		Options:       src.Options,
	}, filename, &src.ID)
}

// admit is the shared tail of Create and Retry.
func (h *Handler) admit(w http.ResponseWriter, r *http.Request, in PreviewInput,
	filename string, retryOf *uuid.UUID) {

	ctx := r.Context()
	ident := web.MustIdent(ctx)

	info, err := h.objects.Head(ctx, in.FileKey)
	if err != nil {
		if errors.Is(err, blob.ErrNotFound) {
			web.ErrorFrom(w, r, ErrUploadNotFound())
			return
		}
		web.ErrorFrom(w, r, err)
		return
	}
	if info.Size > MaxCSVBytes {
		web.ErrorFrom(w, r, ErrFileTooLarge(info.Size))
		return
	}

	scan, err := h.scan(ctx, in.FileKey, in.ColumnMapping, 0, in.Options)
	if err != nil {
		web.ErrorFrom(w, r, err)
		return
	}

	// Take the Redis slot BEFORE the transaction: the SQL check inside it is
	// the authority, but claiming here is what makes five simultaneous requests
	// resolve to five jobs rather than all five reading "four active".
	member := "imp:pending:" + uuid.NewString()
	ok, active, _ := h.slots.Claim(ctx, ident.OrgID, member)
	if !ok {
		web.ErrorFrom(w, r, ErrJobLimit(active))
		return
	}

	out, err := h.store.Create(ctx, CreateParams{
		FileKey: in.FileKey, Filename: filename, SizeBytes: info.Size,
		ColumnMapping: in.ColumnMapping, Options: in.Options,
		TotalRows: scan.TotalRows, SKUs: scan.DistinctSKUs, RetryOf: retryOf,
	})
	if err != nil {
		h.slots.Release(ctx, ident.OrgID, member)
		web.ErrorFrom(w, r, err)
		return
	}
	// Rename the provisional slot to the real job id, so the worker's renew and
	// release find it.
	h.slots.Release(ctx, ident.OrgID, member)
	_, _, _ = h.slots.Claim(ctx, ident.OrgID, ImportMember(out.ID))

	h.enqueue(ctx, ident, out.ID)
	web.JSON(w, http.StatusAccepted, out)
}

// enqueue runs AFTER the transaction has committed. A task that starts before
// commit reads a row that does not exist yet, and a failed enqueue leaves a
// 'queued' row for the reaper — the job row IS the durable intent, so no outbox
// table is needed.
func (h *Handler) enqueue(ctx context.Context, ident web.Identity, jobID uuid.UUID) {
	if h.client == nil {
		return
	}
	task, err := NewProcessTask(ProcessPayload{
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
		slog.WarnContext(ctx, "importer: enqueue import", "job_id", jobID, "error", err)
	}
}

// ---------------------------------------------------------------------------
// GET /v1/imports and GET /v1/imports/{id}
// ---------------------------------------------------------------------------

// List is the paginated job history.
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
		items = append(items, row.Wire(nil, nil))
	}
	web.Page(w, items, meta)
}

// Get returns one job with an inline error preview.
func (h *Handler) Get(w http.ResponseWriter, r *http.Request) {
	id, err := parseUUIDParam(r, "id")
	if err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	row, errs, err := h.store.Get(r.Context(), id)
	if err != nil {
		web.ErrorFrom(w, r, notFoundOr(err))
		return
	}
	web.JSON(w, http.StatusOK, row.Wire(errs, nil))
}

// ErrorReport mints a short-lived signed download URL.
//
// 404 when the job is not visible OR has no report — byte-identical answers, so
// the endpoint is not an existence oracle. 15 minutes because the report is
// generated in direct response to a user action and is re-mintable on demand,
// so a long-lived bearer URL buys nothing.
func (h *Handler) ErrorReport(w http.ResponseWriter, r *http.Request) {
	id, err := parseUUIDParam(r, "id")
	if err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	row, _, err := h.store.Get(r.Context(), id)
	if err != nil {
		web.ErrorFrom(w, r, notFoundOr(err))
		return
	}
	if row.ErrorReportKey == nil {
		web.ErrorFrom(w, r, web.NotFound("Error report"))
		return
	}
	filename := ErrorReportFilename(row.SourceFilename)
	// The forced text/csv is what stops a browser rendering the report inline
	// under the storage origin; it used to be hardcoded inside the signer.
	url, err := h.objects.SignedGetURL(r.Context(), *row.ErrorReportKey, ErrorReportTTL,
		blob.DownloadOptions{Filename: filename, ContentType: "text/csv; charset=utf-8"})
	if err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	web.JSON(w, http.StatusOK, ErrorReportLink{
		DownloadURL: url,
		ExpiresAt:   h.now().UTC().Add(ErrorReportTTL),
		Filename:    filename,
		ErrorRows:   row.ErrorRows,
		ErrorCount:  row.ErrorCount,
	})
}

// ---------------------------------------------------------------------------
// Shared internals
// ---------------------------------------------------------------------------

// checkKey runs the four independent structural checks on a client-supplied
// file_key, any one of which alone is sufficient. Checks 1, 2 and 4 hold with
// Redis down: Redis is availability-critical here, not integrity-critical.
func (h *Handler) checkKey(ctx context.Context, ident web.Identity, key string, forCreate bool) (string, error) {
	// 1 + 2. Allowlist regex, and prefix equality against the REQUEST's org.
	if !IsUploadKeyOf(key, ident.OrgID) {
		return "", ErrUploadNotFound()
	}
	token := TokenOf(key)
	if forCreate {
		// The intent is consumed by the caller; nothing more to check here.
		return token, nil
	}
	// 3. The intent must exist for a preview, but is NOT consumed: the user may
	// preview many times while adjusting the mapping.
	if _, err := h.intents.Peek(ctx, ident.OrgID, token); err != nil {
		if errors.Is(err, ErrNoIntent) {
			return "", ErrUploadNotFound()
		}
		return "", err
	}
	return token, nil
}

// scanResult is one pass over the object.
type scanResult struct {
	Header       []string
	Delimiter    rune
	Index        Index
	TotalRows    int
	DistinctSKUs []string
	Sample       []PreviewRow
	SamplePaths  map[int][]string
}

// scan streams the object ONCE, counting every record and validating the first
// sampleRows of them.
//
// One pass, O(1) memory beyond the SKU set: this is the same read the worker
// does, so a row that scans clean here cannot fail differently there for a
// parsing reason. sampleRows = 0 skips sample building entirely, which is what
// the create path wants.
func (h *Handler) scan(ctx context.Context, key string, mapping ColumnMapping,
	sampleRows int, opts Options) (scanResult, error) {

	body, err := h.objects.Get(ctx, key)
	if err != nil {
		if errors.Is(err, blob.ErrNotFound) {
			return scanResult{}, ErrUploadNotFound()
		}
		return scanResult{}, err
	}
	sc, err := NewScanner(body)
	if err != nil {
		_ = body.Close()
		var rerr *RecordError
		if errors.As(err, &rerr) {
			return scanResult{}, web.Validation(rerr.Message,
				web.FieldIssue{Field: "file_key", Issue: rerr.Issue})
		}
		if errors.Is(err, ErrNotText) {
			return scanResult{}, ErrUnsupportedType(strings.TrimPrefix(err.Error(),
				"importer: source is not a text CSV "))
		}
		return scanResult{}, err
	}
	defer sc.Close()

	out := scanResult{Header: sc.Header(), Delimiter: sc.Delimiter(),
		SamplePaths: map[int][]string{}}

	// An empty mapping means "use what you would suggest", which is what makes a
	// preview possible immediately after upload. A NON-empty mapping is
	// validated strictly.
	effective := mapping
	if len(effective) == 0 {
		effective = SuggestMapping(out.Header)
	}
	ix, err := BuildIndex(out.Header, effective)
	if err != nil {
		return scanResult{}, err
	}
	out.Index = ix

	seen := make(map[string]struct{}, 1024)
	firstAt := make(map[string]int, 1024)
	out.DistinctSKUs = make([]string, 0, 1024)

	for {
		rec, err := sc.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			var rerr *RecordError
			if !errors.As(err, &rerr) {
				return scanResult{}, err
			}
			out.TotalRows++
			if out.TotalRows > MaxRows {
				return scanResult{}, ErrTooManyRows(out.TotalRows)
			}
			if len(out.Sample) < sampleRows {
				out.Sample = append(out.Sample, PreviewRow{
					RowNumber: rerr.RowNumber, Status: "error",
					Values: map[string]string{},
					Errors: []RowError{{Issue: rerr.Issue, Message: rerr.Message}},
				})
			}
			continue
		}
		out.TotalRows++
		if out.TotalRows > MaxRows {
			return scanResult{}, ErrTooManyRows(out.TotalRows)
		}

		res := validateRow(sc.Row(), rec, ix)
		if res.Input.SKUKey != "" {
			if first, dup := firstAt[res.Input.SKUKey]; dup {
				res.addError(res.Input.Row, ix.ColumnOf(FieldSKU), strPtr(FieldSKU),
					res.Input.SKU, IssueDuplicateSKUInFile,
					"This SKU already appeared on row "+itoa(first)+".")
			} else {
				firstAt[res.Input.SKUKey] = res.Input.Row
			}
			if _, ok := seen[res.Input.SKUKey]; !ok {
				seen[res.Input.SKUKey] = struct{}{}
				out.DistinctSKUs = append(out.DistinctSKUs, res.Input.SKUKey)
			}
		}

		if len(out.Sample) < sampleRows {
			out.Sample = append(out.Sample, previewRowOf(res, ix))
			if len(res.Input.CategoryPaths) > 0 {
				out.SamplePaths[res.Input.Row] = res.Input.CategoryPaths
			}
		}
	}
	return out, nil
}

func previewRowOf(res rowResult, ix Index) PreviewRow {
	row := PreviewRow{
		RowNumber: res.Input.Row,
		Status:    "ok",
		Values:    map[string]string{},
		Errors:    []RowError{},
	}
	if res.Input.Name != "" {
		row.Values[FieldName] = res.Input.Name
	}
	if res.Input.SKU != "" {
		row.Values[FieldSKU] = res.Input.SKU
	}
	if ix.Has(FieldPrice) {
		row.Values[FieldPrice] = res.Input.Price
	}
	if ix.Has(FieldStatus) {
		row.Values[FieldStatus] = res.Input.Status
	}
	if len(res.Input.Tags) > 0 {
		row.Values[FieldTags] = strings.Join(res.Input.Tags, ",")
	}
	if len(res.Input.CategoryPaths) > 0 {
		row.Values[FieldCategoryPath] = strings.Join(res.Input.CategoryPaths, "|")
	}
	for _, e := range res.Errors {
		row.Errors = append(row.Errors, RowError{
			Column: e.Column, Field: e.Field, Issue: e.Issue, Message: e.Message,
		})
		row.Status = "error"
	}
	return row
}

// parseStatusFilter accepts a comma list of job_status values. An unknown value
// is a 400, never silently dropped: dropping it would return a page the caller
// did not ask for and looks like a backend bug.
func parseStatusFilter(raw string) ([]JobStatus, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	var out []JobStatus
	seen := map[JobStatus]struct{}{}
	for _, part := range strings.Split(raw, ",") {
		s := JobStatus(strings.TrimSpace(part))
		if s == "" {
			continue
		}
		if !s.Valid() {
			return nil, web.Validation("Unknown import status.",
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

// parseUUIDParam mirrors the products contract: a malformed uuid is a client
// bug and answers 400. A well-formed uuid belonging to another tenant answers
// 404, never 403 — a 403 would confirm the id exists somewhere.
func parseUUIDParam(r *http.Request, name string) (uuid.UUID, error) {
	id, err := uuid.Parse(chi.URLParam(r, name))
	if err != nil {
		return uuid.Nil, web.Validation("The id in the path is not a valid uuid.",
			web.FieldIssue{Field: name, Issue: "invalid_uuid"})
	}
	return id, nil
}

func notFoundOr(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return web.NotFound("Import")
	}
	return err
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}
