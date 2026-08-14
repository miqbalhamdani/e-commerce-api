// Package blob is the object-storage port: one interface, one driver per
// vendor, no application knowledge whatsoever.
//
// It replaces internal/objstore (the CSV mechanics) and media/storage.go (the
// image mechanics), which were the same S3 wrapper written twice with seven
// small divergences between them. Collapsing them is what makes a second vendor
// a driver rather than a third copy.
//
// Three rules hold for the whole package and are what keep a driver swap safe:
//
//  1. blob imports NOTHING from the application — not web, not db, not plan,
//     not any feature package. It is a leaf, like db.
//  2. blob never constructs a key and never parses one. Key derivation stays in
//     media/keys.go and importer/keys.go; a key is an opaque byte sequence
//     here. Tenant isolation therefore lives entirely OUTSIDE the layer being
//     swapped.
//  3. The upload policy is the security boundary, and it pins one EXACT key.
//     There is no code path in this package that emits `starts-with` for a key
//     — the invariant is structural, not documentary, and
//     TestNoStartsWithAnywhereInThePackage fails the build if that changes.
package blob

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
)

// ErrNotFound is THE missing-object sentinel. Every driver maps its vendor's
// 404 shapes onto it. Callers use errors.Is; nobody outside blob inspects an
// SDK error type.
var ErrNotFound = errors.New("blob: object not found")

// ErrUnsupported is returned by a method the driver cannot honour. It must
// never be reachable in a booted process: OpenValidated rejects such a driver
// at startup. It exists so a conformance test can assert the shape.
var ErrUnsupported = errors.New("blob: operation not supported by driver")

// IsNotFound reports whether err is the missing-object sentinel.
func IsNotFound(err error) bool { return errors.Is(err, ErrNotFound) }

// PartSize is one multipart part. S3's minimum for a non-final part is 5 MiB,
// and one buffer of that size is the entire steady-state cost of the streaming
// write path.
const PartSize = 5 << 20

// Store is one object-storage backend. One deployment has exactly one.
//
// Implementations are safe for concurrent use and never dial at construction.
type Store interface {
	// ---- upload grant -------------------------------------------------

	// PresignUpload issues a browser upload grant. The policy IS the security
	// boundary; every field of UploadSpec is a policy condition.
	PresignUpload(ctx context.Context, spec UploadSpec) (*Grant, error)

	// ---- reads --------------------------------------------------------

	// Get opens the object for sequential reading. The caller MUST Close.
	// This is the CSV import read path: never materialise the file.
	Get(ctx context.Context, key string) (io.ReadCloser, error)
	// GetRange reads bytes [from, to] inclusive. A range entirely past the end
	// returns (nil, nil), not an error — the importer relies on it.
	GetRange(ctx context.Context, key string, from, to int64) ([]byte, error)
	Head(ctx context.Context, key string) (ObjectInfo, error)

	// ---- writes -------------------------------------------------------

	Put(ctx context.Context, key string, r io.Reader, opt PutOptions) error
	// NewWriter streams an object without holding more than one part in memory.
	// Close completes the upload; Abort cancels it.
	NewWriter(ctx context.Context, key string, opt PutOptions) (Writer, error)
	// Copy is the promote step. opt.ContentType is REQUIRED and always replaces
	// the source's stored type.
	Copy(ctx context.Context, src, dst string, opt CopyOptions) error
	// Delete removes objects. Deleting an absent key returns nil: the media
	// deletion outbox replays rows, and a missing-key error would make a row
	// whose objects are already gone retry forever.
	Delete(ctx context.Context, keys ...string) error
	// DeletePrefix removes every object under a prefix. An empty prefix is a
	// successful no-op, for the same outbox reason.
	DeletePrefix(ctx context.Context, prefix string) error
	List(ctx context.Context, prefix string) ([]string, error)

	// ---- URLs ---------------------------------------------------------

	SignedGetURL(ctx context.Context, key string, ttl time.Duration, opt DownloadOptions) (string, error)
	// PublicURL is the CDN URL of a promoted key. Falls back to the object URL
	// when no CDN is configured.
	PublicURL(key string) string
	// ObjectURL is the plain, unsigned origin URL. Tests and log lines only:
	// the imports/ and exports/ prefixes are excluded from the CDN origin, so
	// PublicURL would be wrong for them.
	ObjectURL(key string) string

	// ---- metadata and admin -------------------------------------------

	Bucket() string
	// CDNHost is the hostname of CDNBaseURL, or "" when unconfigured. The
	// categories validator reads "" as "any absolute https host".
	CDNHost() string
	// EnsureBucket creates the bucket when absent. Local dev and tests only.
	EnsureBucket(ctx context.Context) error

	Capabilities() Caps
}

// Writer is the streaming write handle returned by NewWriter.
type Writer interface {
	io.WriteCloser
	// Written is the byte count flushed plus buffered.
	Written() int64
	// Abort cancels the upload. Safe to call after Close (no-op).
	Abort()
}

// ReadAll reads a whole object, reading at most max+1 bytes so the caller can
// detect overflow.
//
// This is a free function rather than an interface method: only one call site
// (the thumbnail worker) wants bytes instead of a stream, and a second method
// every driver has to implement identically buys nothing.
func ReadAll(ctx context.Context, s Store, key string, max int64) ([]byte, error) {
	rc, err := s.Get(ctx, key)
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	return io.ReadAll(io.LimitReader(rc, max+1))
}

// ---------------------------------------------------------------------------
// Capabilities
// ---------------------------------------------------------------------------

// Requirements is what the media + CSV pipeline needs from any driver.
type Requirements struct {
	PresignedPOST  bool
	ExactKeyPolicy bool
	ServerSideCopy bool
	SSE            bool
}

// PipelineRequirements is derived from Config, because SSE is only required
// when the deployment asked for it.
//
// PresignedPOST is required unconditionally. docs/01 §4.8 describes a presigned
// PUT fallback for a driver that cannot sign a POST policy; it is NOT
// implemented and must not be stubbed. A presigned PUT carries no
// content-length-range condition, so adopting it would silently delete the
// edge-enforced size cap (STO-T02) unless the signature pins an exact
// Content-Length. Whoever adds it must add that pinning in the same change.
//
// ServerSideCopy is required unconditionally this release: the promote step
// needs it, and the download-and-reupload fallback is likewise unimplemented.
func PipelineRequirements(cfg Config) Requirements {
	return Requirements{
		PresignedPOST:  true,
		ExactKeyPolicy: true,
		ServerSideCopy: true,
		SSE:            cfg.SSE != "",
	}
}

// Satisfies returns a non-nil error naming EVERY missing capability, not just
// the first, so one failed boot tells an operator the whole story.
func (c Caps) Satisfies(r Requirements) error {
	var missing []string
	if r.PresignedPOST && !c.PresignedPOST {
		missing = append(missing, "PresignedPOST (a presigned-PUT fallback is not implemented)")
	}
	if r.ExactKeyPolicy && !c.ExactKeyPolicy {
		// There is no downgrade path here on purpose. A `starts-with` prefix
		// would let one leaked grant overwrite every image in the organization.
		missing = append(missing, "ExactKeyPolicy (a prefix grant is not an acceptable substitute)")
	}
	if r.ServerSideCopy && !c.ServerSideCopy {
		missing = append(missing, "ServerSideCopy (required by the promote step)")
	}
	if r.SSE && !c.SSE {
		missing = append(missing, "SSE (S3_SSE is set, so encryption was asked for)")
	}
	if len(missing) == 0 {
		return nil
	}
	return fmt.Errorf("missing required capabilities: %s", strings.Join(missing, "; "))
}
