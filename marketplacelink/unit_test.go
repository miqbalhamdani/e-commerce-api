package marketplacelink

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/escape/e-commerce-api/web"
)

// unit_test.go is the pure tier: no database, no container. Everything here is
// Validate, the enum and the error shapes.

func in(marketplace, url string, label *string) Input {
	return Input{Marketplace: Marketplace(marketplace), URL: url, Label: label}
}

func str(s string) *string { return &s }

// issues decodes the details array of a 400 into a field->issue map.
func issues(t *testing.T, err *web.APIError) map[string]string {
	t.Helper()
	if err == nil {
		t.Fatal("want a validation error, got nil")
	}
	if err.Status != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (body %+v)", err.Status, err.Details)
	}
	raw, marshalErr := json.Marshal(err.Details)
	if marshalErr != nil {
		t.Fatalf("marshal details: %v", marshalErr)
	}
	var entries []struct {
		Field string `json:"field"`
		Issue string `json:"issue"`
	}
	if marshalErr := json.Unmarshal(raw, &entries); marshalErr != nil {
		t.Fatalf("details is not a [{field, issue}] array: %s", raw)
	}
	out := map[string]string{}
	for _, e := range entries {
		out[e.Field] = e.Issue
	}
	return out
}

// ---------------------------------------------------------------------------
// The empty cases
// ---------------------------------------------------------------------------

func TestValidateNilAndEmptyAreBothValid(t *testing.T) {
	// Clearing the set is always legal, and `null` decodes to a nil slice.
	if err := Validate(nil); err != nil {
		t.Errorf("Validate(nil) = %v, want nil", err)
	}
	if err := Validate([]Input{}); err != nil {
		t.Errorf("Validate([]) = %v, want nil", err)
	}
}

// ---------------------------------------------------------------------------
// MKT-T02 — the ninth link
// ---------------------------------------------------------------------------

func TestMKTT02NinthLinkIs422LimitExceeded(t *testing.T) {
	links := make([]Input, 0, 9)
	for i := 0; i < 9; i++ {
		links = append(links, in("shopee", "https://shopee.co.id/acme/tee", nil))
	}
	err := Validate(links)
	if err == nil {
		t.Fatal("nine links were accepted")
	}
	if err.Status != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422", err.Status)
	}
	if err.Code != CodeLimitExceeded {
		t.Fatalf("code = %q, want LIMIT_EXCEEDED", err.Code)
	}

	// The details shape is {field, limit, given} — variants' shape. NO `used` and
	// NO `plan`: those are 402 fields, and a client that saw them might route this
	// into its upgrade path.
	details, ok := err.Details.(map[string]any)
	if !ok {
		t.Fatalf("details is %T, want an object — clients must use detailsObject()", err.Details)
	}
	if details["field"] != "marketplace_links" {
		t.Errorf("details.field = %v, want marketplace_links", details["field"])
	}
	if details["limit"] != MaxLinks {
		t.Errorf("details.limit = %v, want %d", details["limit"], MaxLinks)
	}
	if details["given"] != 9 {
		t.Errorf("details.given = %v, want 9", details["given"])
	}
	for _, forbidden := range []string{"used", "plan", "resource"} {
		if _, present := details[forbidden]; present {
			t.Errorf("details carries %q — a fixed ceiling must never look like a plan limit", forbidden)
		}
	}
}

func TestMKTT02CardinalityIsCheckedBeforeAnyItem(t *testing.T) {
	// Nine links, every one of them malformed. The answer must still be the 422,
	// not a 400 with nine issues: a 10,000-entry array must cost one length check,
	// not 10,000 URL parses.
	links := make([]Input, 0, 9)
	for i := 0; i < 9; i++ {
		links = append(links, in("nope", "javascript:alert(1)", nil))
	}
	err := Validate(links)
	if err == nil || err.Status != http.StatusUnprocessableEntity {
		t.Fatalf("got %+v, want the 422 ceiling ahead of per-item validation", err)
	}
}

