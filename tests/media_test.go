package tests

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"mime/multipart"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/escape/e-commerce-api/auth"
	"github.com/escape/e-commerce-api/media"
	"github.com/escape/e-commerce-api/web"
)

// tenantRef is what a producer copies out of the request identity so the worker
// can rebuild the same tenant context from the task payload.
func tenantRef(orgID, userID uuid.UUID) auth.TenantRef {
	return auth.TenantRef{OrganizationID: orgID, UserID: userID, Role: web.RoleAdmin}
}

// media_test.go drives the real upload sequence end to end against a real
// object store (MinIO in a container): presign, a direct browser-style
// multipart POST that never transits the API, register with the server-side
// content sniff, the async thumbnail, reorder and delete.
//
// The sniffing path in particular has to run against something that actually
// stores and returns bytes — that is the whole point of MED-T02 — so there is
// no fake storage anywhere in this file.

type presignResponse struct {
	UploadURL  string            `json:"upload_url"`
	Fields     map[string]string `json:"fields"`
	StorageKey string            `json:"storage_key"`
	ExpiresAt  time.Time         `json:"expires_at"`
	MaxBytes   int64             `json:"max_bytes"`
}

type imageBody struct {
	ID        uuid.UUID  `json:"id"`
	ProductID *uuid.UUID `json:"product_id"`
	URL       string     `json:"url"`
	ThumbURL  *string    `json:"thumb_url"`
	AltText   *string    `json:"alt_text"`
	SortOrder int        `json:"sort_order"`
	CreatedAt time.Time  `json:"created_at"`
}

// ---------------------------------------------------------------------------
// Fixtures
// ---------------------------------------------------------------------------

func fixtureJPEG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, color.RGBA{R: uint8(x), G: uint8(y), B: 0x30, A: 0xFF})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, nil); err != nil {
		t.Fatalf("encode jpeg: %v", err)
	}
	return buf.Bytes()
}

func fixturePNG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, color.NRGBA{R: uint8(y), G: 0x10, B: uint8(x), A: 0x90})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	return buf.Bytes()
}

// fixturePNGBomb is 33 bytes that declare 60000x60000 — about 14 GB decoded.
func fixturePNGBomb() []byte {
	ihdr := []byte{'I', 'H', 'D', 'R',
		0x00, 0x00, 0xEA, 0x60, 0x00, 0x00, 0xEA, 0x60, 0x08, 0x02, 0x00, 0x00, 0x00}
	b := []byte{0x89, 'P', 'N', 'G', 0x0D, 0x0A, 0x1A, 0x0A}
	b = binary.BigEndian.AppendUint32(b, uint32(len(ihdr)-4))
	b = append(b, ihdr...)
	return binary.BigEndian.AppendUint32(b, crc32.ChecksumIEEE(ihdr))
}

// ---------------------------------------------------------------------------
// Upload helpers — these mirror exactly what the browser must do.
// ---------------------------------------------------------------------------

func (h *harness) presign(t *testing.T, filename, contentType string, size int) response {
	t.Helper()
	return h.do(http.MethodPost, "/v1/media/uploads", map[string]any{
		"filename": filename, "content_type": contentType, "size_bytes": size,
	})
}

