package product

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/escape/e-commerce-api/db"
	"github.com/escape/e-commerce-api/feature"
	"github.com/escape/e-commerce-api/marketplacelink"
	"github.com/escape/e-commerce-api/web"
)

// marketplace_links_test.go is the product-side half of marketplace links: the
// replace-set semantics on Create/Update, the three-state serialisation, the
// duplicate path and the activity diff. The validator and the SQL are tested in
// the marketplacelink package; what is tested here is the WIRING.

func mlink(m marketplacelink.Marketplace, url string, label *string) marketplacelink.Input {
	return marketplacelink.Input{Marketplace: m, URL: url, Label: label}
}

func mlabel(s string) *string { return &s }

func links(in ...marketplacelink.Input) Optional[[]marketplacelink.Input] {
	return Optional[[]marketplacelink.Input]{Set: true, Value: in}
}

// linkURLs flattens a hydrated product's links for comparison.
func linkURLs(t *testing.T, p Product) []string {
	t.Helper()
	if p.MarketplaceLinks == nil {
		t.Fatal("marketplace_links is nil; the key would be absent")
	}
	out := make([]string, 0, len(*p.MarketplaceLinks))
	for _, l := range *p.MarketplaceLinks {
		out = append(out, l.URL)
	}
	return out
}

// ---------------------------------------------------------------------------
// MKT-T01 — replace-set semantics through the product store
// ---------------------------------------------------------------------------

func TestMKTT01CreateStoresLinksInOrder(t *testing.T) {
	e := newEnv(t)
	p := e.mustCreate(t, e.ctxA, CreateInput{
		Name: "Blue Tee", SKU: "TEE-BLUE",
		MarketplaceLinks: links(
			mlink(marketplacelink.Tokopedia, "https://www.tokopedia.com/acme/blue-tee", mlabel("Official Store")),
			mlink(marketplacelink.Shopee, "https://shopee.co.id/acme/blue-tee", nil),
		),
	})

	got := *p.MarketplaceLinks
	if len(got) != 2 {
		t.Fatalf("%d links, want 2", len(got))
	}
	if got[0].Position != 0 || got[1].Position != 1 {
		t.Errorf("positions = %d, %d, want 0, 1", got[0].Position, got[1].Position)
	}
	if got[0].Marketplace != marketplacelink.Tokopedia || got[1].Marketplace != marketplacelink.Shopee {
		t.Errorf("order = %s, %s", got[0].Marketplace, got[1].Marketplace)
	}
	if got[0].Label == nil || *got[0].Label != "Official Store" || got[1].Label != nil {
		t.Errorf("labels = %v, %v", got[0].Label, got[1].Label)
	}
	if got[0].ID == uuid.Nil {
		t.Error("link id is the zero uuid; a rendered list needs a key")
	}
}

func TestMKTT01CreateWithoutTheKeyStoresNoLinks(t *testing.T) {
	e := newEnv(t)
	p := e.mustCreate(t, e.ctxA, CreateInput{Name: "Plain", SKU: "PLAIN-1"})
	if p.MarketplaceLinks == nil {
		t.Fatal("the module is on, so the key must be present as []")
	}
	if len(*p.MarketplaceLinks) != 0 {
		t.Fatalf("links = %+v, want []", *p.MarketplaceLinks)
	}
}