func TestExactlyEightLinksIsAccepted(t *testing.T) {
	links := make([]Input, 0, MaxLinks)
	for i := 0; i < MaxLinks; i++ {
		links = append(links, in("tokopedia", "https://www.tokopedia.com/acme/tee", nil))
	}
	if err := Validate(links); err != nil {
		t.Fatalf("eight links rejected: %+v", err)
	}
}

// ---------------------------------------------------------------------------
// MKT-T03 — every non-https shape
// ---------------------------------------------------------------------------

func TestMKTT03NonHTTPSURLsAreRejected(t *testing.T) {
	// All five docs/05 cases plus the uppercase scheme. They land on
	// must_be_https for two different reasons and both are deliberate:
	// http/javascript/data have a scheme that is not "https", while //evil and a
	// bare hostname parse with an EMPTY scheme.
	cases := map[string]string{
		"plain http":        "http://www.tokopedia.com/acme/tee",
		"javascript":        "javascript:alert(document.cookie)",
		"data":              "data:text/html;base64,PHNjcmlwdD5hbGVydCgxKTwvc2NyaXB0Pg==",
		"protocol relative": "//evil.example/path/to/thing",
		"bare hostname":     "example.com/acme/tee",
		// net/url LOWERCASES the scheme it reports, so a parse-based
		// `Scheme == "https"` comparison would ACCEPT both of these while the
		// case-sensitive CHECK constraint refuses them. The rule is a literal
		// prefix on the raw string for exactly this reason.
		"uppercase scheme":  "HTTPS://www.tokopedia.com/acme/tee",
		"mixed-case scheme": "HttPs://www.tokopedia.com/acme/tee",
		// One slash: `^https://` does not match, so neither may the validator.
		"single slash": "https:/www.tokopedia.com/acme/tee",
	}
	for name, raw := range cases {
		t.Run(name, func(t *testing.T) {
			got := issues(t, Validate([]Input{in("other", raw, nil)}))
			if got["marketplace_links.0.url"] != "must_be_https" {
				t.Fatalf("issues = %v, want marketplace_links.0.url: must_be_https", got)
			}
		})
	}
}

func TestNoSchemeNormalisation(t *testing.T) {
	// HTTPS:// is REJECTED, not lowercased. A validator that normalised would
	// disagree with the case-sensitive mkt_url_https CHECK about what was checked,
	// and disagreement is how the bypass gets in.
	links := []Input{in("amazon", "HTTPS://www.amazon.com/dp/X", nil)}
	if err := Validate(links); err == nil {
		t.Fatal("HTTPS:// was accepted")
	}
	if links[0].URL != "HTTPS://www.amazon.com/dp/X" {
		t.Fatalf("url was rewritten to %q; nothing may normalise a scheme", links[0].URL)
	}
}

func TestUserinfoIsRejected(t *testing.T) {
	// https://www.tokopedia.com@attacker.example/ passes a naive prefix check and
	// renders as a plausible Tokopedia link while resolving to attacker.example.
	// This is the one rule the CHECK constraint does not duplicate.
	got := issues(t, Validate([]Input{
		in("tokopedia", "https://www.tokopedia.com@attacker.example/acme", nil),
	}))
	if got["marketplace_links.0.url"] != "invalid_url" {
		t.Fatalf("issues = %v, want invalid_url for a userinfo URL", got)
	}
}

func TestControlCharactersAndWhitespaceInURLAreRejected(t *testing.T) {
	// Browsers strip tabs and newlines from a URL before dereferencing it, so a
	// scheme can be smuggled across them wherever a prefix check runs first.
	// Rejecting the characters removes the class rather than the instance.
	cases := map[string]string{
		"tab inside scheme": "ht\ttps://www.tokopedia.com/acme",
		"newline inside":    "https://www.tokopedia.com/a\nb",
		"carriage return":   "https://www.tokopedia.com/a\rb",
		"NUL":               "https://www.tokopedia.com/a\x00b",
		"DEL":               "https://www.tokopedia.com/a\x7fb",
		"space inside":      "https://www.tokopedia.com/a b",
		"tab after prefix":  "https://www.tokopedia.com/\tacme",
	}
	for name, raw := range cases {
		t.Run(name, func(t *testing.T) {
			got := issues(t, Validate([]Input{in("other", raw, nil)}))
			if got["marketplace_links.0.url"] != "invalid_url" {
				t.Fatalf("issues = %v, want invalid_url", got)
			}
		})
	}
}

