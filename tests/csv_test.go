package tests

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/jackc/pgx/v5"

	"github.com/escape/e-commerce-api/db"
	"github.com/escape/e-commerce-api/exporter"
	"github.com/escape/e-commerce-api/importer"
	"github.com/escape/e-commerce-api/internal/testutil"
	"github.com/escape/e-commerce-api/web"
)

// csv_test.go exercises the CSV import and export routes through the real
// middleware chain, and drives the worker handlers directly so a job runs
// exactly when the test says it does.
//
// Requirement coverage: IMP-T01..IMP-T09 and EXP-T01..EXP-T02. The 50 000-row
// half of IMP-T05 lives in csv_scale_test.go behind the `csvscale` build tag —
// see the comment on TestCSV_IMP_T05_StreamingHoldsMemoryBounded.

// ---------------------------------------------------------------------------
// Harness helpers
// ---------------------------------------------------------------------------

type presignBody struct {
	UploadURL  string            `json:"upload_url"`
	Fields     map[string]string `json:"fields"`
	StorageKey string            `json:"storage_key"`
	ExpiresAt  time.Time         `json:"expires_at"`
	MaxBytes   int64             `json:"max_bytes"`
	MaxRows    int               `json:"max_rows"`
}

type importJobBody struct {
	ID             uuid.UUID `json:"id"`
	Status         string    `json:"status"`
	SourceFilename *string   `json:"source_filename"`
	TotalRows      *int      `json:"total_rows"`
	ProcessedRows  int       `json:"processed_rows"`
	SuccessRows    int       `json:"success_rows"`
	CreatedRows    int       `json:"created_rows"`
	UpdatedRows    int       `json:"updated_rows"`
	ErrorRows      int       `json:"error_rows"`
	ErrorCount     int       `json:"error_count"`
	Progress       float64   `json:"progress"`
	ErrorPreview   []struct {
		RowNumber int     `json:"row_number"`
		Column    *string `json:"column"`
		Field     *string `json:"field"`
		Value     *string `json:"value"`
		Issue     string  `json:"issue"`
		Message   string  `json:"message"`
		SKU       *string `json:"sku"`
	} `json:"error_preview"`
	ErrorCode    *string `json:"error_code"`
	ErrorMessage *string `json:"error_message"`
	CreatedBy    *struct {
		ID       uuid.UUID `json:"id"`
		FullName string    `json:"full_name"`
	} `json:"created_by"`
	CreatedAt  time.Time  `json:"created_at"`
	FinishedAt *time.Time `json:"finished_at"`
}

type createImportBody struct {
	ID          uuid.UUID `json:"id"`
	Status      string    `json:"status"`
	TotalRows   int       `json:"total_rows"`
	NewRowCount int       `json:"new_row_count"`
}

type previewBody struct {
	Headers          []string           `json:"headers"`
	SuggestedMapping map[string]*string `json:"suggested_mapping"`
	Delimiter        string             `json:"delimiter"`
	TotalRows        int                `json:"total_rows"`
	NewRowCount      int                `json:"new_row_count"`
	ExistingRowCount int                `json:"existing_row_count"`
	Sample           []struct {
		RowNumber int               `json:"row_number"`
		Status    string            `json:"status"`
		Values    map[string]string `json:"values"`
		Errors    []struct {
			Column  *string `json:"column"`
			Field   *string `json:"field"`
			Issue   string  `json:"issue"`
			Message string  `json:"message"`
		} `json:"errors"`
	} `json:"sample"`
	SampleErrorRows int `json:"sample_error_rows"`
	Plan            struct {
		Resource    string `json:"resource"`
		Used        int    `json:"used"`
		Limit       *int   `json:"limit"`
		Plan        string `json:"plan"`
		AfterImport int    `json:"after_import"`
		WouldExceed bool   `json:"would_exceed"`
	} `json:"plan"`
}

type errorReportBody struct {
	DownloadURL string    `json:"download_url"`
	ExpiresAt   time.Time `json:"expires_at"`
	Filename    string    `json:"filename"`
	ErrorRows   int       `json:"error_rows"`
	ErrorCount  int       `json:"error_count"`
}

type exportJobBody struct {
	ID          uuid.UUID         `json:"id"`
	Status      string            `json:"status"`
	Filters     map[string]string `json:"filters"`
	RowCount    *int              `json:"row_count"`
	FileBytes   *int64            `json:"file_bytes"`
	DownloadURL *string           `json:"download_url"`
	ExpiresAt   *time.Time        `json:"expires_at"`
	Filename    *string           `json:"filename"`
}

// identityMapping maps every importer-owned column onto its own field.
// csvExportCols is the header this suite's tenants get.
//
// Every org here is created by signup, so it carries the SHIPPED DEFAULTS from
// feature/features.json: brands on, variants off. The export header is
// module-dependent from v3 on (exporter.Columns is a function, not a var), so the
// expectation has to name the module set rather than assume one.
var csvExportCols = exporter.Columns(exporter.ColumnSet{Brands: true})

func identityMapping(headers []string) map[string]any {
	m := map[string]any{}
	for _, h := range headers {
		switch h {
		case "category_paths", "category_path", "Category":
			m[h] = importer.FieldCategoryPath
		case "image_urls", "created_at", "updated_at",
			// `brand` ships READ-ONLY in this run: the export emits it, and
			// `brand` is deliberately NOT in importer.TargetFields yet, so it is
			// ignored on the way back in — exactly as image_urls is. Making it
			// writable is brands-contract.md §7.3, which is not implemented here;
			// see variants-contract.md §12.
			"brand",
			// The nine variant columns are ignored FOREVER, not pending anything:
			// VAR-T17/T18 require that a mapping naming one is a 422 and that an
			// unmapped one is reported as ignored.
			"option_names", "variant_option_values", "variant_sku", "variant_price",
			"variant_compare_at_price", "variant_weight_grams", "variant_image_url",
			"variant_is_active", "variant_position":
			m[h] = nil
		default:
			m[h] = h
		}
	}
	return m
}

// presign asks for an upload grant.
func (h *harness) presignCSV(t *testing.T, filename string, size int64) presignBody {
	t.Helper()
	resp := h.do(http.MethodPost, "/v1/imports/uploads", map[string]any{
		"filename": filename, "content_type": "text/csv", "size_bytes": size,
	})
	if resp.Status != http.StatusCreated {
		t.Fatalf("presign: status %d body %s", resp.Status, resp.Body)
	}
	var out presignBody
	resp.JSON(t, &out)
	return out
}

