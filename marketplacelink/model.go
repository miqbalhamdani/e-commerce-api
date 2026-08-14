// Package marketplacelink owns the outbound marketplace links attached to a
// product (PRD §4.7, migration 0013): the enum, the wire shapes, the validator
// and the tx-scoped SQL.
//
// ===========================================================================
// THE SERVER NEVER DEREFERENCES A STORED MARKETPLACE URL.
//
// No preview fetch, no reachability probe, no OG scrape, no favicon, no
// link-health crawl, in any process — API, worker, exporter, importer, admin
// console. A stored URL is a string that travels database -> JSON -> browser,
// parsed exactly once, by net/url.Parse in Validate, which performs no I/O and
// no DNS resolution.
//
// This package therefore imports NO HTTP client, NO net.Dial and NO resolver,
// and tests/no_outbound_fetch_test.go asserts that mechanically — over this
// package's whole import set, so adding an import here is a deliberate,
// reviewed act. The https-only rule below is a DIFFERENT defence, for a
// different threat: it protects the href a browser renders. It is not an SSRF
// control, because https://127.0.0.1/, https://169.254.169.254/ and
// https://billing.internal.svc/ all satisfy it.
// ===========================================================================
//
// Layering. There is no handler.go, because there are no routes: links are a
// replace-set field on the product payload, written by POST /v1/products and
// PATCH /v1/products/{id}, read by the GETs, copied by
// POST /v1/products/{id}/duplicate and removed by FK cascade on DELETE. Every
// function in store.go takes the CALLER'S pgx.Tx and none opens one: a link
// replacement must commit or roll back with the product write, and
// db.WithTenantTx does not nest.
//
// Dependency direction: marketplacelink -> feature, web. product ->
// marketplacelink. Nothing the other way.
package marketplacelink

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/escape/e-commerce-api/feature"
	"github.com/escape/e-commerce-api/web"
)

func init() {
	// The number the platform-admin console quotes back when an operator is
	// about to switch the module off: "88 marketplace links will be hidden but
	// kept" (docs/04 §509).
	//
	// BlocksDisable is deliberately UNSET. Links hide freely; variants is the
	// only module that blocks a disable (FEAT-T06). Disabling keeps the rows and
	// stops serving them, which is exactly what "hidden but kept" promises, and
	// re-enabling restores the links unchanged.
	//
	// The count is unqualified — every link row in the tenant, including links on
	// archived products. Nothing reconciles it against a plan quota because links
	// have no quota: the 8-per-product ceiling is fixed and no plan raises it.
	feature.RegisterUsage(feature.MarketplaceLinks, feature.Counter{
		Label: "links",
		Table: "product_marketplace_links",
		Query: `select count(*) from product_marketplace_links`,
	})
}

// MaxLinks is the fixed ceiling on links per product.
//
// It is NOT a plan limit and never appears in plans.json. No plan raises it, so
// exceeding it is 422 LIMIT_EXCEEDED and MUST NEVER render the upgrade modal.
// The database enforces it independently: CHECK (position BETWEEN 0 AND 7) plus
// UNIQUE (product_id, position) is exactly 8 slots.
const MaxLinks = 8

// URL length bounds, in CHARACTERS — not bytes.
//
// The matching CHECK is `char_length(url) BETWEEN 12 AND 2048`, and Postgres
// char_length counts characters. Counting bytes here would let a short
// multibyte URL pass validation and then violate the CHECK as a 500. Twelve is
// the shortest possible https URL with a host: "https://a.bc".
const (
	MinURLChars   = 12
	MaxURLChars   = 2048
	MaxLabelChars = 80
)

// Marketplace mirrors the `marketplace` Postgres enum.
//
// It is a TENANT-ASSERTED CLASSIFICATION, NOT A VERIFIED FACT. Nothing checks
// that a `tokopedia` link points at a Tokopedia domain, and nothing can: the
// server would have to fetch the URL to know. Consequently no surface may
// present the value as verified — no "Verified store" wording, no checkmark and
// no marketplace logo, because a logo is a trust signal for trust that was
// never established (and sourcing a favicon would itself be an outbound request
// to a tenant-supplied host).
type Marketplace string

