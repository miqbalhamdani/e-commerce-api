package blob

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// ---------------------------------------------------------------------------
// The SigV4 POST-policy signer.
//
// aws-sdk-go-v2 presigns PUT and GET but has no POST-policy signer, so this is
// SigV4 by hand. It is the SAME ~40 lines that lived in objstore.PresignPost
// and media.PresignPost — moved, not rewritten. Given identical inputs it emits
// a byte-identical field map to both, which was proved with a temporary
// old-vs-new diff test before the old packages were deleted (STO-T20).
//
// The policy pins all of:
//
//	bucket                       eq
//	key                          eq, exact, server-generated — NEVER starts-with
//	content-length-range         [MinBytes, MaxBytes] — storage rejects oversize AT THE EDGE
//	Content-Type                 eq the declared accepted type
//	acl                          private
//	x-amz-server-side-encryption eq, when configured
//	expiration                   now + TTL
//
// Handing the browser a POST policy rather than a PUT grant is what makes the
// size cap enforceable by the storage service instead of by us.
// ---------------------------------------------------------------------------

// signerConfig is the subset of Config the signer needs.
type signerConfig struct {
	Bucket     string
	Region     string
	AccessKey  string
	SecretKey  string
	SSE        string
	UploadURL  string
	PresignTTL time.Duration
}

// signPostPolicy issues a single-key upload grant.
func signPostPolicy(cfg signerConfig, spec UploadSpec) (*Grant, error) {
	if spec.Key == "" {
		return nil, errors.New("blob: presign upload: key is required")
	}
	if spec.MaxBytes <= 0 {
		return nil, errors.New("blob: presign upload: max_bytes is required")
	}
	if spec.MinBytes < 0 {
		spec.MinBytes = 0
	}
	ttl := spec.TTL
	if ttl <= 0 {
		ttl = cfg.PresignTTL
	}
	if ttl <= 0 {
		ttl = defaultPresignTTL
	}
	now := spec.Now
	if now.IsZero() {
		now = time.Now()
	}
	now = now.UTC()
	expires := now.Add(ttl)

	amzDate := now.Format("20060102T150405Z")
	scope := strings.Join([]string{now.Format("20060102"), cfg.Region, "s3", "aws4_request"}, "/")
	credential := cfg.AccessKey + "/" + scope

	fields := map[string]string{
		"key":              spec.Key,
		"Content-Type":     spec.ContentType,
		"acl":              "private",
		"x-amz-algorithm":  "AWS4-HMAC-SHA256",
		"x-amz-credential": credential,
		"x-amz-date":       amzDate,
	}
	// One exact key. `starts-with` is the classic mistake: it turns one grant
	// into write access over an entire prefix, which for this key layout means
	// every image of every product in the organization.
	conditions := []any{
		map[string]string{"bucket": cfg.Bucket},
		map[string]string{"key": spec.Key},
		map[string]string{"acl": "private"},
		map[string]string{"Content-Type": spec.ContentType},
		map[string]string{"x-amz-algorithm": "AWS4-HMAC-SHA256"},
		map[string]string{"x-amz-credential": credential},
		map[string]string{"x-amz-date": amzDate},
		[]any{"content-length-range", spec.MinBytes, spec.MaxBytes},
	}
	if cfg.SSE != "" {
		fields["x-amz-server-side-encryption"] = cfg.SSE
		conditions = append(conditions,
			map[string]string{"x-amz-server-side-encryption": cfg.SSE})
	}

	raw, err := json.Marshal(map[string]any{
		"expiration": expires.Format("2006-01-02T15:04:05Z"),
		"conditions": conditions,
	})
	if err != nil {
		return nil, fmt.Errorf("blob: marshal policy: %w", err)
	}
	policy := base64.StdEncoding.EncodeToString(raw)

	signing := hmacSHA256(hmacSHA256(hmacSHA256(hmacSHA256(
		[]byte("AWS4"+cfg.SecretKey), now.Format("20060102")),
		cfg.Region), "s3"), "aws4_request")

	fields["policy"] = policy
	fields["x-amz-signature"] = hex.EncodeToString(hmacSHA256(signing, policy))

	// Never log Grant.Fields: it carries the signature and the base64 policy.
	return &Grant{URL: cfg.UploadURL, Fields: fields, ExpiresAt: expires}, nil
}

func hmacSHA256(key []byte, data string) []byte {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(data))
	return m.Sum(nil)
}

// ---------------------------------------------------------------------------
// Content-Disposition filename
// ---------------------------------------------------------------------------

// maxFilenameLen bounds the Content-Disposition value. importer.SafeFilename
// already caps its output at 80 plus a suffix, so this is slack, not a
// constraint any existing caller can feel.
const maxFilenameLen = 120

// ValidateFilename rejects a filename that could break out of the
// Content-Disposition header it is interpolated into.
//
// Defence in depth. Both existing callers (importer.ErrorReportFilename via
// importer.SafeFilename, and exporter.FilenameOf) already collapse these
// characters to "-", so this is a no-op for every caller that exists today —
// which is exactly why it belongs INSIDE blob rather than in the callers. The
// merge is the moment a third caller appears, and the third caller will not
// have read the two-sentence warning that used to live in objstore's doc
// comment.
//
// CR and LF are the header-injection characters; the double quote closes the
// quoted-string early; a backslash escapes the character after it. Control
// characters have no business in a filename either way.
func ValidateFilename(name string) error {
	if name == "" {
		return nil
	}
	if len(name) > maxFilenameLen {
		return fmt.Errorf("blob: download filename is longer than %d bytes", maxFilenameLen)
	}
	for _, r := range name {
		switch {
		case r == '\r' || r == '\n':
			return errors.New("blob: download filename contains a line break")
		case r == '"' || r == '\\':
			return fmt.Errorf("blob: download filename contains %q", string(r))
		case r < 0x20 || r == 0x7f:
			return errors.New("blob: download filename contains a control character")
		}
	}
	return nil
}