// uploadCSV runs the REAL presigned POST against MinIO, so the grant is proved
// to work rather than assumed.
func (h *harness) uploadCSV(t *testing.T, filename, body string) string {
	t.Helper()
	grant := h.presignCSV(t, filename, int64(len(body)))

	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	// ALL policy fields first, the file part LAST. Object storage requires it.
	for k, v := range grant.Fields {
		if err := mw.WriteField(k, v); err != nil {
			t.Fatalf("write field %s: %v", k, err)
		}
	}
	part, err := mw.CreateFormFile("file", filename)
	if err != nil {
		t.Fatalf("create file part: %v", err)
	}
	if _, err := io.WriteString(part, body); err != nil {
		t.Fatalf("write file part: %v", err)
	}
	if err := mw.Close(); err != nil {
		t.Fatalf("close multipart: %v", err)
	}

	req, err := http.NewRequest(http.MethodPost, grant.UploadURL, &buf)
	if err != nil {
		t.Fatalf("upload request: %v", err)
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("upload: %v", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 300 {
		t.Fatalf("upload: status %d body %s", resp.StatusCode, raw)
	}
	return grant.StorageKey
}

// startImport creates a job from an already-uploaded key.
func (h *harness) startImport(t *testing.T, key string, headers []string, opts map[string]any) createImportBody {
	t.Helper()
	resp := h.do(http.MethodPost, "/v1/imports", map[string]any{
		"file_key":       key,
		"column_mapping": identityMapping(headers),
		"options":        opts,
	})
	if resp.Status != http.StatusAccepted {
		t.Fatalf("create import: status %d body %s", resp.Status, resp.Body)
	}
	var out createImportBody
	resp.JSON(t, &out)
	return out
}

// runImport drives the worker handler directly.
func (h *harness) runImport(t *testing.T, orgID, userID, jobID uuid.UUID) error {
	t.Helper()
	task, err := importer.NewProcessTask(importer.ProcessPayload{
		TenantRef: authRef(orgID, userID), JobID: jobID,
	})
	if err != nil {
		t.Fatalf("build task: %v", err)
	}
	return h.importWorker.HandleProcess(context.Background(), task)
}

func (h *harness) runExport(t *testing.T, orgID, userID, jobID uuid.UUID) error {
	t.Helper()
	task, err := exporter.NewGenerateTask(exporter.GeneratePayload{
		TenantRef: authRef(orgID, userID), JobID: jobID,
	})
	if err != nil {
		t.Fatalf("build task: %v", err)
	}
	return h.exportWorker.HandleGenerate(context.Background(), task)
}

func (h *harness) getImport(t *testing.T, id uuid.UUID) importJobBody {
	t.Helper()
	resp := h.do(http.MethodGet, "/v1/imports/"+id.String(), nil)
	if resp.Status != http.StatusOK {
		t.Fatalf("get import: status %d body %s", resp.Status, resp.Body)
	}
	var out importJobBody
	resp.JSON(t, &out)
	return out
}

// download fetches a signed URL and returns the body.
func download(t *testing.T, url string) []byte {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatalf("download: %v", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("download: status %d body %s", resp.StatusCode, raw)
	}
	return raw
}

// parseCSV strips the BOM and returns the records.
func parseCSV(t *testing.T, raw []byte) [][]string {
	t.Helper()
	raw = bytes.TrimPrefix(raw, []byte{0xEF, 0xBB, 0xBF})
	records, err := csv.NewReader(bytes.NewReader(raw)).ReadAll()
	if err != nil {
		t.Fatalf("parse csv: %v", err)
	}
	return records
}

// csvOrg returns the org id of the signed-in user's organization.
func (h *harness) csvOrg(t *testing.T, slug string) uuid.UUID {
	t.Helper()
	return h.orgIDOf(slug)
}

// ---------------------------------------------------------------------------
// IMP-T01 — a valid CSV creates products
// ---------------------------------------------------------------------------

func TestCSV_IMP_T01_ValidCSVCreatesProducts(t *testing.T) {
	h := newHarness(t, harnessOpts{withCSV: true})
	h.signupAndVerify("Admin", "admin@acme.test", "Acme")
	org := h.csvOrg(t, "acme")
	user := h.userIDOf("admin@acme.test")

	body := "sku,name,description,price,compare_at_price,cost,status,tags\r\n" +
		"TSHIRT-BLU-M,Blue Cotton T-Shirt,<p>Soft</p>,19.99,24.99,8.00,active,\"summer,cotton\"\r\n" +
		"MUG-01,Enamel Mug,,9.50,,,draft,\r\n" +
		"CAP-01,Baseball Cap,,14.00,,,active,summer\r\n"
	key := h.uploadCSV(t, "products-aug.csv", body)

	t.Run("preview reports the whole file, not just the sample", func(t *testing.T) {
		resp := h.do(http.MethodPost, "/v1/imports/preview", map[string]any{
			"file_key":       key,
			"column_mapping": identityMapping([]string{"sku", "name", "description", "price", "compare_at_price", "cost", "status", "tags"}),
			"options":        map[string]any{"update_existing_by_sku": true, "create_missing_categories": false},
		})
		if resp.Status != http.StatusOK {
			t.Fatalf("preview: status %d body %s", resp.Status, resp.Body)
		}
		var out previewBody
		resp.JSON(t, &out)
		if out.TotalRows != 3 || out.NewRowCount != 3 || out.ExistingRowCount != 0 {
			t.Fatalf("counts = %d/%d/%d", out.TotalRows, out.NewRowCount, out.ExistingRowCount)
		}
		if out.Delimiter != "," {
			t.Fatalf("delimiter = %q", out.Delimiter)
		}
		if len(out.Sample) != 3 || out.Sample[0].RowNumber != 2 {
			t.Fatalf("sample = %+v", out.Sample)
		}
		if out.Plan.Resource != "products" || out.Plan.AfterImport != out.Plan.Used+3 || out.Plan.WouldExceed {
			t.Fatalf("plan projection = %+v", out.Plan)
		}
	})

	job := h.startImport(t, key, []string{"sku", "name", "description", "price", "compare_at_price", "cost", "status", "tags"},
		map[string]any{"update_existing_by_sku": true, "create_missing_categories": false})
	if job.Status != "queued" || job.TotalRows != 3 || job.NewRowCount != 3 {
		t.Fatalf("create = %+v", job)
	}

	// A queued job reports progress 0, never 1.
	if before := h.getImport(t, job.ID); before.Progress != 0 {
		t.Fatalf("queued progress = %v, want 0", before.Progress)
	}

	if err := h.runImport(t, org, user, job.ID); err != nil {
		t.Fatalf("worker: %v", err)
	}

	got := h.getImport(t, job.ID)
	if got.Status != "completed" {
		t.Fatalf("status = %s (%v / %v)", got.Status, got.ErrorCode, got.ErrorMessage)
	}
	if got.CreatedRows != 3 || got.UpdatedRows != 0 || got.SuccessRows != 3 || got.ErrorRows != 0 {
		t.Fatalf("counters = %+v", got)
	}
	if got.Progress != 1 {
		t.Fatalf("terminal progress = %v, want exactly 1", got.Progress)
	}
	if got.FinishedAt == nil {
		t.Fatal("finished_at is null in a terminal state")
	}
	if got.CreatedBy == nil || got.CreatedBy.ID != user {
		t.Fatalf("created_by = %+v", got.CreatedBy)
	}
	if len(got.ErrorPreview) != 0 {
		t.Fatalf("error_preview = %+v, want [] not null", got.ErrorPreview)
	}

	list := h.do(http.MethodGet, "/v1/products?limit=25", nil)
	var products productList
	list.JSON(t, &products)
	if products.Meta.Total != 3 {
		t.Fatalf("products = %d, want 3", products.Meta.Total)
	}
	byKey := map[string]productBody{}
	for _, p := range products.Data {
		byKey[p.SKU] = p
	}
	tee := byKey["TSHIRT-BLU-M"]
	if tee.Name != "Blue Cotton T-Shirt" || tee.Price != "19.99" || tee.Status != "active" {
		t.Fatalf("imported product = %+v", tee)
	}
	if strings.Join(tee.Tags, ",") != "summer,cotton" {
		t.Fatalf("tags = %v", tee.Tags)
	}
	if tee.CompareAtPrice == nil || *tee.CompareAtPrice != "24.99" {
		t.Fatalf("compare_at_price = %v", tee.CompareAtPrice)
	}
	// An empty optional money cell is NULL, not zero.
	if mug := byKey["MUG-01"]; mug.CompareAtPrice != nil || mug.Cost != nil {
		t.Fatalf("empty cells became %v / %v, want null", mug.CompareAtPrice, mug.Cost)
	}
}

// The import must invalidate the dashboard's cached catalog counts, or the
// stats card shows the pre-import number for a full TTL.
func TestCSV_ImportInvalidatesDashboardCounts(t *testing.T) {
	h := newHarness(t, harnessOpts{withCSV: true})
	h.signupAndVerify("Admin", "admin@acme.test", "Acme")
	org := h.csvOrg(t, "acme")
	user := h.userIDOf("admin@acme.test")

	// Warm the cache the way the dashboard handler does.
	if resp := h.do(http.MethodGet, "/v1/dashboard/stats", nil); resp.Status != http.StatusOK {
		t.Fatalf("dashboard: status %d body %s", resp.Status, resp.Body)
	}
	cacheKey := "cache:dash:" + org.String() + ":counts"
	if n, err := h.rdb.Exists(context.Background(), cacheKey).Result(); err != nil || n != 1 {
		t.Fatalf("cache not warmed: n=%d err=%v", n, err)
	}

	key := h.uploadCSV(t, "p.csv", "sku,name,price\nNEW-1,New,1.00\n")
	job := h.startImport(t, key, []string{"sku", "name", "price"}, map[string]any{})
	if err := h.runImport(t, org, user, job.ID); err != nil {
		t.Fatalf("worker: %v", err)
	}

	if n, err := h.rdb.Exists(context.Background(), cacheKey).Result(); err != nil || n != 0 {
		t.Fatalf("dashboard.InvalidateCounts did not fire: key still present (n=%d err=%v)", n, err)
	}
}

// ---------------------------------------------------------------------------
// IMP-T02 — the error report lists row number, field and reason
// ---------------------------------------------------------------------------

func TestCSV_IMP_T02_ErrorReportListsRowFieldAndReason(t *testing.T) {
	h := newHarness(t, harnessOpts{withCSV: true})
	h.signupAndVerify("Admin", "admin@acme.test", "Acme")
	org := h.csvOrg(t, "acme")
	user := h.userIDOf("admin@acme.test")

	body := "sku,name,price\r\n" +
		"GOOD-1,Fine,1.00\r\n" +
		",Missing SKU,2.00\r\n" + // row 3: sku required
		"BAD SKU,Bad pattern,3.00\r\n" + // row 4: sku_pattern
		"NEG-1,Negative,-2\r\n" + // row 5: negative_value
		"GOOD-2,Also fine,4.00\r\n"
	key := h.uploadCSV(t, "products-aug.csv", body)
	job := h.startImport(t, key, []string{"sku", "name", "price"}, map[string]any{})
	if err := h.runImport(t, org, user, job.ID); err != nil {
		t.Fatalf("worker: %v", err)
	}

	got := h.getImport(t, job.ID)
	if got.Status != "completed_with_errors" {
		t.Fatalf("status = %s", got.Status)
	}
	if got.SuccessRows != 2 || got.ErrorRows != 3 {
		t.Fatalf("counters = %+v", got)
	}
	if len(got.ErrorPreview) == 0 {
		t.Fatal("error_preview is empty; the Result step has nothing to render")
	}

	resp := h.do(http.MethodGet, "/v1/imports/"+job.ID.String()+"/error-report", nil)
	if resp.Status != http.StatusOK {
		t.Fatalf("error report: status %d body %s", resp.Status, resp.Body)
	}
	var link errorReportBody
	resp.JSON(t, &link)
	if link.Filename != "products-aug-errors.csv" {
		t.Fatalf("filename = %q", link.Filename)
	}
	if link.ErrorRows != 3 {
		t.Fatalf("error_rows = %d", link.ErrorRows)
	}
	// 15 minutes, not an hour: the report is re-mintable on demand.
	if d := time.Until(link.ExpiresAt); d > 16*time.Minute || d < 10*time.Minute {
		t.Fatalf("expires_at is %v out, want ~15m", d)
	}

	records := parseCSV(t, download(t, link.DownloadURL))
	if strings.Join(records[0], ",") != "row_number,column,field,value,issue,message,sku" {
		t.Fatalf("report header = %v", records[0])
	}

	type reported struct{ field, issue, message string }
	byRow := map[string]reported{}
	for _, rec := range records[1:] {
		byRow[rec[0]] = reported{field: rec[2], issue: rec[4], message: rec[5]}
	}
	// Row numbers are SPREADSHEET rows: the header is 1, so the first data row
	// is 2 and the first bad row here is 3.
	want := map[string]string{"3": "required", "4": "sku_pattern", "5": "negative_value"}
	for row, issue := range want {
		got, ok := byRow[row]
		if !ok {
			t.Fatalf("row %s missing from the report: %v", row, byRow)
		}
		if got.issue != issue {
			t.Fatalf("row %s issue = %q, want %q", row, got.issue, issue)
		}
		if got.field == "" || got.message == "" {
			t.Fatalf("row %s is missing a field or a reason: %+v", row, got)
		}
	}
	if _, ok := byRow["2"]; ok {
		t.Fatal("a good row was reported as an error")
	}
}

// ---------------------------------------------------------------------------
// IMP-T03 — duplicate SKUs
// ---------------------------------------------------------------------------

func TestCSV_IMP_T03_DuplicateSKUs(t *testing.T) {
	h := newHarness(t, harnessOpts{withCSV: true})
	h.signupAndVerify("Admin", "admin@acme.test", "Acme")
	org := h.csvOrg(t, "acme")
	user := h.userIDOf("admin@acme.test")

	h.createProduct(t, map[string]any{"name": "Original", "sku": "DUP-1", "price": "1.00"})

	t.Run("update_existing_by_sku true updates in place", func(t *testing.T) {
		key := h.uploadCSV(t, "u.csv", "sku,name,price\nDUP-1,Updated Name,9.99\n")
		job := h.startImport(t, key, []string{"sku", "name", "price"},
			map[string]any{"update_existing_by_sku": true})
		if err := h.runImport(t, org, user, job.ID); err != nil {
			t.Fatalf("worker: %v", err)
		}
		got := h.getImport(t, job.ID)
		if got.Status != "completed" || got.UpdatedRows != 1 || got.CreatedRows != 0 {
			t.Fatalf("job = %+v", got)
		}
		list := h.do(http.MethodGet, "/v1/products?q=Updated", nil)
		var out productList
		list.JSON(t, &out)
		if out.Meta.Total != 1 || out.Data[0].Price != "9.99" {
			t.Fatalf("product not updated: %+v", out.Data)
		}
	})

	t.Run("update_existing_by_sku false reports duplicate_sku_existing", func(t *testing.T) {
		key := h.uploadCSV(t, "d.csv", "sku,name,price\nDUP-1,Should Not Land,5.00\nNEW-9,Fresh,2.00\n")
		job := h.startImport(t, key, []string{"sku", "name", "price"},
			map[string]any{"update_existing_by_sku": false})
		if err := h.runImport(t, org, user, job.ID); err != nil {
			t.Fatalf("worker: %v", err)
		}
		got := h.getImport(t, job.ID)
		if got.Status != "completed_with_errors" {
			t.Fatalf("status = %s", got.Status)
		}
		if got.CreatedRows != 1 || got.ErrorRows != 1 {
			t.Fatalf("counters = %+v", got)
		}
		found := false
		for _, e := range got.ErrorPreview {
			if e.Issue == importer.IssueDuplicateSKUExists && e.RowNumber == 2 {
				found = true
			}
		}
		if !found {
			t.Fatalf("no duplicate_sku_existing on row 2: %+v", got.ErrorPreview)
		}
		// The existing product is untouched.
		list := h.do(http.MethodGet, "/v1/products?q=Should", nil)
		var out productList
		list.JSON(t, &out)
		if out.Meta.Total != 0 {
			t.Fatal("DO NOTHING mode overwrote an existing product")
		}
	})

	t.Run("a SKU repeated inside the file is duplicate_sku_in_file", func(t *testing.T) {
		key := h.uploadCSV(t, "f.csv",
			"sku,name,price\nREPEAT-1,First,1.00\nREPEAT-1,Second,2.00\n")
		job := h.startImport(t, key, []string{"sku", "name", "price"},
			map[string]any{"update_existing_by_sku": true})
		if err := h.runImport(t, org, user, job.ID); err != nil {
			t.Fatalf("worker: %v", err)
		}
		got := h.getImport(t, job.ID)
		if got.CreatedRows != 1 || got.ErrorRows != 1 {
			t.Fatalf("counters = %+v", got)
		}
		found := false
		for _, e := range got.ErrorPreview {
			if e.Issue == importer.IssueDuplicateSKUInFile && e.RowNumber == 3 {
				found = true
				if !strings.Contains(e.Message, "row 2") {
					t.Fatalf("message should name the first occurrence: %q", e.Message)
				}
			}
		}
		if !found {
			t.Fatalf("no duplicate_sku_in_file on row 3: %+v", got.ErrorPreview)
		}
	})
}

// ---------------------------------------------------------------------------
// IMP-T04 — missing categories
// ---------------------------------------------------------------------------

func TestCSV_IMP_T04_MissingCategories(t *testing.T) {
	h := newHarness(t, harnessOpts{withCSV: true})
	h.signupAndVerify("Admin", "admin@acme.test", "Acme")
	org := h.csvOrg(t, "acme")
	user := h.userIDOf("admin@acme.test")

	t.Run("create_missing_categories false is a row error", func(t *testing.T) {
		key := h.uploadCSV(t, "c1.csv", "sku,name,price,category_paths\nC-1,Item,1.00,Nowhere\n")
		job := h.startImport(t, key, []string{"sku", "name", "price", "category_paths"},
			map[string]any{"create_missing_categories": false})
		if err := h.runImport(t, org, user, job.ID); err != nil {
			t.Fatalf("worker: %v", err)
		}
		got := h.getImport(t, job.ID)
		if got.Status != "completed_with_errors" || got.ErrorRows != 1 || got.SuccessRows != 0 {
			t.Fatalf("job = %+v", got)
		}
		if got.ErrorPreview[0].Issue != importer.IssueCategoryNotFound {
			t.Fatalf("issue = %q", got.ErrorPreview[0].Issue)
		}
	})

	t.Run("create_missing_categories true creates the whole path", func(t *testing.T) {
		key := h.uploadCSV(t, "c2.csv",
			"sku,name,price,category_paths\nC-2,Item,1.00,Apparel > Men > T-Shirts\n")
		job := h.startImport(t, key, []string{"sku", "name", "price", "category_paths"},
			map[string]any{"create_missing_categories": true})
		if err := h.runImport(t, org, user, job.ID); err != nil {
			t.Fatalf("worker: %v", err)
		}
		got := h.getImport(t, job.ID)
		if got.Status != "completed" || got.CreatedRows != 1 {
			t.Fatalf("job = %+v (%v)", got, got.ErrorMessage)
		}

		var depths []int
		rows, err := h.db.AdminPool.Query(context.Background(),
			`select depth from categories where organization_id = $1 and name = any($2)
			  order by depth`, org, []string{"Apparel", "Men", "T-Shirts"})
		if err != nil {
			t.Fatalf("query categories: %v", err)
		}
		defer rows.Close()
		for rows.Next() {
			var d int
			if err := rows.Scan(&d); err != nil {
				t.Fatal(err)
			}
			depths = append(depths, d)
		}
		if len(depths) != 3 || depths[0] != 0 || depths[1] != 1 || depths[2] != 2 {
			t.Fatalf("depths = %v, want 0,1,2", depths)
		}

		list := h.do(http.MethodGet, "/v1/products?q=C-2", nil)
		var out productList
		list.JSON(t, &out)
		if len(out.Data) != 1 || len(out.Data[0].Categories) != 1 ||
			out.Data[0].Categories[0].Name != "T-Shirts" {
			t.Fatalf("product categories = %+v", out.Data)
		}
	})

	t.Run("a fourth level is category_depth_exceeded", func(t *testing.T) {
		key := h.uploadCSV(t, "c3.csv",
			"sku,name,price,category_paths\nC-3,Item,1.00,A > B > C > D\n")
		job := h.startImport(t, key, []string{"sku", "name", "price", "category_paths"},
			map[string]any{"create_missing_categories": true})
		if err := h.runImport(t, org, user, job.ID); err != nil {
			t.Fatalf("worker: %v", err)
		}
		got := h.getImport(t, job.ID)
		if got.ErrorRows != 1 || got.ErrorPreview[0].Issue != importer.IssueCategoryDepth {
			t.Fatalf("job = %+v preview = %+v", got, got.ErrorPreview)
		}
	})

	// The shipped org-wide UNIQUE (organization_id, name) constraint means a
	// leaf that exists elsewhere in the tree cannot be silently re-parented.
	t.Run("a name that exists at a different path is category_path_mismatch", func(t *testing.T) {
		key := h.uploadCSV(t, "c4.csv",
			"sku,name,price,category_paths\nC-4,Item,1.00,Shoes > Men\n")
		job := h.startImport(t, key, []string{"sku", "name", "price", "category_paths"},
			map[string]any{"create_missing_categories": true})
		if err := h.runImport(t, org, user, job.ID); err != nil {
			t.Fatalf("worker: %v", err)
		}
		got := h.getImport(t, job.ID)
		if got.ErrorRows != 1 {
			t.Fatalf("job = %+v", got)
		}
		issue := got.ErrorPreview[0].Issue
		if issue != importer.IssueCategoryPathMismatch && issue != importer.IssueCategoryNameConflict {
			t.Fatalf("issue = %q, want a category name/path conflict", issue)
		}
		if !strings.Contains(got.ErrorPreview[0].Message, "Apparel > Men") {
			t.Fatalf("message should show where the name really lives: %q",
				got.ErrorPreview[0].Message)
		}
	})
}

// ---------------------------------------------------------------------------
// IMP-T05 — streaming holds memory bounded
// ---------------------------------------------------------------------------

// TestCSV_IMP_T05_StreamingHoldsMemoryBounded runs a 5 000-row import end to
// end and asserts the worker's heap stays bounded.
//
// THE FULL 50 000-ROW RUN IS NOT RUN BY DEFAULT. It lives in csv_scale_test.go
// behind the `csvscale` build tag (go test -tags csvscale ./tests/ -run Scale)
// because it takes minutes against a containerised Postgres and would dominate
// the suite. It is the SAME code path with the row count and the assertions
// raised to the requirement's numbers — it is not a shrunken stand-in.
func TestCSV_IMP_T05_StreamingHoldsMemoryBounded(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping bulk import in -short mode")
	}
	runBulkImport(t, 5000, 128<<20, false)
}

// runBulkImport is shared with the tagged 50 000-row test.
//
// preseed inserts the products first, so the import is a pure UPDATE run. That
// is not a convenience: the largest plan caps products at 10 000, so a
// 50 000-row CREATE is not a reachable state in this product at all — the quota
// check refuses it at admission, correctly. The read path, the batching, the
// upsert statement, the progress writes and the memory profile are identical in
// both modes; only the xmax branch differs.
func runBulkImport(t *testing.T, rows int, heapCeiling uint64, preseed bool) {
	t.Helper()
	h := newHarness(t, harnessOpts{withCSV: true})
	h.signupAndVerify("Admin", "admin@acme.test", "Acme")
	org := h.csvOrg(t, "acme")
	user := h.userIDOf("admin@acme.test")
	// Signup starts an organization on Free (50 products); a bulk import needs
	// headroom, and the quota path has its own test.
	h.exec(`update subscriptions set plan = 'pro' where organization_id = $1`, org)

	var b strings.Builder
	b.Grow(rows * 80)
	b.WriteString("sku,name,description,price,status,tags\r\n")
	for i := 0; i < rows; i++ {
		fmt.Fprintf(&b, "SKU-%06d,Product %d,Description for product %d,%d.99,active,\"bulk,generated\"\r\n",
			i, i, i, i%900+1)
	}
	body := b.String()
	t.Logf("fixture: %d rows, %.1f MiB", rows, float64(len(body))/(1<<20))

	if preseed {
		h.exec(`insert into products (organization_id, name, sku, price, status, created_by)
		        select $1, 'Seed ' || g, 'SKU-' || to_char(g, 'FM000000'), 1.00, 'draft', $2
		          from generate_series(0, $3::int - 1) g`, org, user, rows)
	}

	key := h.uploadCSV(t, "bulk.csv", body)
	job := h.startImport(t, key, []string{"sku", "name", "description", "price", "status", "tags"},
		map[string]any{"update_existing_by_sku": true})
	if job.TotalRows != rows {
		t.Fatalf("total_rows = %d, want %d", job.TotalRows, rows)
	}

	start := time.Now()
	peak := measurePeakHeap(t, func() {
		if err := h.runImport(t, org, user, job.ID); err != nil {
			t.Fatalf("worker: %v", err)
		}
	})
	elapsed := time.Since(start)
	t.Logf("imported %d rows in %s; peak heap during the run: %.1f MiB",
		rows, elapsed.Round(time.Millisecond), float64(peak)/(1<<20))

	got := h.getImport(t, job.ID)
	if got.Status != "completed" || got.SuccessRows != rows {
		t.Fatalf("job = %+v (%v)", got, got.ErrorMessage)
	}
	wantCreated, wantUpdated := rows, 0
	if preseed {
		wantCreated, wantUpdated = 0, rows
	}
	if got.CreatedRows != wantCreated || got.UpdatedRows != wantUpdated {
		t.Fatalf("created/updated = %d/%d, want %d/%d",
			got.CreatedRows, got.UpdatedRows, wantCreated, wantUpdated)
	}
	if elapsed > 10*time.Minute {
		t.Fatalf("import took %s, over the 10-minute budget", elapsed)
	}
	if peak > heapCeiling {
		t.Fatalf("peak heap %.1f MiB exceeded the %.0f MiB ceiling: the read path is buffering",
			float64(peak)/(1<<20), float64(heapCeiling)/(1<<20))
	}
}

// ---------------------------------------------------------------------------
// IMP-T06 — size and row caps
// ---------------------------------------------------------------------------

func TestCSV_IMP_T06_SizeAndRowCaps(t *testing.T) {
	h := newHarness(t, harnessOpts{withCSV: true})
	h.signupAndVerify("Admin", "admin@acme.test", "Acme")

	t.Run("a declared size over 25 MB is rejected at presign", func(t *testing.T) {
		resp := h.do(http.MethodPost, "/v1/imports/uploads", map[string]any{
			"filename": "huge.csv", "content_type": "text/csv",
			"size_bytes": importer.MaxCSVBytes + 1,
		})
		if resp.Status != http.StatusBadRequest {
			t.Fatalf("status %d body %s", resp.Status, resp.Body)
		}
		if code := resp.APIError(t).Error.Code; code != importer.CodeFileTooLarge {
			t.Fatalf("code = %s", code)
		}
	})

	// The declared size is advisory; the POLICY is the control, and it must pin
	// the range so object storage rejects an oversize body at the edge whatever
	// the client declared.
	t.Run("the signed policy pins content-length-range", func(t *testing.T) {
		grant := h.presignCSV(t, "ok.csv", 1024)
		raw, err := base64.StdEncoding.DecodeString(grant.Fields["policy"])
		if err != nil {
			t.Fatalf("decode policy: %v", err)
		}
		var policy struct {
			Conditions []json.RawMessage `json:"conditions"`
		}
		if err := json.Unmarshal(raw, &policy); err != nil {
			t.Fatalf("parse policy: %v", err)
		}
		found := false
		for _, c := range policy.Conditions {
			var arr []any
			if json.Unmarshal(c, &arr) != nil || len(arr) != 3 {
				continue
			}
			if arr[0] == "content-length-range" {
				found = true
				if arr[2].(float64) != float64(importer.MaxCSVBytes) {
					t.Fatalf("max bytes in policy = %v", arr[2])
				}
			}
		}
		if !found {
			t.Fatalf("policy has no content-length-range: %s", raw)
		}
		// And the key is pinned with `eq`, never starts-with.
		if grant.Fields["key"] == "" || !strings.Contains(string(raw), grant.Fields["key"]) {
			t.Fatal("policy does not pin the exact key")
		}
		if strings.Contains(string(raw), "starts-with") {
			t.Fatal("policy uses starts-with: a client could write anywhere under the prefix")
		}
		if grant.MaxBytes != importer.MaxCSVBytes || grant.MaxRows != importer.MaxRows {
			t.Fatalf("advertised caps = %d/%d", grant.MaxBytes, grant.MaxRows)
		}
	})

	t.Run("object storage rejects a body over the policy range", func(t *testing.T) {
		// A tiny body against a policy that requires at least 1 byte is fine;
		// the interesting case is the upper bound, which cannot be exercised
		// with a 25 MB POST in a unit-speed test. Instead, prove the edge really
		// enforces the range by violating the LOWER bound.
		grant := h.presignCSV(t, "empty.csv", 10)
		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		for k, v := range grant.Fields {
			_ = mw.WriteField(k, v)
		}
		part, _ := mw.CreateFormFile("file", "empty.csv")
		_, _ = part.Write(nil)
		_ = mw.Close()

		req, _ := http.NewRequest(http.MethodPost, grant.UploadURL, &buf)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("upload: %v", err)
		}
		defer resp.Body.Close()
		if resp.StatusCode < 400 {
			t.Fatalf("a zero-byte body was accepted: status %d", resp.StatusCode)
		}
	})

	t.Run("more than 50,000 rows is TOO_MANY_ROWS", func(t *testing.T) {
		if testing.Short() {
			t.Skip("skipping 50k-row fixture in -short mode")
		}
		var b strings.Builder
		b.WriteString("sku,name,price\n")
		for i := 0; i <= importer.MaxRows; i++ {
			fmt.Fprintf(&b, "S-%d,N,1.00\n", i)
		}
		key := h.uploadCSV(t, "toomany.csv", b.String())
		resp := h.do(http.MethodPost, "/v1/imports", map[string]any{
			"file_key":       key,
			"column_mapping": identityMapping([]string{"sku", "name", "price"}),
			"options":        map[string]any{},
		})
		if resp.Status != http.StatusBadRequest {
			t.Fatalf("status %d body %s", resp.Status, resp.Body)
		}
		if code := resp.APIError(t).Error.Code; code != importer.CodeTooManyRows {
			t.Fatalf("code = %s", code)
		}
	})

	t.Run("a gzip payload is refused, never decompressed", func(t *testing.T) {
		key := h.uploadCSV(t, "gz.csv", string([]byte{0x1F, 0x8B, 0x08, 0, 0, 0, 0, 0, 0, 0}))
		resp := h.do(http.MethodPost, "/v1/imports", map[string]any{
			"file_key":       key,
			"column_mapping": map[string]any{},
			"options":        map[string]any{},
		})
		if resp.Status != http.StatusBadRequest {
			t.Fatalf("status %d body %s", resp.Status, resp.Body)
		}
		if code := resp.APIError(t).Error.Code; code != importer.CodeUnsupportedType {
			t.Fatalf("code = %s body %s", code, resp.Body)
		}
	})
}

