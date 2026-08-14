package product

import (
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/escape/e-commerce-api/curation"
	"github.com/escape/e-commerce-api/feature"
	"github.com/escape/e-commerce-api/web"
)

// variants_unit_test.go is the pure-unit tier: no database, no containers. It
// covers the things that are cheaper to assert structurally than to reach through
// SQL — the bind-count invariant, the single-write-path control, the validator's
// ordering, and the two error codes that must never be confused with a plan limit.

// ---------------------------------------------------------------------------
// The bind-count invariant
// ---------------------------------------------------------------------------

// A mismatch between filterBinds and the highest $n in the predicate is otherwise
// a runtime "bind message supplies N parameters" 500 on EVERY product list
// request — not a subtle wrong answer, but also not something any unit test would
// notice, because nothing else in this package reads the number.
func TestFilterBindsMatchesSQL(t *testing.T) {
	sql := filterSQL("p")
	highest := 0
	for i := 0; i < len(sql); i++ {
		if sql[i] != '$' {
			continue
		}
		j := i + 1
		for j < len(sql) && sql[j] >= '0' && sql[j] <= '9' {
			j++
		}
		if j == i+1 {
			continue
		}
		n := 0
		for _, c := range sql[i+1 : j] {
			n = n*10 + int(c-'0')
		}
		if n > highest {
			highest = n
		}
	}
	if highest != filterBinds {
		t.Fatalf("highest placeholder in filterSQL is $%d, filterBinds is %d", highest, filterBinds)
	}
	if got := len(filterArgs(ListQuery{})); got != filterBinds {
		t.Fatalf("filterArgs returns %d values, filterBinds is %d", got, filterBinds)
	}
}

// The featured predicate must come from curation's exported fragment, not from a
// copy of its text: a second copy is a second thing to update when the table
// changes, and the whole point of the seam is that no other package writes SQL
// against product_curations.
func TestFeaturedPredicateComesFromTheCurationSeam(t *testing.T) {
	sql := filterSQL("p")
	if !strings.Contains(sql, curation.FilterSQL("p", filterBinds)) {
		t.Fatalf("filterSQL does not embed curation.FilterSQL verbatim:\n%s", sql)
	}
	if !strings.Contains(sortable[SortFeatured].expr, curation.SortAlias) {
		t.Fatalf("sortable[featured].expr = %q, want it built from curation.SortAlias",
			sortable[SortFeatured].expr)
	}
	if sortable[SortFeatured].pgType != curation.SortPgType {
		t.Fatalf("sortable[featured].pgType = %q, want curation.SortPgType",
			sortable[SortFeatured].pgType)
	}
}

// sort=featured cannot use the keyset cursor, and must say so, or every page after
// the first compares (NULL, id) against (NULL, id).
func TestFeaturedSortForcesTheColdPath(t *testing.T) {
	if (ListQuery{SortKey: SortFeatured}).usesKeyset() {
		t.Fatal("sort=featured claims it can use the keyset cursor")
	}
	if !(ListQuery{SortKey: "price"}).usesKeyset() {
		t.Fatal("sort=price lost its keyset path")
	}
	if !(ListQuery{SortKey: SortFeatured}).needsCurationJoin() {
		t.Fatal("sort=featured does not ask for the curation join")
	}
	if (ListQuery{SortKey: "name"}).needsCurationJoin() {
		t.Fatal("sort=name asks for a join it does not need")
	}
}

// ---------------------------------------------------------------------------
// SECURITY PASS §1, CONTROL 2 — the single write path, asserted mechanically
// ---------------------------------------------------------------------------