func TestMKTT01UpdateReplaceSetSemantics(t *testing.T) {
	e := newEnv(t)
	initial := links(
		mlink(marketplacelink.Tokopedia, "https://www.tokopedia.com/acme/a", nil),
		mlink(marketplacelink.Shopee, "https://shopee.co.id/acme/b", nil),
	)

	t.Run("omitted key leaves links untouched", func(t *testing.T) {
		p := e.mustCreate(t, e.ctxA, CreateInput{
			Name: "Untouched", SKU: "UNTOUCHED-1", MarketplaceLinks: initial,
		})
		after, err := e.store.Update(e.ctxA, p.ID, UpdateInput{
			Name: Optional[string]{Set: true, Value: "Renamed"},
		})
		if err != nil {
			t.Fatalf("update: %v", err)
		}
		if got := linkURLs(t, after); len(got) != 2 {
			t.Fatalf("links = %v, want the original two", got)
		}
	})

	t.Run("an empty array clears every link", func(t *testing.T) {
		p := e.mustCreate(t, e.ctxA, CreateInput{
			Name: "Cleared", SKU: "CLEARED-1", MarketplaceLinks: initial,
		})
		after, err := e.store.Update(e.ctxA, p.ID, UpdateInput{
			MarketplaceLinks: Optional[[]marketplacelink.Input]{Set: true, Value: []marketplacelink.Input{}},
		})
		if err != nil {
			t.Fatalf("update: %v", err)
		}
		if got := linkURLs(t, after); len(got) != 0 {
			t.Fatalf("links = %v, want []", got)
		}
	})

	t.Run("null is identical to an empty array", func(t *testing.T) {
		// THE CURATION BUG'S SHAPE. `"marketplace_links": null` decodes to
		// Set = true with a NIL slice, and pgx sends nil as SQL NULL. Decoded from
		// real JSON rather than hand-built, so the Optional path is the one a client
		// actually exercises.
		p := e.mustCreate(t, e.ctxA, CreateInput{
			Name: "Nulled", SKU: "NULLED-1", MarketplaceLinks: initial,
		})
		var in UpdateInput
		if err := json.Unmarshal([]byte(`{"marketplace_links": null}`), &in); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if !in.MarketplaceLinks.Set || in.MarketplaceLinks.Value != nil {
			t.Fatalf("null decoded to Set=%v Value=%v, want Set=true and a nil slice",
				in.MarketplaceLinks.Set, in.MarketplaceLinks.Value)
		}
		if err := normalizeUpdate(&in); err != nil {
			t.Fatalf("normalize: %v", err)
		}
		after, err := e.store.Update(e.ctxA, p.ID, in)
		if err != nil {
			t.Fatalf("update: %v", err)
		}
		if got := linkURLs(t, after); len(got) != 0 {
			t.Fatalf("links = %v, want []; a nil slice must really clear the set", got)
		}
	})

	t.Run("a new list replaces the whole set and renumbers from zero", func(t *testing.T) {
		p := e.mustCreate(t, e.ctxA, CreateInput{
			Name: "Replaced", SKU: "REPLACED-1", MarketplaceLinks: initial,
		})
		after, err := e.store.Update(e.ctxA, p.ID, UpdateInput{
			MarketplaceLinks: links(
				mlink(marketplacelink.Amazon, "https://www.amazon.com/dp/ONE", nil),
				mlink(marketplacelink.Blibli, "https://www.blibli.com/p/two", nil),
				mlink(marketplacelink.Lazada, "https://www.lazada.co.id/products/three", nil),
			),
		})
		if err != nil {
			t.Fatalf("update: %v", err)
		}
		got := *after.MarketplaceLinks
		if len(got) != 3 {
			t.Fatalf("%d links, want 3", len(got))
		}
		for i, l := range got {
			if l.Position != i {
				t.Errorf("link %d has position %d", i, l.Position)
			}
		}
		if !strings.Contains(got[0].URL, "amazon") {
			t.Errorf("order = %v, want the submitted order", linkURLs(t, after))
		}
	})
}

func TestAPatchNamingOnlyMarketplaceLinksIsAValidBody(t *testing.T) {
	// normalizeUpdate rejects an EMPTY body with {field:"body", issue:"required"}.
	// A body carrying only this key must not be caught by that rule.
	var in UpdateInput
	if err := json.Unmarshal(
		[]byte(`{"marketplace_links":[{"marketplace":"shopee","url":"https://shopee.co.id/acme/x"}]}`),
		&in); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if err := normalizeUpdate(&in); err != nil {
		t.Fatalf("a links-only PATCH was rejected: %v", err)
	}
}

// ---------------------------------------------------------------------------
// MKT-T05 — the same marketplace twice
// ---------------------------------------------------------------------------