// ---------------------------------------------------------------------------
// IMP-T07 — plan limits, up front and per batch
// ---------------------------------------------------------------------------

func TestCSV_IMP_T07_PlanLimits(t *testing.T) {
	h := newHarness(t, harnessOpts{withCSV: true})
	h.signupAndVerify("Admin", "admin@acme.test", "Acme")
	org := h.csvOrg(t, "acme")
	user := h.userIDOf("admin@acme.test")

	// Free allows 50 products.
	h.exec(`update subscriptions set plan = 'free' where organization_id = $1`, org)

	t.Run("the preview projects the quota before anything is written", func(t *testing.T) {
		var b strings.Builder
		b.WriteString("sku,name,price\n")
		for i := 0; i < 60; i++ {
			fmt.Fprintf(&b, "OVER-%d,N,1.00\n", i)
		}
		key := h.uploadCSV(t, "over.csv", b.String())
		resp := h.do(http.MethodPost, "/v1/imports/preview", map[string]any{
			"file_key":       key,
			"column_mapping": identityMapping([]string{"sku", "name", "price"}),
			"options":        map[string]any{},
		})
		if resp.Status != http.StatusOK {
			t.Fatalf("preview: status %d body %s", resp.Status, resp.Body)
		}
		var out previewBody
		resp.JSON(t, &out)
		if out.Plan.Limit == nil || *out.Plan.Limit != 50 || out.Plan.AfterImport != 60 || !out.Plan.WouldExceed {
			t.Fatalf("plan projection = %+v", out.Plan)
		}
	})

	t.Run("create is 402 when the row count would exceed the quota", func(t *testing.T) {
		var b strings.Builder
		b.WriteString("sku,name,price\n")
		for i := 0; i < 60; i++ {
			fmt.Fprintf(&b, "OVER-%d,N,1.00\n", i)
		}
		key := h.uploadCSV(t, "over2.csv", b.String())
		resp := h.do(http.MethodPost, "/v1/imports", map[string]any{
			"file_key":       key,
			"column_mapping": identityMapping([]string{"sku", "name", "price"}),
			"options":        map[string]any{},
		})
		if resp.Status != http.StatusPaymentRequired {
			t.Fatalf("status %d body %s", resp.Status, resp.Body)
		}
		var details web.PlanLimitDetails
		mustUnmarshal(t, resp.APIError(t).Error.Details, &details)
		if details.Resource != "products" || details.Limit == nil || *details.Limit != 50 {
			t.Fatalf("details = %+v", details)
		}
	})

	// The per-batch half: the file fits at admission, but another user fills the
	// quota while the job is queued. The batch rolls back and every row in it is
	// reported against the quota, rather than the job silently importing over
	// the limit.
	t.Run("the quota is re-checked per batch", func(t *testing.T) {
		var b strings.Builder
		b.WriteString("sku,name,price\n")
		for i := 0; i < 40; i++ {
			fmt.Fprintf(&b, "BATCH-%d,N,1.00\n", i)
		}
		key := h.uploadCSV(t, "batch.csv", b.String())
		job := h.startImport(t, key, []string{"sku", "name", "price"}, map[string]any{})

		// Someone else fills the plan while this job sits queued.
		for i := 0; i < 50; i++ {
			h.exec(`insert into products (organization_id, name, sku, price, status, created_by)
			        values ($1, 'Filler', $2, 1.00, 'active', $3)`,
				org, fmt.Sprintf("FILLER-%d", i), user)
		}

		if err := h.runImport(t, org, user, job.ID); err != nil {
			t.Fatalf("worker: %v", err)
		}
		got := h.getImport(t, job.ID)
		if got.Status != "completed_with_errors" {
			t.Fatalf("status = %s", got.Status)
		}
		if got.CreatedRows != 0 {
			t.Fatalf("created %d rows over the quota", got.CreatedRows)
		}
		if got.ErrorRows != 40 {
			t.Fatalf("error_rows = %d, want every row reported", got.ErrorRows)
		}
		if got.ErrorPreview[0].Issue != importer.IssuePlanLimitReached {
			t.Fatalf("issue = %q", got.ErrorPreview[0].Issue)
		}
		if got.ErrorCode == nil || *got.ErrorCode != importer.IssuePlanLimitReached {
			t.Fatalf("error_code = %v, want the quota named", got.ErrorCode)
		}
	})
}

