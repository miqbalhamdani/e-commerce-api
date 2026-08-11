package media

import (
	"bytes"
	"encoding/json"
	"image"
	"testing"

	"github.com/google/uuid"
	"github.com/hibiken/asynq"

	"github.com/escape/e-commerce-api/auth"
)

func TestRenderVariants(t *testing.T) {
	tests := []struct {
		name     string
		body     []byte
		wantExt  string
		wantMIME string
		thumbW   int
		thumbH   int
	}{
		// Opaque source: JPEG q82, because there is nothing to preserve.
		{"opaque jpeg", jpegBytes(t, 1000, 500), "jpg", "image/jpeg", 200, 100},
		{"opaque png", pngBytes(t, 400, 400, false), "jpg", "image/jpeg", 200, 200},
		// Alpha survives: PNG output, since we do not encode WebP.
		{"png with alpha", pngBytes(t, 600, 300, true), "png", "image/png", 200, 100},
		// Never upscaled.
		{"already smaller than the thumb", pngBytes(t, 80, 40, false), "jpg", "image/jpeg", 80, 40},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			v, err := RenderVariants(tt.body)
			if err != nil {
				t.Fatalf("RenderVariants: %v", err)
			}
			if v.Ext != tt.wantExt || v.MIME != tt.wantMIME {
				t.Fatalf("ext/mime = %s/%s, want %s/%s", v.Ext, v.MIME, tt.wantExt, tt.wantMIME)
			}
			cfg, _, err := image.DecodeConfig(bytes.NewReader(v.Thumb))
			if err != nil {
				t.Fatalf("decode thumb: %v", err)
			}
			if cfg.Width != tt.thumbW || cfg.Height != tt.thumbH {
				t.Fatalf("thumb = %dx%d, want %dx%d", cfg.Width, cfg.Height, tt.thumbW, tt.thumbH)
			}
			dcfg, _, err := image.DecodeConfig(bytes.NewReader(v.Display))
			if err != nil {
				t.Fatalf("decode display: %v", err)
			}
			if dcfg.Width > DisplaySize || dcfg.Height > DisplaySize {
				t.Fatalf("display = %dx%d, exceeds %d", dcfg.Width, dcfg.Height, DisplaySize)
			}
			// Both variants are re-encoded from a decoded bitmap, which is what
			// drops EXIF (including GPS) from anything we serve.
			if len(v.Thumb) == 0 || len(v.Display) == 0 {
				t.Fatal("empty variant")
			}
		})
	}
}

func TestRenderVariantsRejectsUndecodable(t *testing.T) {
	tests := []struct {
		name string
		body []byte
	}{
		{"html", []byte("<html><script>alert(1)</script></html>")},
		{"truncated jpeg", jpegBytes(t, 100, 100)[:20]},
		{"empty", nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := RenderVariants(tt.body); err == nil {
				t.Fatal("want an error")
			}
		})
	}
}

func TestTaskOptions(t *testing.T) {
	imageID := uuid.New()
	orgID := uuid.New()

	task, err := NewThumbnailTask(ThumbnailPayload{
		TenantRef: auth.TenantRef{OrganizationID: orgID, UserID: uuid.New()},
		ImageID:   imageID,
	})
	if err != nil {
		t.Fatalf("NewThumbnailTask: %v", err)
	}
	if task.Type() != TaskTypeThumbnail {
		t.Fatalf("type = %q, want %q", task.Type(), TaskTypeThumbnail)
	}

	// Every payload carries its tenant: the worker has no HTTP request and
	// therefore no tenant middleware.
	var p ThumbnailPayload
	if err := json.Unmarshal(task.Payload(), &p); err != nil {
		t.Fatalf("payload: %v", err)
	}
	if p.OrganizationID != orgID || p.ImageID != imageID {
		t.Fatalf("payload = %+v", p)
	}

	// Payloads carry IDs only — never bytes, never presigned URLs, never
	// secrets. Redis is not a secure store and payloads show up in asynqmon.
	raw := string(task.Payload())
	for _, forbidden := range []string{"x-amz-signature", "policy", "http"} {
		if bytes.Contains([]byte(raw), []byte(forbidden)) {
			t.Fatalf("payload leaks %q: %s", forbidden, raw)
		}
	}

	purge, err := NewPurgeTask([]int64{1, 2, 3})
	if err != nil {
		t.Fatalf("NewPurgeTask: %v", err)
	}
	if purge.Type() != TaskTypePurge {
		t.Fatalf("type = %q", purge.Type())
	}
	var pp PurgePayload
	if err := json.Unmarshal(purge.Payload(), &pp); err != nil {
		t.Fatalf("payload: %v", err)
	}
	if len(pp.DeletionIDs) != 3 {
		t.Fatalf("deletion ids = %v", pp.DeletionIDs)
	}
}

func TestNewPurgeTaskCapsTheBatch(t *testing.T) {
	ids := make([]int64, MaxPurgeBatch+50)
	for i := range ids {
		ids[i] = int64(i)
	}
	task, err := NewPurgeTask(ids)
	if err != nil {
		t.Fatalf("NewPurgeTask: %v", err)
	}
	var p PurgePayload
	if err := json.Unmarshal(task.Payload(), &p); err != nil {
		t.Fatalf("payload: %v", err)
	}
	if len(p.DeletionIDs) != MaxPurgeBatch {
		t.Fatalf("batch = %d, want %d", len(p.DeletionIDs), MaxPurgeBatch)
	}
}

// A malformed payload must never be retried: retrying a permanently bad input
// just burns the queue.
func TestHandleThumbnailSkipsRetryOnBadPayload(t *testing.T) {
	w := &Worker{deps: Deps{}, sem: make(chan struct{}, 1)}

	tests := []struct {
		name    string
		payload []byte
	}{
		{"not json", []byte("{")},
		{"missing ids", []byte(`{}`)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := w.HandleThumbnail(t.Context(), asynq.NewTask(TaskTypeThumbnail, tt.payload))
			if err == nil {
				t.Fatal("want an error")
			}
			if !bytes.Contains([]byte(err.Error()), []byte(asynq.SkipRetry.Error())) {
				t.Fatalf("error %v does not wrap SkipRetry", err)
			}
		})
	}
}