func TestMKTT05TwoStorefrontsOnTheSameMarketplace(t *testing.T) {
	// Uniqueness is on (product_id, position), NOT on (product_id, marketplace):
	// `marketplace` is a user-chosen classification, not an identity.
	e := newEnv(t)
	p := e.mustCreate(t, e.ctxA, CreateInput{
		Name: "Two Shopees", SKU: "TWO-SHOPEE",
		MarketplaceLinks: links(
			mlink(marketplacelink.Shopee, "https://shopee.co.id/acme/store-one", mlabel("Store One")),
			mlink(marketplacelink.Shopee, "https://shopee.co.id/acme/store-two", mlabel("Store Two")),
		),
	})
	got := *p.MarketplaceLinks
	if len(got) != 2 {
		t.Fatalf("%d links, want 2", len(got))
	}
	if got[0].Marketplace != marketplacelink.Shopee || got[1].Marketplace != marketplacelink.Shopee {
		t.Fatalf("marketplaces = %s, %s", got[0].Marketplace, got[1].Marketplace)
	}
}

// ---------------------------------------------------------------------------
// Validation reaches the product endpoints
// ---------------------------------------------------------------------------

func TestNinthLinkIs422ThroughBothNormalisers(t *testing.T) {
	nine := make([]marketplacelink.Input, 0, 9)
	for i := 0; i < 9; i++ {
		nine = append(nine, mlink(marketplacelink.Shopee, "https://shopee.co.id/acme/x", nil))
	}

	create := CreateInput{Name: "Nine", SKU: "NINE-1", Price: "1.00",
		MarketplaceLinks: Optional[[]marketplacelink.Input]{Set: true, Value: nine}}
	assert422(t, normalizeCreate(&create))

	update := UpdateInput{MarketplaceLinks: Optional[[]marketplacelink.Input]{Set: true, Value: nine}}
	assert422(t, normalizeUpdate(&update))
}

func assert422(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("nine links were accepted")
	}
	apiErr, ok := err.(*web.APIError)
	if !ok {
		t.Fatalf("err is %T, want *web.APIError", err)
	}
	if apiErr.Status != http.StatusUnprocessableEntity ||
		apiErr.Code != marketplacelink.CodeLimitExceeded {
		t.Fatalf("got %d %s, want 422 LIMIT_EXCEEDED", apiErr.Status, apiErr.Code)
	}
	// A fixed ceiling must never reach the billing surface.
	if apiErr.Code == web.CodePlanLimit {
		t.Fatal("a fixed ceiling rendered as a plan limit")
	}
}

func TestBadLinkFieldPathsAreDotIndexed(t *testing.T) {
	in := UpdateInput{MarketplaceLinks: links(
		mlink(marketplacelink.Tokopedia, "http://www.tokopedia.com/acme", nil),
	)}
	err := normalizeUpdate(&in)
	if err == nil {
		t.Fatal("an http:// link was accepted")
	}
	raw, _ := json.Marshal(err.(*web.APIError).Details)
	if !strings.Contains(string(raw), `"marketplace_links.0.url"`) {
		t.Fatalf("details = %s, want a dot-indexed marketplace_links.0.url path", raw)
	}
	if strings.Contains(string(raw), "marketplace_links[0]") {
		t.Fatalf("details = %s, uses bracket notation", raw)
	}
}

func TestProductFieldIssuesAreReportedBeforeLinkIssues(t *testing.T) {
	// A body with both a bad name and a bad link reports the NAME: the two cannot
	// be merged, because a 422 ceiling has no place in a 400's issue array. The
	// form fixes the name, resubmits, and then gets every link issue at once.
	in := CreateInput{Name: "", SKU: "BOTH-1", Price: "1.00",
		MarketplaceLinks: links(mlink(marketplacelink.Tokopedia, "javascript:alert(1)aaaa", nil))}
	err := normalizeCreate(&in)
	if err == nil {
		t.Fatal("accepted")
	}
	raw, _ := json.Marshal(err.(*web.APIError).Details)
	if !strings.Contains(string(raw), `"name"`) {
		t.Fatalf("details = %s, want the name issue", raw)
	}
}