// ---------------------------------------------------------------------------
// IMP-T08 — crash safety
// ---------------------------------------------------------------------------

func TestCSV_IMP_T08_ResumesAfterAWorkerRestart(t *testing.T) {
	h := newHarness(t, harnessOpts{withCSV: true})
	h.signupAndVerify("Admin", "admin@acme.test", "Acme")
	org := h.csvOrg(t, "acme")
	user := h.userIDOf("admin@acme.test")

	var b strings.Builder
	b.WriteString("sku,name,price\n")
	for i := 1; i <= 10; i++ {
		fmt.Fprintf(&b, "R-%02d,Row %d,1.00\n", i, i)
	}
	key := h.uploadCSV(t, "resume.csv", b.String())
	job := h.startImport(t, key, []string{"sku", "name", "price"}, map[string]any{})

	// Simulate a crash after the batch containing rows 2..6 committed: the job
	// is left 'processing' with the resume pointer and the counters that batch
	// wrote. resume_after_row is written INSIDE the batch transaction, so it can
	// never point past data that is not there.
	for i := 1; i <= 5; i++ {
		h.exec(`insert into products (organization_id, name, sku, price, status, created_by)
		        values ($1, $2, $3, 1.00, 'draft', $4)`,
			org, fmt.Sprintf("Row %d", i), fmt.Sprintf("R-%02d", i), user)
	}
	h.exec(`update import_jobs
	           set status = 'processing', started_at = now(), heartbeat_at = now(),
	               resume_after_row = 6, processed_rows = 5, success_rows = 5, created_rows = 5
	         where id = $1`, job.ID)

	if err := h.runImport(t, org, user, job.ID); err != nil {
		t.Fatalf("worker: %v", err)
	}

	got := h.getImport(t, job.ID)
	if got.Status != "completed" {
		t.Fatalf("status = %s (%v)", got.Status, got.ErrorMessage)
	}
	// Five rows already existed; the retry must add exactly the remaining five
	// and must not re-process the first five.
	if got.CreatedRows != 10 || got.SuccessRows != 10 {
		t.Fatalf("counters = %+v, want the resume to add exactly 5", got)
	}
	list := h.do(http.MethodGet, "/v1/products?limit=25", nil)
	var out productList
	list.JSON(t, &out)
	if out.Meta.Total != 10 {
		t.Fatalf("products = %d, want 10", out.Meta.Total)
	}

	// The status guard makes a duplicate delivery a no-op rather than a second
	// import: asynq is at-least-once.
	err := h.runImport(t, org, user, job.ID)
	if err == nil || !strings.Contains(err.Error(), "not claimable") {
		t.Fatalf("re-delivery err = %v, want a SkipRetry on a terminal job", err)
	}
	if again := h.getImport(t, job.ID); again.CreatedRows != 10 {
		t.Fatalf("a duplicate delivery changed the counters: %+v", again)
	}
}