// The arity invariant (cardinality(option_values) == cardinality(option_names))
// lives in Go because it is a cross-row condition a CHECK cannot see. THAT IS
// SOUND ONLY WHILE product_variants HAS EXACTLY ONE WRITE PATH.
//
// A future agent adding a second writer — a bulk variant importer, a "duplicate
// variant" endpoint, an admin repair script — makes the table start holding rows
// whose arity disagrees with their parent, and NOTHING ERRORS. The symptoms are a
// grid rendering a blank column, a variant_index missing values, and a from-price
// computed over rows the UI cannot display: a silent data-integrity failure with
// no alarm.
//
// A comment cannot stop that. This test can. If it fails, read
// migrations/0011_product_variants.sql and variants-contract.md §9: THE INVARIANT
// MUST BE PROMOTED TO A CONSTRAINT TRIGGER BEFORE A THIRD WRITER SHIPS.
func TestSingleVariantWritePath(t *testing.T) {
	const table = "product_variants"
	allowed := map[string]bool{
		// The one exported write path. Its DELETE is here; its INSERT is in
		// insertVariants, which exists only to keep one function readable and is
		// asserted to have exactly one caller below.
		"ReplaceVariants": true,
		"insertVariants":  true,
		// INSERT … SELECT from an already-valid set, inside Duplicate's transaction.
		"copyVariants": true,
	}
	// A helper is only as safe as its call sites: insertVariants skips the arity
	// check, the image verification and the SKU probe, all of which live in
	// ReplaceVariants. A second caller reintroduces the write path this test exists
	// to forbid.
	assertSoleCaller(t, "insertVariants", "ReplaceVariants")
	assertSoleCaller(t, "copyVariants", "Duplicate")

	fset := token.NewFileSet()
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("read package dir: %v", err)
	}
	found := map[string]bool{}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, filepath.Join(".", name), nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		ast.Inspect(file, func(n ast.Node) bool {
			fn, ok := n.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				return true
			}
			ast.Inspect(fn.Body, func(inner ast.Node) bool {
				lit, ok := inner.(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING {
					return true
				}
				sql := strings.ToUpper(lit.Value)
				if !strings.Contains(sql, strings.ToUpper(table)) {
					return true
				}
				if !writesTo(sql, table) {
					return true
				}
				found[fn.Name.Name] = true
				return true
			})
			return true
		})
	}

	// recomputeFromPriceSQL and the read queries mention the table without writing
	// it; writesTo is what separates them.
	for fn := range found {
		if !allowed[fn] {
			t.Errorf("%s writes product_variants. Only ReplaceVariants and copyVariants may. "+
				"Promote the arity invariant to a CONSTRAINT TRIGGER first — "+
				"see variants-contract.md §9.", fn)
		}
	}
	for fn := range allowed {
		if !found[fn] {
			t.Errorf("%s no longer contains a write to product_variants: this test has "+
				"stopped protecting anything", fn)
		}
	}
}

// assertSoleCaller fails unless `callee` is called from exactly `caller` and
// nowhere else in the package's non-test files.
func assertSoleCaller(t *testing.T, callee, caller string) {
	t.Helper()
	fset := token.NewFileSet()
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("read package dir: %v", err)
	}
	callers := map[string]bool{}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, filepath.Join(".", name), nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		ast.Inspect(file, func(n ast.Node) bool {
			fn, ok := n.(*ast.FuncDecl)
			if !ok || fn.Body == nil || fn.Name.Name == callee {
				return true
			}
			ast.Inspect(fn.Body, func(inner ast.Node) bool {
				call, ok := inner.(*ast.CallExpr)
				if !ok {
					return true
				}
				if ident, ok := call.Fun.(*ast.Ident); ok && ident.Name == callee {
					callers[fn.Name.Name] = true
				}
				return true
			})
			return true
		})
	}
	if len(callers) != 1 || !callers[caller] {
		t.Errorf("%s is called from %v; only %s may call it — see variants-contract.md §9",
			callee, keysOf(callers), caller)
	}
}