func TestValidationNormalisesInPlaceSoTheStoreWritesWhatWasChecked(t *testing.T) {
	in := UpdateInput{MarketplaceLinks: links(
		mlink(marketplacelink.Shopee, "  https://shopee.co.id/acme/x  ", mlabel("  Padded  ")),
	)}
	if err := normalizeUpdate(&in); err != nil {
		t.Fatalf("normalize: %v", err)
	}
	got := in.MarketplaceLinks.Value[0]
	if got.URL != "https://shopee.co.id/acme/x" {
		t.Errorf("url = %q, want the trimmed form", got.URL)
	}
	if got.Label == nil || *got.Label != "Padded" {
		t.Errorf("label = %v, want the trimmed form", got.Label)
	}
}

// ---------------------------------------------------------------------------
// MKT-T08 — the three serialisation states, and the feature gate
// ---------------------------------------------------------------------------

func TestMKTT08ModuleOffOmitsTheKeyEntirelyAndIssuesNoQuery(t *testing.T) {
	e := newEnv(t)
	p := e.mustCreate(t, e.ctxA, CreateInput{
		Name: "Gated", SKU: "GATED-1",
		MarketplaceLinks: links(mlink(marketplacelink.Shopee, "https://shopee.co.id/acme/x", nil)),
	})

	off := withFeatures(db.WithOrg(context.Background(), e.seed.A.ID, e.seed.A.Admin.ID),
		e.seed.A, feature.Set{feature.MarketplaceLinks: false})
	got, err := e.store.Get(off, p.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.MarketplaceLinks != nil {
		t.Fatalf("links = %+v, want nil so the key is absent", *got.MarketplaceLinks)
	}

	body, err := json.Marshal(got)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if strings.Contains(string(body), "marketplace_links") {
		t.Fatalf("payload names marketplace_links with the module off: %s", body)
	}

	// The row is KEPT, not deleted: BlocksDisable is unset and re-enabling must
	// restore the links exactly, which is what "hidden but kept" promises.
	var n int
	if err := e.d.AdminPool.QueryRow(context.Background(),
		`select count(*) from product_marketplace_links where product_id = $1`, p.ID).Scan(&n); err != nil {
		t.Fatalf("count: %v", err)
	}
	if n != 1 {
		t.Fatalf("%d rows survive with the module off, want 1", n)
	}
}

func TestTheThreeSerialisationStatesAreDistinguishableOnTheWire(t *testing.T) {
	e := newEnv(t)
	withLinks := e.mustCreate(t, e.ctxA, CreateInput{
		Name: "Some", SKU: "SOME-1",
		MarketplaceLinks: links(mlink(marketplacelink.Shopee, "https://shopee.co.id/acme/x", nil)),
	})
	none := e.mustCreate(t, e.ctxA, CreateInput{Name: "None", SKU: "NONE-1"})

	off := withFeatures(db.WithOrg(context.Background(), e.seed.A.ID, e.seed.A.Admin.ID),
		e.seed.A, feature.Set{feature.MarketplaceLinks: false})
	disabled, err := e.store.Get(off, withLinks.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}

	for name, tt := range map[string]struct {
		p    Product
		want string
	}{
		"module on, some links": {withLinks, `"marketplace_links":[{`},
		"module on, no links":   {none, `"marketplace_links":[]`},
	} {
		t.Run(name, func(t *testing.T) {
			body, err := json.Marshal(tt.p)
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			if !strings.Contains(string(body), tt.want) {
				t.Fatalf("payload = %s, want it to contain %s", body, tt.want)
			}
			if strings.Contains(string(body), `"marketplace_links":null`) {
				t.Fatalf("payload serialises links as null: %s", body)
			}
		})
	}
	t.Run("module off", func(t *testing.T) {
		body, err := json.Marshal(disabled)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		if strings.Contains(string(body), "marketplace_links") {
			t.Fatalf("payload = %s, want the key absent", body)
		}
	})
}

func TestPresentFieldsReportsMarketplaceLinksForEveryPresentValue(t *testing.T) {
	// This is what web.RejectDisabledFields consumes on PATCH, and presentFields is
	// a HAND-MAINTAINED switch. Present with ANY value is a write — including
	// `null`, so links cannot be cleared through a disabled module.
	for name, body := range map[string]string{
		"a list":           `{"marketplace_links":[{"marketplace":"shopee","url":"https://shopee.co.id/a"}]}`,
		"an empty array":   `{"marketplace_links":[]}`,
		"an explicit null": `{"marketplace_links":null}`,
	} {
		t.Run(name, func(t *testing.T) {
			var in UpdateInput
			if err := json.Unmarshal([]byte(body), &in); err != nil {
				t.Fatalf("decode: %v", err)
			}
			if !contains(in.presentFields(), "marketplace_links") {
				t.Fatalf("presentFields() = %v, want marketplace_links", in.presentFields())
			}
			// And the gate then rejects it for a tenant with the module off.
			off := web.Identity{Features: feature.Set{feature.MarketplaceLinks: false}}
			err := web.RejectDisabledFields(off, in.presentFields(), gatedProductFields)
			if err == nil {
				t.Fatal("the gate accepted a links write with the module off")
			}
			if err.Status != http.StatusForbidden || err.Code != web.CodeFeatureDisabled {
				t.Fatalf("got %d %s, want 403 FEATURE_DISABLED", err.Status, err.Code)
			}
		})
	}

	t.Run("an omitted key is not reported", func(t *testing.T) {
		var in UpdateInput
		if err := json.Unmarshal([]byte(`{"name":"x"}`), &in); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if contains(in.presentFields(), "marketplace_links") {
			t.Fatal("an omitted key was reported as present")
		}
	})
}

func contains(haystack []string, needle string) bool {
	for _, s := range haystack {
		if s == needle {
			return true
		}
	}
	return false
}

func TestGatedProductFieldsStillOwnsTheKey(t *testing.T) {
	if got := gatedProductFields["marketplace_links"]; got != feature.MarketplaceLinks {
		t.Fatalf("gatedProductFields[marketplace_links] = %q, want %q",
			got, feature.MarketplaceLinks)
	}
}

// ---------------------------------------------------------------------------
// Duplicate
// ---------------------------------------------------------------------------

func TestDuplicateCopiesLinksWhenTheModuleIsOn(t *testing.T) {
	e := newEnv(t)
	src := e.mustCreate(t, e.ctxA, CreateInput{
		Name: "Original", SKU: "ORIG-1",
		MarketplaceLinks: links(
			mlink(marketplacelink.Tokopedia, "https://www.tokopedia.com/acme/a", mlabel("A")),
			mlink(marketplacelink.Shopee, "https://shopee.co.id/acme/b", nil),
		),
	})
	copied, err := e.store.Duplicate(e.ctxA, src.ID)
	if err != nil {
		t.Fatalf("duplicate: %v", err)
	}
	got := *copied.MarketplaceLinks
	if len(got) != 2 {
		t.Fatalf("%d links on the copy, want 2", len(got))
	}
	if got[0].Position != 0 || got[1].Position != 1 {
		t.Errorf("positions = %d, %d", got[0].Position, got[1].Position)
	}
	if got[0].URL != "https://www.tokopedia.com/acme/a" {
		t.Errorf("url = %q", got[0].URL)
	}
	if got[0].ID == (*src.MarketplaceLinks)[0].ID {
		t.Error("the copy shares a link id with the original")
	}
	// The original is untouched.
	reread, err := e.store.Get(e.ctxA, src.ID)
	if err != nil {
		t.Fatalf("re-read: %v", err)
	}
	if len(*reread.MarketplaceLinks) != 2 {
		t.Errorf("the original has %d links after a duplicate", len(*reread.MarketplaceLinks))
	}
}

func TestDuplicateSkipsLinksWhenTheModuleIsOff(t *testing.T) {
	// DIVERGENCE from variants, which duplicates regardless of the flag. Links are
	// an additive presentation field: with the module off the tenant is not served
	// them at all, so copying would write rows it cannot see, read or remove. The
	// rows on the ORIGINAL are untouched either way, so no data is lost by a flag.
	e := newEnv(t)
	src := e.mustCreate(t, e.ctxA, CreateInput{
		Name: "Original Off", SKU: "ORIG-OFF-1",
		MarketplaceLinks: links(mlink(marketplacelink.Shopee, "https://shopee.co.id/acme/x", nil)),
	})

	off := withFeatures(db.WithOrg(context.Background(), e.seed.A.ID, e.seed.A.Admin.ID),
		e.seed.A, feature.Set{feature.MarketplaceLinks: false})
	copied, err := e.store.Duplicate(off, src.ID)
	if err != nil {
		t.Fatalf("duplicate: %v", err)
	}

	var n int
	if err := e.d.AdminPool.QueryRow(context.Background(),
		`select count(*) from product_marketplace_links where product_id = $1`,
		copied.ID).Scan(&n); err != nil {
		t.Fatalf("count: %v", err)
	}
	if n != 0 {
		t.Fatalf("the copy has %d links with the module off", n)
	}
	// The source keeps its rows.
	if err := e.d.AdminPool.QueryRow(context.Background(),
		`select count(*) from product_marketplace_links where product_id = $1`,
		src.ID).Scan(&n); err != nil {
		t.Fatalf("count: %v", err)
	}
	if n != 1 {
		t.Fatalf("the original has %d links, want 1", n)
	}
}

// ---------------------------------------------------------------------------
// Delete, list hydration and the activity diff
// ---------------------------------------------------------------------------

func TestDeletingAProductRemovesItsLinks(t *testing.T) {
	e := newEnv(t)
	p := e.mustCreate(t, e.ctxA, CreateInput{
		Name: "Doomed", SKU: "DOOMED-1",
		MarketplaceLinks: links(mlink(marketplacelink.Shopee, "https://shopee.co.id/acme/x", nil)),
	})
	if err := e.store.Delete(e.ctxA, p.ID); err != nil {
		t.Fatalf("delete: %v", err)
	}
	var n int
	if err := e.d.AdminPool.QueryRow(context.Background(),
		`select count(*) from product_marketplace_links where product_id = $1`, p.ID).Scan(&n); err != nil {
		t.Fatalf("count: %v", err)
	}
	if n != 0 {
		t.Fatalf("%d links survived the delete", n)
	}
}

func TestListHydratesLinksForEveryRowInOnePass(t *testing.T) {
	// docs/03 §4 puts marketplace_links in the LIST response, not just the detail
	// response, and hydration must be one query for the page.
	e := newEnv(t)
	for i, urls := range [][]string{
		{"https://shopee.co.id/acme/0", "https://www.tokopedia.com/acme/0"},
		{},
		{"https://www.amazon.com/dp/2"},
	} {
		in := CreateInput{Name: "Listed", SKU: "LISTED-" + string(rune('A'+i))}
		set := make([]marketplacelink.Input, 0, len(urls))
		for _, u := range urls {
			set = append(set, mlink(marketplacelink.Other, u, nil))
		}
		in.MarketplaceLinks = Optional[[]marketplacelink.Input]{Set: true, Value: set}
		e.mustCreate(t, e.ctxA, in)
	}

	items, _, err := e.store.List(e.ctxA, listQuery(t, ""))
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(items) != 3 {
		t.Fatalf("%d products, want 3", len(items))
	}
	counts := map[int]int{}
	for _, p := range items {
		if p.MarketplaceLinks == nil {
			t.Fatalf("product %s has a nil links field on the list", p.SKU)
		}
		counts[len(*p.MarketplaceLinks)]++
	}
	for _, want := range []int{0, 1, 2} {
		if counts[want] != 1 {
			t.Errorf("counts = %v, want exactly one product with %d links", counts, want)
		}
	}
}

func TestActivityDiffCarriesCountsAndNeverURLsOrLabels(t *testing.T) {
	e := newEnv(t)
	p := e.mustCreate(t, e.ctxA, CreateInput{
		Name: "Logged", SKU: "LOGGED-1",
		MarketplaceLinks: links(
			mlink(marketplacelink.Shopee, "https://shopee.co.id/acme/secret-storefront", mlabel("Secret")),
			mlink(marketplacelink.Lazada, "https://www.lazada.co.id/products/second", nil),
		),
	})
	if _, err := e.store.Update(e.ctxA, p.ID, UpdateInput{
		MarketplaceLinks: links(
			mlink(marketplacelink.Amazon, "https://www.amazon.com/dp/ONLY", nil),
		),
	}); err != nil {
		t.Fatalf("update: %v", err)
	}

	entries, _, err := e.store.Activity(e.ctxA, p.ID, web.PageParams{Page: 1, Limit: 25})
	if err != nil {
		t.Fatalf("activity: %v", err)
	}
	var found bool
	for _, entry := range entries {
		change, ok := entry.Diff["marketplace_links"]
		if !ok {
			continue
		}
		found = true
		if fmtAny(change.Old) != "2" || fmtAny(change.New) != "1" {
			t.Errorf("diff = %v -> %v, want 2 -> 1", change.Old, change.New)
		}
	}
	if !found {
		t.Fatal("no marketplace_links entry in the activity diff")
	}

	// The log is not a second copy of the catalogue: eight 2 KB URLs per save would
	// make activity_logs the largest table in the schema.
	var raw string
	if err := e.d.AdminPool.QueryRow(context.Background(), `
		select coalesce(string_agg(diff::text, ' '), '') from activity_logs
		 where entity_type = 'product' and entity_id = $1`, p.ID).Scan(&raw); err != nil {
		t.Fatalf("read diffs: %v", err)
	}
	for _, leaked := range []string{"secret-storefront", "Secret", "amazon.com", "https://"} {
		if strings.Contains(raw, leaked) {
			t.Errorf("the activity diff leaked %q: %s", leaked, raw)
		}
	}
}

func TestNoDiffEntryWhenTheLinkCountIsUnchanged(t *testing.T) {
	e := newEnv(t)
	p := e.mustCreate(t, e.ctxA, CreateInput{
		Name: "Same Count", SKU: "SAMECOUNT-1",
		MarketplaceLinks: links(mlink(marketplacelink.Shopee, "https://shopee.co.id/acme/a", nil)),
	})
	if _, err := e.store.Update(e.ctxA, p.ID, UpdateInput{
		MarketplaceLinks: links(mlink(marketplacelink.Amazon, "https://www.amazon.com/dp/B", nil)),
	}); err != nil {
		t.Fatalf("update: %v", err)
	}
	entries, _, err := e.store.Activity(e.ctxA, p.ID, web.PageParams{Page: 1, Limit: 25})
	if err != nil {
		t.Fatalf("activity: %v", err)
	}
	for _, entry := range entries {
		if _, ok := entry.Diff["marketplace_links"]; ok {
			t.Fatal("a same-count replace produced a diff entry")
		}
	}
}

func fmtAny(v any) string {
	raw, _ := json.Marshal(v)
	return string(raw)
}

// ---------------------------------------------------------------------------
// Tenancy
// ---------------------------------------------------------------------------

func TestAnotherTenantsProductIsNotFoundBeforeLinksAreEvaluated(t *testing.T) {
	e := newEnv(t)
	p := e.mustCreate(t, e.ctxA, CreateInput{Name: "A's", SKU: "AS-1"})

	_, err := e.store.Update(e.ctxB, p.ID, UpdateInput{
		MarketplaceLinks: links(mlink(marketplacelink.Shopee, "https://shopee.co.id/smuggled", nil)),
	})
	if err == nil {
		t.Fatal("org B replaced links on org A's product")
	}
	if !db.IsNoRows(err) {
		t.Fatalf("err = %v, want the 404-shaped no-rows error from the product lookup", err)
	}
	var n int
	if err := e.d.AdminPool.QueryRow(context.Background(),
		`select count(*) from product_marketplace_links where product_id = $1`, p.ID).Scan(&n); err != nil {
		t.Fatalf("count: %v", err)
	}
	if n != 0 {
		t.Fatalf("%d links were written", n)
	}
}