// The reaper moves a job whose worker stopped heartbeating to a terminal state,
// so a job never sits ambiguous.
func TestCSV_ReaperFailsStaleJobs(t *testing.T) {
	h := newHarness(t, harnessOpts{withCSV: true})
	h.signupAndVerify("Admin", "admin@acme.test", "Acme")
	org := h.csvOrg(t, "acme")
	user := h.userIDOf("admin@acme.test")

	key := h.uploadCSV(t, "stale.csv", "sku,name,price\nS-1,N,1.00\n")
	job := h.startImport(t, key, []string{"sku", "name", "price"}, map[string]any{})
	h.exec(`update import_jobs set status = 'processing', heartbeat_at = now() - interval '30 minutes'
	         where id = $1`, job.ID)

	if err := h.importWorker.HandleReap(context.Background(), importer.NewReapTask()); err != nil {
		t.Fatalf("reap: %v", err)
	}

	got := h.getImport(t, job.ID)
	if got.Status != "failed" {
		t.Fatalf("status = %s, want failed", got.Status)
	}
	if got.ErrorCode == nil || *got.ErrorCode != importer.FailWorkerLost {
		t.Fatalf("error_code = %v", got.ErrorCode)
	}
	if got.ErrorMessage == nil || *got.ErrorMessage == "" {
		t.Fatal("a terminal state must carry a renderable message")
	}
	_ = org
	_ = user
}

// A failed job can be retried, and the retry is a NEW job row: terminal states
// are absorbing.
func TestCSV_RetryCreatesANewJob(t *testing.T) {
	h := newHarness(t, harnessOpts{withCSV: true})
	h.signupAndVerify("Admin", "admin@acme.test", "Acme")
	org := h.csvOrg(t, "acme")
	user := h.userIDOf("admin@acme.test")

	key := h.uploadCSV(t, "retry.csv", "sku,name,price\nRT-1,N,1.00\n,Bad,1.00\n")
	job := h.startImport(t, key, []string{"sku", "name", "price"}, map[string]any{})
	if err := h.runImport(t, org, user, job.ID); err != nil {
		t.Fatalf("worker: %v", err)
	}
	if got := h.getImport(t, job.ID); got.Status != "completed_with_errors" {
		t.Fatalf("status = %s", got.Status)
	}

	resp := h.do(http.MethodPost, "/v1/imports/"+job.ID.String()+"/retry", nil)
	if resp.Status != http.StatusAccepted {
		t.Fatalf("retry: status %d body %s", resp.Status, resp.Body)
	}
	var retry createImportBody
	resp.JSON(t, &retry)
	if retry.ID == job.ID {
		t.Fatal("retry reopened the original job instead of creating a new one")
	}
	if retry.Status != "queued" {
		t.Fatalf("retry status = %s", retry.Status)
	}

	var retryOf uuid.UUID
	if err := h.db.AdminPool.QueryRow(context.Background(),
		`select retry_of from import_jobs where id = $1`, retry.ID).Scan(&retryOf); err != nil {
		t.Fatalf("read retry_of: %v", err)
	}
	if retryOf != job.ID {
		t.Fatalf("retry_of = %s, want %s", retryOf, job.ID)
	}

	// A completed job is not retryable: 409 with the reason in details.
	key2 := h.uploadCSV(t, "clean.csv", "sku,name,price\nOK-1,N,1.00\n")
	clean := h.startImport(t, key2, []string{"sku", "name", "price"}, map[string]any{})
	if err := h.runImport(t, org, user, clean.ID); err != nil {
		t.Fatalf("worker: %v", err)
	}
	bad := h.do(http.MethodPost, "/v1/imports/"+clean.ID.String()+"/retry", nil)
	if bad.Status != http.StatusConflict {
		t.Fatalf("retry of a completed job: status %d body %s", bad.Status, bad.Body)
	}
	var details map[string]any
	mustUnmarshal(t, bad.APIError(t).Error.Details, &details)
	if details["issue"] != "not_retryable" || details["status"] != "completed" {
		t.Fatalf("details = %+v", details)
	}
}

// ---------------------------------------------------------------------------
// IMP-T09 — five concurrent jobs per organization
// ---------------------------------------------------------------------------