// uploadToStorage posts the multipart body straight to object storage: all the
// presign fields first, the file part LAST (anything after the file part is
// ignored), no cookies and no Authorization header.
func (h *harness) uploadToStorage(t *testing.T, p presignResponse, body []byte, contentType string) int {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	for k, v := range p.Fields {
		if err := mw.WriteField(k, v); err != nil {
			t.Fatalf("write field %s: %v", k, err)
		}
	}
	part, err := mw.CreateFormFile("file", "upload.bin")
	if err != nil {
		t.Fatalf("create file part: %v", err)
	}
	if _, err := part.Write(body); err != nil {
		t.Fatalf("write file part: %v", err)
	}
	if err := mw.Close(); err != nil {
		t.Fatalf("close writer: %v", err)
	}

	req, err := http.NewRequest(http.MethodPost, p.UploadURL, &buf)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())

	resp, err := (&http.Client{Timeout: 60 * time.Second}).Do(req)
	if err != nil {
		t.Fatalf("upload: %v", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 400 {
		t.Logf("storage rejected the upload: %d %s", resp.StatusCode, raw)
	}
	return resp.StatusCode
}

// upload runs presign + the direct POST and returns the storage key.
func (h *harness) upload(t *testing.T, contentType string, body []byte) string {
	t.Helper()
	resp := h.presign(t, "photo.bin", contentType, len(body))
	if resp.Status != http.StatusCreated {
		t.Fatalf("presign: status %d body %s", resp.Status, resp.Body)
	}
	var p presignResponse
	resp.JSON(t, &p)
	if code := h.uploadToStorage(t, p, body, contentType); code >= 400 {
		t.Fatalf("storage rejected a legitimate upload: %d", code)
	}
	return p.StorageKey
}

func (h *harness) registerImage(t *testing.T, key string, productID *uuid.UUID) response {
	t.Helper()
	body := map[string]any{"storage_key": key}
	if productID != nil {
		body["product_id"] = productID.String()
	}
	return h.do(http.MethodPost, "/v1/media/images", body)
}

// runThumbnail executes the media:thumbnail task inline. The API enqueues it;
// asserting on the enqueue and then running the handler keeps the test
// deterministic without a live worker process.
func (h *harness) runThumbnail(t *testing.T, orgID, userID, imageID uuid.UUID) {
	t.Helper()
	task, err := media.NewThumbnailTask(media.ThumbnailPayload{
		TenantRef: tenantRef(orgID, userID),
		ImageID:   imageID,
	})
	if err != nil {
		t.Fatalf("build task: %v", err)
	}
	if err := h.mediaWorker.HandleThumbnail(context.Background(), task); err != nil {
		t.Fatalf("thumbnail task: %v", err)
	}
}

func (h *harness) objectsUnder(t *testing.T, prefix string) []string {
	t.Helper()
	keys, err := h.storage.List(context.Background(), prefix)
	if err != nil {
		t.Fatalf("list %s: %v", prefix, err)
	}
	return keys
}

func (h *harness) storageKeyOf(t *testing.T, imageID uuid.UUID) string {
	t.Helper()
	var key string
	if err := h.db.AdminPool.QueryRow(context.Background(),
		`select storage_key from product_images where id = $1`, imageID).Scan(&key); err != nil {
		t.Fatalf("storage key: %v", err)
	}
	return key
}

// ---------------------------------------------------------------------------
// MED-T01 — presign, upload, register, async thumbnail
// ---------------------------------------------------------------------------

func TestMED_T01_UploadRegisterAndThumbnail(t *testing.T) {
	h := newHarness(t, harnessOpts{withMedia: true})
	h.signupAndVerify("Ada", "ada@med1.test", "Med One")
	orgID := h.orgIDOf("med-one")
	userID := h.userIDOf("ada@med1.test")

	product := h.createProduct(t, map[string]any{"name": "Tee", "sku": "MED-T01"})

	body := fixtureJPEG(t, 1200, 600)
	key := h.upload(t, "image/jpeg", body)

	// The pending object exists and is NOT under the CDN-served img/ prefix.
	if got := h.objectsUnder(t, "orgs/"+orgID.String()+"/pending/"); len(got) != 1 {
		t.Fatalf("pending objects = %v, want exactly one", got)
	}

	resp := h.registerImage(t, key, &product.ID)
	if resp.Status != http.StatusCreated {
		t.Fatalf("register: status %d body %s", resp.Status, resp.Body)
	}
	var img imageBody
	resp.JSON(t, &img)

	t.Run("the response carries the transient state the client must handle", func(t *testing.T) {
		if img.ThumbURL != nil {
			t.Fatalf("thumb_url = %v immediately after register, want null", *img.ThumbURL)
		}
		if img.URL == "" {
			t.Fatal("url is empty; the client has nothing to render while the thumb is pending")
		}
		if img.SortOrder != 0 {
			t.Fatalf("sort_order = %d, want 0", img.SortOrder)
		}
	})

	t.Run("the pending object was promoted and the pending copy dropped", func(t *testing.T) {
		if got := h.objectsUnder(t, "orgs/"+orgID.String()+"/pending/"); len(got) != 0 {
			t.Fatalf("pending objects survived: %v", got)
		}
		promoted := h.storageKeyOf(t, img.ID)
		if !strings.HasSuffix(promoted, "/orig.jpg") {
			t.Fatalf("promoted key = %q, want a .../orig.jpg", promoted)
		}
		if !strings.Contains(promoted, "/img/") {
			t.Fatalf("promoted key %q is not under the CDN-served prefix", promoted)
		}
	})

	t.Run("a thumbnail task was enqueued", func(t *testing.T) {
		tasks, err := h.inspector.ListPendingTasks("default")
		if err != nil {
			t.Fatalf("inspect: %v", err)
		}
		found := false
		for _, task := range tasks {
			if task.Type == media.TaskTypeThumbnail {
				found = true
			}
		}
		if !found {
			t.Fatalf("no %s task pending; the thumbnail would never be generated", media.TaskTypeThumbnail)
		}
	})

	h.runThumbnail(t, orgID, userID, img.ID)

	t.Run("the product now carries a thumb_url and both variants exist", func(t *testing.T) {
		var out struct {
			Images []imageBody `json:"images"`
		}
		got := h.do(http.MethodGet, "/v1/products/"+product.ID.String(), nil)
		if got.Status != http.StatusOK {
			t.Fatalf("get product: status %d body %s", got.Status, got.Body)
		}
		got.JSON(t, &out)
		if len(out.Images) != 1 {
			t.Fatalf("images = %d, want 1", len(out.Images))
		}
		if out.Images[0].ThumbURL == nil {
			t.Fatal("thumb_url is still null after the task ran")
		}

		dir := media.DirOf(h.storageKeyOf(t, img.ID))
		keys := h.objectsUnder(t, dir)
		if len(keys) != 3 {
			t.Fatalf("objects under %s = %v, want orig + 200 + 800", dir, keys)
		}
	})

	t.Run("the task is idempotent", func(t *testing.T) {
		h.runThumbnail(t, orgID, userID, img.ID)
		dir := media.DirOf(h.storageKeyOf(t, img.ID))
		if keys := h.objectsUnder(t, dir); len(keys) != 3 {
			t.Fatalf("a rerun produced %v", keys)
		}
	})
}

// ---------------------------------------------------------------------------
// MED-T02 — size and content-type rejection, including the fake extension
// ---------------------------------------------------------------------------

func TestMED_T02_RejectsOversizeAndNonImages(t *testing.T) {
	h := newHarness(t, harnessOpts{withMedia: true})
	h.signupAndVerify("Bob", "bob@med2.test", "Med Two")
	orgID := h.orgIDOf("med-two")

	t.Run("presign refuses a declared size over 5MB", func(t *testing.T) {
		resp := h.presign(t, "huge.jpg", "image/jpeg", int(media.MaxImageBytes)+1)
		if resp.Status != http.StatusBadRequest {
			t.Fatalf("status %d body %s, want 400", resp.Status, resp.Body)
		}
		if code := resp.APIError(t).Error.Code; string(code) != "FILE_TOO_LARGE" {
			t.Fatalf("code = %s, want FILE_TOO_LARGE", code)
		}
	})

	t.Run("presign refuses a non-image content type", func(t *testing.T) {
		for _, ct := range []string{"text/html", "image/svg+xml", "application/pdf", "image/gif"} {
			resp := h.presign(t, "x.jpg", ct, 1000)
			if resp.Status != http.StatusBadRequest {
				t.Fatalf("%s: status %d body %s, want 400", ct, resp.Status, resp.Body)
			}
			if code := resp.APIError(t).Error.Code; string(code) != "UNSUPPORTED_MEDIA_TYPE" {
				t.Fatalf("%s: code = %s", ct, code)
			}
		}
	})

	// The policy's content-length-range is the real control: object storage
	// rejects the body at the edge, so a 5 GB upload never lands and never costs
	// us anything. The client-declared size_bytes is only a UX nicety.
	t.Run("the storage policy itself rejects an oversize body", func(t *testing.T) {
		resp := h.presign(t, "photo.jpg", "image/jpeg", 1000)
		if resp.Status != http.StatusCreated {
			t.Fatalf("presign: %d %s", resp.Status, resp.Body)
		}
		var p presignResponse
		resp.JSON(t, &p)

		oversize := make([]byte, media.MaxImageBytes+1024)
		copy(oversize, []byte{0xFF, 0xD8, 0xFF})
		if code := h.uploadToStorage(t, p, oversize, "image/jpeg"); code < 400 {
			t.Fatalf("storage accepted %d bytes with a 5MB policy (status %d)", len(oversize), code)
		}
	})

	// The headline case: an HTML page named tee-front.jpg, uploaded under a
	// declared Content-Type of image/jpeg. Everything the client says matches;
	// only the bytes disagree.
	t.Run("a fake extension is caught by the content sniff", func(t *testing.T) {
		evil := []byte("<!DOCTYPE html><html><body><script>alert(document.cookie)</script></body></html>")
		key := h.upload(t, "image/jpeg", evil)

		resp := h.registerImage(t, key, nil)
		if resp.Status != http.StatusBadRequest {
			t.Fatalf("status %d body %s, want 400", resp.Status, resp.Body)
		}
		if code := resp.APIError(t).Error.Code; string(code) != "UNSUPPORTED_MEDIA_TYPE" {
			t.Fatalf("code = %s, want UNSUPPORTED_MEDIA_TYPE", code)
		}

		// No row, and the unverified bytes are gone from the bucket rather than
		// sitting in a prefix waiting to be mistaken for content.
		var rows int
		if err := h.db.AdminPool.QueryRow(context.Background(),
			`select count(*) from product_images where storage_key like $1`,
			"orgs/"+orgID.String()+"%").Scan(&rows); err != nil {
			t.Fatalf("count: %v", err)
		}
		if rows != 0 {
			t.Fatalf("%d rows created for a rejected upload", rows)
		}
		if got := h.objectsUnder(t, key); len(got) != 0 {
			t.Fatalf("the rejected object survived: %v", got)
		}
	})

	t.Run("an SVG is never accepted", func(t *testing.T) {
		svg := []byte(`<?xml version="1.0"?><svg xmlns="http://www.w3.org/2000/svg" onload="alert(1)"><script>x</script></svg>`)
		key := h.upload(t, "image/png", svg)
		resp := h.registerImage(t, key, nil)
		if resp.Status != http.StatusBadRequest {
			t.Fatalf("status %d body %s", resp.Status, resp.Body)
		}
	})

	// Real image bytes, but not the type declared at presign. One of the two
	// statements is a lie; reject either way.
	t.Run("a type mismatch between presign and the bytes is rejected", func(t *testing.T) {
		key := h.upload(t, "image/png", fixtureJPEG(t, 40, 40))
		resp := h.registerImage(t, key, nil)
		if resp.Status != http.StatusBadRequest {
			t.Fatalf("status %d body %s", resp.Status, resp.Body)
		}
		if code := resp.APIError(t).Error.Code; string(code) != "UNSUPPORTED_MEDIA_TYPE" {
			t.Fatalf("code = %s", code)
		}
	})

	t.Run("a decompression bomb is rejected before anything decodes", func(t *testing.T) {
		key := h.upload(t, "image/png", fixturePNGBomb())
		resp := h.registerImage(t, key, nil)
		if resp.Status != http.StatusBadRequest {
			t.Fatalf("status %d body %s", resp.Status, resp.Body)
		}
		if code := resp.APIError(t).Error.Code; string(code) != "IMAGE_TOO_LARGE" {
			t.Fatalf("code = %s, want IMAGE_TOO_LARGE", code)
		}
	})

	t.Run("a real PNG with alpha is accepted", func(t *testing.T) {
		key := h.upload(t, "image/png", fixturePNG(t, 300, 200))
		resp := h.registerImage(t, key, nil)
		if resp.Status != http.StatusCreated {
			t.Fatalf("status %d body %s", resp.Status, resp.Body)
		}
	})
}

// ---------------------------------------------------------------------------
// Registering a key you were not given
// ---------------------------------------------------------------------------

func TestRegisterRejectsKeysItDidNotIssue(t *testing.T) {
	h := newHarness(t, harnessOpts{withMedia: true})
	h.signupAndVerify("Cara", "cara@med5.test", "Med Five")
	orgID := h.orgIDOf("med-five")

	key := h.upload(t, "image/jpeg", fixtureJPEG(t, 50, 50))

	tests := []struct {
		name string
		key  string
	}{
		{"never issued", media.PendingKey(orgID, "AAAAAAAAAAAAAAAAAAAAAA")},
		{"another org's prefix", media.PendingKey(uuid.New(), "AAAAAAAAAAAAAAAAAAAAAA")},
		{"a promoted key", media.ImageKey(orgID, "AAAAAAAAAAAAAAAAAAAAAA", "jpg")},
		{"a traversal out of the prefix", media.PendingPrefix(orgID) + "../img/x/orig.jpg"},
		{"empty-ish", media.PendingPrefix(orgID)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp := h.registerImage(t, tt.key, nil)
			if resp.Status != http.StatusBadRequest {
				t.Fatalf("status %d body %s, want 400", resp.Status, resp.Body)
			}
			if code := resp.APIError(t).Error.Code; string(code) != "UPLOAD_NOT_FOUND" {
				t.Fatalf("code = %s, want UPLOAD_NOT_FOUND", code)
			}
		})
	}

	// The intent is single-use: the same upload cannot be fanned out onto ten
	// different products.
	t.Run("a key can be registered exactly once", func(t *testing.T) {
		if resp := h.registerImage(t, key, nil); resp.Status != http.StatusCreated {
			t.Fatalf("first register: %d %s", resp.Status, resp.Body)
		}
		resp := h.registerImage(t, key, nil)
		if resp.Status != http.StatusBadRequest {
			t.Fatalf("replay: status %d body %s, want 400", resp.Status, resp.Body)
		}
		if code := resp.APIError(t).Error.Code; string(code) != "UPLOAD_NOT_FOUND" {
			t.Fatalf("code = %s", code)
		}
	})
}

