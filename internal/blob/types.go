package blob

import "time"

// UploadSpec is a presigned upload request. EVERY field is a policy condition,
// and the policy IS the security boundary — the caller decides all of them and
// blob invents none.
type UploadSpec struct {
	// Key is pinned with `eq`, never `starts-with`. There is no code path in
	// this package that emits `starts-with` for a key: a prefix grant would let
	// a leaked policy overwrite another product's image.
	Key string
	// ContentType is pinned with `eq`, so the stored object cannot later be
	// served as text/html.
	ContentType string
	// MinBytes/MaxBytes become the content-length-range condition, which object
	// storage enforces AT THE EDGE regardless of what the client declared.
	// MaxBytes is REQUIRED (> 0).
	MinBytes int64
	MaxBytes int64
	// TTL bounds a leaked grant's usefulness. Zero means Config.PresignTTL.
	TTL time.Duration
	// Now is the signing time. Injected ONLY so tests are deterministic; it must
	// never be derived from request input. A request-controlled Now lets a
	// client forward-date the policy and extend the window arbitrarily. Zero
	// means time.Now().
	Now time.Time
}

// Grant is a form action plus the fields to post with it.
//
// Field NAMES differ per driver (x-amz-* vs OSSAccessKeyId/Signature); the
// client posts the map opaquely and must never index it by name. See docs/03
// §5.
type Grant struct {
	URL       string
	Fields    map[string]string
	ExpiresAt time.Time
}

// ObjectInfo is what Head reports.
type ObjectInfo struct {
	Size        int64
	ContentType string
	ETag        string
}

// PutOptions are the options of a write.
//
// SSE is deliberately not a field: it comes from Config and is applied by the
// driver to every write, so a caller cannot opt out of encryption.
type PutOptions struct {
	ContentType string // required
}

// CopyOptions are the options of a server-side copy.
type CopyOptions struct {
	// ContentType is REQUIRED and always REPLACES the source's stored type. The
	// promote step passes the SERVER-SNIFFED type; inheriting the source's
	// (attacker-declared) type would let a text/html claim survive onto the CDN
	// origin.
	ContentType string
}

// DownloadOptions shape a signed GET.
type DownloadOptions struct {
	// Filename, when set, produces a Content-Disposition attachment header.
	// blob validates it — see ValidateFilename.
	Filename string
	// ContentType overrides the response content type of the signed GET.
	ContentType string
}

// Caps is verbatim from docs/01 §4.8. Do not add fields without an ADR.
type Caps struct {
	PresignedPOST  bool // false ⇒ the pipeline would need a presigned PUT fallback
	ExactKeyPolicy bool // can the grant pin one exact key?
	ServerSideCopy bool // required by promote; false ⇒ download-and-reupload
	SSE            bool
}
