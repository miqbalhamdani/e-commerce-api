package product

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/escape/e-commerce-api/curation"
	"github.com/escape/e-commerce-api/db"
	"github.com/escape/e-commerce-api/feature"
	"github.com/escape/e-commerce-api/web"
)

// variants_test.go is the integration tier for VAR-T01..T20 and for the three v3
// list filters, against a real Postgres through the app_rw role, so every statement
// runs under real RLS. Nothing here mocks the database: most of these cases are
// about what Postgres does.

// ---------------------------------------------------------------------------
// Fixture helpers
// ---------------------------------------------------------------------------

func (e *env) seedImage(t *testing.T, org, product uuid.UUID, sortOrder int) uuid.UUID {
	t.Helper()
	key := fmt.Sprintf("orgs/%s/img/%s/%d.jpg", org, product, sortOrder)
	var id uuid.UUID
	if err := e.d.AdminPool.QueryRow(context.Background(), `
		insert into product_images (organization_id, product_id, storage_key, url, sort_order)
		values ($1, $2, $3, $4, $5) returning id`,
		org, product, key, "https://cdn.example.test/"+key, sortOrder).Scan(&id); err != nil {
		t.Fatalf("seed image: %v", err)
	}
	return id
}

// rawPrice reads products.price with the ADMIN pool, so a value here is the value
// in the table and not something RLS or a hydration path could have shaped.
func (e *env) rawPrice(t *testing.T, id uuid.UUID) string {
	t.Helper()
	var price string
	if err := e.d.AdminPool.QueryRow(context.Background(),
		`select price::text from products where id = $1`, id).Scan(&price); err != nil {
		t.Fatalf("read price: %v", err)
	}
	return price
}

func (e *env) rawVariantIndex(t *testing.T, id uuid.UUID) string {
	t.Helper()
	var idx *string
	if err := e.d.AdminPool.QueryRow(context.Background(),
		`select variant_index from products where id = $1`, id).Scan(&idx); err != nil {
		t.Fatalf("read variant_index: %v", err)
	}
	if idx == nil {
		return ""
	}
	return *idx
}

func (e *env) countVariants(t *testing.T, productID uuid.UUID) int {
	t.Helper()
	var n int
	if err := e.d.AdminPool.QueryRow(context.Background(),
		`select count(*) from product_variants where product_id = $1`, productID).Scan(&n); err != nil {
		t.Fatalf("count variants: %v", err)
	}
	return n
}

// set builds a ReplaceVariantsInput from a compact literal form.
func set(optionNames []string, vs ...VariantInput) ReplaceVariantsInput {
	if optionNames == nil {
		optionNames = []string{}
	}
	if vs == nil {
		vs = []VariantInput{}
	}
	return ReplaceVariantsInput{OptionNames: &optionNames, Variants: &vs}
}

func variant(price string, values ...string) VariantInput {
	return VariantInput{OptionValues: values, Price: price}
}

func active(b bool) *bool { return &b }

// mustReplace normalises then stores, exactly as the handler does, so a test can
// never accidentally skip the validator the real path runs.
func (e *env) mustReplace(t *testing.T, ctx context.Context, id uuid.UUID,
	in ReplaceVariantsInput) ReplaceResult {
	t.Helper()
	out, err := e.replace(ctx, id, in)
	if err != nil {
		t.Fatalf("replace variants: %v", err)
	}
	return out
}

func (e *env) replace(ctx context.Context, id uuid.UUID, in ReplaceVariantsInput) (ReplaceResult, error) {
	if err := normalizeReplaceVariants(&in); err != nil {
		return ReplaceResult{}, err
	}
	return e.store.ReplaceVariants(ctx, id, in)
}

// ---------------------------------------------------------------------------
// VAR-T01 — 1, 2 and 3 axes, stored aligned to option_names
// ---------------------------------------------------------------------------

func TestVART01FullMatrixAcrossOneTwoAndThreeAxes(t *testing.T) {
	e := newEnv(t)

	cases := []struct {
		names  []string
		values [][]string
	}{
		{[]string{"Color"}, [][]string{{"Red"}, {"Blue"}}},
		{[]string{"Color", "Size"}, [][]string{{"Red", "S"}, {"Red", "M"}, {"Blue", "S"}, {"Blue", "M"}}},
		{[]string{"Color", "Size", "Fit"}, [][]string{
			{"Red", "S", "Slim"}, {"Red", "S", "Regular"},
			{"Blue", "M", "Slim"}, {"Blue", "M", "Regular"},
		}},
	}
	for i, tc := range cases {
		t.Run(fmt.Sprintf("%d axes", len(tc.names)), func(t *testing.T) {
			p := e.mustCreate(t, e.ctxA, CreateInput{
				Name: fmt.Sprintf("Matrix %d", i), SKU: fmt.Sprintf("MATRIX-%d", i), Price: "10.00",
			})
			vs := make([]VariantInput, 0, len(tc.values))
			for j, values := range tc.values {
				vs = append(vs, variant(fmt.Sprintf("%d.00", 10+j), values...))
			}
			out := e.mustReplace(t, e.ctxA, p.ID, set(tc.names, vs...))

			if strings.Join(out.OptionNames, "|") != strings.Join(tc.names, "|") {
				t.Fatalf("option_names = %v, want %v", out.OptionNames, tc.names)
			}
			if len(out.Data) != len(tc.values) {
				t.Fatalf("stored %d variants, want %d", len(out.Data), len(tc.values))
			}
			for j, v := range out.Data {
				if len(v.OptionValues) != len(tc.names) {
					t.Fatalf("variant %d has %d values against %d option names — the ARITY "+
						"INVARIANT is broken and no constraint will catch it",
						j, len(v.OptionValues), len(tc.names))
				}
				if strings.Join(v.OptionValues, "|") != strings.Join(tc.values[j], "|") {
					t.Fatalf("variant %d = %v, want %v", j, v.OptionValues, tc.values[j])
				}
				if v.Position != j {
					t.Fatalf("variant %d has position %d: position is the ARRAY INDEX", j, v.Position)
				}
			}
		})
	}
}

// ---------------------------------------------------------------------------
// VAR-T02 — arity mismatch writes NOTHING
// ---------------------------------------------------------------------------

func TestVART02ArityMismatchWritesNothing(t *testing.T) {
	e := newEnv(t)
	p := e.mustCreate(t, e.ctxA, CreateInput{Name: "Arity", SKU: "ARITY-1", Price: "10.00"})

	// A good set first, so there is prior state to preserve.
	e.mustReplace(t, e.ctxA, p.ID, set([]string{"Color"}, variant("11.00", "Red")))

	_, err := e.replace(e.ctxA, p.ID, set([]string{"Color", "Size"}, variant("12.00", "Red")))
	if !isFieldIssue(err, "variants.0.option_values", "arity_mismatch") {
		t.Fatalf("err = %v", err)
	}
	if n := e.countVariants(t, p.ID); n != 1 {
		t.Fatalf("%d variants after a rejected save, want the prior 1", n)
	}

	// And the store's own copy of the check — the one that is the invariant rather
	// than a fast fail — refuses even when the handler's validator is bypassed.
	names := []string{"Color", "Size"}
	vs := []VariantInput{variant("12.00", "Red")}
	if _, err := e.store.ReplaceVariants(e.ctxA, p.ID,
		ReplaceVariantsInput{OptionNames: &names, Variants: &vs}); err == nil {
		t.Fatal("the store accepted an arity mismatch with the validator bypassed: " +
			"the invariant has no enforcement left")
	}
	if n := e.countVariants(t, p.ID); n != 1 {
		t.Fatalf("%d variants, want 1", n)
	}
}

// ---------------------------------------------------------------------------
// VAR-T03 — duplicate combination is a 409, case-insensitively
// ---------------------------------------------------------------------------