func TestSurroundingWhitespaceIsTrimmedNotRejected(t *testing.T) {
	links := []Input{in("shopee", "  https://shopee.co.id/acme/tee\n", nil)}
	if err := Validate(links); err != nil {
		t.Fatalf("a padded URL was rejected: %+v", err)
	}
	if links[0].URL != "https://shopee.co.id/acme/tee" {
		t.Fatalf("url = %q, want the trimmed form", links[0].URL)
	}
}

func TestEmptyURLIsRequired(t *testing.T) {
	got := issues(t, Validate([]Input{in("shopee", "   ", nil)}))
	if got["marketplace_links.0.url"] != "required" {
		t.Fatalf("issues = %v, want required", got)
	}
}

// ---------------------------------------------------------------------------
// MKT-T04 — length
// ---------------------------------------------------------------------------

func TestMKTT04OverLengthURLIsRejected(t *testing.T) {
	long := "https://www.tokopedia.com/acme/" + strings.Repeat("a", 2048)
	got := issues(t, Validate([]Input{in("tokopedia", long, nil)}))
	if got["marketplace_links.0.url"] != "too_long" {
		t.Fatalf("issues = %v, want too_long", got)
	}

	// Exactly at the ceiling is accepted, so the bound is inclusive in both layers.
	const prefix = "https://www.tokopedia.com/"
	exact := prefix + strings.Repeat("a", MaxURLChars-len(prefix))
	if err := Validate([]Input{in("tokopedia", exact, nil)}); err != nil {
		t.Fatalf("a %d-character URL was rejected: %+v", MaxURLChars, err)
	}
}

func TestLengthIsCountedInCharactersNotBytes(t *testing.T) {
	// The matching CHECK is char_length(url) BETWEEN 12 AND 2048, and Postgres
	// char_length counts CHARACTERS. Counting bytes here would let this URL — 14
	// bytes, 11 characters — pass validation and then violate the CHECK as a 500.
	got := issues(t, Validate([]Input{in("other", "https://ääa", nil)}))
	if got["marketplace_links.0.url"] != "invalid_url" {
		t.Fatalf("issues = %v; a sub-minimum multibyte URL must not reach SQL", got)
	}

	// And the upper bound the same way: 2049 multibyte characters is over the
	// ceiling even though nothing about its byte count is informative.
	over := "https://x.test/" + strings.Repeat("ä", MaxURLChars)
	if got := issues(t, Validate([]Input{in("other", over, nil)})); got["marketplace_links.0.url"] != "too_long" {
		t.Fatalf("issues = %v, want too_long", got)
	}
}

func TestOverLengthNonHTTPSURLReadsAsMustBeHTTPS(t *testing.T) {
	// The scheme check runs BEFORE the length check, so the message names the
	// problem the user can act on rather than a consequence of it.
	long := "http://www.tokopedia.com/acme/" + strings.Repeat("a", 3000)
	got := issues(t, Validate([]Input{in("tokopedia", long, nil)}))
	if got["marketplace_links.0.url"] != "must_be_https" {
		t.Fatalf("issues = %v, want must_be_https", got)
	}
}

// ---------------------------------------------------------------------------
// The marketplace enum
// ---------------------------------------------------------------------------

func TestMarketplaceEnum(t *testing.T) {
	if len(Marketplaces) != 8 {
		t.Fatalf("Marketplaces has %d members, want 8", len(Marketplaces))
	}
	for _, m := range Marketplaces {
		if !m.Valid() {
			t.Errorf("%q is in Marketplaces but not Valid()", m)
		}
	}
	for _, m := range []Marketplace{"", "Tokopedia", "etsy", "tiktok-shop", "OTHER"} {
		if m.Valid() {
			t.Errorf("%q reports Valid()", m)
		}
	}
}