// ---------------------------------------------------------------------------
// MED-T03 — the eleventh image
// ---------------------------------------------------------------------------

func TestMED_T03_EleventhImageIsA409(t *testing.T) {
	h := newHarness(t, harnessOpts{withMedia: true})
	h.signupAndVerify("Dan", "dan@med3.test", "Med Three")
	product := h.createProduct(t, map[string]any{"name": "Tee", "sku": "MED-T03"})

	body := fixtureJPEG(t, 60, 60)
	for i := 0; i < media.MaxImagesPerProduct; i++ {
		key := h.upload(t, "image/jpeg", body)
		resp := h.registerImage(t, key, &product.ID)
		if resp.Status != http.StatusCreated {
			t.Fatalf("register %d: status %d body %s", i, resp.Status, resp.Body)
		}
		var img imageBody
		resp.JSON(t, &img)
		if img.SortOrder != i {
			t.Fatalf("image %d landed in slot %d", i, img.SortOrder)
		}
	}

	key := h.upload(t, "image/jpeg", body)
	resp := h.registerImage(t, key, &product.ID)
	if resp.Status != http.StatusConflict {
		t.Fatalf("status %d body %s, want 409", resp.Status, resp.Body)
	}
	envelope := resp.APIError(t)
	if string(envelope.Error.Code) != "IMAGE_LIMIT_REACHED" {
		t.Fatalf("code = %s, want IMAGE_LIMIT_REACHED", envelope.Error.Code)
	}
	if !strings.Contains(string(envelope.Error.Details), `"limit":10`) {
		t.Fatalf("details = %s, want an object carrying limit: 10", envelope.Error.Details)
	}
}