func TestVART03DuplicateCombinationIsA409(t *testing.T) {
	e := newEnv(t)
	p := e.mustCreate(t, e.ctxA, CreateInput{Name: "Dup", SKU: "DUP-1", Price: "10.00"})

	for _, tc := range []struct{ name, a, b string }{
		{"exact", "Red", "Red"},
		{"different case", "Red", "red"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := e.replace(e.ctxA, p.ID,
				set([]string{"Color"}, variant("1.00", tc.a), variant("2.00", tc.b)))
			var combo *ErrVariantCombo
			if !errors.As(err, &combo) {
				t.Fatalf("err = %v, want ErrVariantCombo", err)
			}
			apiErr := combo.APIError()
			if apiErr.Status != http.StatusConflict {
				t.Fatalf("status = %d, want 409", apiErr.Status)
			}
			details, _ := apiErr.Details.(map[string]any)
			if details["issue"] != "duplicate_combination" {
				t.Fatalf("details = %#v", details)
			}
			if n := e.countVariants(t, p.ID); n != 0 {
				t.Fatalf("%d variants written by a rejected save", n)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// VAR-T04 — the declarative ceilings, at the database
// ---------------------------------------------------------------------------

// The Go limit is one control; the CHECK plus the unique is the other. 100 slots
// means a 101st row is UNREPRESENTABLE regardless of concurrency, which is why
// there is no counting trigger.
func TestVART04TheHundredVariantCeilingIsDeclarative(t *testing.T) {
	e := newEnv(t)
	p := e.mustCreate(t, e.ctxA, CreateInput{Name: "Cap", SKU: "CAP-1", Price: "10.00"})

	// Exactly 100 is accepted.
	vs := make([]VariantInput, 0, MaxVariants)
	for i := 0; i < MaxVariants; i++ {
		vs = append(vs, variant("1.00", fmt.Sprintf("V%03d", i)))
	}
	e.mustReplace(t, e.ctxA, p.ID, set([]string{"Color"}, vs...))
	if n := e.countVariants(t, p.ID); n != MaxVariants {
		t.Fatalf("%d variants, want %d", n, MaxVariants)
	}

	// A 101st row cannot be written even as SUPERUSER: position 100 fails the
	// CHECK, and reusing a position fails the unique.
	_, err := e.d.AdminPool.Exec(context.Background(), `
		insert into product_variants (organization_id, product_id, option_values, price, position)
		values ($1, $2, array['Overflow'], 1.00, 100)`, e.seed.A.ID, p.ID)
	if err == nil || !strings.Contains(err.Error(), "variants_position_ck") {
		t.Fatalf("position 100 was accepted (err = %v): variants_position_ck is missing", err)
	}
	_, err = e.d.AdminPool.Exec(context.Background(), `
		insert into product_variants (organization_id, product_id, option_values, price, position)
		values ($1, $2, array['Overflow'], 1.00, 0)`, e.seed.A.ID, p.ID)
	if err == nil || !strings.Contains(err.Error(), "uq_variants_position") {
		t.Fatalf("a duplicate position was accepted (err = %v)", err)
	}
}

// ---------------------------------------------------------------------------
// VAR-T05 — the SKU namespace spans BOTH tables
// ---------------------------------------------------------------------------

func TestVART05VariantSKUIsUniquePerOrgAcrossProductsAndVariants(t *testing.T) {
	e := newEnv(t)
	a := e.mustCreate(t, e.ctxA, CreateInput{Name: "A", SKU: "SHARED-1", Price: "10.00"})
	b := e.mustCreate(t, e.ctxA, CreateInput{Name: "B", SKU: "B-1", Price: "10.00"})

	// Optional: no SKU at all is fine.
	e.mustReplace(t, e.ctxA, a.ID, set([]string{"Color"}, variant("1.00", "Red")))

	t.Run("collides with a PRODUCT sku", func(t *testing.T) {
		_, err := e.replace(e.ctxA, b.ID, set([]string{"Color"},
			VariantInput{OptionValues: []string{"Red"}, Price: "1.00", SKU: strptr("SHARED-1")}))
		var conflict *ErrVariantSKU
		if !errors.As(err, &conflict) {
			t.Fatalf("err = %v, want ErrVariantSKU", err)
		}
		if conflict.APIError().Status != http.StatusConflict {
			t.Fatalf("status = %d", conflict.APIError().Status)
		}
		// No existing_product_id: the holder may be a variant, which has no page
		// and no stable id.
		details, _ := conflict.APIError().Details.(map[string]any)
		if _, present := details["existing_product_id"]; present {
			t.Fatalf("details leaks existing_product_id: %#v", details)
		}
	})

	t.Run("collides with another product's VARIANT sku", func(t *testing.T) {
		e.mustReplace(t, e.ctxA, a.ID, set([]string{"Color"},
			VariantInput{OptionValues: []string{"Red"}, Price: "1.00", SKU: strptr("VAR-SKU-1")}))
		_, err := e.replace(e.ctxA, b.ID, set([]string{"Color"},
			VariantInput{OptionValues: []string{"Blue"}, Price: "1.00", SKU: strptr("var-sku-1")}))
		var conflict *ErrVariantSKU
		if !errors.As(err, &conflict) {
			t.Fatalf("citext should make this case-insensitive; err = %v", err)
		}
	})

	t.Run("a NEW PRODUCT cannot take a variant's sku", func(t *testing.T) {
		_, err := e.store.Create(e.ctxA, CreateInput{
			Name: "C", SKU: "VAR-SKU-1", Price: "1.00", Status: StatusDraft,
		})
		var conflict *ErrVariantSKU
		if !errors.As(err, &conflict) {
			t.Fatalf("the reverse direction of VAR-04 is unguarded; err = %v", err)
		}
	})

	t.Run("re-saving the SAME set is not a conflict with itself", func(t *testing.T) {
		e.mustReplace(t, e.ctxA, a.ID, set([]string{"Color"},
			VariantInput{OptionValues: []string{"Red"}, Price: "1.00", SKU: strptr("VAR-SKU-1")}))
	})

	t.Run("another ORG may reuse the sku", func(t *testing.T) {
		pb := e.mustCreate(t, e.ctxB, CreateInput{Name: "B org", SKU: "OTHER-1", Price: "10.00"})
		e.mustReplace(t, e.ctxB, pb.ID, set([]string{"Color"},
			VariantInput{OptionValues: []string{"Red"}, Price: "1.00", SKU: strptr("VAR-SKU-1")}))
	})
}

// ---------------------------------------------------------------------------
// VAR-T06 — the from-price after EVERY mutating path
// ---------------------------------------------------------------------------

// The from-price is a DERIVED column, and a derived column is only as good as the
// completeness of its recompute hooks. This enumerates every path that can change
// the set or the product, because a missing hook is invisible until a customer
// notices a wrong price on a list page.
func TestVART06FromPriceAfterEveryMutatingPath(t *testing.T) {
	e := newEnv(t)
	p := e.mustCreate(t, e.ctxA, CreateInput{Name: "From", SKU: "FROM-1", Price: "99.00"})

	check := func(t *testing.T, step, want string) {
		t.Helper()
		if got := e.rawPrice(t, p.ID); got != want {
			t.Fatalf("after %s: price = %s, want %s", step, got, want)
		}
	}

	// create
	e.mustReplace(t, e.ctxA, p.ID, set([]string{"Size"},
		variant("30.00", "S"), variant("20.00", "M"), variant("40.00", "L")))
	check(t, "create", "20.00")

	// update — lower the minimum
	e.mustReplace(t, e.ctxA, p.ID, set([]string{"Size"},
		variant("30.00", "S"), variant("15.00", "M"), variant("40.00", "L")))
	check(t, "update", "15.00")

	// deactivate the cheapest
	e.mustReplace(t, e.ctxA, p.ID, set([]string{"Size"},
		variant("30.00", "S"),
		VariantInput{OptionValues: []string{"M"}, Price: "15.00", IsActive: active(false)},
		variant("40.00", "L")))
	check(t, "deactivate", "30.00")

	// reactivate it
	e.mustReplace(t, e.ctxA, p.ID, set([]string{"Size"},
		variant("30.00", "S"),
		VariantInput{OptionValues: []string{"M"}, Price: "15.00", IsActive: active(true)},
		variant("40.00", "L")))
	check(t, "reactivate", "15.00")

	// delete one (the cheapest)
	e.mustReplace(t, e.ctxA, p.ID, set([]string{"Size"},
		variant("30.00", "S"), variant("40.00", "L")))
	check(t, "delete-one", "30.00")

	// replace all
	e.mustReplace(t, e.ctxA, p.ID, set([]string{"Size"},
		variant("7.50", "XS"), variant("8.00", "XXL")))
	check(t, "replace-all", "7.50")

	// duplicate — the copy carries the copied minimum
	copied, err := e.store.Duplicate(e.ctxA, p.ID)
	if err != nil {
		t.Fatalf("duplicate: %v", err)
	}
	if got := e.rawPrice(t, copied.ID); got != "7.50" {
		t.Fatalf("after duplicate: copy price = %s, want 7.50", got)
	}

	// bulk status change — status is NOT in the min() predicate, so the price must
	// not move.
	if _, err := e.store.Bulk(e.ctxA, BulkInput{
		IDs: []uuid.UUID{p.ID}, Action: BulkSetStatus,
		Params: BulkParams{Status: statusPtr(StatusArchived)},
	}); err != nil {
		t.Fatalf("bulk: %v", err)
	}
	check(t, "bulk status change", "7.50")

	// single status change, same reason
	if _, err := e.store.Update(e.ctxA, p.ID, UpdateInput{
		Status: Optional[Status]{Set: true, Value: StatusActive},
	}); err != nil {
		t.Fatalf("update status: %v", err)
	}
	check(t, "single status change", "7.50")
}

func statusPtr(s Status) *Status { return &s }

// A no-op replace must write an IDENTICAL variant_index. Without ORDER BY
// v.position inside string_agg the aggregation order is unspecified, so two
// recomputes over identical data can differ — and variant_index feeds the GENERATED
// search_vector, so the column and its GIN entry get rewritten on a save that
// changed nothing, bloating the index and bumping updated_at.
func TestVariantIndexIsStableAcrossIdenticalSaves(t *testing.T) {
	e := newEnv(t)
	p := e.mustCreate(t, e.ctxA, CreateInput{Name: "Stable", SKU: "STABLE-1", Price: "10.00"})

	in := set([]string{"Size"},
		VariantInput{OptionValues: []string{"S"}, Price: "10.00", SKU: strptr("ST-S")},
		VariantInput{OptionValues: []string{"M"}, Price: "11.00", SKU: strptr("ST-M")},
		VariantInput{OptionValues: []string{"L"}, Price: "12.00", SKU: strptr("ST-L")},
	)
	e.mustReplace(t, e.ctxA, p.ID, in)
	first := e.rawVariantIndex(t, p.ID)
	if first == "" {
		t.Fatal("variant_index is empty after a save with three variants")
	}
	// Position order, not insertion or physical order.
	if want := "ST-S S ST-M M ST-L L"; first != want {
		t.Fatalf("variant_index = %q, want %q (ORDER BY v.position)", first, want)
	}
	for i := 0; i < 3; i++ {
		e.mustReplace(t, e.ctxA, p.ID, in)
		if got := e.rawVariantIndex(t, p.ID); got != first {
			t.Fatalf("recompute %d produced %q, first produced %q — the aggregation order "+
				"is unspecified", i, got, first)
		}
	}
}

// ---------------------------------------------------------------------------
// VAR-T07 — all variants inactive retains the last price
// ---------------------------------------------------------------------------

func TestVART07AllInactiveRetainsTheLastKnownPrice(t *testing.T) {
	e := newEnv(t)
	p := e.mustCreate(t, e.ctxA, CreateInput{Name: "Inactive", SKU: "INACT-1", Price: "99.00"})

	e.mustReplace(t, e.ctxA, p.ID, set([]string{"Size"},
		variant("25.00", "S"), variant("35.00", "M")))
	if got := e.rawPrice(t, p.ID); got != "25.00" {
		t.Fatalf("price = %s", got)
	}

	e.mustReplace(t, e.ctxA, p.ID, set([]string{"Size"},
		VariantInput{OptionValues: []string{"S"}, Price: "25.00", IsActive: active(false)},
		VariantInput{OptionValues: []string{"M"}, Price: "35.00", IsActive: active(false)},
	))
	got := e.rawPrice(t, p.ID)
	if got == "0.00" {
		t.Fatal("an all-inactive product is showing as FREE: min() is NULL and the " +
			"COALESCE retaining the previous price is missing")
	}
	if got != "25.00" {
		t.Fatalf("price = %s, want the retained 25.00", got)
	}
}

// ---------------------------------------------------------------------------
// VAR-T08 — removing all options deletes the set and makes price authored again
// ---------------------------------------------------------------------------

func TestVART08RemovingAllOptionsMakesPriceAuthoredAgain(t *testing.T) {
	e := newEnv(t)
	p := e.mustCreate(t, e.ctxA, CreateInput{Name: "Clear", SKU: "CLEAR-1", Price: "99.00"})

	e.mustReplace(t, e.ctxA, p.ID, set([]string{"Size"}, variant("25.00", "S")))

	// While variants exist, price is READ-ONLY.
	_, err := e.store.Update(e.ctxA, p.ID, UpdateInput{
		Price: Optional[string]{Set: true, Value: "50.00"},
	})
	if !isFieldIssue(err, "price", "derived_from_variants") {
		t.Fatalf("err = %v, want a 400 derived_from_variants", err)
	}
	if got := e.rawPrice(t, p.ID); got != "25.00" {
		t.Fatalf("the rejected PATCH still wrote: price = %s", got)
	}

	// THE nil-SLICE TRAP. An empty set must actually clear the rows. pgx sends a
	// nil slice as SQL NULL, and `x <> ALL(NULL)` is NULL for every row, so a
	// set-replacement written with ALL(...) over a nil slice DELETES NOTHING and
	// returns success. Asserted on the row count, not on the response.
	out := e.mustReplace(t, e.ctxA, p.ID, set(nil))
	if n := e.countVariants(t, p.ID); n != 0 {
		t.Fatalf("%d variants survived a clear-the-set request", n)
	}
	if len(out.Data) != 0 || len(out.OptionNames) != 0 {
		t.Fatalf("response still carries a set: %+v", out)
	}
	if out.Product.PriceIsFrom {
		t.Fatal("price_is_from is still true after clearing the set")
	}

	// And price is authored again.
	after, err := e.store.Update(e.ctxA, p.ID, UpdateInput{
		Price: Optional[string]{Set: true, Value: "50.00"},
	})
	if err != nil {
		t.Fatalf("price is still read-only after clearing the set: %v", err)
	}
	if after.Price != "50.00" {
		t.Fatalf("price = %s", after.Price)
	}
}

// ---------------------------------------------------------------------------
// VAR-T09 — the price filter and sort still use idx_products_org_price
// ---------------------------------------------------------------------------

// An EXPLAIN assertion, NOT a timing: a timing on a test-sized table measures
// nothing, and the risk this guards is that variants changed what `products.price`
// MEANS — from-price is written into the column by a recompute, and the obvious
// alternative implementation is a correlated `coalesce((SELECT min(price) FROM
// product_variants …), p.price)` in the list query. That alternative is invisible to
// every other test in this file (it returns the same rows) and it makes the price
// column unindexable and the list query O(products x variants). This gate is what
// stands between that refactor and the 10k-product tenant.
//
// THE FIXTURE IS AT THE 10k SCALE THE GATE NAMES, and `enable_seqscan` is left ON.
// The first version of this test did the opposite — 40 rows with
// `enable_seqscan = off` — and asserted `idx_products_org_price` appears in the plan
// for BOTH the filter and the sort. The sort half held. The filter half could never
// hold, for a reason that has nothing to do with variants:
//
//	Under FORCE ROW LEVEL SECURITY with a NOBYPASSRLS role, the policy qual
//	`organization_id = (SELECT app_current_org())` is a SECURITY qual, and
//	PostgreSQL will not evaluate a non-leakproof qual before a security qual.
//	Index conditions are evaluated before quals, so a non-leakproof qual can
//	never be promoted to an index condition on an RLS-protected table.
//	`numeric_ge` and `numeric_le` have `proleakproof = false` (16.14, and every
//	version — a numeric comparison can raise, and the error text can leak a value).
//
// So `price >= $n` is a heap Filter for app_rw no matter what index exists. It was a
// Filter in 0003 and it is a Filter now. Measured, same role, same table, same
// transaction: `updated_at >= now() - '1 day'` (timestamptz_ge, leakproof) IS promoted
// to `Index Cond` on idx_products_org_updated; the price range is not. The index is
// reachable for the tenant predicate and for ORDERING, and that is the whole of what
// is available.
//
// The assertions below are therefore the strongest TRUE ones, and are strictly
// stronger than the original `strings.Contains`:
//
//   - price sort: idx_products_org_price supplies the ORDER, proven by the absence of
//     a full Sort node. `Contains` alone would still pass if the index were used only
//     for the tenant predicate and every row then sorted.
//   - price filter: the predicate is applied against the plain `price` COLUMN and the
//     plan never touches product_variants. That is the regression this gate exists to
//     catch, stated as something RLS permits it to assert.
func TestVART09PriceFilterAndSortUseTheOrgPriceIndex(t *testing.T) {
	e := newEnv(t)
	for i := 0; i < 40; i++ {
		p := e.mustCreate(t, e.ctxA, CreateInput{
			Name: fmt.Sprintf("Plan %02d", i), SKU: fmt.Sprintf("PLAN-%02d", i),
			Price: fmt.Sprintf("%d.00", 10+i), Status: StatusActive,
		})
		if i%2 == 0 {
			e.mustReplace(t, e.ctxA, p.ID, set([]string{"Size"},
				variant(fmt.Sprintf("%d.00", 5+i), "S")))
		}
	}
	// Scale, in one statement. The 40 rows above are the ones that exercise the
	// from-price rewrite; these 10k are what make the planner's choice the choice it
	// makes in production. A per-row Create loop would take minutes for no extra
	// coverage — these rows only have to exist and be ANALYZEd.
	if _, err := e.d.AdminPool.Exec(context.Background(), `
INSERT INTO products (organization_id, name, sku, price, status)
SELECT $1, 'Bulk ' || g, 'BULK-' || g, (g % 5000)::numeric + 0.50, 'active'
  FROM generate_series(1, 10000) g`, e.seed.A.ID); err != nil {
		t.Fatalf("seed 10k: %v", err)
	}
	if _, err := e.d.AdminPool.Exec(context.Background(), `analyze products`); err != nil {
		t.Fatalf("analyze: %v", err)
	}

	t.Run("price sort is index-ordered", func(t *testing.T) {
		plan, err := e.explainList(t, ListQuery{
			SortKey: "price", SortDir: dirASC, Page: 1, Limit: 25,
		})
		if err != nil {
			t.Fatalf("explain: %v", err)
		}
		if !strings.Contains(plan, "idx_products_org_price") {
			t.Fatalf("the plan no longer reaches idx_products_org_price:\n%s", plan)
		}
		// A full Sort node means the index was NOT supplying the order. Incremental
		// Sort is the expected shape and is not this string: idx_products_org_price is
		// (organization_id, price) and the ORDER BY carries a p.id tiebreak, so price
		// is presorted and only each price group is sorted. Both are index-ordered;
		// `->  Sort` is not.
		for _, line := range strings.Split(plan, "\n") {
			if strings.TrimSpace(line) == "->  Sort" {
				t.Fatalf("the whole result is being sorted, so the index is not supplying the order:\n%s", plan)
			}
		}
		if !strings.Contains(plan, "Presorted Key: p.price") &&
			strings.Contains(plan, "Sort Key:") {
			t.Fatalf("a sort appears with no presorted price key:\n%s", plan)
		}
	})

	t.Run("price filter stays on the price column", func(t *testing.T) {
		plan, err := e.explainList(t, ListQuery{
			PriceMin: strptr("45.00"), PriceMax: strptr("48.00"),
			SortKey: "price", SortDir: dirASC, Page: 1, Limit: 25,
		})
		if err != nil {
			t.Fatalf("explain: %v", err)
		}
		// The bare column, both bounds, one node. A from-price read through
		// product_variants would show up as `SubPlan`/`InitPlan` over that table or a
		// join node, and the literal below would not appear at all.
		if !strings.Contains(plan, "price >= 45.00") || !strings.Contains(plan, "price <= 48.00") {
			t.Fatalf("the price range is no longer a predicate on products.price:\n%s", plan)
		}
		if strings.Contains(plan, "product_variants") {
			t.Fatalf("the list plan reads product_variants; from-price must stay a stored column:\n%s", plan)
		}
		for _, join := range []string{"Nested Loop", "Hash Join", "Merge Join"} {
			if strings.Contains(plan, join) {
				t.Fatalf("the list plan gained a %s:\n%s", join, plan)
			}
		}
	})
}

// explainList runs EXPLAIN over the SAME statement pgSearcher builds, so the
// assertion is about production SQL and not about a hand-written approximation.
//
// It runs inside WithTenantTx as app_rw, which is load-bearing: RLS is what
// determines which quals may become index conditions (see VAR-T09). An EXPLAIN taken
// on the admin pool shows a DIFFERENT and more optimistic plan for the same SQL — the
// price range becomes an Index Cond there — so probing as anything but the
// application role would assert a plan production never gets.
//
// enable_seqscan is deliberately LEFT ON. Turning it off forces some index path and
// so makes a "did we regress to a seq scan" assertion structurally unable to fail;
// the plans here are the planner's real choices at the seeded scale.
func (e *env) explainList(t *testing.T, q ListQuery) (string, error) {
	t.Helper()
	return db.WithTenantTx(e.ctxA, e.d.Pool, func(tx pgx.Tx) (string, error) {
		col := q.sortCol()
		args := append(filterArgs(q), q.Limit, (q.Page-1)*q.Limit)
		sql := fmt.Sprintf(`
EXPLAIN (COSTS OFF)
WITH q AS (
    SELECT websearch_to_tsquery('simple', $1) || websearch_to_tsquery('english', $1) AS tsq
)
SELECT p.id, (%[1]s)::text
  FROM products p
 WHERE %[2]s
 ORDER BY %[3]s
 LIMIT $%[4]d OFFSET $%[5]d`,
			col.expr, filterSQL("p"), q.orderBy(), filterBinds+1, filterBinds+2)

		rows, err := tx.Query(e.ctxA, sql, args...)
		if err != nil {
			return "", err
		}
		defer rows.Close()
		var b strings.Builder
		for rows.Next() {
			var line string
			if err := rows.Scan(&line); err != nil {
				return "", err
			}
			b.WriteString(line)
			b.WriteByte('\n')
		}
		return b.String(), rows.Err()
	})
}

// ---------------------------------------------------------------------------
// VAR-T10 / VAR-T11 — image ownership and the cascade
// ---------------------------------------------------------------------------

func TestVART10VariantImageMustBelongToTheSameProduct(t *testing.T) {
	e := newEnv(t)
	a := e.mustCreate(t, e.ctxA, CreateInput{Name: "Own", SKU: "OWN-1", Price: "10.00"})
	b := e.mustCreate(t, e.ctxA, CreateInput{Name: "Other", SKU: "OTHER-1", Price: "10.00"})
	imgA := e.seedImage(t, e.seed.A.ID, a.ID, 0)
	imgB := e.seedImage(t, e.seed.A.ID, b.ID, 0)

	pB := e.mustCreate(t, e.ctxB, CreateInput{Name: "Foreign", SKU: "FOREIGN-1", Price: "10.00"})
	imgForeign := e.seedImage(t, e.seed.B.ID, pB.ID, 0)

	// The happy path first, or the rejections below prove nothing.
	e.mustReplace(t, e.ctxA, a.ID, set([]string{"Color"},
		VariantInput{OptionValues: []string{"Red"}, Price: "1.00", ImageID: &imgA}))

	// THE THREAT IS NOT THE OBVIOUS ONE. imgB is in the SAME org, so the composite
	// FK and the RLS WITH CHECK both pass; only the product-scoped SELECT refuses
	// it. All three causes answer identically.
	for _, tc := range []struct {
		name string
		id   uuid.UUID
	}{
		{"another product in the same tenant", imgB},
		{"another tenant's image", imgForeign},
		{"an id that does not exist", uuid.New()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := tc.id
			_, err := e.replace(e.ctxA, a.ID, set([]string{"Color"},
				VariantInput{OptionValues: []string{"Blue"}, Price: "1.00", ImageID: &id}))
			var imageErr *ErrVariantImage
			if !errors.As(err, &imageErr) {
				t.Fatalf("err = %v, want ErrVariantImage", err)
			}
			apiErr := imageErr.APIError()
			if apiErr.Status != http.StatusNotFound {
				t.Fatalf("status = %d, want 404", apiErr.Status)
			}
			if apiErr.Details != nil {
				t.Fatalf("details = %#v, want null — anything else is a membership oracle",
					apiErr.Details)
			}
			if apiErr.Message != "One or more images could not be found." {
				t.Fatalf("message = %q; it must be byte-identical for all three causes",
					apiErr.Message)
			}
		})
	}

	// The prior set survived every rejection.
	if n := e.countVariants(t, a.ID); n != 1 {
		t.Fatalf("%d variants after three rejected saves, want 1", n)
	}
}

// Deleting the image NULLs image_id and the variant SURVIVES. The column list on
// ON DELETE SET NULL is what makes that work: a bare form would try to null the
// NOT NULL organization_id and the delete would FAIL instead.
func TestVART10DeletingAnImageDetachesTheVariantWithoutDeletingIt(t *testing.T) {
	e := newEnv(t)
	p := e.mustCreate(t, e.ctxA, CreateInput{Name: "Detach", SKU: "DETACH-1", Price: "10.00"})
	img := e.seedImage(t, e.seed.A.ID, p.ID, 0)
	e.mustReplace(t, e.ctxA, p.ID, set([]string{"Color"},
		VariantInput{OptionValues: []string{"Red"}, Price: "1.00", ImageID: &img}))

	if _, err := e.d.AdminPool.Exec(context.Background(),
		`delete from product_images where id = $1`, img); err != nil {
		t.Fatalf("deleting the image FAILED, which is the bare-ON-DELETE-SET-NULL bug: %v", err)
	}

	after, err := e.store.GetVariants(e.ctxA, p.ID)
	if err != nil {
		t.Fatalf("get variants: %v", err)
	}
	if len(after.Data) != 1 {
		t.Fatalf("the variant was deleted with its image: %d rows", len(after.Data))
	}
	if after.Data[0].ImageID != nil {
		t.Fatalf("image_id = %v, want nil", after.Data[0].ImageID)
	}
}

// VAR-T11. Variants hold no storage_key, so they add no second reference to an
// object and the 0004 reference-counting deletion guard is untouched. Asserted
// structurally: the column does not exist, so no code can create the reference.
func TestVART11VariantsHoldNoStorageKey(t *testing.T) {
	e := newEnv(t)
	var n int
	if err := e.d.AdminPool.QueryRow(context.Background(), `
		select count(*) from information_schema.columns
		 where table_name = 'product_variants'
		   and column_name in ('storage_key', 'url', 'thumb_url')`).Scan(&n); err != nil {
		t.Fatalf("probe: %v", err)
	}
	if n != 0 {
		t.Fatalf("product_variants has %d storage columns: a variant now holds a SECOND "+
			"reference to an object key, and media's reference-counting deletion guard "+
			"no longer sees it", n)
	}
}

// ---------------------------------------------------------------------------
// VAR-T12 — a rejected save leaves the prior set byte-identical
// ---------------------------------------------------------------------------

func TestVART12ARejectedSaveLeavesThePriorSetByteIdentical(t *testing.T) {
	e := newEnv(t)
	p := e.mustCreate(t, e.ctxA, CreateInput{Name: "Atomic", SKU: "ATOMIC-1", Price: "10.00"})
	other := e.mustCreate(t, e.ctxA, CreateInput{Name: "Holder", SKU: "HOLDER-1", Price: "10.00"})

	good := set([]string{"Color", "Size"},
		VariantInput{OptionValues: []string{"Red", "S"}, Price: "11.00", SKU: strptr("AT-RS")},
		VariantInput{OptionValues: []string{"Blue", "M"}, Price: "12.00", SKU: strptr("AT-BM")},
	)
	e.mustReplace(t, e.ctxA, p.ID, good)
	beforeSet := e.canonicalSet(t, p.ID)
	beforePrice := e.rawPrice(t, p.ID)
	beforeIndex := e.rawVariantIndex(t, p.ID)

	// Every rejection reachable from the store, each of which happens AFTER the
	// DELETE would have run if the transaction were not atomic.
	rejections := []struct {
		name string
		in   ReplaceVariantsInput
	}{
		{"duplicate combination", set([]string{"Color", "Size"},
			variant("1.00", "Red", "S"), variant("2.00", "red", "s"))},
		{"sku held by another product", set([]string{"Color", "Size"},
			VariantInput{OptionValues: []string{"Green", "L"}, Price: "1.00", SKU: strptr("HOLDER-1")})},
		{"foreign image", set([]string{"Color", "Size"},
			VariantInput{OptionValues: []string{"Green", "L"}, Price: "1.00",
				ImageID: uuidPtr(e.seedImage(t, e.seed.A.ID, other.ID, 0))})},
		{"arity mismatch", set([]string{"Color", "Size"}, variant("1.00", "Green"))},
	}
	for _, tc := range rejections {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := e.replace(e.ctxA, p.ID, tc.in); err == nil {
				t.Fatal("the save was accepted")
			}
			if afterSet := e.canonicalSet(t, p.ID); afterSet != beforeSet {
				t.Fatalf("the set changed:\nbefore %s\nafter  %s", beforeSet, afterSet)
			}
			if got := e.rawPrice(t, p.ID); got != beforePrice {
				t.Fatalf("price moved: %s -> %s", beforePrice, got)
			}
			if got := e.rawVariantIndex(t, p.ID); got != beforeIndex {
				t.Fatalf("variant_index moved: %q -> %q", beforeIndex, got)
			}
		})
	}
}

func uuidPtr(id uuid.UUID) *uuid.UUID { return &id }

// canonicalSet renders a variant set as comparable TEXT, including the row IDs.
//
// fmt.Sprint over the structs would compare POINTER ADDRESSES for every nullable
// field, so two reads of an unchanged set never match and the assertion passes or
// fails on allocation luck. Including the ids is the point: an atomic rollback must
// leave the SAME ROWS, not equivalent ones.
func (e *env) canonicalSet(t *testing.T, productID uuid.UUID) string {
	t.Helper()
	got, err := e.store.GetVariants(e.ctxA, productID)
	if err != nil {
		t.Fatalf("get variants: %v", err)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "names=%s;", strings.Join(got.OptionNames, "|"))
	for _, v := range got.Data {
		fmt.Fprintf(&b, "[%s %s %s sku=%s cmp=%s w=%s img=%s active=%t pos=%d]",
			v.ID, strings.Join(v.OptionValues, "|"), v.Price,
			derefStr(v.SKU), derefStr(v.CompareAtPrice), intText(v.WeightGrams),
			uuidText(v.ImageID), v.IsActive, v.Position)
	}
	return b.String()
}

func intText(n *int) string {
	if n == nil {
		return "-"
	}
	return fmt.Sprint(*n)
}

func uuidText(id *uuid.UUID) string {
	if id == nil {
		return "-"
	}
	return id.String()
}

// ---------------------------------------------------------------------------
// VAR-T13 — search by variant SKU and option value; NO trigram on either
// ---------------------------------------------------------------------------

func TestVART13SearchFindsAProductByVariantSKUAndOptionValue(t *testing.T) {
	e := newEnv(t)
	p := e.mustCreate(t, e.ctxA, CreateInput{
		Name: "Findable", SKU: "FIND-1", Price: "10.00", Status: StatusActive,
	})
	e.mustReplace(t, e.ctxA, p.ID, set([]string{"Color"},
		VariantInput{OptionValues: []string{"Chartreuse"}, Price: "1.00", SKU: strptr("VARIANTSKU9")}))

	for _, q := range []string{"VARIANTSKU9", "Chartreuse"} {
		t.Run(q, func(t *testing.T) {
			items, _, err := e.store.List(e.ctxA, ListQuery{
				Q: q, SortKey: "relevance", SortDir: dirDESC, Desc: true, Page: 1, Limit: 25,
			})
			if err != nil {
				t.Fatalf("list: %v", err)
			}
			if len(items) != 1 || items[0].ID != p.ID {
				t.Fatalf("q=%q returned %d items; variant_index is not reaching search_vector", q, len(items))
			}
		})
	}

	// PARTIAL match on a variant SKU is explicitly NOT expected: variant_index is
	// in the tsvector but deliberately not in idx_products_name_trgm or
	// idx_products_sku_trgm. A future agent that "improves" search by adding it
	// should have to change this assertion on purpose.
	items, _, err := e.store.List(e.ctxA, ListQuery{
		Q: "RIANTSK", SortKey: "updated_at", SortDir: dirDESC, Desc: true, Page: 1, Limit: 25,
	})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(items) != 0 {
		t.Fatalf("a mid-token partial match on a variant SKU returned %d items; "+
			"VAR-T13 asserts this is NOT expected in v3", len(items))
	}
}

// ---------------------------------------------------------------------------
// VAR-T14 — duplicate copies options and variants, with EMPTY SKUs
// ---------------------------------------------------------------------------

func TestVART14DuplicateCopiesTheSetWithEmptySKUsAndRemappedImages(t *testing.T) {
	e := newEnv(t)
	p := e.mustCreate(t, e.ctxA, CreateInput{Name: "Source", SKU: "SRC-1", Price: "10.00"})
	img0 := e.seedImage(t, e.seed.A.ID, p.ID, 0)
	img1 := e.seedImage(t, e.seed.A.ID, p.ID, 1)

	e.mustReplace(t, e.ctxA, p.ID, set([]string{"Color"},
		VariantInput{OptionValues: []string{"Red"}, Price: "11.00", SKU: strptr("SRC-RED"), ImageID: &img0},
		VariantInput{OptionValues: []string{"Blue"}, Price: "12.00", SKU: strptr("SRC-BLU"), ImageID: &img1},
	))

	copied, err := e.store.Duplicate(e.ctxA, p.ID)
	if err != nil {
		t.Fatalf("duplicate: %v", err)
	}
	got, err := e.store.GetVariants(e.ctxA, copied.ID)
	if err != nil {
		t.Fatalf("get variants: %v", err)
	}
	if strings.Join(got.OptionNames, "|") != "Color" {
		t.Fatalf("option_names = %v", got.OptionNames)
	}
	if len(got.Data) != 2 {
		t.Fatalf("copied %d variants, want 2", len(got.Data))
	}
	for i, v := range got.Data {
		if v.SKU != nil {
			t.Fatalf("variant %d kept sku %q; a duplicated SKU would collide in the "+
				"shared namespace, so the copy must have none", i, *v.SKU)
		}
		if v.ImageID == nil {
			t.Fatalf("variant %d lost its image", i)
		}
		// The remap is the point: a verbatim image_id would point a variant of the
		// COPY at an image of the ORIGINAL — same org, wrong product, which is
		// exactly the state the write path refuses.
		if *v.ImageID == img0 || *v.ImageID == img1 {
			t.Fatalf("variant %d still points at the ORIGINAL's image %s", i, *v.ImageID)
		}
		var owner uuid.UUID
		if err := e.d.AdminPool.QueryRow(context.Background(),
			`select product_id from product_images where id = $1`, *v.ImageID).Scan(&owner); err != nil {
			t.Fatalf("read image owner: %v", err)
		}
		if owner != copied.ID {
			t.Fatalf("variant %d points at an image of %s, not of the copy", i, owner)
		}
	}
	// variant_index has to be recomputed, or the copy is unfindable by option value.
	if idx := e.rawVariantIndex(t, copied.ID); !strings.Contains(idx, "Red") {
		t.Fatalf("variant_index of the copy = %q, want the option values", idx)
	}
	if got := e.rawPrice(t, copied.ID); got != "11.00" {
		t.Fatalf("copy price = %s, want the copied minimum 11.00", got)
	}
}

// Duplicate is deliberately NOT gated on the variants module: a flag must not
// silently delete the tenant's data on copy.
func TestDuplicateCopiesVariantsEvenWithTheModuleOff(t *testing.T) {
	e := newEnv(t)
	p := e.mustCreate(t, e.ctxA, CreateInput{Name: "Ungated", SKU: "UNGATED-1", Price: "10.00"})
	e.mustReplace(t, e.ctxA, p.ID, set([]string{"Color"}, variant("11.00", "Red")))

	off := withFeatures(db.WithOrg(context.Background(), e.seed.A.ID, e.seed.A.Admin.ID),
		e.seed.A, feature.Set{feature.Variants: false})
	copied, err := e.store.Duplicate(off, p.ID)
	if err != nil {
		t.Fatalf("duplicate: %v", err)
	}
	if n := e.countVariants(t, copied.ID); n != 1 {
		t.Fatalf("%d variants on the copy; a disabled flag deleted the tenant's data", n)
	}
}

// ---------------------------------------------------------------------------
// VAR-T15 — variants never touch the plan quota
// ---------------------------------------------------------------------------

func TestVART15VariantsDoNotConsumeTheProductQuota(t *testing.T) {
	e := newEnv(t)
	// Free is the smallest plan, so the limit is reachable in a test.
	if _, err := e.d.AdminPool.Exec(context.Background(),
		`update subscriptions set plan = 'free' where organization_id = $1`, e.seed.A.ID); err != nil {
		t.Fatalf("downgrade: %v", err)
	}

	p := e.mustCreate(t, e.ctxA, CreateInput{Name: "Quota", SKU: "QUOTA-1", Price: "10.00"})

	before := e.planUsage(t)
	e.mustReplace(t, e.ctxA, p.ID, set([]string{"Size"},
		variant("1.00", "S"), variant("2.00", "M"), variant("3.00", "L")))
	after := e.planUsage(t)
	if before != after {
		t.Fatalf("products usage moved from %d to %d: variants are being counted as products",
			before, after)
	}

	// Fill the product quota, then prove a variant save still works.
	var limit int
	if err := e.d.AdminPool.QueryRow(context.Background(),
		`select count(*) from products where organization_id = $1 and status <> 'archived'`,
		e.seed.A.ID).Scan(&limit); err != nil {
		t.Fatalf("count: %v", err)
	}
	for i := 0; ; i++ {
		_, err := e.store.Create(e.ctxA, CreateInput{
			Name: fmt.Sprintf("Filler %d", i), SKU: fmt.Sprintf("FILL-%03d", i),
			Price: "1.00", Status: StatusActive,
		})
		if err != nil {
			var apiErr *web.APIError
			if errors.As(err, &apiErr) && apiErr.Status == http.StatusPaymentRequired {
				break
			}
			t.Fatalf("create %d: %v", i, err)
		}
		if i > 200 {
			t.Fatal("never hit the product quota")
		}
	}

	// AT the limit, a variant save is still accepted.
	e.mustReplace(t, e.ctxA, p.ID, set([]string{"Size"},
		variant("1.00", "S"), variant("2.00", "M"), variant("3.00", "L"), variant("4.00", "XL")))
	if n := e.countVariants(t, p.ID); n != 4 {
		t.Fatalf("%d variants; an org at its PRODUCT limit was refused a VARIANT", n)
	}
}

func (e *env) planUsage(t *testing.T) int {
	t.Helper()
	var n int
	if err := e.d.AdminPool.QueryRow(context.Background(),
		`select count(*) from products where organization_id = $1 and status <> 'archived'`,
		e.seed.A.ID).Scan(&n); err != nil {
		t.Fatalf("usage: %v", err)
	}
	return n
}

// ---------------------------------------------------------------------------
// VAR-T16 — the export fan-out
// ---------------------------------------------------------------------------

// One row per variant with the parent columns REPEATED, and exactly one row —
// identical to v2 — for a product without variants. This is asserted at the seam,
// because the seam is where the paging hazard lives: the "more" heuristic and the
// cursor must advance per PRODUCT, never per row.
func TestVART16ExportFansOutPerVariantWithoutPerturbingPaging(t *testing.T) {
	e := newEnv(t)
	plain := e.mustCreate(t, e.ctxA, CreateInput{
		Name: "Plain", SKU: "EXP-PLAIN", Price: "5.00", Status: StatusActive,
	})
	fanned := e.mustCreate(t, e.ctxA, CreateInput{
		Name: "Fanned", SKU: "EXP-FAN", Price: "5.00", Status: StatusActive,
	})
	img := e.seedImage(t, e.seed.A.ID, fanned.ID, 0)
	e.mustReplace(t, e.ctxA, fanned.ID, set([]string{"Color"},
		VariantInput{OptionValues: []string{"Red"}, Price: "11.00", SKU: strptr("FAN-RED"), ImageID: &img},
		VariantInput{OptionValues: []string{"Blue"}, Price: "12.00", SKU: strptr("FAN-BLU")},
		VariantInput{OptionValues: []string{"Green"}, Price: "13.00", SKU: strptr("FAN-GRN")},
	))

	filters, err := ParseListFilters(nil)
	if err != nil {
		t.Fatalf("parse filters: %v", err)
	}

	t.Run("variants enabled", func(t *testing.T) {
		rows, page := e.streamAll(t, filters, 10, true)
		if page.Products != 2 {
			t.Fatalf("page.Products = %d, want 2 — the fan-out is being counted as products, "+
				"which breaks the cursor and the more heuristic", page.Products)
		}
		if page.Rows != 4 {
			t.Fatalf("page.Rows = %d, want 4 (1 + 3)", page.Rows)
		}
		if len(rows) != 4 {
			t.Fatalf("%d callbacks, want 4", len(rows))
		}

		byProduct := map[uuid.UUID][]ExportRow{}
		for _, r := range rows {
			byProduct[r.ProductID] = append(byProduct[r.ProductID], r)
		}
		if got := len(byProduct[plain.ID]); got != 1 {
			t.Fatalf("the product WITHOUT variants emitted %d rows, want exactly 1", got)
		}
		if byProduct[plain.ID][0].Variant != nil {
			t.Fatal("a product without variants got a non-nil Variant")
		}
		fan := byProduct[fanned.ID]
		if len(fan) != 3 {
			t.Fatalf("the fanned product emitted %d rows, want 3", len(fan))
		}
		for i, r := range fan {
			// The parent columns are REPEATED, not blanked: the file's primary
			// reader is a spreadsheet and a blank SKU column breaks every pivot.
			if r.SKU != "EXP-FAN" || r.Name != "Fanned" {
				t.Fatalf("row %d lost its parent columns: %+v", i, r)
			}
			if r.Price != "11.00" {
				t.Fatalf("row %d parent price = %s, want the FROM price 11.00", i, r.Price)
			}
			if r.Variant == nil {
				t.Fatalf("row %d has no variant", i)
			}
			if r.Variant.Position != i {
				t.Fatalf("row %d has variant position %d: the aggregate is not ordered", i, r.Variant.Position)
			}
			if strings.Join(r.OptionNames, "|") != "Color" {
				t.Fatalf("row %d option_names = %v", i, r.OptionNames)
			}
		}
		if fan[0].Variant.ImageURL == nil {
			t.Fatal("variant_image_url did not resolve through product_images")
		}
		if fan[1].Variant.ImageURL != nil {
			t.Fatalf("a variant with no image got a URL: %q", *fan[1].Variant.ImageURL)
		}
	})

	t.Run("variants disabled emits one row per product", func(t *testing.T) {
		rows, page := e.streamAll(t, filters, 10, false)
		if page.Products != 2 || page.Rows != 2 || len(rows) != 2 {
			t.Fatalf("page = %+v, rows = %d; a variants-disabled tenant must get the v2 "+
				"file exactly", page, len(rows))
		}
		for _, r := range rows {
			if r.Variant != nil || len(r.OptionNames) != 0 {
				t.Fatalf("a disabled tenant's row carries variant data: %+v", r)
			}
		}
	})

	// A page boundary must fall between PRODUCTS. With pageSize 1 the fanned
	// product's three rows all arrive in one page, and the cursor still advances by
	// exactly one product.
	t.Run("a page boundary never falls inside one product's variants", func(t *testing.T) {
		var cursor Cursor
		seen := 0
		pages := 0
		for {
			var page Page
			var err error
			page, err = db.WithTenantTx(e.ctxA, e.d.Pool, func(tx pgx.Tx) (Page, error) {
				return StreamExport(e.ctxA, tx, filters, cursor, 1, true,
					func(r ExportRow) error { seen++; return nil })
			})
			if err != nil {
				t.Fatalf("stream: %v", err)
			}
			pages++
			if page.Products > 1 {
				t.Fatalf("page %d returned %d products against pageSize 1", pages, page.Products)
			}
			cursor = page.Next
			if !page.More {
				break
			}
			if pages > 10 {
				t.Fatal("the export did not terminate: the cursor is not advancing")
			}
		}
		if seen != 4 {
			t.Fatalf("%d rows across %d pages, want 4 with no repeats or skips", seen, pages)
		}
	})
}

func (e *env) streamAll(t *testing.T, filters ListFilters, pageSize int, withVariants bool) ([]ExportRow, Page) {
	t.Helper()
	var rows []ExportRow
	page, err := db.WithTenantTx(e.ctxA, e.d.Pool, func(tx pgx.Tx) (Page, error) {
		return StreamExport(e.ctxA, tx, filters, Cursor{}, pageSize, withVariants,
			func(r ExportRow) error { rows = append(rows, r); return nil })
	})
	if err != nil {
		t.Fatalf("stream export: %v", err)
	}
	return rows, page
}

// ---------------------------------------------------------------------------
// VAR-T19 — concurrent replaces
// ---------------------------------------------------------------------------

// Two PUTs for the same product must serialise under the products row lock. Without
// it both delete the other's rows, both insert, uq_variants_position fires or does
// not depending on timing, and the from-price is recomputed from a set neither
// client sent.
func TestVART19ConcurrentReplacesSerialiseAndNeverCorruptTheSet(t *testing.T) {
	e := newEnv(t)
	p := e.mustCreate(t, e.ctxA, CreateInput{Name: "Race", SKU: "RACE-1", Price: "99.00"})

	first := set([]string{"Size"}, variant("10.00", "S"), variant("20.00", "M"))
	second := set([]string{"Size"}, variant("30.00", "L"), variant("40.00", "XL"), variant("50.00", "XXL"))

	for round := 0; round < 8; round++ {
		var wg sync.WaitGroup
		errs := make([]error, 2)
		for i, in := range []ReplaceVariantsInput{first, second} {
			wg.Add(1)
			go func(i int, in ReplaceVariantsInput) {
				defer wg.Done()
				_, errs[i] = e.replace(e.ctxA, p.ID, in)
			}(i, in)
		}
		wg.Wait()

		for i, err := range errs {
			if err == nil {
				continue
			}
			// A queued caller may time out; that is the honest answer and is in the
			// rejection table as 503. A DEADLOCK is not.
			if strings.Contains(err.Error(), "40P01") ||
				strings.Contains(strings.ToLower(err.Error()), "deadlock") {
				t.Fatalf("round %d writer %d deadlocked: %v", round, i, err)
			}
			t.Fatalf("round %d writer %d: %v", round, i, err)
		}

		// The committed state is ONE of the two sets, never a mixture. Last writer
		// wins on the whole set, which is the documented semantics of a PUT.
		got, err := e.store.GetVariants(e.ctxA, p.ID)
		if err != nil {
			t.Fatalf("get: %v", err)
		}
		values := make([]string, 0, len(got.Data))
		for _, v := range got.Data {
			values = append(values, v.OptionValues[0])
		}
		joined := strings.Join(values, ",")
		if joined != "S,M" && joined != "L,XL,XXL" {
			t.Fatalf("round %d: the set is a MIXTURE: %q", round, joined)
		}
		// And the from-price matches the set that actually won.
		wantPrice := "10.00"
		if joined == "L,XL,XXL" {
			wantPrice = "30.00"
		}
		if price := e.rawPrice(t, p.ID); price != wantPrice {
			t.Fatalf("round %d: set %q but price %s (want %s): the recompute ran against "+
				"a set neither client sent", round, joined, price, wantPrice)
		}
		// Positions are dense and unique whichever set won.
		for i, v := range got.Data {
			if v.Position != i {
				t.Fatalf("round %d: variant %d has position %d", round, i, v.Position)
			}
		}
	}
}

// ---------------------------------------------------------------------------
// THE LOCK ORDER — the deadlock nobody's unit tests can catch
// ---------------------------------------------------------------------------

// featured-curation established ONE global lock order: the curation advisory lock
// is taken BEFORE any products row lock, in every write path. curation's
// TestInvertedLockOrderDeadlocks proves the forbidden order produces a real SQLSTATE
// 40P01, so this is not theoretical.
//
// Two of this package's paths touch both: Store.Update and Store.Bulk, and both
// take the curation lock as their first statement. ReplaceVariants takes only the
// products row lock and never the curation one, so it cannot be the second half of
// a cycle. This drives all three against each other, unsynchronised, and asserts
// that nothing ever answers 40P01.
func TestVariantWritesNeverDeadlockAgainstCurationOrStatusChanges(t *testing.T) {
	e := newEnv(t)
	ids := make([]uuid.UUID, 0, 3)
	for i := 0; i < 3; i++ {
		p := e.mustCreate(t, e.ctxA, CreateInput{
			Name: fmt.Sprintf("Lock %d", i), SKU: fmt.Sprintf("LOCK-%d", i),
			Price: "10.00", Status: StatusActive,
		})
		ids = append(ids, p.ID)
		e.mustReplace(t, e.ctxA, p.ID, set([]string{"Size"}, variant("10.00", "S")))
	}
	// Feature the products, so the curation paths have rows to remove.
	e.featureAll(t, ids)

	deadlocked := func(err error) bool {
		if err == nil {
			return false
		}
		return strings.Contains(err.Error(), "40P01") ||
			strings.Contains(strings.ToLower(err.Error()), "deadlock")
	}

	for round := 0; round < 6; round++ {
		e.featureAll(t, ids)
		var wg sync.WaitGroup
		errs := make(chan error, 12)

		for _, id := range ids {
			id := id
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, err := e.replace(e.ctxA, id, set([]string{"Size"},
					variant("11.00", "S"), variant("12.00", "M")))
				errs <- err
			}()
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, err := e.store.Update(e.ctxA, id, UpdateInput{
					Status: Optional[Status]{Set: true, Value: StatusDraft},
				})
				errs <- err
			}()
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := e.store.Bulk(e.ctxA, BulkInput{
				IDs: ids, Action: BulkSetStatus,
				Params: BulkParams{Status: statusPtr(StatusArchived)},
			})
			errs <- err
		}()
		wg.Wait()
		close(errs)

		for err := range errs {
			if deadlocked(err) {
				t.Fatalf("round %d: SQLSTATE 40P01. The lock order has been inverted "+
					"somewhere in product/: the curation advisory lock must be taken "+
					"BEFORE any products row lock. See curation/seam.go and "+
					"featured-curation-contract.md §1. err = %v", round, err)
			}
		}
	}
}