// The complete set. `other` is the escape hatch that keeps the enum honest: a
// tenant listing somewhere we do not enumerate picks `other` rather than
// misfiling under a brand name. It must NOT render as a marketplace name — the
// client's fallback chain is label -> known display name -> hostname, and for
// `other` the middle rung is deliberately absent.
const (
	Tokopedia  Marketplace = "tokopedia"
	Shopee     Marketplace = "shopee"
	Lazada     Marketplace = "lazada"
	TikTokShop Marketplace = "tiktok_shop"
	Blibli     Marketplace = "blibli"
	Bukalapak  Marketplace = "bukalapak"
	Amazon     Marketplace = "amazon"
	Other      Marketplace = "other"
)

// Marketplaces is the enum in picker order. Exported so the enum-drift test and
// any consumer enumerate from one list rather than a second copy.
var Marketplaces = []Marketplace{
	Tokopedia, Shopee, Lazada, TikTokShop, Blibli, Bukalapak, Amazon, Other,
}

// Valid reports whether m is one of the eight members.
func (m Marketplace) Valid() bool {
	for _, k := range Marketplaces {
		if k == m {
			return true
		}
	}
	return false
}

// Link is one stored link as it appears on the wire.
//
// `position` is server-assigned, contiguous 0..n-1, and appears in RESPONSES
// ONLY — it is never an input. Ordering in the array is always by position, so
// a client that ignores the field still renders the authored order.
//
// Ids are NOT STABLE ACROSS A REPLACE: editing one label re-issues ids for
// every link on that product, because the replace-set deletes and re-inserts.
// `id` exists so a rendered list has a React key and a debug handle; nothing may
// depend on its stability (see the contract's known limitations).
type Link struct {
	ID          uuid.UUID   `json:"id"`
	Marketplace Marketplace `json:"marketplace"`
	Label       *string     `json:"label"`
	URL         string      `json:"url"`
	Position    int         `json:"position"`
}

// Input is one submitted link. EXACTLY THREE KEYS.
//
// `id` and `position` are not accepted: either is a
// 400 {field:"marketplace_links.id", issue:"unknown_field"}, so a client cannot
// pin an id or reorder by integer. Array order is the only ordering channel.
// The rejection comes from UnmarshalJSON below, NOT from web.Decode — read that
// comment before assuming the outer decoder covers this.
type Input struct {
	Marketplace Marketplace `json:"marketplace"`
	// Label is optional: omitted, null and "" all mean "no label" and store NULL,
	// so "empty" has exactly one representation in the database and the renderer's
	// `label?.trim() || fallback` has exactly one branch.
	Label *string `json:"label"`
	URL   string  `json:"url"`
}

// inputFields is Input without the custom unmarshaller, to decode into.
type inputFields Input

// UnmarshalJSON rejects any key other than the three above.
//
// THIS METHOD EXISTS BECAUSE web.Decode's DisallowUnknownFields DOES NOT REACH
// HERE, and the design assumed it did.
//
// The product DTO field is `Optional[[]Input]`, and Optional's own
// UnmarshalJSON calls json.Unmarshal on its Value — a FRESH call, with none of
// the outer decoder's settings. So an outer DisallowUnknownFields stops applying
// at the first Optional boundary. (Variants is unaffected: its input is a plain
// `*[]VariantInput`, which the outer decoder still owns.)
//
// Without this method `{"marketplace":"shopee","url":"…","position":3}` would be
// accepted and the position silently discarded — and accepting a field that is
// thrown away is how a client comes to believe it can pin an id or reorder by
// integer. Array order is the only ordering channel, and this is what makes that
// true rather than merely documented.
//
// The error text deliberately matches what encoding/json produces, so
// web.decodeError's existing branch renders the ordinary
// `400 {field, issue:"unknown_field"}` with no change to web.
func (in *Input) UnmarshalJSON(b []byte) error {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	var fields inputFields
	if err := dec.Decode(&fields); err != nil {
		if name, ok := unknownFieldName(err); ok {
			return fmt.Errorf("json: unknown field %q", "marketplace_links."+name)
		}
		return err
	}
	*in = Input(fields)
	return nil
}