func keysOf(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// writesTo reports whether an uppercased SQL literal writes `table` rather than
// merely reading it.
func writesTo(sql, table string) bool {
	up := strings.ToUpper(table)
	for _, verb := range []string{"INSERT INTO " + up, "UPDATE " + up, "DELETE FROM " + up} {
		if strings.Contains(sql, verb) {
			return true
		}
	}
	return false
}

// The same argument covers products.option_names: it is written in exactly two
// places, both of which also write the variant set in the same transaction.
func TestOptionNamesIsWrittenOnlyAlongsideTheVariantSet(t *testing.T) {
	fset := token.NewFileSet()
	entries, _ := os.ReadDir(".")
	writers := map[string]bool{}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, filepath.Join(".", name), nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		ast.Inspect(file, func(n ast.Node) bool {
			fn, ok := n.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				return true
			}
			ast.Inspect(fn.Body, func(inner ast.Node) bool {
				lit, ok := inner.(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING {
					return true
				}
				sql := strings.ToUpper(lit.Value)
				if strings.Contains(sql, "SET OPTION_NAMES") ||
					(strings.Contains(sql, "INSERT INTO PRODUCTS") && strings.Contains(sql, "OPTION_NAMES")) {
					writers[fn.Name.Name] = true
				}
				return true
			})
			return true
		})
	}
	want := map[string]bool{"ReplaceVariants": true, "Duplicate": true}
	for fn := range writers {
		if !want[fn] {
			t.Errorf("%s writes products.option_names; only ReplaceVariants (the set write) "+
				"and Duplicate (the INSERT … SELECT that copies both) may", fn)
		}
	}
	for fn := range want {
		if !writers[fn] {
			t.Errorf("%s no longer writes option_names: this test protects nothing", fn)
		}
	}
}

// ---------------------------------------------------------------------------
// Validation
// ---------------------------------------------------------------------------

func names(v ...string) *[]string { return &v }

func variantsOf(vs ...VariantInput) *[]VariantInput { return &vs }

func one(values ...string) VariantInput {
	return VariantInput{OptionValues: values, Price: "1.00"}
}

// A field where "absent" and "present but empty" mean different things cannot be
// []T with a `required` tag: `required` fails on a zero-length slice, so
// {"variants": []} — which MEANS "delete every variant" — would be rejected as a
// missing field. Both fields are *[]T for exactly that reason, and this test is
// what keeps someone from "simplifying" them back.
func TestAbsentAndEmptyAreDifferentOnTheVariantSet(t *testing.T) {
	// Absent: a 400 naming the field.
	in := ReplaceVariantsInput{Variants: variantsOf()}
	err := normalizeReplaceVariants(&in)
	if !isFieldIssue(err, "option_names", "required") {
		t.Fatalf("absent option_names: %v", err)
	}
	in = ReplaceVariantsInput{OptionNames: names()}
	if err := normalizeReplaceVariants(&in); !isFieldIssue(err, "variants", "required") {
		t.Fatalf("absent variants: %v", err)
	}

	// Present but empty: the clear-the-set request, and it must validate.
	empty := ReplaceVariantsInput{OptionNames: names(), Variants: variantsOf()}
	if err := normalizeReplaceVariants(&empty); err != nil {
		t.Fatalf("clearing the set was rejected: %v", err)
	}
}

// VAR-T02, the fast-fail half.
func TestArityMismatchIsA400(t *testing.T) {
	in := ReplaceVariantsInput{
		OptionNames: names("Color", "Size"),
		Variants:    variantsOf(one("Red")),
	}
	if err := normalizeReplaceVariants(&in); !isFieldIssue(err, "variants.0.option_values", "arity_mismatch") {
		t.Fatalf("err = %v", err)
	}

	// Dropping the axes while keeping rows is the one shape the per-variant arity
	// rule cannot describe, so it has its own check and its own field.
	dropped := ReplaceVariantsInput{OptionNames: names(), Variants: variantsOf(one())}
	if err := normalizeReplaceVariants(&dropped); !isFieldIssue(err, "variants.0.option_values", "arity_mismatch") &&
		!isFieldIssue(err, "variants", "arity_mismatch") {
		t.Fatalf("err = %v", err)
	}
}