func (e *env) featureAll(t *testing.T, ids []uuid.UUID) {
	t.Helper()
	if _, err := e.d.AdminPool.Exec(context.Background(),
		`update products set status = 'active' where id = any($1::uuid[])`, ids); err != nil {
		t.Fatalf("reactivate: %v", err)
	}
	if _, err := e.d.AdminPool.Exec(context.Background(),
		`delete from product_curations where organization_id = $1`, e.seed.A.ID); err != nil {
		t.Fatalf("clear curations: %v", err)
	}
	for i, id := range ids {
		if _, err := e.d.AdminPool.Exec(context.Background(), `
			insert into product_curations (organization_id, product_id, position)
			values ($1, $2, $3)`, e.seed.A.ID, id, i); err != nil {
			t.Fatalf("seed curation: %v", err)
		}
	}
}

// The archive hook itself: a status change away from active unfeatures, through
// BOTH status paths (CUR-T06).
func TestStatusChangeUnfeaturesThroughBothPaths(t *testing.T) {
	e := newEnv(t)
	ids := make([]uuid.UUID, 0, 2)
	for i := 0; i < 2; i++ {
		p := e.mustCreate(t, e.ctxA, CreateInput{
			Name: fmt.Sprintf("Feat %d", i), SKU: fmt.Sprintf("FEAT-%d", i),
			Price: "10.00", Status: StatusActive,
		})
		ids = append(ids, p.ID)
	}

	t.Run("single edit", func(t *testing.T) {
		e.featureAll(t, ids)
		if _, err := e.store.Update(e.ctxA, ids[0], UpdateInput{
			Status: Optional[Status]{Set: true, Value: StatusArchived},
		}); err != nil {
			t.Fatalf("update: %v", err)
		}
		if n := e.countCurations(t); n != 1 {
			t.Fatalf("%d curation rows, want 1", n)
		}
	})

	t.Run("active to draft also unfeatures", func(t *testing.T) {
		e.featureAll(t, ids)
		if _, err := e.store.Update(e.ctxA, ids[0], UpdateInput{
			Status: Optional[Status]{Set: true, Value: StatusDraft},
		}); err != nil {
			t.Fatalf("update: %v", err)
		}
		if n := e.countCurations(t); n != 1 {
			t.Fatalf("%d curation rows; the rule is active -> ANYTHING else, not just "+
				"archiving, or a draft product stays in a curated list silently", n)
		}
	})

	t.Run("bulk reports the count", func(t *testing.T) {
		e.featureAll(t, ids)
		out, err := e.store.Bulk(e.ctxA, BulkInput{
			IDs: ids, Action: BulkSetStatus,
			Params: BulkParams{Status: statusPtr(StatusArchived)},
		})
		if err != nil {
			t.Fatalf("bulk: %v", err)
		}
		if out.Unfeatured != 2 {
			t.Fatalf("Unfeatured = %d, want 2 — docs/04 needs it for the toast", out.Unfeatured)
		}
		if n := e.countCurations(t); n != 0 {
			t.Fatalf("%d curation rows", n)
		}
	})

	t.Run("Unfeatured is always present and zero when nothing moved", func(t *testing.T) {
		out, err := e.store.Bulk(e.ctxA, BulkInput{
			IDs: ids, Action: BulkSetStatus,
			Params: BulkParams{Status: statusPtr(StatusActive)},
		})
		if err != nil {
			t.Fatalf("bulk: %v", err)
		}
		if out.Unfeatured != 0 {
			t.Fatalf("Unfeatured = %d, want 0", out.Unfeatured)
		}
	})
}