func unknownFieldName(err error) (string, bool) {
	const prefix = `json: unknown field `
	msg := err.Error()
	if !strings.HasPrefix(msg, prefix) {
		return "", false
	}
	return strings.Trim(strings.TrimPrefix(msg, prefix), `"`), true
}

// CodeLimitExceeded is the canonical code for a FIXED ceiling that no plan
// raises. Declared here next to the DTO exactly as product, brand and curation
// declare their own copies.
//
// 402 PLAN_LIMIT_REACHED means "your plan won't allow more, talk to us"; 422
// LIMIT_EXCEEDED means "no plan raises this ceiling". IT MUST NEVER RENDER THE
// UPGRADE MODAL, and its details carry NO `used` and NO `plan` — those are 402
// fields, and a client that saw them might route this into its upgrade path.
const CodeLimitExceeded web.ErrorCode = "LIMIT_EXCEEDED"

// ErrLimit is the 8-link ceiling.
type ErrLimit struct {
	Limit int
	Given int
}

func (e *ErrLimit) Error() string {
	return fmt.Sprintf("marketplace_links exceeds the fixed limit of %d (given %d)", e.Limit, e.Given)
}

// APIError renders the 422. The details shape is {field, limit, given} — the
// same shape variants' two ceilings use (variants-contract.md §4), so one client
// branch handles every LIMIT_EXCEEDED in the API.
func (e *ErrLimit) APIError() *web.APIError {
	return &web.APIError{
		Status:  http.StatusUnprocessableEntity,
		Code:    CodeLimitExceeded,
		Message: fmt.Sprintf("At most %d marketplace links are allowed per product.", e.Limit),
		Details: map[string]any{
			"field": "marketplace_links",
			"limit": e.Limit,
			"given": e.Given,
		},
	}
}

// Validate checks a submitted replace-set and normalises it in place.
//
// Order is fixed and load-bearing:
//
//  1. CARDINALITY FIRST, before any per-item work. A 10,000-entry array costs
//     one length check, not 10,000 URL parses.
//  2. Then every item, collecting EVERY issue in array order, so a form with
//     three bad URLs marks all three rather than making the user submit three
//     times.
//
// Validate(nil) and Validate([]) are both nil: clearing the set is always valid.
//
// The FEATURE GATE RUNS BEFORE THIS, in the product handler
// (web.RejectDisabledFields), so a caller with the module off learns nothing
// about which of their links was malformed.
//
// Field paths are DOT-INDEXED — `marketplace_links.0.url`, never
// `marketplace_links[0].url`. useApiFormErrors hands details[].field straight to
// react-hook-form's setError, and RHF's useFieldArray paths are dot-indexed.
// CHEATSHEET-api-conventions.md records the convention; this feature set the
// precedent and variants follows it.
func Validate(in []Input) *web.APIError {
	if len(in) > MaxLinks {
		return (&ErrLimit{Limit: MaxLinks, Given: len(in)}).APIError()
	}

	var issues []web.FieldIssue
	for i := range in {
		item := &in[i]
		path := func(field string) string {
			return fmt.Sprintf("marketplace_links.%d.%s", i, field)
		}

		if !item.Marketplace.Valid() {
			issue := "unsupported_value"
			if item.Marketplace == "" {
				issue = "required"
			}
			issues = append(issues, web.FieldIssue{Field: path("marketplace"), Issue: issue})
		}

		// Label: "" and null are one thing. Trimmed BEFORE the length check, so
		// the bound is on what gets stored.
		if item.Label != nil {
			trimmed := strings.TrimSpace(*item.Label)
			if trimmed == "" {
				item.Label = nil
			} else {
				if utf8.RuneCountInString(trimmed) > MaxLabelChars {
					issues = append(issues, web.FieldIssue{Field: path("label"), Issue: "too_long"})
				}
				// A label is PLAIN TEXT with no markup semantics anywhere: it is
				// rendered as a React text child, which HTML-escapes it, and it must
				// never acquire a sanitiser (the product description has one because
				// it is rich text; a label is not). Control characters are refused
				// rather than stripped, so the class is removed instead of an
				// instance.
				if hasControlChar(trimmed) {
					issues = append(issues, web.FieldIssue{Field: path("label"), Issue: "unsupported_value"})
				}
				item.Label = &trimmed
			}
		}

		item.URL = strings.TrimSpace(item.URL)
		if issue := checkURL(item.URL); issue != "" {
			issues = append(issues, web.FieldIssue{Field: path("url"), Issue: issue})
		}
	}

	if len(issues) == 0 {
		return nil
	}
	return web.Validation("One or more marketplace links are not valid.", issues...)
}

