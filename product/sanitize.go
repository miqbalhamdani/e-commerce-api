package product

import (
	"strings"

	"github.com/microcosm-cc/bluemonday"
)

// MaxDescriptionBytes caps the description BEFORE sanitisation, so a megabyte
// of nested tags can never reach the parser. 100KB of rich text is far more
// than any real product description.
const MaxDescriptionBytes = 100 * 1024

// descriptionPolicy is the allowlist applied to every description on write.
//
// PRD-T02 words the requirement as "strip script tags". Implemented literally
// that is a blacklist, and a blacklist here is bypassable in a dozen documented
// ways: <img src=x onerror=...>, <svg/onload=...>, javascript: hrefs,
// <iframe srcdoc>, <style> with expression(), mutation XSS via malformed
// nesting. An allowlist subsumes the stated requirement and closes the rest,
// so that is what ships.
//
// Sanitisation happens on WRITE and the clean value is what is stored. Not on
// read: sanitising on read leaves live payloads in the database, and they then
// leak through whichever consumer forgets — CSV export, the activity log, a
// future public API. One clean value, every consumer.
var descriptionPolicy = newDescriptionPolicy()

func newDescriptionPolicy() *bluemonday.Policy {
	p := bluemonday.NewPolicy()

	// Structure and inline emphasis only. No media, no embeds, no forms.
	p.AllowElements(
		"p", "br", "strong", "em", "b", "i", "u", "s",
		"ul", "ol", "li",
		"h2", "h3", "h4",
		"blockquote", "code", "pre",
	)

	// href on <a> is the single permitted attribute in the whole policy.
	// Everything else — every on* handler, style, class, id, srcdoc, data-* —
	// is dropped because it was never allowed in the first place.
	p.AllowAttrs("href").OnElements("a")
	p.AllowURLSchemes("http", "https", "mailto")
	p.RequireNoFollowOnLinks(true)
	p.RequireNoReferrerOnLinks(true)
	p.AddTargetBlankToFullyQualifiedLinks(true)

	// A relative href cannot carry a scheme, so it cannot be javascript:.
	p.AllowRelativeURLs(true)

	return p
}

// SanitizeDescription returns the storable form of a client-supplied
// description, and reports whether the input was within the size cap.
//
// A description that sanitises down to nothing (input was entirely markup that
// the policy dropped) is stored as NULL rather than as an empty string, so
// "no description" has exactly one representation.
func SanitizeDescription(raw string) (clean *string, ok bool) {
	if len(raw) > MaxDescriptionBytes {
		return nil, false
	}
	// Null bytes are not valid in a Postgres text value and are a classic
	// filter-evasion trick; strip them before the parser sees them.
	raw = strings.ReplaceAll(raw, "\x00", "")

	out := strings.TrimSpace(descriptionPolicy.Sanitize(raw))
	if out == "" {
		return nil, true
	}
	return &out, true
}