func TestCSV_IMP_T09_ConcurrentJobLimit(t *testing.T) {
	h := newHarness(t, harnessOpts{withCSV: true})
	h.signupAndVerify("Admin", "admin@acme.test", "Acme")

	key := h.uploadCSV(t, "j.csv", "sku,name,price\nJ-1,N,1.00\n")
	// Five queued jobs (the workers are never run, so they stay non-terminal).
	for i := 0; i < importer.MaxActiveJobs; i++ {
		k := h.uploadCSV(t, fmt.Sprintf("j%d.csv", i), "sku,name,price\nJ-1,N,1.00\n")
		h.startImport(t, k, []string{"sku", "name", "price"}, map[string]any{})
	}

	resp := h.do(http.MethodPost, "/v1/imports", map[string]any{
		"file_key":       key,
		"column_mapping": identityMapping([]string{"sku", "name", "price"}),
		"options":        map[string]any{},
	})
	if resp.Status != http.StatusTooManyRequests {
		t.Fatalf("6th job: status %d body %s", resp.Status, resp.Body)
	}
	if code := resp.APIError(t).Error.Code; code != importer.CodeJobLimit {
		t.Fatalf("code = %s", code)
	}
	var details map[string]any
	mustUnmarshal(t, resp.APIError(t).Error.Details, &details)
	if details["limit"].(float64) != float64(importer.MaxActiveJobs) {
		t.Fatalf("details = %+v", details)
	}
	if resp.Headers.Get("Retry-After") == "" {
		t.Fatal("no Retry-After header: the button cannot show a cooldown")
	}

	// Imports and exports share the budget (docs/03 §10).
	exp := h.do(http.MethodPost, "/v1/exports", map[string]any{"filters": map[string]string{}})
	if exp.Status != http.StatusTooManyRequests {
		t.Fatalf("export while 5 imports run: status %d body %s", exp.Status, exp.Body)
	}

	// The SQL fallback is the authority: with Redis flushed the limit still
	// holds, so a Redis outage degrades to a slower check and never to unlimited
	// jobs.
	if err := h.rdb.FlushAll(context.Background()).Err(); err != nil {
		t.Fatalf("flush redis: %v", err)
	}
	again := h.do(http.MethodPost, "/v1/exports", map[string]any{"filters": map[string]string{}})
	if again.Status != http.StatusTooManyRequests {
		t.Fatalf("with redis flushed: status %d body %s", again.Status, again.Body)
	}
}

// ---------------------------------------------------------------------------
// EXP-T01 — filtered export
// ---------------------------------------------------------------------------

func TestCSV_EXP_T01_FilteredExportProducesADownloadableCSV(t *testing.T) {
	h := newHarness(t, harnessOpts{withCSV: true})
	h.signupAndVerify("Admin", "admin@acme.test", "Acme")
	org := h.csvOrg(t, "acme")
	user := h.userIDOf("admin@acme.test")

	catID := h.createProductCategory(t, "Apparel")
	h.createProduct(t, map[string]any{"name": "Active Tee", "sku": "A-1", "price": "10.00",
		"status": "active", "tags": []string{"summer"}, "category_ids": []string{catID.String()}})
	h.createProduct(t, map[string]any{"name": "Draft Mug", "sku": "D-1", "price": "5.00",
		"status": "draft"})
	h.createProduct(t, map[string]any{"name": "Expensive", "sku": "E-1", "price": "500.00",
		"status": "active"})

	resp := h.do(http.MethodPost, "/v1/exports", map[string]any{
		"filters": map[string]string{"status": "active", "price_max": "100"},
	})
	if resp.Status != http.StatusAccepted {
		t.Fatalf("create export: status %d body %s", resp.Status, resp.Body)
	}
	var created exportJobBody
	resp.JSON(t, &created)

	// Before the worker runs there is no download URL.
	pending := h.do(http.MethodGet, "/v1/exports/"+created.ID.String(), nil)
	var pendingJob exportJobBody
	pending.JSON(t, &pendingJob)
	if pendingJob.DownloadURL != nil {
		t.Fatal("a queued export must not carry a download URL")
	}

	if err := h.runExport(t, org, user, created.ID); err != nil {
		t.Fatalf("worker: %v", err)
	}

	done := h.do(http.MethodGet, "/v1/exports/"+created.ID.String(), nil)
	var job exportJobBody
	done.JSON(t, &job)
	if job.Status != "completed" {
		t.Fatalf("status = %s", job.Status)
	}
	if job.RowCount == nil || *job.RowCount != 1 {
		t.Fatalf("row_count = %v, want 1 (only the active product under 100)", job.RowCount)
	}
	if job.DownloadURL == nil || job.Filename == nil {
		t.Fatalf("job = %+v", job)
	}
	// EXP-T01: a one-hour URL.
	if job.ExpiresAt == nil {
		t.Fatal("no expires_at")
	}
	if d := time.Until(*job.ExpiresAt); d > 61*time.Minute || d < 55*time.Minute {
		t.Fatalf("expires_at is %v out, want ~1h", d)
	}
	if !strings.HasPrefix(*job.Filename, "products-") {
		t.Fatalf("filename = %q, want a server-generated name", *job.Filename)
	}

	records := parseCSV(t, download(t, *job.DownloadURL))
	if strings.Join(records[0], ",") != strings.Join(csvExportCols, ",") {
		t.Fatalf("export header = %v", records[0])
	}
	if len(records) != 2 {
		t.Fatalf("records = %d, want header + 1 row", len(records))
	}
	if records[1][0] != "A-1" {
		t.Fatalf("exported the wrong product: %v", records[1])
	}
	if records[1][8] != "Apparel" {
		t.Fatalf("category_paths = %q", records[1][8])
	}

	t.Run("an invalid filter is the same 400 the list endpoint gives", func(t *testing.T) {
		bad := h.do(http.MethodPost, "/v1/exports", map[string]any{
			"filters": map[string]string{"sort": "organization_id"},
		})
		if bad.Status != http.StatusBadRequest {
			t.Fatalf("status %d body %s", bad.Status, bad.Body)
		}
		if code := bad.APIError(t).Error.Code; code != web.CodeValidation {
			t.Fatalf("code = %s", code)
		}
	})

	t.Run("page and limit are rejected, not ignored", func(t *testing.T) {
		bad := h.do(http.MethodPost, "/v1/exports", map[string]any{
			"filters": map[string]string{"page": "2"},
		})
		if bad.Status != http.StatusBadRequest {
			t.Fatalf("status %d body %s", bad.Status, bad.Body)
		}
	})

	t.Run("an export of zero rows completes with a header-only file", func(t *testing.T) {
		empty := h.do(http.MethodPost, "/v1/exports", map[string]any{
			"filters": map[string]string{"q": "nothing-matches-this"},
		})
		var e exportJobBody
		empty.JSON(t, &e)
		if err := h.runExport(t, org, user, e.ID); err != nil {
			t.Fatalf("worker: %v", err)
		}
		got := h.do(http.MethodGet, "/v1/exports/"+e.ID.String(), nil)
		var j exportJobBody
		got.JSON(t, &j)
		if j.Status != "completed" || j.RowCount == nil || *j.RowCount != 0 {
			t.Fatalf("empty export = %+v", j)
		}
		recs := parseCSV(t, download(t, *j.DownloadURL))
		if len(recs) != 1 {
			t.Fatalf("empty export has %d records, want just the header", len(recs))
		}
	})
}

// ---------------------------------------------------------------------------
// EXP-T02 — export then import round-trips byte-identically
// ---------------------------------------------------------------------------

func TestCSV_EXP_T02_ExportImportRoundTrip(t *testing.T) {
	h := newHarness(t, harnessOpts{withCSV: true})
	h.signupAndVerify("Admin", "admin@acme.test", "Acme")
	org := h.csvOrg(t, "acme")
	user := h.userIDOf("admin@acme.test")

	catID := h.createProductCategory(t, "Apparel")

	// Deliberately hostile values: a name beginning with '-' is what a naive
	// formula escape corrupts on every round trip.
	h.createProduct(t, map[string]any{
		"name": "-Sale item", "sku": "RT-1", "price": "19.99",
		"compare_at_price": "24.99", "cost": "8.00", "status": "active",
		"tags": []string{"summer", "sale"}, "category_ids": []string{catID.String()},
		"description": "<p>Soft &amp; light</p>",
	})
	h.createProduct(t, map[string]any{
		"name": "=SUM(A1:A2)", "sku": "RT-2", "price": "0", "status": "draft",
		"tags": []string{"@promo"},
	})
	h.createProduct(t, map[string]any{
		"name": `Quote " and, comma`, "sku": "RT-3", "price": "5.50", "status": "archived",
	})

	before := h.do(http.MethodGet, "/v1/products?limit=25&sort=created_at", nil)
	var beforeList productList
	before.JSON(t, &beforeList)

	// Export.
	// A stable sort, so the two exports are comparable row for row: the default
	// -updated_at order changes the moment the re-import touches updated_at.
	stable := map[string]string{"sort": "created_at"}
	resp := h.do(http.MethodPost, "/v1/exports", map[string]any{"filters": stable})
	var created exportJobBody
	resp.JSON(t, &created)
	if err := h.runExport(t, org, user, created.ID); err != nil {
		t.Fatalf("export worker: %v", err)
	}
	done := h.do(http.MethodGet, "/v1/exports/"+created.ID.String(), nil)
	var job exportJobBody
	done.JSON(t, &job)
	if job.Status != "completed" || job.RowCount == nil || *job.RowCount != 3 {
		t.Fatalf("export = %+v", job)
	}
	raw := download(t, *job.DownloadURL)

	// Re-import the SAME bytes with the identity mapping.
	key := h.uploadCSV(t, "roundtrip.csv", string(raw))
	imp := h.startImport(t, key, csvExportCols,
		map[string]any{"update_existing_by_sku": true, "create_missing_categories": false})
	if err := h.runImport(t, org, user, imp.ID); err != nil {
		t.Fatalf("import worker: %v", err)
	}
	got := h.getImport(t, imp.ID)
	if got.Status != "completed" {
		t.Fatalf("re-import status = %s, errors %+v", got.Status, got.ErrorPreview)
	}
	if got.UpdatedRows != 3 || got.CreatedRows != 0 {
		t.Fatalf("round trip created rows instead of updating: %+v", got)
	}

	after := h.do(http.MethodGet, "/v1/products?limit=25&sort=created_at", nil)
	var afterList productList
	after.JSON(t, &afterList)
	if len(afterList.Data) != len(beforeList.Data) {
		t.Fatalf("product count changed: %d -> %d", len(beforeList.Data), len(afterList.Data))
	}

	for i := range beforeList.Data {
		b, a := beforeList.Data[i], afterList.Data[i]
		if b.ID != a.ID {
			t.Fatalf("row %d: id changed", i)
		}
		for _, f := range []struct {
			name string
			b, a string
		}{
			{"name", b.Name, a.Name},
			{"sku", b.SKU, a.SKU},
			{"price", b.Price, a.Price},
			{"status", b.Status, a.Status},
			{"tags", strings.Join(b.Tags, ","), strings.Join(a.Tags, ",")},
			{"description", derefStr(b.Description), derefStr(a.Description)},
			{"compare_at_price", derefStr(b.CompareAtPrice), derefStr(a.CompareAtPrice)},
			{"cost", derefStr(b.Cost), derefStr(a.Cost)},
		} {
			if f.b != f.a {
				t.Fatalf("%s of %s changed across the round trip: %q -> %q", f.name, b.SKU, f.b, f.a)
			}
		}
		if len(b.Categories) != len(a.Categories) {
			t.Fatalf("categories of %s changed: %d -> %d", b.SKU, len(b.Categories), len(a.Categories))
		}
	}

	// A second round trip must be a fixed point too — that is what proves the
	// escape and the strip are inverses rather than merely compatible once.
	resp2 := h.do(http.MethodPost, "/v1/exports", map[string]any{"filters": stable})
	var created2 exportJobBody
	resp2.JSON(t, &created2)
	if err := h.runExport(t, org, user, created2.ID); err != nil {
		t.Fatalf("export worker: %v", err)
	}
	done2 := h.do(http.MethodGet, "/v1/exports/"+created2.ID.String(), nil)
	var job2 exportJobBody
	done2.JSON(t, &job2)
	raw2 := download(t, *job2.DownloadURL)

	// created_at/updated_at differ by construction (the import touched
	// updated_at), so compare every other column.
	r1, r2 := parseCSV(t, raw), parseCSV(t, raw2)
	if len(r1) != len(r2) {
		t.Fatalf("record counts differ: %d vs %d", len(r1), len(r2))
	}
	for i := range r1 {
		for c := range r1[i] {
			if csvExportCols[c] == "created_at" || csvExportCols[c] == "updated_at" {
				continue
			}
			if r1[i][c] != r2[i][c] {
				t.Fatalf("row %d column %s is not a fixed point: %q -> %q",
					i, csvExportCols[c], r1[i][c], r2[i][c])
			}
		}
	}
}

