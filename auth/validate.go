package auth

import (
	"net/mail"
	"regexp"
	"strconv"
	"strings"
	"unicode"

	"github.com/escape/e-commerce-api/web"
)

// commonPasswords is a trimmed stand-in for the 10k-entry list shipped in
// production. Membership is checked case-insensitively after trimming.
// Replace the contents, not the check.
var commonPasswords = map[string]struct{}{}

func init() {
	for _, p := range []string{
		"password", "password1", "password123", "passw0rd", "p@ssword",
		"123456", "12345678", "123456789", "1234567890", "qwerty",
		"qwerty123", "letmein", "welcome", "welcome123", "admin",
		"administrator", "iloveyou", "monkey", "dragon", "sunshine",
		"princess", "football", "baseball", "trustno1", "abc123",
		"changeme", "correcthorsebatterystaple", "correct horse battery staple",
		"passwordpassword", "qwertyuiop", "asdfghjkl", "zxcvbnm",
		"1q2w3e4r5t", "letmein123", "secret", "starwars", "whatever",
	} {
		commonPasswords[p] = struct{}{}
	}
}

// ValidatePassword enforces length and the common-password list. There are no
// composition rules (no forced symbols/digits) — length plus a denylist is the
// current guidance.
func ValidatePassword(field, password string) *web.APIError {
	n := len([]rune(password))
	switch {
	case n < MinPasswordLen:
		return web.Validation("Password is too short.",
			web.FieldIssue{Field: field, Issue: "too_short"})
	case n > MaxPasswordLen:
		return web.Validation("Password is too long.",
			web.FieldIssue{Field: field, Issue: "too_long"})
	}
	if IsCommonPassword(password) {
		return web.Validation("That password is too common. Please choose another.",
			web.FieldIssue{Field: field, Issue: "too_common"})
	}
	return nil
}

// IsCommonPassword reports membership in the common-password list.
func IsCommonPassword(password string) bool {
	normalized := strings.ToLower(strings.TrimSpace(password))
	_, hit := commonPasswords[normalized]
	if hit {
		return true
	}
	// Collapse internal whitespace: "correct horse battery staple" and
	// "correcthorsebatterystaple" are the same secret.
	_, hit = commonPasswords[strings.Join(strings.Fields(normalized), "")]
	return hit
}

// NormalizeEmail lowercases and trims. Returns "" when the address is not a
// valid RFC 5322 address or exceeds 254 characters.
func NormalizeEmail(raw string) string {
	trimmed := strings.ToLower(strings.TrimSpace(raw))
	if trimmed == "" || len(trimmed) > 254 {
		return ""
	}
	addr, err := mail.ParseAddress(trimmed)
	if err != nil || addr.Address != trimmed {
		return ""
	}
	if !strings.Contains(trimmed, "@") || strings.Count(trimmed, "@") != 1 {
		return ""
	}
	return trimmed
}

var slugStrip = regexp.MustCompile(`[^a-z0-9]+`)

// Slugify turns an organization name into a URL slug.
func Slugify(name string) string {
	lowered := strings.ToLower(strings.TrimSpace(name))
	var b strings.Builder
	for _, r := range lowered {
		switch {
		case r < unicode.MaxASCII:
			b.WriteRune(r)
		default:
			b.WriteRune('-')
		}
	}
	s := slugStrip.ReplaceAllString(b.String(), "-")
	s = strings.Trim(s, "-")
	if s == "" {
		s = "org"
	}
	if len(s) > 60 {
		s = strings.Trim(s[:60], "-")
	}
	return s
}

// SlugCandidate returns the nth candidate slug: base, base-2, base-3, ...
func SlugCandidate(base string, n int) string {
	if n <= 1 {
		return base
	}
	return base + "-" + strconv.Itoa(n)
}

// SafeReturnTo enforces the open-redirect defence: a relative path with exactly
// one leading slash. Anything else collapses to "/dashboard".
func SafeReturnTo(raw string) string {
	const fallback = "/dashboard"
	if raw == "" || raw[0] != '/' {
		return fallback
	}
	if strings.HasPrefix(raw, "//") || strings.HasPrefix(raw, "/\\") {
		return fallback
	}
	if strings.ContainsAny(raw, "\r\n") {
		return fallback
	}
	return raw
}