// ---------------------------------------------------------------------------
// MED-T04 — reorder persists; delete removes the objects
// ---------------------------------------------------------------------------

func TestMED_T04_ReorderAndDelete(t *testing.T) {
	h := newHarness(t, harnessOpts{withMedia: true})
	h.signupAndVerify("Eve", "eve@med4.test", "Med Four")
	orgID := h.orgIDOf("med-four")
	userID := h.userIDOf("eve@med4.test")

	product := h.createProduct(t, map[string]any{"name": "Tee", "sku": "MED-T04"})

	var ids []uuid.UUID
	var dirs []string
	for i := 0; i < 3; i++ {
		key := h.upload(t, "image/jpeg", fixtureJPEG(t, 200+i, 100))
		resp := h.registerImage(t, key, &product.ID)
		if resp.Status != http.StatusCreated {
			t.Fatalf("register %d: %d %s", i, resp.Status, resp.Body)
		}
		var img imageBody
		resp.JSON(t, &img)
		ids = append(ids, img.ID)
		h.runThumbnail(t, orgID, userID, img.ID)
		dirs = append(dirs, media.DirOf(h.storageKeyOf(t, img.ID)))
	}

	t.Run("a permutation persists across a refetch", func(t *testing.T) {
		want := []string{ids[2].String(), ids[0].String(), ids[1].String()}
		resp := h.do(http.MethodPut,
			"/v1/products/"+product.ID.String()+"/images/reorder",
			map[string]any{"image_ids": want})
		if resp.Status != http.StatusOK {
			t.Fatalf("reorder: status %d body %s", resp.Status, resp.Body)
		}
		var out struct {
			Images []imageBody `json:"images"`
		}
		resp.JSON(t, &out)
		for i, img := range out.Images {
			if img.ID.String() != want[i] || img.SortOrder != i {
				t.Fatalf("position %d = %s slot %d", i, img.ID, img.SortOrder)
			}
		}

		var product2 struct {
			Images []imageBody `json:"images"`
		}
		again := h.do(http.MethodGet, "/v1/products/"+product.ID.String(), nil)
		again.JSON(t, &product2)
		for i, img := range product2.Images {
			if img.ID.String() != want[i] {
				t.Fatalf("after refetch position %d = %s, want %s", i, img.ID, want[i])
			}
		}
	})

	t.Run("an incomplete list is 422", func(t *testing.T) {
		resp := h.do(http.MethodPut,
			"/v1/products/"+product.ID.String()+"/images/reorder",
			map[string]any{"image_ids": []string{ids[0].String()}})
		if resp.Status != http.StatusUnprocessableEntity {
			t.Fatalf("status %d body %s, want 422", resp.Status, resp.Body)
		}
		if code := resp.APIError(t).Error.Code; string(code) != "INVALID_IMAGE_SET" {
			t.Fatalf("code = %s", code)
		}
	})

	t.Run("delete removes every object, via the durable outbox", func(t *testing.T) {
		if got := h.objectsUnder(t, dirs[0]); len(got) != 3 {
			t.Fatalf("objects before delete = %v, want three", got)
		}

		resp := h.do(http.MethodDelete, "/v1/media/images/"+ids[0].String(), nil)
		if resp.Status != http.StatusNoContent {
			t.Fatalf("delete: status %d body %s", resp.Status, resp.Body)
		}

		// The row and the intent-to-delete committed together, so the storage
		// delete cannot be lost even if the enqueue or the process dies here.
		var pending int
		if err := h.db.AdminPool.QueryRow(context.Background(),
			`select count(*) from media_deletions`).Scan(&pending); err != nil {
			t.Fatalf("count outbox: %v", err)
		}
		if pending == 0 {
			t.Fatal("nothing in the outbox; a failed purge would orphan the objects silently")
		}

		// Drain the purge queue the way the worker would.
		h.drainPurge(t)

		if got := h.objectsUnder(t, dirs[0]); len(got) != 0 {
			t.Fatalf("objects survived the purge: %v", got)
		}
		// The other two images are untouched.
		if got := h.objectsUnder(t, dirs[1]); len(got) != 3 {
			t.Fatalf("an unrelated image lost objects: %v", got)
		}

		if err := h.db.AdminPool.QueryRow(context.Background(),
			`select count(*) from media_deletions`).Scan(&pending); err != nil {
			t.Fatalf("count outbox: %v", err)
		}
		if pending != 0 {
			t.Fatalf("%d outbox rows survived a successful purge", pending)
		}

		// Remaining slots are compacted so sort_order stays dense from 0.
		var out struct {
			Images []imageBody `json:"images"`
		}
		h.do(http.MethodGet, "/v1/products/"+product.ID.String(), nil).JSON(t, &out)
		if len(out.Images) != 2 {
			t.Fatalf("images = %d, want 2", len(out.Images))
		}
		for i, img := range out.Images {
			if img.SortOrder != i {
				t.Fatalf("slot %d is %d after compaction", i, img.SortOrder)
			}
		}
	})

	t.Run("deleting the product cascades into the outbox", func(t *testing.T) {
		if resp := h.do(http.MethodDelete, "/v1/products/"+product.ID.String(), nil); resp.Status != http.StatusNoContent {
			t.Fatalf("delete product: %d %s", resp.Status, resp.Body)
		}
		var pending int
		if err := h.db.AdminPool.QueryRow(context.Background(),
			`select count(*) from media_deletions`).Scan(&pending); err != nil {
			t.Fatalf("count: %v", err)
		}
		if pending != 2 {
			t.Fatalf("outbox = %d rows, want 2; the cascade would otherwise orphan them", pending)
		}
		h.drainPurge(t)
		for _, dir := range dirs[1:] {
			if got := h.objectsUnder(t, dir); len(got) != 0 {
				t.Fatalf("objects survived the product delete: %v", got)
			}
		}
	})
}