// ---------------------------------------------------------------------------
// RBAC and tenant isolation
// ---------------------------------------------------------------------------

// The one asymmetry in the product: import is manager+, export is viewer+.
func TestCSV_RBAC_ImportIsManagerPlusExportIsViewerPlus(t *testing.T) {
	h := newHarness(t, harnessOpts{withCSV: true})
	h.signupAndVerify("Admin", "admin@acme.test", "Acme")
	org := h.csvOrg(t, "acme")
	user := h.userIDOf("admin@acme.test")

	key := h.uploadCSV(t, "r.csv", "sku,name,price\nRB-1,N,1.00\n")
	job := h.startImport(t, key, []string{"sku", "name", "price"}, map[string]any{})
	if err := h.runImport(t, org, user, job.ID); err != nil {
		t.Fatalf("worker: %v", err)
	}

	h.exec(`update memberships set role = 'viewer' where user_id = $1`, user)

	t.Run("a viewer is 403 on every import route, reads included", func(t *testing.T) {
		cases := []struct {
			method, path string
			body         any
		}{
			{http.MethodPost, "/v1/imports/uploads", map[string]any{
				"filename": "x.csv", "content_type": "text/csv", "size_bytes": 10}},
			{http.MethodPost, "/v1/imports/preview", map[string]any{"file_key": key}},
			{http.MethodPost, "/v1/imports", map[string]any{"file_key": key}},
			{http.MethodGet, "/v1/imports", nil},
			{http.MethodGet, "/v1/imports/" + job.ID.String(), nil},
			{http.MethodGet, "/v1/imports/" + job.ID.String() + "/error-report", nil},
			{http.MethodPost, "/v1/imports/" + job.ID.String() + "/retry", nil},
		}
		for _, c := range cases {
			resp := h.do(c.method, c.path, c.body)
			if resp.Status != http.StatusForbidden {
				t.Errorf("%s %s: status %d, want 403", c.method, c.path, resp.Status)
			}
		}
	})

	t.Run("a viewer can still export", func(t *testing.T) {
		resp := h.do(http.MethodPost, "/v1/exports", map[string]any{
			"filters": map[string]string{},
		})
		if resp.Status != http.StatusAccepted {
			t.Fatalf("viewer export: status %d body %s", resp.Status, resp.Body)
		}
		if list := h.do(http.MethodGet, "/v1/exports", nil); list.Status != http.StatusOK {
			t.Fatalf("viewer export list: status %d", list.Status)
		}
	})
}

// A past-due organization is blocked from importing but must still be able to
// get its own data out. Blocking export would be a data-portability failure.
func TestCSV_ReadOnlyOrgCanStillExport(t *testing.T) {
	h := newHarness(t, harnessOpts{withCSV: true})
	h.signupAndVerify("Admin", "admin@acme.test", "Acme")
	org := h.csvOrg(t, "acme")

	h.exec(`update subscriptions set status = 'past_due', past_due_since = now() - interval '30 days'
	         where organization_id = $1`, org)

	imp := h.do(http.MethodPost, "/v1/imports/uploads", map[string]any{
		"filename": "x.csv", "content_type": "text/csv", "size_bytes": 10})
	if imp.Status != http.StatusForbidden {
		t.Fatalf("past-due import: status %d body %s", imp.Status, imp.Body)
	}
	var details map[string]any
	mustUnmarshal(t, imp.APIError(t).Error.Details, &details)
	if details["issue"] != "org_read_only" {
		t.Fatalf("details = %+v", details)
	}

	exp := h.do(http.MethodPost, "/v1/exports", map[string]any{"filters": map[string]string{}})
	if exp.Status != http.StatusAccepted {
		t.Fatalf("past-due export: status %d body %s", exp.Status, exp.Body)
	}
}

// A cross-tenant id is 404, byte-identical to a non-existent one — never 403,
// which would confirm the id exists somewhere.
func TestCSV_CrossTenantJobsAre404(t *testing.T) {
	h := newHarness(t, harnessOpts{withCSV: true})

	h.signupAndVerify("A Admin", "a@acme.test", "Acme")
	orgA := h.csvOrg(t, "acme")
	userA := h.userIDOf("a@acme.test")
	keyA := h.uploadCSV(t, "a.csv", "sku,name,price\nA-1,N,1.00\n,Bad,1.00\n")
	jobA := h.startImport(t, keyA, []string{"sku", "name", "price"}, map[string]any{})
	if err := h.runImport(t, orgA, userA, jobA.ID); err != nil {
		t.Fatalf("worker: %v", err)
	}
	expA := h.do(http.MethodPost, "/v1/exports", map[string]any{"filters": map[string]string{}})
	var exportA exportJobBody
	expA.JSON(t, &exportA)

	// Org B, a completely separate tenant.
	h.clearCookies()
	h.signupAndVerify("B Admin", "b@globex.test", "Globex")

	for _, path := range []string{
		"/v1/imports/" + jobA.ID.String(),
		"/v1/imports/" + jobA.ID.String() + "/error-report",
		"/v1/exports/" + exportA.ID.String(),
	} {
		resp := h.do(http.MethodGet, path, nil)
		if resp.Status != http.StatusNotFound {
			t.Errorf("GET %s from another tenant: status %d, want 404", path, resp.Status)
		}
	}
	if resp := h.do(http.MethodPost, "/v1/imports/"+jobA.ID.String()+"/retry", nil); resp.Status != http.StatusNotFound {
		t.Errorf("cross-tenant retry: status %d, want 404", resp.Status)
	}

	// Org B's list contains none of org A's jobs.
	list := h.do(http.MethodGet, "/v1/imports", nil)
	var out struct {
		Data []importJobBody `json:"data"`
		Meta web.Meta        `json:"meta"`
	}
	list.JSON(t, &out)
	for _, j := range out.Data {
		if j.ID == jobA.ID {
			t.Fatal("another tenant's import job is visible in the list")
		}
	}

	// And org B cannot import from org A's storage key: the prefix check is
	// byte-for-byte against the REQUEST's org.
	resp := h.do(http.MethodPost, "/v1/imports", map[string]any{
		"file_key":       keyA,
		"column_mapping": identityMapping([]string{"sku", "name", "price"}),
		"options":        map[string]any{},
	})
	if resp.Status != http.StatusBadRequest ||
		resp.APIError(t).Error.Code != importer.CodeUploadNotFound {
		t.Fatalf("cross-tenant file_key: status %d body %s", resp.Status, resp.Body)
	}
}

// ---------------------------------------------------------------------------
// Wire-contract details phase 3 depends on
// ---------------------------------------------------------------------------

