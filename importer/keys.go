package importer

import (
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"regexp"
	"strings"

	"github.com/google/uuid"
)

// Key layout:
//
//	orgs/{org_id}/imports/{token}.csv          client writes here (presigned POST)
//	orgs/{org_id}/imports/{job_id}/errors.csv  worker-written error report
//
// The user's filename NEVER enters a key. It is stored in
// import_jobs.source_filename for display only.
//
// Neither prefix is reachable from the CDN. These objects are read only by the
// API and the worker, server-side, or through a short-lived signed GET.

// NewToken returns 22 characters of base64url over 16 crypto/rand bytes. Same
// rule as media: brute-forcing a key is 2^128.
func NewToken() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("importer: read random: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(b[:]), nil
}

// UploadPrefix is the only prefix a presigned CSV upload may write into.
func UploadPrefix(org uuid.UUID) string {
	return "orgs/" + org.String() + "/imports/"
}

// UploadKey is the exact key pinned into a presigned POST policy.
func UploadKey(org uuid.UUID, token string) string {
	return UploadPrefix(org) + token + ".csv"
}

// ErrorReportKey is where the worker writes a job's error report.
func ErrorReportKey(org, jobID uuid.UUID) string {
	return UploadPrefix(org) + jobID.String() + "/errors.csv"
}

// uploadKeyPattern is an ALLOWLIST, not a scan for "..".
//
// Rejecting by allowlist is what makes every encoding trick irrelevant at once:
// %2e%2e, ..%2f, overlong UTF-8, backslashes, unicode look-alikes and doubled
// slashes all fail to match a pattern whose alphabet is base64url and nothing
// else. A blacklist of traversal sequences would have to enumerate them.
var uploadKeyPattern = regexp.MustCompile(`^orgs/[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}/imports/[A-Za-z0-9_-]{22}\.csv$`)

// IsUploadKeyOf reports whether key is structurally an upload key belonging to
// org.
//
// Deliberately independent of Redis: if the intent store is flushed, job
// creation degrades to "imports fail", never to "any key is importable". This
// check plus the org-prefix equality plus the API's IAM scope all hold with
// Redis down, which is why Redis is availability-critical here and not
// integrity-critical.
func IsUploadKeyOf(key string, org uuid.UUID) bool {
	if !uploadKeyPattern.MatchString(key) {
		return false
	}
	// Prefix equality, byte for byte, against the REQUEST's org — not against
	// whatever org the key claims.
	return strings.HasPrefix(key, UploadPrefix(org))
}

// TokenOf extracts the 22-character token from a validated upload key. Callers
// must have run IsUploadKeyOf first.
func TokenOf(key string) string {
	base := key[strings.LastIndexByte(key, '/')+1:]
	return strings.TrimSuffix(base, ".csv")
}

// safeFilenamePattern is what a filename is reduced to before it can appear in
// a Content-Disposition header.
var unsafeFilenameRun = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

// SafeFilename reduces a user-supplied filename to [A-Za-z0-9._-]{1,80}.
//
// This is the value that ends up inside a quoted Content-Disposition header on
// a signed download URL. Anything that could terminate the quote, inject a
// header, or traverse a path is gone by construction, and a name that reduces
// to nothing gets a server-chosen default rather than an empty filename.
func SafeFilename(raw, fallback string) string {
	out := unsafeFilenameRun.ReplaceAllString(raw, "-")
	out = strings.Trim(out, "-.")
	if len(out) > 80 {
		out = out[:80]
	}
	if out == "" {
		return fallback
	}
	return out
}

// ErrorReportFilename turns "products-aug.csv" into "products-aug-errors.csv".
func ErrorReportFilename(sourceFilename *string) string {
	base := "import"
	if sourceFilename != nil {
		base = SafeFilename(strings.TrimSuffix(*sourceFilename, ".csv"), "import")
	}
	return base + "-errors.csv"
}