// drainPurge runs the sweeper's work synchronously: pick up everything in the
// outbox and execute the purge handler over it.
func (h *harness) drainPurge(t *testing.T) {
	t.Helper()
	rows, err := h.db.AdminPool.Query(context.Background(), `select id from media_deletions`)
	if err != nil {
		t.Fatalf("read outbox: %v", err)
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			t.Fatalf("scan: %v", err)
		}
		ids = append(ids, id)
	}
	rows.Close()
	if len(ids) == 0 {
		return
	}
	task, err := media.NewPurgeTask(ids)
	if err != nil {
		t.Fatalf("build purge: %v", err)
	}
	if err := h.mediaWorker.HandlePurge(context.Background(), task); err != nil {
		t.Fatalf("purge: %v", err)
	}
}

// ---------------------------------------------------------------------------
// AuthZ and tenancy
// ---------------------------------------------------------------------------

func TestMediaRoutesAreManagerPlus(t *testing.T) {
	h := newHarness(t, harnessOpts{withMedia: true})
	h.signupAndVerify("Frank", "frank@med6.test", "Med Six")
	product := h.createProduct(t, map[string]any{"name": "Tee", "sku": "MED-RBAC"})
	orgID := h.orgIDOf("med-six")

	// Demote to viewer: the role is resolved per request from memberships, so
	// this takes effect immediately.
	h.exec(`update memberships set role = 'viewer' where organization_id = $1`, orgID)

	tests := []struct {
		name, method, path string
		body               any
	}{
		{"presign", http.MethodPost, "/v1/media/uploads",
			map[string]any{"filename": "a.jpg", "content_type": "image/jpeg", "size_bytes": 10}},
		{"register", http.MethodPost, "/v1/media/images",
			map[string]any{"storage_key": media.PendingKey(orgID, "AAAAAAAAAAAAAAAAAAAAAA")}},
		{"delete", http.MethodDelete, "/v1/media/images/" + uuid.New().String(), nil},
		{"reorder", http.MethodPut, "/v1/products/" + product.ID.String() + "/images/reorder",
			map[string]any{"image_ids": []string{uuid.New().String()}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp := h.do(tt.method, tt.path, tt.body)
			if resp.Status != http.StatusForbidden {
				t.Fatalf("viewer got %d %s, want 403", resp.Status, resp.Body)
			}
		})
	}
}