// VAR-T04. Both ceilings, and the thing that matters MORE than the status: the
// code is LIMIT_EXCEEDED and the details carry no `used` and no `plan`, so no
// client can mistake either for a 402 and open the upgrade modal.
func TestFixedCeilingsAre422LimitExceededAndNeverAPlanLimit(t *testing.T) {
	cases := []struct {
		name  string
		in    ReplaceVariantsInput
		field string
		limit int
	}{
		{
			name:  "four option names",
			in:    ReplaceVariantsInput{OptionNames: names("A", "B", "C", "D"), Variants: variantsOf()},
			field: "option_names", limit: MaxOptionNames,
		},
		{
			name:  "101 variants",
			in:    ReplaceVariantsInput{OptionNames: names("Color"), Variants: manyVariants(MaxVariants + 1)},
			field: "variants", limit: MaxVariants,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := tc.in
			err := normalizeReplaceVariants(&in)
			apiErr, ok := err.(*web.APIError)
			if !ok {
				t.Fatalf("err = %v (%T), want *web.APIError", err, err)
			}
			if apiErr.Status != http.StatusUnprocessableEntity {
				t.Fatalf("status = %d, want 422", apiErr.Status)
			}
			if apiErr.Code != CodeLimitExceeded {
				t.Fatalf("code = %q, want LIMIT_EXCEEDED", apiErr.Code)
			}
			if apiErr.Code == web.CodePlanLimit {
				t.Fatal("a fixed ceiling reported itself as a plan limit")
			}
			details, ok := apiErr.Details.(map[string]any)
			if !ok {
				t.Fatalf("details = %#v", apiErr.Details)
			}
			if details["field"] != tc.field || details["limit"] != tc.limit {
				t.Fatalf("details = %#v", details)
			}
			for _, forbidden := range []string{"used", "plan", "resource"} {
				if _, present := details[forbidden]; present {
					t.Fatalf("details carries %q, which a client may route into the "+
						"upgrade path: %#v", forbidden, details)
				}
			}
		})
	}
}

func manyVariants(n int) *[]VariantInput {
	out := make([]VariantInput, 0, n)
	for i := 0; i < n; i++ {
		out = append(out, one(string(rune('a'+i%26))+strings.Repeat("x", i/26)))
	}
	return &out
}

func TestOptionNameValidation(t *testing.T) {
	cases := []struct {
		name  string
		in    ReplaceVariantsInput
		field string
		issue string
	}{
		{"blank", ReplaceVariantsInput{OptionNames: names(" "), Variants: variantsOf()},
			"option_names", "required"},
		{"too long", ReplaceVariantsInput{OptionNames: names(strings.Repeat("x", MaxOptionNameChars+1)), Variants: variantsOf()},
			"option_names", "too_long"},
		{"case-insensitive duplicate", ReplaceVariantsInput{OptionNames: names("Color", "COLOR"), Variants: variantsOf()},
			"option_names", "duplicate_value"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := tc.in
			if err := normalizeReplaceVariants(&in); !isFieldIssue(err, tc.field, tc.issue) {
				t.Fatalf("err = %v", err)
			}
		})
	}
}

func TestVariantFieldValidation(t *testing.T) {
	neg := -1
	cases := []struct {
		name  string
		v     VariantInput
		field string
		issue string
	}{
		{"blank option value", VariantInput{OptionValues: []string{"  "}, Price: "1.00"},
			"variants.0.option_values", "required"},
		{"option value too long", VariantInput{OptionValues: []string{strings.Repeat("x", MaxOptionValueChars+1)}, Price: "1.00"},
			"variants.0.option_values", "too_long"},
		{"negative price", VariantInput{OptionValues: []string{"Red"}, Price: "-1.00"},
			"variants.0.price", "negative_value"},
		{"three decimals", VariantInput{OptionValues: []string{"Red"}, Price: "1.005"},
			"variants.0.price", "invalid_number"},
		{"bad sku alphabet", VariantInput{OptionValues: []string{"Red"}, Price: "1.00", SKU: strptr("bad sku!")},
			"variants.0.sku", "sku_pattern"},
		{"negative weight", VariantInput{OptionValues: []string{"Red"}, Price: "1.00", WeightGrams: &neg},
			"variants.0.weight_grams", "negative_value"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := ReplaceVariantsInput{OptionNames: names("Color"), Variants: variantsOf(tc.v)}
			if err := normalizeReplaceVariants(&in); !isFieldIssue(err, tc.field, tc.issue) {
				t.Fatalf("err = %v", err)
			}
		})
	}
}

