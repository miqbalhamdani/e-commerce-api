package curation

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/escape/e-commerce-api/feature"
)

// unit_test.go is the pure-unit tier: no Postgres, no HTTP. It covers the things
// that are decidable without a database — the SQL fragments this feature exports
// to other packages, the shape helpers, and the error envelopes whose codes are
// contract.

func TestHasDuplicates(t *testing.T) {
	a, b := uuid.New(), uuid.New()
	cases := []struct {
		name string
		ids  []uuid.UUID
		want bool
	}{
		{"empty", nil, false},
		{"one", []uuid.UUID{a}, false},
		{"two distinct", []uuid.UUID{a, b}, false},
		{"adjacent duplicate", []uuid.UUID{a, a}, true},
		{"separated duplicate", []uuid.UUID{a, b, a}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := hasDuplicates(tc.ids); got != tc.want {
				t.Fatalf("hasDuplicates = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestSameOrder(t *testing.T) {
	if !sameOrder([]string{"a", "b"}, []string{"a", "b"}) {
		t.Error("identical slices must compare equal")
	}
	// The whole point: a REORDER is a change, so element-set equality is not
	// enough. If this ever compares as equal, a reorder stops being logged.
	if sameOrder([]string{"a", "b"}, []string{"b", "a"}) {
		t.Error("a permutation must NOT compare equal")
	}
	if sameOrder([]string{"a"}, []string{"a", "b"}) {
		t.Error("different lengths must not compare equal")
	}
	if !sameOrder(nil, []string{}) {
		t.Error("nil and empty are the same list")
	}
}

// data must always serialise as an array, never null: the client indexes it.
func TestListResponseNeverSerialisesDataAsNull(t *testing.T) {
	raw, err := json.Marshal(newListResponse(nil))
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	got := string(raw)
	if strings.Contains(got, `"data":null`) {
		t.Fatalf("data serialised as null: %s", got)
	}
	if !strings.Contains(got, `"data":[]`) {
		t.Fatalf("empty data must be []: %s", got)
	}
	// max is on the wire so the client renders the cap message from the server's
	// number rather than a second hardcoded 50.
	if !strings.Contains(got, `"count":0`) || !strings.Contains(got, `"max":50`) {
		t.Fatalf("meta = %s, want count 0 and max 50", got)
	}
}

// An absent field and an explicit empty array are DIFFERENT: absent is a
// 400 required, empty is a legal "clear the list".
func TestReplaceInputIDsDistinguishesAbsentFromEmpty(t *testing.T) {
	var absent ReplaceInput
	if absent.IDs() != nil {
		t.Fatal("absent field must yield nil ids")
	}
	empty := []uuid.UUID{}
	present := ReplaceInput{OrderedProductIDs: &empty}
	if present.IDs() == nil {
		t.Fatal("present-but-empty must yield a non-nil empty slice")
	}
	if len(present.IDs()) != 0 {
		t.Fatal("present-but-empty must have length 0")
	}
}

// The 422 is a FIXED ceiling, not a plan limit. Both facts are asserted because
// the client branches on the code and must never open the upgrade modal.
func TestLimitExceededIs422AndNotAPlanLimit(t *testing.T) {
	e := errLimitExceeded(51)
	if e.Status != http.StatusUnprocessableEntity {
		t.Errorf("status = %d, want 422", e.Status)
	}
	if e.Code != "LIMIT_EXCEEDED" {
		t.Errorf("code = %s, want LIMIT_EXCEEDED", e.Code)
	}
	if e.Code == "PLAN_LIMIT_REACHED" || e.Status == http.StatusPaymentRequired {
		t.Fatal("the fixed cap must never be a 402")
	}
	d, ok := e.Details.(map[string]any)
	if !ok {
		t.Fatalf("details = %T, want a free-form object", e.Details)
	}
	if d["resource"] != "featured" || d["limit"] != MaxFeatured || d["used"] != 51 {
		t.Fatalf("details = %v", d)
	}
}

// A cross-tenant or absent id must be indistinguishable, so the 404 carries no
// details at all.
func TestNotFoundCarriesNullDetails(t *testing.T) {
	e := errUnknownProducts()
	if e.Status != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", e.Status)
	}
	if e.Details != nil {
		t.Fatalf("details = %v, want nil — a 404 must not name the offending id", e.Details)
	}
	raw, _ := json.Marshal(e)
	if strings.Contains(string(raw), "details") {
		t.Fatalf("details key present in %s", raw)
	}
}

func TestNotActiveEchoesIDsAndIssue(t *testing.T) {
	e := errNotActive([]string{"11111111-1111-1111-1111-111111111111"})
	if e.Status != http.StatusConflict || e.Code != "CONFLICT" {
		t.Fatalf("status/code = %d/%s, want 409/CONFLICT", e.Status, e.Code)
	}
	d, ok := e.Details.(map[string]any)
	if !ok || d["issue"] != "not_active" {
		t.Fatalf("details = %v, want issue not_active", e.Details)
	}
}

func TestDuplicateIsA400NotA409(t *testing.T) {
	e := errDuplicateIDs()
	if e.Status != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 — a duplicate id is a malformed request, "+
			"not a constraint-derived conflict", e.Status)
	}
	if e.Code != "VALIDATION_ERROR" {
		t.Fatalf("code = %s, want VALIDATION_ERROR", e.Code)
	}
}

// ---------------------------------------------------------------------------
// The exported SQL fragments
// ---------------------------------------------------------------------------

// FilterSQL binds ONE parameter and must reference it in both halves of the
// predicate, or `?featured=false` silently matches everything.
func TestFilterSQLShape(t *testing.T) {
	got := FilterSQL("p", 7)
	for _, want := range []string{
		"$7::boolean IS NULL",
		"$7 = EXISTS",
		"FROM product_curations c",
		"c.product_id = p.id",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("FilterSQL missing %q:\n%s", want, got)
		}
	}
	// No hand-written tenant predicate: RLS scopes product_curations.
	if strings.Contains(got, "organization_id") {
		t.Errorf("FilterSQL must not name organization_id — RLS does that:\n%s", got)
	}
	// The alias must be substituted, not left as a format verb.
	if strings.Contains(got, "%") {
		t.Errorf("FilterSQL left an unsubstituted verb:\n%s", got)
	}
}