func TestMediaCrossTenantIs404(t *testing.T) {
	h := newHarness(t, harnessOpts{withMedia: true})

	h.signupAndVerify("Gina", "gina@med7.test", "Med Seven A")
	productA := h.createProduct(t, map[string]any{"name": "Tee", "sku": "MED-X"})
	keyA := h.upload(t, "image/jpeg", fixtureJPEG(t, 40, 40))
	resp := h.registerImage(t, keyA, &productA.ID)
	if resp.Status != http.StatusCreated {
		t.Fatalf("register: %d %s", resp.Status, resp.Body)
	}
	var imgA imageBody
	resp.JSON(t, &imgA)

	// A second organization, with its own session.
	h.clearCookies()
	h.signupAndVerify("Hugo", "hugo@med7.test", "Med Seven B")

	tests := []struct {
		name, method, path string
		body               any
		want               int
	}{
		{"delete another org's image", http.MethodDelete,
			"/v1/media/images/" + imgA.ID.String(), nil, http.StatusNotFound},
		{"reorder another org's product", http.MethodPut,
			"/v1/products/" + productA.ID.String() + "/images/reorder",
			map[string]any{"image_ids": []string{imgA.ID.String()}}, http.StatusNotFound},
		{"register another org's storage key", http.MethodPost,
			"/v1/media/images", map[string]any{"storage_key": keyA}, http.StatusBadRequest},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := h.do(tt.method, tt.path, tt.body)
			if got.Status != tt.want {
				t.Fatalf("status %d body %s, want %d", got.Status, got.Body, tt.want)
			}
		})
	}

	// Org A's image is untouched.
	h.clearCookies()
	if r := h.login("gina@med7.test"); r.Status != http.StatusOK {
		t.Fatalf("re-login: %d %s", r.Status, r.Body)
	}
	var out struct {
		Images []imageBody `json:"images"`
	}
	h.do(http.MethodGet, "/v1/products/"+productA.ID.String(), nil).JSON(t, &out)
	if len(out.Images) != 1 {
		t.Fatalf("org A lost its image: %+v", out.Images)
	}
}