// An empty SKU and a null SKU are the same thing — no SKU — because the partial
// unique index is `WHERE sku IS NOT NULL` and an empty string would occupy the
// namespace with a value nobody typed.
func TestBlankSKUNormalisesToNull(t *testing.T) {
	in := ReplaceVariantsInput{
		OptionNames: names("Color"),
		Variants:    variantsOf(VariantInput{OptionValues: []string{"Red"}, Price: "1.00", SKU: strptr("   ")}),
	}
	if err := normalizeReplaceVariants(&in); err != nil {
		t.Fatalf("err = %v", err)
	}
	if got := (*in.Variants)[0].SKU; got != nil {
		t.Fatalf("sku = %q, want nil", *got)
	}
}

// is_active absent means true. A grid that omits the column must not silently
// deactivate every row.
func TestIsActiveDefaultsToTrue(t *testing.T) {
	in := ReplaceVariantsInput{
		OptionNames: names("Color"),
		Variants:    variantsOf(one("Red")),
	}
	if err := normalizeReplaceVariants(&in); err != nil {
		t.Fatalf("err = %v", err)
	}
	if v := (*in.Variants)[0]; v.IsActive == nil || !*v.IsActive {
		t.Fatalf("is_active = %v, want true", v.IsActive)
	}
}

// ---------------------------------------------------------------------------
// Filter parsing
// ---------------------------------------------------------------------------

func TestParseTriBoolAcceptsExactlyTrueAndFalse(t *testing.T) {
	for _, name := range []string{"has_variants", "featured"} {
		t.Run(name, func(t *testing.T) {
			for _, bad := range []string{"1", "0", "yes", "no", "TRUE", "True", "on"} {
				v := url.Values{name: []string{bad}}
				var out ListQuery
				if err := parseTriBool(v, name, triTarget(&out, name)); !isFieldIssue(err, name, "must_be_boolean") {
					t.Fatalf("%q was accepted or gave the wrong issue: %v", bad, err)
				}
			}
			// Absent and empty both mean "any", never a silent default.
			for _, blank := range []string{"", " "} {
				v := url.Values{name: []string{blank}}
				var out ListQuery
				if err := parseTriBool(v, name, triTarget(&out, name)); err != nil {
					t.Fatalf("blank %q: %v", blank, err)
				}
				if *triTarget(&out, name) != nil {
					t.Fatal("a blank value produced a filter")
				}
			}
		})
	}
}

func triTarget(q *ListQuery, name string) **bool {
	if name == "featured" {
		return &q.Featured
	}
	return &q.HasVariants
}

// brand_id accepts a uuid or the literal `none`, and nothing else.
func TestParseBrandFilter(t *testing.T) {
	var q ListQuery
	if err := parseFilterValues(url.Values{"brand_id": []string{"NONE"}}, &q); err != nil {
		t.Fatalf("brand_id=NONE: %v", err)
	}
	if !q.BrandNone || q.BrandID != nil {
		t.Fatalf("BrandNone = %v, BrandID = %v", q.BrandNone, q.BrandID)
	}

	q = ListQuery{}
	if err := parseFilterValues(url.Values{"brand_id": []string{"not-a-uuid"}}, &q); !isFieldIssue(err, "brand_id", "invalid_uuid") {
		t.Fatalf("err = %v", err)
	}
}