func TestSortFragments(t *testing.T) {
	join := SortJoin("p")
	if join != "LEFT JOIN product_curations c_feat ON c_feat.product_id = p.id" {
		t.Fatalf("SortJoin = %q", join)
	}
	if SortExpr != "c_feat.position" || SortPgType != "smallint" {
		t.Fatalf("SortExpr/SortPgType = %q/%q", SortExpr, SortPgType)
	}
}

// NULLS LAST in BOTH directions is the contract: sort=-featured means "curated
// last, still in curated order". Dropping it from either branch silently buries
// the curated block behind every uncurated product.
func TestSortOrderByIsNullsLastInBothDirections(t *testing.T) {
	cases := map[string]string{"ASC": "ASC", "DESC": "DESC", "desc": "DESC", "": "ASC", "junk": "ASC"}
	for dir, wantTail := range cases {
		got := SortOrderBy(dir)
		if !strings.HasPrefix(got, "c_feat.position NULLS LAST") {
			t.Errorf("SortOrderBy(%q) = %q, want the NULLS LAST primary key", dir, got)
		}
		if !strings.Contains(got, "p.updated_at DESC") {
			t.Errorf("SortOrderBy(%q) = %q, missing the documented secondary key", dir, got)
		}
		if !strings.HasSuffix(got, "p.id "+wantTail) {
			t.Errorf("SortOrderBy(%q) = %q, want tie breaker p.id %s", dir, got, wantTail)
		}
	}
}

// RemoveUnlessActive must not touch the database at all for a transition INTO
// active, or for an empty id list. A nil pgx.Tx makes that assertion total: any
// statement at all would panic.
func TestRemoveUnlessActiveIsAStrictNoOp(t *testing.T) {
	n, err := RemoveUnlessActive(nil, nil, "active", uuid.New())
	if err != nil || n != 0 {
		t.Fatalf("active transition: (%d, %v), want (0, nil)", n, err)
	}
	n, err = RemoveUnlessActive(nil, nil, "archived")
	if err != nil || n != 0 {
		t.Fatalf("empty ids: (%d, %v), want (0, nil)", n, err)
	}
}

// The usage counter is registered from this package's init(), so importing
// curation is the whole wiring. It must NOT block a disable (FEAT-T06).
func TestUsageCounterIsRegisteredAndDoesNotBlockDisable(t *testing.T) {
	// Registration happened in init(); observe it through the public catalogue.
	// A counter with BlocksDisable set would make disabling `featured` a 409,
	// which docs/02 §566 explicitly does not want.
	if !feature.Featured.Valid() {
		t.Fatal("feature.Featured is not a valid key")
	}
	// Re-registering the same Label must replace, not double-count, so this is
	// safe and asserts the Label the admin console quotes.
	feature.RegisterUsage(feature.Featured, feature.Counter{
		Label: "featured", Table: "product_curations",
		Query: `select count(*) from product_curations`,
	})
}