func TestMediaValidation(t *testing.T) {
	h := newHarness(t, harnessOpts{withMedia: true})
	h.signupAndVerify("Iris", "iris@med8.test", "Med Eight")

	tests := []struct {
		name, method, path string
		body               any
		wantStatus         int
		wantCode           string
	}{
		{"presign with no filename", http.MethodPost, "/v1/media/uploads",
			map[string]any{"content_type": "image/jpeg", "size_bytes": 10},
			http.StatusBadRequest, "VALIDATION_ERROR"},
		{"presign with a zero size", http.MethodPost, "/v1/media/uploads",
			map[string]any{"filename": "a.jpg", "content_type": "image/jpeg", "size_bytes": 0},
			http.StatusBadRequest, "VALIDATION_ERROR"},
		{"presign with an unknown field", http.MethodPost, "/v1/media/uploads",
			map[string]any{"filename": "a.jpg", "content_type": "image/jpeg", "size_bytes": 1, "nope": 1},
			http.StatusBadRequest, "VALIDATION_ERROR"},
		{"register with no storage key", http.MethodPost, "/v1/media/images",
			map[string]any{}, http.StatusBadRequest, "VALIDATION_ERROR"},
		{"delete with a malformed uuid", http.MethodDelete, "/v1/media/images/not-a-uuid",
			nil, http.StatusBadRequest, "VALIDATION_ERROR"},
		{"reorder with a malformed product uuid", http.MethodPut,
			"/v1/products/not-a-uuid/images/reorder",
			map[string]any{"image_ids": []string{uuid.New().String()}},
			http.StatusBadRequest, "VALIDATION_ERROR"},
		{"reorder with more than ten ids", http.MethodPut,
			"/v1/products/" + uuid.New().String() + "/images/reorder",
			map[string]any{"image_ids": manyUUIDs(11)},
			http.StatusBadRequest, "VALIDATION_ERROR"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp := h.do(tt.method, tt.path, tt.body)
			if resp.Status != tt.wantStatus {
				t.Fatalf("status %d body %s, want %d", resp.Status, resp.Body, tt.wantStatus)
			}
			env := resp.APIError(t)
			if string(env.Error.Code) != tt.wantCode {
				t.Fatalf("code = %s, want %s", env.Error.Code, tt.wantCode)
			}
			// details is an ARRAY of {field, issue} for VALIDATION_ERROR.
			if tt.wantCode == "VALIDATION_ERROR" && !strings.HasPrefix(string(env.Error.Details), "[") {
				t.Fatalf("details = %s, want an array of {field, issue}", env.Error.Details)
			}
		})
	}
}