// The three tri-state and brand keys round-trip through the stored jsonb and back
// through the parser unchanged, so an export covers the same set as the list view
// that launched it (EXP-T01).
func TestExportFiltersRoundTripTheV3Keys(t *testing.T) {
	in := url.Values{
		"brand_id":     []string{"none"},
		"has_variants": []string{"true"},
		"featured":     []string{"false"},
	}
	first, err := ParseListFilters(in)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	second, err := ParseListFilters(first.Values())
	if err != nil {
		t.Fatalf("re-parse: %v", err)
	}
	if second.BrandID != "none" || second.HasVariants != "true" || second.Featured != "false" {
		t.Fatalf("round trip lost a filter: %+v", second)
	}
	if !second.query.BrandNone {
		t.Fatal("brand_id=none did not survive as BrandNone")
	}
	if second.query.HasVariants == nil || !*second.query.HasVariants {
		t.Fatal("has_variants did not survive into the validated query")
	}
	if second.query.Featured == nil || *second.query.Featured {
		t.Fatal("featured=false did not survive into the validated query")
	}

	// An ABSENT key is omitted, not stored as "": two requests meaning the same
	// thing must produce the same jsonb.
	bare, _ := ParseListFilters(url.Values{})
	if _, present := bare.Normalized()["has_variants"]; present {
		t.Fatalf("an absent filter was stored: %#v", bare.Normalized())
	}
}

// A KEY ENTERS FilterKeys ONLY TOGETHER WITH ITS PARSER. ParseListFilters rejects
// unknown keys but silently ACCEPTS a declared key it cannot parse — which is an
// export covering a different set than the list view that launched it.
func TestEveryDeclaredFilterKeyIsActuallyParsed(t *testing.T) {
	sample := map[string]string{
		"q": "shirt", "category_id": "00000000-0000-0000-0000-000000000001",
		"status": "active", "price_min": "1.00", "price_max": "2.00",
		"tags": "a", "sort": "name", "brand_id": "none",
		"has_variants": "true", "featured": "true",
	}
	for _, key := range FilterKeys {
		value, ok := sample[key]
		if !ok {
			t.Fatalf("FilterKeys contains %q with no sample value: add it here and check "+
				"parseFilterValues actually reads it", key)
		}
		f, err := ParseListFilters(url.Values{key: []string{value}})
		if err != nil {
			t.Fatalf("%s=%s: %v", key, value, err)
		}
		if len(f.Normalized()) == 0 {
			t.Fatalf("%s=%s parsed to an EMPTY normalized form: the key is declared but "+
				"not read, so an export would silently ignore it", key, value)
		}
	}
}

// ---------------------------------------------------------------------------
// The gated maps
// ---------------------------------------------------------------------------

// Neither map existed before this run; both must stay complete. A gated param
// present with ANY value — including empty — is a 403 (FEAT-T09).
func TestGatedQueryParamsAreRejectedNotIgnored(t *testing.T) {
	off := web.Identity{Features: feature.Set{
		feature.Brands: false, feature.Variants: false, feature.Featured: false,
	}}
	for _, param := range GatedQueryKeys() {
		for _, value := range []string{"", "true", "anything"} {
			err := RejectDisabledFilters(off, url.Values{param: []string{value}})
			apiErr, ok := err.(*web.APIError)
			if !ok {
				t.Fatalf("%s=%q: err = %v, want a 403", param, value, err)
			}
			if apiErr.Status != http.StatusForbidden || apiErr.Code != web.CodeFeatureDisabled {
				t.Fatalf("%s=%q: %d %s", param, value, apiErr.Status, apiErr.Code)
			}
			details, _ := apiErr.Details.(map[string]string)
			if details["field"] != param {
				t.Fatalf("%s=%q: details = %#v", param, value, details)
			}
		}
	}
}