func TestMissingAndUnknownMarketplace(t *testing.T) {
	got := issues(t, Validate([]Input{
		in("", "https://shopee.co.id/acme/tee", nil),
		in("etsy", "https://www.etsy.com/listing/1", nil),
	}))
	if got["marketplace_links.0.marketplace"] != "required" {
		t.Errorf("issues = %v, want marketplace_links.0.marketplace: required", got)
	}
	if got["marketplace_links.1.marketplace"] != "unsupported_value" {
		t.Errorf("issues = %v, want marketplace_links.1.marketplace: unsupported_value", got)
	}
}

// MKT-T05 at the validator: nothing about `marketplace` is unique per product.
func TestMKTT05SameMarketplaceTwiceIsValid(t *testing.T) {
	if err := Validate([]Input{
		in("shopee", "https://shopee.co.id/acme/store-one", str("Store One")),
		in("shopee", "https://shopee.co.id/acme/store-two", str("Store Two")),
	}); err != nil {
		t.Fatalf("two Shopee storefronts rejected: %+v", err)
	}
}

// ---------------------------------------------------------------------------
// label
// ---------------------------------------------------------------------------

func TestLabelEmptyFormsAllNormaliseToNil(t *testing.T) {
	// Omitted, null and "" all mean "no label" and store NULL, so "empty" has one
	// representation and the renderer's `label?.trim() || fallback` has one branch.
	for name, label := range map[string]*string{
		"omitted / null": nil,
		"empty string":   str(""),
		"whitespace":     str("   \t "),
	} {
		t.Run(name, func(t *testing.T) {
			links := []Input{in("lazada", "https://www.lazada.co.id/products/x", label)}
			if err := Validate(links); err != nil {
				t.Fatalf("rejected: %+v", err)
			}
			if links[0].Label != nil {
				t.Fatalf("label = %q, want nil", *links[0].Label)
			}
		})
	}
}

func TestLabelIsTrimmedBeforeTheLengthCheck(t *testing.T) {
	padded := "  " + strings.Repeat("x", MaxLabelChars) + "  "
	links := []Input{in("blibli", "https://www.blibli.com/p/x", str(padded))}
	if err := Validate(links); err != nil {
		t.Fatalf("an 80-character label with padding was rejected: %+v", err)
	}
	if links[0].Label == nil || *links[0].Label != strings.Repeat("x", MaxLabelChars) {
		t.Fatalf("label = %v, want the trimmed 80-character form", links[0].Label)
	}
}

func TestLabelTooLong(t *testing.T) {
	got := issues(t, Validate([]Input{
		in("blibli", "https://www.blibli.com/p/x", str(strings.Repeat("x", MaxLabelChars+1))),
	}))
	if got["marketplace_links.0.label"] != "too_long" {
		t.Fatalf("issues = %v, want too_long", got)
	}
}

func TestLabelControlCharactersAreRejected(t *testing.T) {
	got := issues(t, Validate([]Input{
		in("bukalapak", "https://www.bukalapak.com/p/x", str("Official\x00Store")),
	}))
	if got["marketplace_links.0.label"] != "unsupported_value" {
		t.Fatalf("issues = %v, want unsupported_value", got)
	}
}

func TestLabelMarkupIsStoredVerbatimAndNotSanitised(t *testing.T) {
	// A label is PLAIN TEXT with no markup semantics: it is rendered as a React
	// text child, which HTML-escapes it. The server must not acquire a sanitiser
	// here — the product description has one because it is rich text, a label is
	// not — and it must not silently rewrite what the tenant typed.
	payload := `<img src=x onerror=alert(1)>`
	links := []Input{in("other", "https://shop.example/p/1", str(payload))}
	if err := Validate(links); err != nil {
		t.Fatalf("rejected: %+v", err)
	}
	if links[0].Label == nil || *links[0].Label != payload {
		t.Fatalf("label = %v, want the verbatim text", links[0].Label)
	}
}

// ---------------------------------------------------------------------------
// Field paths and multi-issue reporting
// ---------------------------------------------------------------------------

