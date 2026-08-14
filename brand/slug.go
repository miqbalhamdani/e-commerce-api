package brand

import (
	"context"
	"fmt"
	"strings"
	"unicode"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// maxSlugBaseLen leaves headroom under the brands_slug_len CHECK (1..140) so the
// "-2", "-3" … collision suffix, and the 8-hex escape hatch, always fit.
const maxSlugBaseLen = MaxNameLen

// foldTable maps the accented Latin letters that actually occur in brand names
// onto their ASCII base.
//
// Deliberately a small table rather than golang.org/x/text/unicode/norm: it keeps
// the dependency graph flat, and any rune it does not know degrades safely to a
// '-' separator, with the empty-slug fallback in uniqueSlug as the backstop.
var foldTable = map[rune]string{
	'à': "a", 'á': "a", 'â': "a", 'ã': "a", 'ä': "a", 'å': "a", 'ā': "a", 'ă': "a", 'ą': "a",
	'ç': "c", 'ć': "c", 'ĉ': "c", 'ċ': "c", 'č': "c",
	'ď': "d", 'đ': "d", 'ð': "d",
	'è': "e", 'é': "e", 'ê': "e", 'ë': "e", 'ē': "e", 'ĕ': "e", 'ė': "e", 'ę': "e", 'ě': "e",
	'ĝ': "g", 'ğ': "g", 'ġ': "g", 'ģ': "g",
	'ĥ': "h", 'ħ': "h",
	'ì': "i", 'í': "i", 'î': "i", 'ï': "i", 'ĩ': "i", 'ī': "i", 'ĭ': "i", 'į': "i", 'ı': "i",
	'ĵ': "j", 'ķ': "k",
	'ĺ': "l", 'ļ': "l", 'ľ': "l", 'ł': "l",
	'ñ': "n", 'ń': "n", 'ņ': "n", 'ň': "n",
	'ò': "o", 'ó': "o", 'ô': "o", 'õ': "o", 'ö': "o", 'ø': "o", 'ō': "o", 'ŏ': "o", 'ő': "o",
	'ŕ': "r", 'ŗ': "r", 'ř': "r",
	'ś': "s", 'ŝ': "s", 'ş': "s", 'š': "s",
	'ţ': "t", 'ť': "t", 'ŧ': "t", 'þ': "th",
	'ù': "u", 'ú': "u", 'û': "u", 'ü': "u", 'ũ': "u", 'ū': "u", 'ŭ': "u", 'ů': "u", 'ű': "u", 'ų': "u",
	'ŵ': "w", 'ý': "y", 'ÿ': "y", 'ŷ': "y",
	'ź': "z", 'ż': "z", 'ž': "z",
	'ß': "ss", 'æ': "ae", 'œ': "oe",
}

// Slugify folds a brand name into a URL slug: lowercase, accents stripped, runs
// of non-alphanumerics collapsed to a single '-', trimmed.
//
// Slugs are server-generated, never accepted from a client, and immutable after
// create — renaming a brand does not re-slug it. The output alphabet is closed
// ([a-z0-9-]), which is what would make a slug safe in a URL if a storefront
// ever needs one.
//
// Exported because the CSV importer needs the same fold when it creates a
// missing brand, and because the frontend mirrors it for the create-form slug
// preview.
func Slugify(name string) string {
	var b strings.Builder
	b.Grow(len(name))

	lastDash := true // suppresses a leading dash
	write := func(s string) {
		b.WriteString(s)
		lastDash = false
	}

	for _, r := range strings.ToLower(name) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			write(string(r))
		case foldTable[r] != "":
			write(foldTable[r])
		case unicode.Is(unicode.Mn, r):
			// a combining mark left over after folding: drop it silently rather
			// than turning it into a separator
		default:
			if !lastDash {
				b.WriteByte('-')
				lastDash = true
			}
		}
	}

	out := strings.Trim(b.String(), "-")
	if len(out) > maxSlugBaseLen {
		// Trim again: truncation must not leave a trailing dash.
		out = strings.Trim(out[:maxSlugBaseLen], "-")
	}
	return out
}

// uniqueSlug returns a slug that is free within the caller's organization.
//
// The probe carries NO organization_id predicate and relies on RLS, exactly as
// the category package's does. Under FORCE ROW LEVEL SECURITY an untenanted
// probe returns zero rows, so the worst failure mode is "the loop guesses base,
// the insert 409s" — safe, not a leak.
//
// The loop is an optimisation. brands_org_slug_key is the arbiter under
// concurrency, and a losing race surfaces as ErrDuplicateName on `name`, the
// field the user actually typed.
func uniqueSlug(ctx context.Context, tx pgx.Tx, name string) (string, error) {
	base := Slugify(name)
	if base == "" {
		// A name made entirely of emoji or CJK punctuation folds to nothing.
		return "brand-" + uuid.NewString()[:8], nil
	}

	candidate := base
	for i := 2; i < 100; i++ {
		var taken bool
		if err := tx.QueryRow(ctx,
			`select exists (select 1 from brands where slug = $1)`, candidate).Scan(&taken); err != nil {
			return "", err
		}
		if !taken {
			return candidate, nil
		}
		candidate = fmt.Sprintf("%s-%d", base, i)
	}
	return base + "-" + uuid.NewString()[:8], nil
}