// sort=featured is a VALUE of an ungated param, so web.RejectDisabledQuery cannot
// see it. It is rejected explicitly (CUR-T10).
func TestSortFeaturedIsRejectedWhenTheModuleIsOff(t *testing.T) {
	off := web.Identity{Features: feature.Set{feature.Featured: false}}
	for _, value := range []string{"featured", "-featured"} {
		err := RejectDisabledFilters(off, url.Values{"sort": []string{value}})
		apiErr, ok := err.(*web.APIError)
		if !ok || apiErr.Status != http.StatusForbidden {
			t.Fatalf("sort=%s: err = %v", value, err)
		}
		details, _ := apiErr.Details.(map[string]string)
		if details["field"] != "sort" || details["feature"] != string(feature.Featured) {
			t.Fatalf("sort=%s: details = %#v", value, details)
		}
	}
	on := web.Identity{Features: feature.Set{feature.Featured: true}}
	if err := RejectDisabledFilters(on, url.Values{"sort": []string{"featured"}}); err != nil {
		t.Fatalf("sort=featured with the module ON: %v", err)
	}
	// An ungated sort value is never touched.
	if err := RejectDisabledFilters(off, url.Values{"sort": []string{"-price"}}); err != nil {
		t.Fatalf("sort=-price: %v", err)
	}
}

// The reserved names matter: `variants` and `option_names` have no field on any
// product body today, and are listed anyway so a future agent cannot ship one
// ungated.
func TestGatedFieldsReserveTheVariantNames(t *testing.T) {
	for _, name := range []string{"variants", "option_names"} {
		if gatedProductFields[name] != feature.Variants {
			t.Fatalf("gatedProductFields[%q] = %q, want variants", name, gatedProductFields[name])
		}
	}
	if gatedProductFields["brand_id"] != feature.Brands {
		t.Fatal("brand_id is not gated on brands")
	}
	if gatedProductFields["marketplace_links"] != feature.MarketplaceLinks {
		t.Fatal("marketplace_links is not gated")
	}
}

// The FIRST gated name in sorted order is reported, so the response is
// deterministic and a client fixing one field at a time terminates. That decision
// predates the maps — it lived in the doc comment at web/feature.go:98, which these
// maps replaced — so it is asserted here rather than lost.
func TestTheFirstGatedNameInSortedOrderIsReported(t *testing.T) {
	off := web.Identity{Features: feature.Set{feature.Brands: false, feature.Variants: false}}
	err := web.RejectDisabledFields(off, []string{"variants", "brand_id"}, gatedProductFields)
	if err == nil {
		t.Fatal("no error")
	}
	details, _ := err.Details.(map[string]string)
	if details["field"] != "brand_id" {
		t.Fatalf("reported %q; sorted order makes brand_id first, and a "+
			"non-deterministic answer makes a client loop", details["field"])
	}
}

// ---------------------------------------------------------------------------
// Body field extraction
// ---------------------------------------------------------------------------

// `"brand_id": null` on a CREATE is a WRITE to that field and must be rejected
// when the module is off; an omitted key must pass. A pointer field cannot tell
// them apart, which is why Create re-reads the raw body.
func TestBodyFieldNamesSeesAnExplicitNull(t *testing.T) {
	got := bodyFieldNames([]byte(`{"name":"x","brand_id":null}`))
	found := false
	for _, n := range got {
		if n == "brand_id" {
			found = true
		}
	}
	if !found {
		t.Fatalf("names = %v, want brand_id present", got)
	}
	if names := bodyFieldNames([]byte(`{"name":"x"}`)); len(names) != 1 || names[0] != "name" {
		t.Fatalf("names = %v", names)
	}
	// A malformed body yields nothing: web.Decode is about to produce the proper
	// 400, and a feature gate for a body we could not parse is the wrong error.
	if names := bodyFieldNames([]byte(`{oops`)); names != nil {
		t.Fatalf("names = %v, want nil", names)
	}
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

func strptr(s string) *string { return &s }

func isFieldIssue(err error, field, issue string) bool {
	apiErr, ok := err.(*web.APIError)
	if !ok {
		return false
	}
	issues, ok := apiErr.Details.([]web.FieldIssue)
	if !ok {
		return false
	}
	for _, fi := range issues {
		if fi.Field == field && fi.Issue == issue {
			return true
		}
	}
	return false
}