func manyUUIDs(n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = uuid.NewString()
	}
	return out
}

// The categories feature left AllowedImageHosts empty for media to populate,
// since media owns the bucket and the CDN host. Populating it must narrow the
// rule, never weaken the absolute-https requirement.
func TestCategoryImageHostAllowlistIncludesTheCDN(t *testing.T) {
	h := newHarness(t, harnessOpts{withMedia: true})
	h.signupAndVerify("Jane", "jane@med9.test", "Med Nine")

	cdn := h.storage.CDNHost()
	if cdn == "" {
		t.Fatal("no CDN host configured; the allowlist would stay empty")
	}

	tests := []struct {
		name string
		url  string
		want int
	}{
		{"our CDN over https", "https://" + cdn + "/orgs/x/img/y/orig.jpg", http.StatusCreated},
		{"someone else's host", "https://evil.example.com/x.jpg", http.StatusBadRequest},
		{"our CDN over http", "http://" + cdn + "/x.jpg", http.StatusBadRequest},
		{"a relative path", "/x.jpg", http.StatusBadRequest},
	}
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp := h.do(http.MethodPost, "/v1/categories", map[string]any{
				"name": fmt.Sprintf("Cat %d", i), "image_url": tt.url,
			})
			if resp.Status != tt.want {
				t.Fatalf("status %d body %s, want %d", resp.Status, resp.Body, tt.want)
			}
		})
	}
}