func (e *env) countCurations(t *testing.T) int {
	t.Helper()
	var n int
	if err := e.d.AdminPool.QueryRow(context.Background(),
		`select count(*) from product_curations where organization_id = $1`, e.seed.A.ID).Scan(&n); err != nil {
		t.Fatalf("count curations: %v", err)
	}
	return n
}

// ---------------------------------------------------------------------------
// VAR-T20 — the module off
// ---------------------------------------------------------------------------

func TestVART20DisabledModuleOmitsEveryVariantField(t *testing.T) {
	e := newEnv(t)
	p := e.mustCreate(t, e.ctxA, CreateInput{Name: "Gated", SKU: "GATED-1", Price: "10.00"})
	e.mustReplace(t, e.ctxA, p.ID, set([]string{"Color"}, variant("11.00", "Red")))

	off := withFeatures(db.WithOrg(context.Background(), e.seed.A.ID, e.seed.A.Admin.ID),
		e.seed.A, feature.Set{feature.Variants: false, feature.Brands: false, feature.Featured: false})

	got, err := e.store.Get(off, p.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.OptionNames != nil || got.HasVariants != nil || got.PriceIsFrom != nil {
		t.Fatalf("a variants-disabled payload carries variant fields: %+v", got)
	}
	if got.Brand != nil {
		t.Fatal("a brands-disabled payload carries a brand")
	}
	if got.Featured != nil {
		t.Fatal("a featured-disabled payload carries the featured key: it must be ABSENT, " +
			"not null")
	}

	// The DATA is untouched — disable never deletes (FEAT-T04).
	if n := e.countVariants(t, p.ID); n != 1 {
		t.Fatalf("%d variants: disabling the module deleted data", n)
	}

	// And with the module on, the three fields are back and the featured key is
	// present-and-null for an uncurated product.
	on, err := e.store.Get(e.ctxA, p.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if on.HasVariants == nil || !*on.HasVariants || on.PriceIsFrom == nil || !*on.PriceIsFrom {
		t.Fatalf("has_variants/price_is_from = %v/%v", on.HasVariants, on.PriceIsFrom)
	}
	if on.Featured == nil {
		t.Fatal("featured is absent with the module on")
	}
	if on.Featured.Ref != nil {
		t.Fatal("an uncurated product reported a position")
	}
}

// The three-state `featured` key, asserted on the JSON rather than the struct: it
// is the serialisation that the contract fixes, and omitempty alone cannot produce
// it.
func TestFeaturedKeyHasThreeDistinctSerialisations(t *testing.T) {
	e := newEnv(t)
	p := e.mustCreate(t, e.ctxA, CreateInput{
		Name: "Feat", SKU: "FEATJSON-1", Price: "10.00", Status: StatusActive,
	})

	off := withFeatures(db.WithOrg(context.Background(), e.seed.A.ID, e.seed.A.Admin.ID),
		e.seed.A, feature.Set{feature.Featured: false})
	if body := e.marshal(t, off, p.ID); strings.Contains(body, `"featured"`) {
		t.Fatalf("module off must OMIT the key: %s", body)
	}
	if body := e.marshal(t, e.ctxA, p.ID); !strings.Contains(body, `"featured":null`) {
		t.Fatalf("module on + uncurated must be an explicit null: %s", body)
	}
	e.featureAll(t, []uuid.UUID{p.ID})
	if body := e.marshal(t, e.ctxA, p.ID); !strings.Contains(body, `"featured":{"position":0}`) {
		t.Fatalf("module on + curated must carry the dense position: %s", body)
	}
}

func (e *env) marshal(t *testing.T, ctx context.Context, id uuid.UUID) string {
	t.Helper()
	p, err := e.store.Get(ctx, id)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return string(raw)
}

// ---------------------------------------------------------------------------
// The three filters, and meta.total
// ---------------------------------------------------------------------------

// THE COUNT SUBQUERY'S ARG SLICE IS THE SITE A GREEN SUITE MISSES. Every filter is
// `($n IS NULL OR …)`, so a misnumbered or short-sliced parameter reads as "filter
// absent": `data` comes back correctly filtered while `meta.total` counts the whole
// catalogue. Nothing else in the system notices. These cases assert the TOTAL, not
// only the rows, for all three new filters and on BOTH the populated and the
// past-the-end page — the two paths bind their arguments separately.
func TestMetaTotalHonoursEveryNewFilter(t *testing.T) {
	e := newEnv(t)
	brandA := e.seedBrand(t, e.seed.A.ID, "Acme")
	brandB := e.seedBrand(t, e.seed.A.ID, "Beta")

	// 6 products: 2 branded Acme (one with variants), 2 branded Beta, 2 unbranded.
	// One Acme product is featured.
	mk := func(name, sku string, brand *uuid.UUID, variants bool) uuid.UUID {
		p := e.mustCreate(t, e.ctxA, CreateInput{
			Name: name, SKU: sku, Price: "10.00", Status: StatusActive, BrandID: brand,
		})
		if variants {
			e.mustReplace(t, e.ctxA, p.ID, set([]string{"Size"}, variant("9.00", "S")))
		}
		return p.ID
	}
	acme1 := mk("Acme one", "ACME-1", &brandA, true)
	mk("Acme two", "ACME-2", &brandA, false)
	mk("Beta one", "BETA-1", &brandB, false)
	mk("Beta two", "BETA-2", &brandB, true)
	mk("Bare one", "BARE-1", nil, false)
	mk("Bare two", "BARE-2", nil, false)
	e.featureAll(t, []uuid.UUID{acme1})

	tri := func(b bool) *bool { return &b }
	cases := []struct {
		name  string
		q     ListQuery
		total int
	}{
		{"brand_id", ListQuery{BrandID: &brandA}, 2},
		{"brand_id=none", ListQuery{BrandNone: true}, 2},
		{"has_variants=true", ListQuery{HasVariants: tri(true)}, 2},
		{"has_variants=false", ListQuery{HasVariants: tri(false)}, 4},
		{"featured=true", ListQuery{Featured: tri(true)}, 1},
		{"featured=false", ListQuery{Featured: tri(false)}, 5},
		{"brand_id + has_variants", ListQuery{BrandID: &brandA, HasVariants: tri(true)}, 1},
		{"all three", ListQuery{BrandID: &brandA, HasVariants: tri(true), Featured: tri(true)}, 1},
		{"no filter", ListQuery{}, 6},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			q := tc.q
			q.SortKey, q.SortDir, q.Desc = "updated_at", dirDESC, true
			q.Page, q.Limit = 1, 25

			items, meta, err := e.store.List(e.ctxA, q)
			if err != nil {
				t.Fatalf("list: %v", err)
			}
			if len(items) != tc.total {
				t.Fatalf("data has %d rows, want %d", len(items), tc.total)
			}
			if meta.Total != tc.total {
				t.Fatalf("meta.total = %d but data has %d rows. The count subquery is "+
					"IGNORING this filter — check that it binds filterArgs(q) and not a "+
					"slice prefix.", meta.Total, len(items))
			}

			// The past-the-end page binds its arguments in a SECOND statement, and
			// PRD-T07 requires accurate meta there too.
			q.Page = 99
			empty, meta2, err := e.store.List(e.ctxA, q)
			if err != nil {
				t.Fatalf("list page 99: %v", err)
			}
			if len(empty) != 0 {
				t.Fatalf("page 99 returned %d rows", len(empty))
			}
			if meta2.Total != tc.total {
				t.Fatalf("the EMPTY-PAGE count query ignores this filter: total = %d, want %d",
					meta2.Total, tc.total)
			}
		})
	}
}