func TestEveryBadItemIsReportedInOneResponseWithDotIndexedPaths(t *testing.T) {
	got := issues(t, Validate([]Input{
		in("tokopedia", "http://www.tokopedia.com/a", nil),
		in("shopee", "https://shopee.co.id/acme/tee", nil),
		in("lazada", "https://www.lazada.co.id/p/x", str(strings.Repeat("y", 200))),
	}))
	want := map[string]string{
		"marketplace_links.0.url":   "must_be_https",
		"marketplace_links.2.label": "too_long",
	}
	for field, issue := range want {
		if got[field] != issue {
			t.Errorf("issues[%q] = %q, want %q (all: %v)", field, got[field], issue, got)
		}
	}
	if len(got) != len(want) {
		t.Errorf("issues = %v, want exactly %v — the valid item must not be reported", got, want)
	}
	// Dots, not brackets: useApiFormErrors hands details[].field straight to
	// react-hook-form's setError, whose useFieldArray paths are dot-indexed.
	for field := range got {
		if strings.ContainsAny(field, "[]") {
			t.Errorf("field %q uses bracket notation", field)
		}
	}
}

// ---------------------------------------------------------------------------
// Decoding
// ---------------------------------------------------------------------------

func TestInputRejectsEveryKeyBeyondTheThree(t *testing.T) {
	// Accepting a field that is thrown away is how a client comes to believe it can
	// pin an id or reorder by integer. `web.Decode`'s DisallowUnknownFields does NOT
	// reach here — see Input.UnmarshalJSON — so this rejection is the package's own.
	for name, body := range map[string]string{
		"id":          `{"marketplace":"shopee","url":"https://shopee.co.id/a","id":"6f1c"}`,
		"position":    `{"marketplace":"shopee","url":"https://shopee.co.id/a","position":3}`,
		"product_id":  `{"marketplace":"shopee","url":"https://shopee.co.id/a","product_id":"x"}`,
		"org":         `{"marketplace":"shopee","url":"https://shopee.co.id/a","organization_id":"x"}`,
		"a typo":      `{"marketplace":"shopee","urls":"https://shopee.co.id/a"}`,
		"created_at":  `{"marketplace":"shopee","url":"https://shopee.co.id/a","created_at":"now"}`,
		"nested slip": `{"marketplace":"shopee","url":"https://shopee.co.id/a","Position":3}`,
	} {
		t.Run(name, func(t *testing.T) {
			var got Input
			err := json.Unmarshal([]byte(body), &got)
			if err == nil {
				t.Fatalf("%s was accepted and silently discarded", name)
			}
			// The text is the one web.decodeError already recognises, so the API
			// answers 400 {field, issue:"unknown_field"} with no change to web.
			if !strings.HasPrefix(err.Error(), `json: unknown field "marketplace_links.`) {
				t.Fatalf("err = %v, want a marketplace_links-prefixed unknown field", err)
			}
		})
	}

	t.Run("the three real keys decode", func(t *testing.T) {
		var got Input
		if err := json.Unmarshal(
			[]byte(`{"marketplace":"shopee","label":"Shop","url":"https://shopee.co.id/a"}`),
			&got); err != nil {
			t.Fatalf("a well-formed link was rejected: %v", err)
		}
		if got.Marketplace != Shopee || got.URL != "https://shopee.co.id/a" ||
			got.Label == nil || *got.Label != "Shop" {
			t.Fatalf("decoded = %+v", got)
		}
	})

	t.Run("a null label decodes to nil", func(t *testing.T) {
		var got Input
		if err := json.Unmarshal(
			[]byte(`{"marketplace":"shopee","label":null,"url":"https://shopee.co.id/a"}`),
			&got); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if got.Label != nil {
			t.Fatalf("label = %q, want nil", *got.Label)
		}
	})
}

func TestValidateKeepsGoodItemsUntouched(t *testing.T) {
	links := []Input{in("tiktok_shop", "https://www.tiktok.com/@acme/x", str("TikTok"))}
	if err := Validate(links); err != nil {
		t.Fatalf("rejected: %+v", err)
	}
	if links[0].Marketplace != TikTokShop || links[0].URL != "https://www.tiktok.com/@acme/x" ||
		links[0].Label == nil || *links[0].Label != "TikTok" {
		t.Fatalf("a valid item was rewritten: %+v", links[0])
	}
}
