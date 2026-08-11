package media

import (
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"strings"

	"github.com/google/uuid"
)

// Key layout:
//
//	orgs/{org_id}/pending/{token}                  client writes here, never CDN-served
//	orgs/{org_id}/img/{token}/orig.{jpg|png|webp}  promoted after the content sniff passes
//	orgs/{org_id}/img/{token}/200.{jpg|png}        worker-written thumbnail
//	orgs/{org_id}/img/{token}/800.{jpg|png}        worker-written display variant
//
// The client's filename NEVER appears in a key. Only an extension derived from
// the SNIFFED type is used, which removes path traversal, key injection,
// encoding tricks and the "invoice.pdf.exe" class in one move.
//
// org_id in the prefix is defence in depth for IAM/CDN prefix scoping and for
// per-tenant cost attribution. It is NOT the authorization mechanism — RLS is.

// NewToken returns 22 characters of base64url over 16 crypto/rand bytes.
// Brute-forcing a key is 2^128; keys are unguessable, not merely unlisted.
func NewToken() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("media: read random: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(b[:]), nil
}

// PendingPrefix is the only prefix a presigned upload may write into.
func PendingPrefix(org uuid.UUID) string {
	return "orgs/" + org.String() + "/pending/"
}

// PendingKey is the exact key pinned into a presigned POST policy.
func PendingKey(org uuid.UUID, token string) string {
	return PendingPrefix(org) + token
}

// ImageDir is the directory holding one image's original and its variants.
func ImageDir(org uuid.UUID, token string) string {
	return "orgs/" + org.String() + "/img/" + token + "/"
}

// ImageKey is the promoted original.
func ImageKey(org uuid.UUID, token, ext string) string {
	return ImageDir(org, token) + "orig." + ext
}

// VariantKey is a resized variant sibling of an original.
func VariantKey(originalKey string, size int, ext string) string {
	return DirOf(originalKey) + fmt.Sprintf("%d.%s", size, ext)
}

// DirOf returns everything up to and including the final slash. The purge task
// uses it to delete an image's whole directory without having to reproduce the
// variant extension rule in SQL.
func DirOf(key string) string {
	if i := strings.LastIndex(key, "/"); i >= 0 {
		return key[:i+1]
	}
	return ""
}

// IsPendingKeyOf reports whether key is structurally a pending key belonging to
// org. This is deliberately independent of Redis: if the intent store is
// flushed, registration degrades to "uploads fail", never to "any key is
// registerable".
func IsPendingKeyOf(key string, org uuid.UUID) bool {
	prefix := PendingPrefix(org)
	if !strings.HasPrefix(key, prefix) {
		return false
	}
	token := key[len(prefix):]
	if token == "" || len(token) > 64 {
		return false
	}
	// A single flat token segment: no traversal, no nesting, no dots.
	for _, r := range token {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
		default:
			return false
		}
	}
	return true
}