func (e *env) seedBrand(t *testing.T, org uuid.UUID, name string) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	if err := e.d.AdminPool.QueryRow(context.Background(), `
		insert into brands (organization_id, name, slug) values ($1, $2, $3) returning id`,
		org, name, strings.ToLower(name)).Scan(&id); err != nil {
		t.Fatalf("seed brand: %v", err)
	}
	return id
}

// BRA-T02 / BRA-T03: assign on create, assign on update, clear with null, and the
// two filter forms return the right rows.
func TestBrandAssignmentAndFilter(t *testing.T) {
	e := newEnv(t)
	brand := e.seedBrand(t, e.seed.A.ID, "Acme")
	foreign := e.seedBrand(t, e.seed.B.ID, "Foreign")

	created, err := e.store.Create(e.ctxA, CreateInput{
		Name: "Branded", SKU: "BR-1", Price: "10.00", Status: StatusActive, BrandID: &brand,
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if created.Brand == nil || created.Brand.ID != brand {
		t.Fatalf("brand = %+v", created.Brand)
	}

	// Clear with null.
	cleared, err := e.store.Update(e.ctxA, created.ID, UpdateInput{
		BrandID: Optional[*uuid.UUID]{Set: true, Value: nil},
	})
	if err != nil {
		t.Fatalf("clear: %v", err)
	}
	if cleared.Brand != nil {
		t.Fatalf("brand survived a null: %+v", cleared.Brand)
	}

	// Re-assign.
	if _, err := e.store.Update(e.ctxA, created.ID, UpdateInput{
		BrandID: Optional[*uuid.UUID]{Set: true, Value: &brand},
	}); err != nil {
		t.Fatalf("reassign: %v", err)
	}

	// A nonexistent brand and ANOTHER TENANT'S brand must produce the SAME error,
	// or the endpoint is a membership oracle.
	unknown := uuid.New()
	for _, tc := range []struct {
		name string
		id   uuid.UUID
	}{
		{"unknown", unknown},
		{"another tenant's", foreign},
	} {
		t.Run(tc.name+" brand", func(t *testing.T) {
			id := tc.id
			_, err := e.store.Create(e.ctxA, CreateInput{
				Name: "Bad", SKU: "BAD-" + id.String()[:8], Price: "1.00",
				Status: StatusDraft, BrandID: &id,
			})
			if !isFieldIssue(err, "brand_id", "not_found") {
				t.Fatalf("err = %v, want 400 brand_id/not_found", err)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// sort=featured
// ---------------------------------------------------------------------------

// CUR-T07. Curated products first in curated order, then the default sort, and
// NULLS LAST in both directions.
func TestSortFeaturedOrdersCuratedFirst(t *testing.T) {
	e := newEnvRedis(t)
	ids := make([]uuid.UUID, 0, 4)
	for i := 0; i < 4; i++ {
		p := e.mustCreate(t, e.ctxA, CreateInput{
			Name: fmt.Sprintf("Sort %d", i), SKU: fmt.Sprintf("SORT-%d", i),
			Price: "10.00", Status: StatusActive,
		})
		ids = append(ids, p.ID)
	}
	// Feature the LAST two, in reverse order, so curated order cannot be confused
	// with insertion or updated_at order.
	if _, err := e.d.AdminPool.Exec(context.Background(), `
		insert into product_curations (organization_id, product_id, position)
		values ($1, $2, 0), ($1, $3, 1)`, e.seed.A.ID, ids[3], ids[2]); err != nil {
		t.Fatalf("seed curations: %v", err)
	}

	for _, dir := range []struct {
		name string
		q    ListQuery
	}{
		{"featured", ListQuery{SortKey: SortFeatured, SortDir: dirASC, Page: 1, Limit: 25}},
		{"-featured", ListQuery{SortKey: SortFeatured, SortDir: dirDESC, Desc: true, Page: 1, Limit: 25}},
	} {
		t.Run(dir.name, func(t *testing.T) {
			items, meta, err := e.store.List(e.ctxA, dir.q)
			if err != nil {
				t.Fatalf("list: %v", err)
			}
			if meta.Total != 4 || len(items) != 4 {
				t.Fatalf("total %d, items %d", meta.Total, len(items))
			}
			if items[0].ID != ids[3] || items[1].ID != ids[2] {
				t.Fatal("the curated block is not first, in curated order")
			}
		})
	}

	// Page 2 of a featured sort must not silently return page 1's rows: the cursor
	// is unusable for this key, so the cold path has to serve it.
	page2, _, err := e.store.List(e.ctxA, ListQuery{
		SortKey: SortFeatured, SortDir: dirASC, Page: 2, Limit: 2,
	})
	if err != nil {
		t.Fatalf("list page 2: %v", err)
	}
	if len(page2) != 2 {
		t.Fatalf("page 2 has %d rows, want 2", len(page2))
	}
	for _, p := range page2 {
		if p.ID == ids[3] || p.ID == ids[2] {
			t.Fatal("page 2 repeated a curated row: the keyset cursor is being used for " +
				"a sort whose column is NULL for most rows")
		}
	}
}

// ---------------------------------------------------------------------------
// GetVariants
// ---------------------------------------------------------------------------

func TestGetVariantsIsNotACrossTenantProbe(t *testing.T) {
	e := newEnv(t)
	pB := e.mustCreate(t, e.ctxB, CreateInput{Name: "B", SKU: "PROBE-B", Price: "10.00"})
	e.mustReplace(t, e.ctxB, pB.ID, set([]string{"Color"}, variant("1.00", "Red")))

	// Org A asking for org B's product must get the SAME answer as for an id that
	// does not exist: 404, not an empty set.
	_, err := e.store.GetVariants(e.ctxA, pB.ID)
	if !errors.Is(err, pgx.ErrNoRows) && !db.IsNoRows(err) {
		t.Fatalf("err = %v, want pgx.ErrNoRows (which the handler maps to 404)", err)
	}
	_, err = e.store.GetVariants(e.ctxA, uuid.New())
	if !errors.Is(err, pgx.ErrNoRows) && !db.IsNoRows(err) {
		t.Fatalf("err = %v", err)
	}

	// And a product with NO variants is an empty set, never a 404 and never null.
	pA := e.mustCreate(t, e.ctxA, CreateInput{Name: "A", SKU: "PROBE-A", Price: "10.00"})
	got, err := e.store.GetVariants(e.ctxA, pA.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Data == nil || got.OptionNames == nil {
		t.Fatalf("Data and OptionNames must never serialise as null: %+v", got)
	}
	if len(got.Data) != 0 {
		t.Fatalf("%d variants", len(got.Data))
	}
}

// The feature usage counter is what makes FEAT-T05's 409 correct, and it is the
// ONLY counter in the system that blocks a disable.
func TestVariantsUsageCounterBlocksDisable(t *testing.T) {
	e := newEnv(t)
	p := e.mustCreate(t, e.ctxA, CreateInput{Name: "Usage", SKU: "USAGE-1", Price: "10.00"})

	usage, err := db.WithTenantTx(e.ctxA, e.d.Pool, func(tx pgx.Tx) (feature.Usage, error) {
		return feature.UsageFor(e.ctxA, tx, feature.Variants)
	})
	if err != nil {
		t.Fatalf("usage: %v", err)
	}
	if usage.BlockingCount != 0 || usage.BlockedReason != nil {
		t.Fatalf("a tenant with NO variants is blocked from disabling: %+v", usage)
	}

	e.mustReplace(t, e.ctxA, p.ID, set([]string{"Color"},
		variant("1.00", "Red"), variant("2.00", "Blue")))

	usage, err = db.WithTenantTx(e.ctxA, e.d.Pool, func(tx pgx.Tx) (feature.Usage, error) {
		return feature.UsageFor(e.ctxA, tx, feature.Variants)
	})
	if err != nil {
		t.Fatalf("usage: %v", err)
	}
	// count(distinct product_id) — PRODUCTS with variants, not variant rows.
	if usage.Counts["products_with_variants"] != 1 {
		t.Fatalf("counts = %#v, want one PRODUCT (not two variant rows)", usage.Counts)
	}
	if usage.BlockingCount != 1 || usage.BlockedReason == nil {
		t.Fatalf("variants must BLOCK a disable while data exists: %+v", usage)
	}
	if !strings.Contains(*usage.BlockedReason, "1 product") {
		t.Fatalf("reason = %q, want the product count", *usage.BlockedReason)
	}

	// Removing them unblocks it.
	e.mustReplace(t, e.ctxA, p.ID, set(nil))
	usage, err = db.WithTenantTx(e.ctxA, e.d.Pool, func(tx pgx.Tx) (feature.Usage, error) {
		return feature.UsageFor(e.ctxA, tx, feature.Variants)
	})
	if err != nil {
		t.Fatalf("usage: %v", err)
	}
	if usage.BlockingCount != 0 {
		t.Fatalf("still blocked after removing every variant: %+v", usage)
	}
}

// curation's exported fragments must actually work against real SQL from THIS
// package's statement builders, not only in isolation.
func TestCurationFragmentsWorkInThisPackagesStatements(t *testing.T) {
	e := newEnv(t)
	if curation.SortAlias == "" || curation.SortExpr == "" {
		t.Fatal("the curation sort constants are empty")
	}
	p := e.mustCreate(t, e.ctxA, CreateInput{
		Name: "Frag", SKU: "FRAG-1", Price: "10.00", Status: StatusActive,
	})
	e.featureAll(t, []uuid.UUID{p.ID})

	// The export path needs the join too, or a CSV sorted by featured silently
	// falls back to the default order.
	filters, err := ParseListFilters(url.Values{"sort": {"featured"}})
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	rows, page := e.streamAll(t, filters, 10, true)
	if page.Products != 1 || len(rows) != 1 {
		t.Fatalf("page = %+v, rows = %d", page, len(rows))
	}
}
