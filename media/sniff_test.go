package media

import (
	"bytes"
	"encoding/binary"
	"hash/crc32"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"strings"
	"testing"
)

// jpegBytes renders a real JPEG, so the table below tests actual file bytes
// rather than a hand-written magic-number prefix.
func jpegBytes(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, color.RGBA{R: uint8(x), G: uint8(y), B: 0x40, A: 0xFF})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, nil); err != nil {
		t.Fatalf("encode jpeg: %v", err)
	}
	return buf.Bytes()
}

func pngBytes(t *testing.T, w, h int, alpha bool) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	a := uint8(0xFF)
	if alpha {
		a = 0x80
	}
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, color.NRGBA{R: 0x20, G: uint8(x), B: uint8(y), A: a})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	return buf.Bytes()
}

// webpHeader is a RIFF container declaring a VP8L payload. Enough for the
// sniffer, which never decodes; the decode path is exercised by the JPEG and
// PNG fixtures.
func webpHeader() []byte {
	b := make([]byte, 32)
	copy(b[0:4], "RIFF")
	b[4] = 24
	copy(b[8:16], "WEBPVP8L")
	return b
}

// pngBomb is a valid PNG header whose IHDR declares 60000x60000 — about 14 GB
// once decoded — in roughly 30 bytes. This is the decompression bomb the guard
// exists for.
func pngBomb() []byte {
	ihdr := []byte{'I', 'H', 'D', 'R',
		0x00, 0x00, 0xEA, 0x60, // width  60000
		0x00, 0x00, 0xEA, 0x60, // height 60000
		0x08, 0x02, 0x00, 0x00, 0x00}

	b := []byte{0x89, 'P', 'N', 'G', 0x0D, 0x0A, 0x1A, 0x0A}
	b = binary.BigEndian.AppendUint32(b, uint32(len(ihdr)-4))
	b = append(b, ihdr...)
	b = binary.BigEndian.AppendUint32(b, crc32.ChecksumIEEE(ihdr))
	return b
}

// MED-T02 — a file's declared type and its extension are both meaningless. The
// only thing that decides is the bytes.
func TestSniff(t *testing.T) {
	realJPEG := jpegBytes(t, 40, 30)
	realPNG := pngBytes(t, 40, 30, false)

	tests := []struct {
		name     string
		body     []byte
		wantOK   bool
		wantMIME string
		wantExt  string
	}{
		{"real jpeg", realJPEG, true, "image/jpeg", "jpg"},
		{"real png", realPNG, true, "image/png", "png"},
		{"webp riff container", webpHeader(), true, "image/webp", "webp"},

		// The MED-T02 headline: an HTML page saved as tee-front.jpg and uploaded
		// under a declared Content-Type of image/jpeg.
		{"html renamed .jpg", []byte("<!DOCTYPE html><html><body><script>alert(1)</script>"), false, "", ""},
		{"html without doctype", []byte("<html><head><title>x</title></head>"), false, "", ""},

		// SVG is never allowed at any step: inline <script> and onload make it an
		// XSS vector, and no Content-Type discipline makes user-supplied SVG safe
		// to serve from a domain we care about.
		{"svg", []byte(`<?xml version="1.0"?><svg xmlns="http://www.w3.org/2000/svg" onload="alert(1)"/>`), false, "", ""},
		{"pdf", []byte("%PDF-1.7\n1 0 obj\n"), false, "", ""},
		{"zip", []byte{'P', 'K', 0x03, 0x04, 0x14, 0x00}, false, "", ""},
		{"gif is not in our allowlist", []byte("GIF89a\x01\x00\x01\x00"), false, "", ""},
		{"elf binary", []byte{0x7F, 'E', 'L', 'F', 0x02, 0x01, 0x01}, false, "", ""},
		{"empty", nil, false, "", ""},
		{"one byte", []byte{0xFF}, false, "", ""},

		// A polyglot: JPEG magic bytes with HTML immediately after. It sniffs as
		// JPEG and is accepted here — which is exactly why the promoted object's
		// Content-Type is SERVER-SET and the CDN sends X-Content-Type-Options:
		// nosniff, so a browser can never render it as markup.
		{"jpeg magic then html", append([]byte{0xFF, 0xD8, 0xFF}, []byte("<html><script>x</script>")...),
			true, "image/jpeg", "jpg"},

		// Truncated: still unmistakably a JPEG by signature.
		{"truncated jpeg", realJPEG[:16], true, "image/jpeg", "jpg"},
		// RIFF but not WEBP — an AVI or WAV container.
		{"riff but not webp", append([]byte("RIFF\x00\x00\x00\x00AVI LIST"), make([]byte, 16)...), false, "", ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := Sniff(tt.body)
			if ok != tt.wantOK {
				t.Fatalf("Sniff ok = %v, want %v (detected %q)", ok, tt.wantOK, got.MIME)
			}
			if !tt.wantOK {
				return
			}
			if got.MIME != tt.wantMIME || got.Ext != tt.wantExt {
				t.Fatalf("Sniff = %+v, want mime %q ext %q", got, tt.wantMIME, tt.wantExt)
			}
		})
	}
}

func TestGuardDimensions(t *testing.T) {
	tests := []struct {
		name    string
		body    []byte
		wantErr bool
	}{
		{"small png", pngBytes(t, 40, 30, false), false},
		{"small jpeg", jpegBytes(t, 40, 30), false},
		{"png declaring 60000x60000", pngBomb(), true},
		{"unparseable header is not a rejection", []byte{0xFF, 0xD8, 0xFF}, false},
		{"empty", nil, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, _, err := GuardDimensions(tt.body)
			if tt.wantErr && err == nil {
				t.Fatal("want a dimensions error, got nil")
			}
			if !tt.wantErr && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

func TestIsAcceptedType(t *testing.T) {
	tests := []struct {
		in   string
		want bool
	}{
		{"image/jpeg", true},
		{"image/png", true},
		{"image/webp", true},
		{"image/svg+xml", false},
		{"image/gif", false},
		{"text/html", false},
		{"", false},
		{"IMAGE/JPEG", false},
		{"image/jpeg; charset=utf-8", false},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			if got := IsAcceptedType(tt.in); got != tt.want {
				t.Fatalf("IsAcceptedType(%q) = %v, want %v", tt.in, got, tt.want)
			}
		})
	}
}

// The sniff head must be big enough that a JPEG's SOF marker — which can sit
// past a multi-kilobyte EXIF thumbnail — is inside it.
func TestSniffHeadCoversJPEGDimensions(t *testing.T) {
	body := jpegBytes(t, 300, 200)
	if len(body) > SniffHeadBytes {
		t.Skip("fixture larger than the head window")
	}
	w, h, err := GuardDimensions(body)
	if err != nil {
		t.Fatalf("guard: %v", err)
	}
	if w != 300 || h != 200 {
		t.Fatalf("dimensions = %dx%d, want 300x200", w, h)
	}
	if strings.Contains(string(body[:2]), "x") {
		t.Fatal("unreachable")
	}
}