// checkURL returns the machine issue string, or "" when the URL is acceptable.
//
// NOTHING IS NORMALISED. `HTTPS://x.com` is REJECTED, not lowercased: the
// mkt_url_https CHECK is case-sensitive, and a validator that normalises means
// the two layers disagree about what was checked. Rejection is one rule in both
// layers.
//
// net/url.Parse is the only parse this value ever gets, and it performs NO I/O
// and NO DNS resolution.
func checkURL(raw string) string {
	if raw == "" {
		return "required"
	}
	// Control characters and whitespace ANYWHERE, not only at the start.
	// Browsers strip tabs and newlines from a URL before dereferencing it, so a
	// scheme can be smuggled across them wherever a prefix check runs first.
	if hasControlChar(raw) || strings.ContainsAny(raw, " \t\r\n") {
		return "invalid_url"
	}

	// THE SCHEME RULE IS A LITERAL, CASE-SENSITIVE PREFIX ON THE RAW STRING, and
	// deliberately NOT `url.Parse(raw).Scheme == "https"`.
	//
	// net/url LOWERCASES the scheme it reports, so `HTTPS://x.example/` parses with
	// Scheme == "https" and would pass a parse-based comparison — while the
	// mkt_url_https CHECK is `url ~ '^https://'`, which is case-sensitive and
	// refuses it. That disagreement is a 500 waiting to happen, and the design's
	// claim that HTTPS:// "lands on must_be_https" is only true of the prefix form.
	// One rule, byte-identical in both layers.
	//
	// This is also where http://, javascript:, data:, the protocol-relative
	// //evil.example/path and a bare `example.com` all land.
	if !strings.HasPrefix(raw, "https://") {
		return "must_be_https"
	}

	u, err := url.Parse(raw)
	if err != nil {
		return "invalid_url"
	}
	if u.Host == "" {
		return "invalid_url"
	}
	// Userinfo is refused. https://www.tokopedia.com@attacker.example/ passes a
	// naive prefix check and renders as a plausible Tokopedia link while
	// resolving to attacker.example. This is the one rule the CHECK constraint
	// does not duplicate.
	if u.User != nil {
		return "invalid_url"
	}
	// LAST, so a 3 KB `http://…` still reads as must_be_https rather than as a
	// length problem. Characters, not bytes: the CHECK constraint counts
	// characters, and counting bytes here would let a short multibyte URL pass
	// validation and then violate the CHECK as a 500.
	//
	// DIVERGENCE from the design table, which mapped BOTH bounds to `too_long`:
	// below the minimum is `invalid_url`, because "https://a.b" is not long.
	switch n := utf8.RuneCountInString(raw); {
	case n < MinURLChars:
		return "invalid_url"
	case n > MaxURLChars:
		return "too_long"
	}
	return ""
}

// hasControlChar reports a C0 control character or DEL anywhere in s.
func hasControlChar(s string) bool {
	return strings.ContainsFunc(s, func(r rune) bool {
		return r < 0x20 || r == 0x7f
	})
}