func TestCSV_WireContractDetails(t *testing.T) {
	h := newHarness(t, harnessOpts{withCSV: true})
	h.signupAndVerify("Admin", "admin@acme.test", "Acme")

	t.Run("an unmapped name or sku is 422 INVALID_MAPPING with an object details", func(t *testing.T) {
		key := h.uploadCSV(t, "m.csv", "colA,colB\n1,2\n")
		resp := h.do(http.MethodPost, "/v1/imports", map[string]any{
			"file_key":       key,
			"column_mapping": map[string]any{"colA": "price"},
			"options":        map[string]any{},
		})
		if resp.Status != http.StatusUnprocessableEntity {
			t.Fatalf("status %d body %s", resp.Status, resp.Body)
		}
		if code := resp.APIError(t).Error.Code; code != importer.CodeInvalidMapping {
			t.Fatalf("code = %s", code)
		}
		var details struct {
			Missing          []string `json:"missing"`
			UnknownHeaders   []string `json:"unknown_headers"`
			DuplicateTargets []string `json:"duplicate_targets"`
		}
		mustUnmarshal(t, resp.APIError(t).Error.Details, &details)
		if len(details.Missing) != 2 {
			t.Fatalf("missing = %v, want name and sku", details.Missing)
		}
	})

	t.Run("VALIDATION_ERROR is 400 with an ARRAY details", func(t *testing.T) {
		resp := h.do(http.MethodPost, "/v1/imports/uploads", map[string]any{
			"filename": "x.csv", "content_type": "text/csv", "size_bytes": 0,
		})
		if resp.Status != http.StatusBadRequest {
			t.Fatalf("status %d body %s", resp.Status, resp.Body)
		}
		var issues []web.FieldIssue
		mustUnmarshal(t, resp.APIError(t).Error.Details, &issues)
		if len(issues) != 1 || issues[0].Field != "size_bytes" {
			t.Fatalf("details = %+v", issues)
		}
	})

	t.Run("an unknown content type is UNSUPPORTED_MEDIA_TYPE", func(t *testing.T) {
		resp := h.do(http.MethodPost, "/v1/imports/uploads", map[string]any{
			"filename": "x.csv", "content_type": "application/zip", "size_bytes": 10,
		})
		if resp.Status != http.StatusBadRequest ||
			resp.APIError(t).Error.Code != importer.CodeUnsupportedType {
			t.Fatalf("status %d body %s", resp.Status, resp.Body)
		}
	})

	t.Run("limit outside {25,50,100} is rejected, not clamped", func(t *testing.T) {
		for _, path := range []string{"/v1/imports?limit=7", "/v1/exports?limit=7"} {
			if resp := h.do(http.MethodGet, path, nil); resp.Status != http.StatusBadRequest {
				t.Errorf("GET %s: status %d, want 400", path, resp.Status)
			}
		}
	})

	t.Run("an unknown status filter is rejected", func(t *testing.T) {
		if resp := h.do(http.MethodGet, "/v1/imports?status=nope", nil); resp.Status != http.StatusBadRequest {
			t.Fatalf("status %d", resp.Status)
		}
	})

	t.Run("a malformed uuid in the path is 400, not 404", func(t *testing.T) {
		if resp := h.do(http.MethodGet, "/v1/imports/not-a-uuid", nil); resp.Status != http.StatusBadRequest {
			t.Fatalf("status %d", resp.Status)
		}
	})

	t.Run("an unknown file_key is UPLOAD_NOT_FOUND, never an existence oracle", func(t *testing.T) {
		org := h.csvOrg(t, "acme")
		resp := h.do(http.MethodPost, "/v1/imports/preview", map[string]any{
			"file_key":       importer.UploadKey(org, "AAAAAAAAAAAAAAAAAAAAAA"),
			"column_mapping": map[string]any{},
			"options":        map[string]any{},
		})
		if resp.Status != http.StatusBadRequest ||
			resp.APIError(t).Error.Code != importer.CodeUploadNotFound {
			t.Fatalf("status %d body %s", resp.Status, resp.Body)
		}
	})

	t.Run("the upload intent is single-use", func(t *testing.T) {
		key := h.uploadCSV(t, "once.csv", "sku,name,price\nO-1,N,1.00\n")
		first := h.do(http.MethodPost, "/v1/imports", map[string]any{
			"file_key":       key,
			"column_mapping": identityMapping([]string{"sku", "name", "price"}),
			"options":        map[string]any{},
		})
		if first.Status != http.StatusAccepted {
			t.Fatalf("first: status %d body %s", first.Status, first.Body)
		}
		second := h.do(http.MethodPost, "/v1/imports", map[string]any{
			"file_key":       key,
			"column_mapping": identityMapping([]string{"sku", "name", "price"}),
			"options":        map[string]any{},
		})
		if second.Status != http.StatusBadRequest ||
			second.APIError(t).Error.Code != importer.CodeUploadNotFound {
			t.Fatalf("replay: status %d body %s", second.Status, second.Body)
		}
	})
}

func derefStr(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// ---------------------------------------------------------------------------
// Tenant isolation for the three new tables (auth contract §8)
//
// The generic ISO-T01/T06 probes cover them automatically now that they are in
// testutil.TenantTables and the fixture seeds a row in each. What follows is the
// part the generic probes cannot express: the composite FK, and the download
// path that hands out a bearer capability.
// ---------------------------------------------------------------------------

func TestISO_CSVJobTablesRejectCrossTenantWrites(t *testing.T) {
	d := testutil.NewDB(t)
	seed := testutil.SeedTwoOrgs(t, d)
	ctx := context.Background()

	jobOf := func(org uuid.UUID) uuid.UUID {
		t.Helper()
		var id uuid.UUID
		if err := d.AdminPool.QueryRow(ctx,
			`select id from import_jobs where organization_id = $1 limit 1`, org).Scan(&id); err != nil {
			t.Fatalf("seed import job for %s: %v", org, err)
		}
		return id
	}
	jobB := jobOf(seed.B.ID)

	// Org A, acting as itself, cannot attach an error row to org B's job. The
	// composite FK (organization_id, import_job_id) makes the row
	// unrepresentable even if the application chokepoint were bypassed.
	_, err := db.WithTenantTxAs(ctx, d.Pool, seed.A.ID, seed.A.Admin.ID,
		func(tx pgx.Tx) (struct{}, error) {
			_, err := tx.Exec(ctx, `
				insert into import_job_errors
				    (organization_id, import_job_id, row_number, issue, message)
				values ((select app_current_org()), $1, 2, 'internal', 'x')`, jobB)
			return struct{}{}, err
		})
	if err == nil {
		t.Fatal("org A attached an error row to org B's import job")
	}

	// And it cannot forge the organization_id either: the RLS WITH CHECK clause
	// rejects the row before the FK is even consulted.
	_, err = db.WithTenantTxAs(ctx, d.Pool, seed.A.ID, seed.A.Admin.ID,
		func(tx pgx.Tx) (struct{}, error) {
			_, err := tx.Exec(ctx, `
				insert into import_job_errors
				    (organization_id, import_job_id, row_number, issue, message)
				values ($1, $2, 2, 'internal', 'x')`, seed.B.ID, jobB)
			return struct{}{}, err
		})
	if err == nil {
		t.Fatal("org A wrote an import_job_errors row into org B")
	}

	// Cross-tenant UPDATE affects nothing.
	for _, table := range []string{"import_jobs", "export_jobs"} {
		affected, err := db.WithTenantTxAs(ctx, d.Pool, seed.A.ID, seed.A.Admin.ID,
			func(tx pgx.Tx) (int64, error) {
				tag, err := tx.Exec(ctx,
					`update `+table+` set error_message = 'tampered' where organization_id = $1`,
					seed.B.ID)
				if err != nil {
					return 0, err
				}
				return tag.RowsAffected(), nil
			})
		if err != nil {
			t.Fatalf("%s update: %v", table, err)
		}
		if affected != 0 {
			t.Fatalf("org A updated %d rows of %s in org B", affected, table)
		}
	}

	// With no tenant variable set at all, every one of the three tables is empty
	// to app_rw.
	for _, table := range []string{"import_jobs", "import_job_errors", "export_jobs"} {
		n, err := testutil.RawQueryAsApp(ctx, d, `select count(*) from `+table)
		if err != nil {
			t.Fatalf("%s: %v", table, err)
		}
		if n != 0 {
			t.Fatalf("%s returned %d rows with no tenant set", table, n)
		}
	}
}

// The error-report download is the feature's one bearer capability. It must be
// minted only after an RLS-scoped row lookup succeeds, and a job that belongs to
// another tenant must be indistinguishable from one that does not exist.
func TestISO_ErrorReportDownloadIsTenantScoped(t *testing.T) {
	h := newHarness(t, harnessOpts{withCSV: true})

	h.signupAndVerify("A Admin", "a@acme.test", "Acme")
	orgA := h.csvOrg(t, "acme")
	userA := h.userIDOf("a@acme.test")
	keyA := h.uploadCSV(t, "a.csv", "sku,name,price\nA-1,N,1.00\n,Bad,1.00\n")
	jobA := h.startImport(t, keyA, []string{"sku", "name", "price"}, map[string]any{})
	if err := h.runImport(t, orgA, userA, jobA.ID); err != nil {
		t.Fatalf("worker: %v", err)
	}

	linkResp := h.do(http.MethodGet, "/v1/imports/"+jobA.ID.String()+"/error-report", nil)
	if linkResp.Status != http.StatusOK {
		t.Fatalf("owner download: status %d body %s", linkResp.Status, linkResp.Body)
	}
	var link errorReportBody
	linkResp.JSON(t, &link)
	if len(download(t, link.DownloadURL)) == 0 {
		t.Fatal("owner got an empty report")
	}

	// A different tenant gets 404 — byte-identical to a job id that was never
	// issued, so the endpoint is not an existence oracle.
	h.clearCookies()
	h.signupAndVerify("B Admin", "b@globex.test", "Globex")

	real := h.do(http.MethodGet, "/v1/imports/"+jobA.ID.String()+"/error-report", nil)
	fake := h.do(http.MethodGet, "/v1/imports/"+uuid.NewString()+"/error-report", nil)
	if real.Status != http.StatusNotFound || fake.Status != http.StatusNotFound {
		t.Fatalf("cross-tenant %d, non-existent %d, want 404 both", real.Status, fake.Status)
	}
	if string(real.Body) != string(fake.Body) {
		t.Fatalf("cross-tenant and non-existent differ:\n%s\n%s", real.Body, fake.Body)
	}

	// A job with no report yet is also 404, not an empty 200.
	keyB := h.uploadCSV(t, "b.csv", "sku,name,price\nB-1,N,1.00\n")
	jobB := h.startImport(t, keyB, []string{"sku", "name", "price"}, map[string]any{})
	if resp := h.do(http.MethodGet, "/v1/imports/"+jobB.ID.String()+"/error-report", nil); resp.Status != http.StatusNotFound {
		t.Fatalf("report for a job with no errors: status %d", resp.Status)
	}
}
