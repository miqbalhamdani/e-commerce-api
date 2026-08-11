package media

import (
	"bytes"
	"errors"
	"image"
	"net/http"

	// Decoders. Pure Go, no cgo: the static binary and the ~20 MB runtime image
	// are worth more than libvips' throughput for two resizes off the request
	// path. WebP is decode-only; variants are emitted as JPEG or PNG.
	_ "image/jpeg"
	_ "image/png"

	_ "golang.org/x/image/webp"
)

// SniffHeadBytes is how much of the object the register call pulls with a
// ranged GET. 512 bytes covers every signature we accept, but a JPEG's SOF
// marker — the one carrying the dimensions — routinely sits past an EXIF
// thumbnail, so the decode-config guard needs considerably more.
const SniffHeadBytes = 64 << 10

// Detected is the outcome of a magic-byte sniff.
type Detected struct {
	MIME string // image/jpeg | image/png | image/webp
	Ext  string // jpg | png | webp
}

var magic = []struct {
	mime, ext string
	match     func(b []byte) bool
}{
	{"image/jpeg", "jpg", func(b []byte) bool {
		return len(b) >= 3 && b[0] == 0xFF && b[1] == 0xD8 && b[2] == 0xFF
	}},
	{"image/png", "png", func(b []byte) bool {
		return bytes.HasPrefix(b, []byte{0x89, 'P', 'N', 'G', 0x0D, 0x0A, 0x1A, 0x0A})
	}},
	{"image/webp", "webp", func(b []byte) bool {
		return len(b) >= 12 && bytes.Equal(b[0:4], []byte("RIFF")) && bytes.Equal(b[8:12], []byte("WEBP"))
	}},
}

// Sniff identifies the bytes by their content, not by any client-supplied
// extension or Content-Type.
//
// The declared type is meaningless on both ends of a presigned upload: the
// client picks it at presign time, and object storage enforces only that the
// upload's header MATCHES the declaration, never that the bytes match the
// header. So this is the control, and it runs before any row exists and before
// the object is reachable from the CDN.
//
// Two independent checks must agree: our explicit magic-byte table, and
// http.DetectContentType, whose allowlist is broader than ours. Anything the
// table does not recognise — HTML renamed .jpg, SVG, PDF, zip, a polyglot — is
// rejected.
func Sniff(head []byte) (Detected, bool) {
	for _, m := range magic {
		if !m.match(head) {
			continue
		}
		// Belt and braces: stdlib must agree it is the same image type.
		if got := http.DetectContentType(head); got != m.mime {
			return Detected{MIME: got}, false
		}
		return Detected{MIME: m.mime, Ext: m.ext}, true
	}
	return Detected{MIME: http.DetectContentType(head)}, false
}

// ErrImageDimensions is returned by GuardDimensions for a decompression bomb.
var ErrImageDimensions = errors.New("media: image dimensions exceed the guard")

// GuardDimensions reads only the image header and rejects anything that would
// cost too much to decode. imaging decodes to image.NRGBA at 4 bytes/pixel, so
// a 50 MP declaration is already ~200 MB of RSS; a bomb declaring 60000x60000
// would be 14 GB.
//
// A header too truncated to parse is NOT an error here: the register path has
// only the first 64 KiB, and a genuinely undecodable file is caught by the
// worker, which has the whole object and skips retry on it. The point of this
// check is to stop a bomb before anything allocates, not to fully validate.
func GuardDimensions(head []byte) (w, h int, err error) {
	cfg, _, cfgErr := image.DecodeConfig(bytes.NewReader(head))
	if cfgErr != nil {
		// Undecodable from a partial header. Not a rejection: see above.
		return 0, 0, nil
	}
	if cfg.Width > MaxDimension || cfg.Height > MaxDimension ||
		int64(cfg.Width)*int64(cfg.Height) > MaxPixels {
		return cfg.Width, cfg.Height, ErrImageDimensions
	}
	return cfg.Width, cfg.Height, nil
}

// IsAcceptedType reports whether a client-declared content type is one we will
// ever issue a presign for.
func IsAcceptedType(ct string) bool {
	for _, t := range AcceptedTypes {
		if t == ct {
			return true
		}
	}
	return false
}
