package curation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/escape/e-commerce-api/db"
	"github.com/escape/e-commerce-api/internal/testutil"
	"github.com/escape/e-commerce-api/web"
)

// store_test.go covers CUR-T01, CUR-T02, CUR-T04..CUR-T08 against a real
// Postgres, through the app_rw role, so every statement runs under real RLS.
// Nothing here mocks the database: the whole point of most of these cases is what
// Postgres does.

// ---------------------------------------------------------------------------
// Fixture
// ---------------------------------------------------------------------------

type env struct {
	d     *testutil.DB
	seed  testutil.Seed
	store *Store
	ctxA  context.Context
	ctxB  context.Context
}

func newEnv(t *testing.T) *env {
	t.Helper()
	d := testutil.NewDB(t)
	seed := testutil.SeedTwoOrgs(t, d)
	ctx := context.Background()

	// The shared fixture seeds one product per org, and (once the wiring agent
	// lands the fixture change declared in internal/curation/wiring.md) five
	// curation rows per org in a deliberately non-sequential order. These tests
	// assert on exact orders and counts, so start from an empty curation table.
	if _, err := d.AdminPool.Exec(ctx, `delete from product_curations`); err != nil {
		t.Fatalf("clear product_curations: %v", err)
	}
	if _, err := d.AdminPool.Exec(ctx,
		`delete from activity_logs where entity_type = 'organization'`); err != nil {
		t.Fatalf("clear activity: %v", err)
	}

	return &env{
		d:     d,
		seed:  seed,
		store: NewStore(d.Pool),
		ctxA:  db.WithOrg(ctx, seed.A.ID, seed.A.Admin.ID),
		ctxB:  db.WithOrg(ctx, seed.B.ID, seed.B.Admin.ID),
	}
}

// seedProduct writes a product with the ADMIN pool, bypassing RLS: org B's
// products have to exist for the cross-tenant cases and org A can never create
// them.
func (e *env) seedProduct(t *testing.T, org uuid.UUID, name, sku, status string) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	if err := e.d.AdminPool.QueryRow(context.Background(), `
		insert into products (organization_id, name, sku, price, status)
		values ($1, $2, $3, 19.99, $4::product_status) returning id`,
		org, name, sku, status).Scan(&id); err != nil {
		t.Fatalf("seed product %s: %v", sku, err)
	}
	return id
}

// seedProducts writes n active products for org and returns their ids.
func (e *env) seedProducts(t *testing.T, org uuid.UUID, prefix string, n int) []uuid.UUID {
	t.Helper()
	out := make([]uuid.UUID, 0, n)
	for i := 0; i < n; i++ {
		out = append(out, e.seedProduct(t, org,
			fmt.Sprintf("%s %d", prefix, i), fmt.Sprintf("%s-%03d", prefix, i), "active"))
	}
	return out
}

// storedPositions reads the RAW stored position column with the admin pool, so a
// test can tell the stored value apart from the exposed dense rank.
func (e *env) storedPositions(t *testing.T, org uuid.UUID) map[uuid.UUID]int {
	t.Helper()
	rows, err := e.d.AdminPool.Query(context.Background(),
		`select product_id, position from product_curations where organization_id = $1`, org)
	if err != nil {
		t.Fatalf("stored positions: %v", err)
	}
	defer rows.Close()
	out := map[uuid.UUID]int{}
	for rows.Next() {
		var id uuid.UUID
		var pos int
		if err := rows.Scan(&id, &pos); err != nil {
			t.Fatalf("stored positions scan: %v", err)
		}
		out[id] = pos
	}
	return out
}

func idsOf(entries []Entry) []uuid.UUID {
	out := make([]uuid.UUID, 0, len(entries))
	for _, e := range entries {
		out = append(out, e.Product.ID)
	}
	return out
}

func assertOrder(t *testing.T, entries []Entry, want []uuid.UUID) {
	t.Helper()
	got := idsOf(entries)
	if len(got) != len(want) {
		t.Fatalf("list has %d entries, want %d", len(got), len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("entry %d = %s, want %s", i, got[i], want[i])
		}
	}
	// The exposed position is always the DENSE rank, 0 … count-1, contiguous.
	for i, e := range entries {
		if e.Position != i {
			t.Fatalf("entry %d exposes position %d, want %d (dense rank)", i, e.Position, i)
		}
	}
}

func apiErr(t *testing.T, err error) *web.APIError {
	t.Helper()
	var e *web.APIError
	if !errors.As(err, &e) {
		t.Fatalf("err = %v (%T), want *web.APIError", err, err)
	}
	return e
}

// ---------------------------------------------------------------------------
// CUR-T01 — add, remove and reorder; order persists and round-trips
// ---------------------------------------------------------------------------

func TestCurationAddRemoveReorderRoundTrips(t *testing.T) {
	e := newEnv(t)
	p := e.seedProducts(t, e.seed.A.ID, "RT", 4)

	// Empty to begin with, and never a 404.
	got, err := e.store.List(e.ctxA)
	if err != nil {
		t.Fatalf("list empty: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("fresh list has %d entries, want 0", len(got))
	}

	// Add three.
	got, err = e.store.Replace(e.ctxA, []uuid.UUID{p[0], p[1], p[2]})
	if err != nil {
		t.Fatalf("add: %v", err)
	}
	assertOrder(t, got, []uuid.UUID{p[0], p[1], p[2]})

	// The order persists across transactions.
	got, err = e.store.List(e.ctxA)
	if err != nil {
		t.Fatalf("list after add: %v", err)
	}
	assertOrder(t, got, []uuid.UUID{p[0], p[1], p[2]})

	// Reorder: full reversal.
	got, err = e.store.Replace(e.ctxA, []uuid.UUID{p[2], p[1], p[0]})
	if err != nil {
		t.Fatalf("reorder: %v", err)
	}
	assertOrder(t, got, []uuid.UUID{p[2], p[1], p[0]})

	// Remove the middle one and append a new one, in one call.
	got, err = e.store.Replace(e.ctxA, []uuid.UUID{p[2], p[0], p[3]})
	if err != nil {
		t.Fatalf("remove + add: %v", err)
	}
	assertOrder(t, got, []uuid.UUID{p[2], p[0], p[3]})

	// Clearing the list is legal and is not a special case in Go.
	got, err = e.store.Replace(e.ctxA, []uuid.UUID{})
	if err != nil {
		t.Fatalf("clear: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("cleared list has %d entries, want 0", len(got))
	}
	var n int
	if err := e.d.AdminPool.QueryRow(context.Background(),
		`select count(*) from product_curations where organization_id = $1`,
		e.seed.A.ID).Scan(&n); err != nil {
		t.Fatalf("count: %v", err)
	}
	if n != 0 {
		t.Fatalf("%d rows survived the clear", n)
	}
}

// ON CONFLICT DO UPDATE rather than delete-all-then-insert, so "featured since"
// stays meaningful and a reorder does not rewrite authorship.
func TestReorderPreservesCreatedAtAndCreatedBy(t *testing.T) {
	e := newEnv(t)
	p := e.seedProducts(t, e.seed.A.ID, "KEEP", 2)

	if _, err := e.store.Replace(e.ctxA, []uuid.UUID{p[0], p[1]}); err != nil {
		t.Fatalf("first write: %v", err)
	}
	type row struct {
		createdAt string
		createdBy *uuid.UUID
	}
	read := func() map[uuid.UUID]row {
		rows, err := e.d.AdminPool.Query(context.Background(), `
			select product_id, created_at::text, created_by
			  from product_curations where organization_id = $1`, e.seed.A.ID)
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		defer rows.Close()
		out := map[uuid.UUID]row{}
		for rows.Next() {
			var id uuid.UUID
			var r row
			if err := rows.Scan(&id, &r.createdAt, &r.createdBy); err != nil {
				t.Fatalf("scan: %v", err)
			}
			out[id] = r
		}
		return out
	}
	before := read()
	if before[p[0]].createdBy == nil || *before[p[0]].createdBy != e.seed.A.Admin.ID {
		t.Fatalf("created_by = %v, want the acting admin", before[p[0]].createdBy)
	}

	// Reorder as a DIFFERENT user. Authorship must not move.
	ctxManager := db.WithOrg(context.Background(), e.seed.A.ID, e.seed.A.Manager.ID)
	if _, err := e.store.Replace(ctxManager, []uuid.UUID{p[1], p[0]}); err != nil {
		t.Fatalf("reorder: %v", err)
	}
	after := read()
	for _, id := range p {
		if after[id].createdAt != before[id].createdAt {
			t.Errorf("created_at changed for %s: %s -> %s", id, before[id].createdAt, after[id].createdAt)
		}
		if after[id].createdBy == nil || *after[id].createdBy != *before[id].createdBy {
			t.Errorf("created_by changed for %s: %v -> %v", id, before[id].createdBy, after[id].createdBy)
		}
	}
}

// ---------------------------------------------------------------------------
// CUR-T02 — a full permutation of 50 entries applies in one request
// ---------------------------------------------------------------------------

func TestFullPermutationOfFiftyEntries(t *testing.T) {
	e := newEnv(t)
	p := e.seedProducts(t, e.seed.A.ID, "PERM", MaxFeatured)

	got, err := e.store.Replace(e.ctxA, p)
	if err != nil {
		t.Fatalf("fill to the cap: %v", err)
	}
	assertOrder(t, got, p)

	// Reverse all fifty. Without SET CONSTRAINTS ... DEFERRED this raises 23505
	// mid-statement: swapping 0 and 49 transiently duplicates a position.
	reversed := make([]uuid.UUID, len(p))
	for i := range p {
		reversed[i] = p[len(p)-1-i]
	}
	got, err = e.store.Replace(e.ctxA, reversed)
	if err != nil {
		t.Fatalf("reverse fifty: %v", err)
	}
	assertOrder(t, got, reversed)

	// A single adjacent swap is the other shape of the same hazard.
	swapped := append([]uuid.UUID(nil), reversed...)
	swapped[0], swapped[1] = swapped[1], swapped[0]
	got, err = e.store.Replace(e.ctxA, swapped)
	if err != nil {
		t.Fatalf("adjacent swap: %v", err)
	}
	assertOrder(t, got, swapped)
}

// The cap is a DATABASE invariant, not only a handler check: the CHECK plus the
// UNIQUE constraint are exactly fifty slots, so a 51st row is unrepresentable
// even for a superuser going around the application.
func TestFiftyFirstSlotIsPhysicallyImpossible(t *testing.T) {
	e := newEnv(t)
	p := e.seedProducts(t, e.seed.A.ID, "CAP", 1)

	_, err := e.d.AdminPool.Exec(context.Background(), `
		insert into product_curations (organization_id, product_id, position)
		values ($1, $2, 50)`, e.seed.A.ID, p[0])
	if err == nil {
		t.Fatal("position 50 was accepted; curations_position_ck is missing")
	}
	if !strings.Contains(err.Error(), "curations_position_ck") {
		t.Fatalf("err = %v, want curations_position_ck", err)
	}
}

func TestTwoProductsCannotShareAPosition(t *testing.T) {
	e := newEnv(t)
	p := e.seedProducts(t, e.seed.A.ID, "UQ", 2)
	ctx := context.Background()

	if _, err := e.d.AdminPool.Exec(ctx, `
		insert into product_curations (organization_id, product_id, position)
		values ($1, $2, 0)`, e.seed.A.ID, p[0]); err != nil {
		t.Fatalf("first row: %v", err)
	}
	_, err := e.d.AdminPool.Exec(ctx, `
		insert into product_curations (organization_id, product_id, position)
		values ($1, $2, 0)`, e.seed.A.ID, p[1])
	if err == nil {
		t.Fatal("a duplicate position was accepted; uq_curations_position is missing")
	}
	if !strings.Contains(err.Error(), "uq_curations_position") {
		t.Fatalf("err = %v, want uq_curations_position", err)
	}
}

// ---------------------------------------------------------------------------
// CUR-T04 — a non-active product is a 409 not_active
// ---------------------------------------------------------------------------

func TestNonActiveProductIsRejected(t *testing.T) {
	e := newEnv(t)
	active := e.seedProduct(t, e.seed.A.ID, "Active", "NA-ACTIVE", "active")

	for _, status := range []string{"draft", "archived"} {
		t.Run(status, func(t *testing.T) {
			bad := e.seedProduct(t, e.seed.A.ID, "Bad "+status, "NA-"+strings.ToUpper(status), status)
			_, err := e.store.Replace(e.ctxA, []uuid.UUID{active, bad})
			api := apiErr(t, err)
			if api.Status != http.StatusConflict {
				t.Fatalf("status = %d, want 409", api.Status)
			}
			d, ok := api.Details.(map[string]any)
			if !ok || d["issue"] != "not_active" {
				t.Fatalf("details = %v, want issue not_active", api.Details)
			}
			ids, _ := d["product_ids"].([]string)
			if len(ids) != 1 || ids[0] != bad.String() {
				t.Fatalf("product_ids = %v, want [%s]", d["product_ids"], bad)
			}
			// Nothing was written: the whole PUT rolled back.
			list, err := e.store.List(e.ctxA)
			if err != nil {
				t.Fatalf("list: %v", err)
			}
			if len(list) != 0 {
				t.Fatalf("the rejected PUT left %d rows behind", len(list))
			}
		})
	}
}

// The echoed ids are sorted, so the response is deterministic.
func TestNotActiveIDsAreSorted(t *testing.T) {
	e := newEnv(t)
	var drafts []uuid.UUID
	for i := 0; i < 4; i++ {
		drafts = append(drafts, e.seedProduct(t, e.seed.A.ID,
			fmt.Sprintf("Draft %d", i), fmt.Sprintf("SORT-%d", i), "draft"))
	}
	_, err := e.store.Replace(e.ctxA, drafts)
	api := apiErr(t, err)
	got := api.Details.(map[string]any)["product_ids"].([]string)
	for i := 1; i < len(got); i++ {
		if got[i-1] > got[i] {
			t.Fatalf("product_ids not sorted: %v", got)
		}
	}
}

// THE ORACLE TEST. A DRAFT product in another tenant must answer 404, not 409:
// only a row that EXISTS can be non-active, so a "not_active" answer would
// confirm that row's existence in Org B. Tenant scope resolves FIRST.
func TestCrossTenantDraftIsA404NotAnExistenceOracle(t *testing.T) {
	e := newEnv(t)
	mine := e.seedProduct(t, e.seed.A.ID, "Mine", "ORACLE-MINE", "active")
	foreignDraft := e.seedProduct(t, e.seed.B.ID, "Theirs", "ORACLE-THEIRS", "draft")
	random := uuid.New()

	byID := map[string]uuid.UUID{"foreign draft": foreignDraft, "random uuid": random}
	var bodies []string
	for name, id := range byID {
		_, err := e.store.Replace(e.ctxA, []uuid.UUID{mine, id})
		api := apiErr(t, err)
		if api.Status != http.StatusNotFound {
			t.Fatalf("%s: status = %d, want 404 (details %v)", name, api.Status, api.Details)
		}
		if api.Details != nil {
			t.Fatalf("%s: details = %v, want nil", name, api.Details)
		}
		raw, _ := json.Marshal(api)
		bodies = append(bodies, string(raw))
	}
	// Byte-identical: same status, same code, same null details, same message.
	if bodies[0] != bodies[1] {
		t.Fatalf("a cross-tenant id is distinguishable from a random uuid:\n%s\n%s",
			bodies[0], bodies[1])
	}
}

// ---------------------------------------------------------------------------
// CUR-T05 — deleting a featured product removes its curation row (FK cascade),
// and the gap it leaves is invisible above the store layer
// ---------------------------------------------------------------------------

func TestProductDeleteCascadesAndTheGapIsInvisible(t *testing.T) {
	e := newEnv(t)
	p := e.seedProducts(t, e.seed.A.ID, "CASC", 4)
	if _, err := e.store.Replace(e.ctxA, p); err != nil {
		t.Fatalf("feature four: %v", err)
	}

	// Delete the SECOND one. No application code runs — this is the FK cascade.
	if _, err := e.d.AdminPool.Exec(context.Background(),
		`delete from products where id = $1`, p[1]); err != nil {
		t.Fatalf("delete product: %v", err)
	}

	// The stored positions are now SPARSE: 0, 2, 3.
	stored := e.storedPositions(t, e.seed.A.ID)
	if len(stored) != 3 {
		t.Fatalf("%d curation rows survived, want 3", len(stored))
	}
	if stored[p[2]] != 2 {
		t.Fatalf("stored position of p2 = %d, want 2 (the cascade leaves a gap)", stored[p[2]])
	}

	// But every read exposes the DENSE rank, so the gap is invisible.
	got, err := e.store.List(e.ctxA)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	assertOrder(t, got, []uuid.UUID{p[0], p[2], p[3]})

	// Positions() and Strip() agree with the list, because all three share the
	// row_number() fragment. "#3 in Featured" must mean the same thing everywhere.
	pos, err := db.WithTenantTx(e.ctxA, e.d.Pool,
		func(tx pgx.Tx) (map[uuid.UUID]int, error) { return Positions(e.ctxA, tx) })
	if err != nil {
		t.Fatalf("positions: %v", err)
	}
	for i, id := range []uuid.UUID{p[0], p[2], p[3]} {
		if pos[id] != i {
			t.Errorf("Positions()[%s] = %d, want %d", id, pos[id], i)
		}
	}

	// The next PUT heals the stored values.
	if _, err := e.store.Replace(e.ctxA, []uuid.UUID{p[0], p[2], p[3]}); err != nil {
		t.Fatalf("healing put: %v", err)
	}
	stored = e.storedPositions(t, e.seed.A.ID)
	for i, id := range []uuid.UUID{p[0], p[2], p[3]} {
		if stored[id] != i {
			t.Errorf("stored position of %s = %d, want %d after the healing PUT", id, stored[id], i)
		}
	}
}

// ---------------------------------------------------------------------------
// CUR-T06 — a status change away from `active` unfeatures the product
// ---------------------------------------------------------------------------

// RemoveUnlessActive is the seam both product status paths call. It is exercised
// here directly, in the caller's transaction, exactly as product/store.go will.
func TestRemoveUnlessActive(t *testing.T) {
	cases := []struct {
		name      string
		newStatus string
		wantGone  bool
	}{
		// The WIDER rule (design open question 1, resolved yes): any transition
		// away from active unfeatures. A draft product must not sit in a curated
		// list, and the narrower archive-only rule would leave one there silently.
		{"archived", "archived", true},
		{"draft — unpublishing also unfeatures", "draft", true},
		{"active is a no-op", "active", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			p := e.seedProducts(t, e.seed.A.ID, "RUA", 3)
			if _, err := e.store.Replace(e.ctxA, p); err != nil {
				t.Fatalf("feature three: %v", err)
			}

			removed, err := db.WithTenantTx(e.ctxA, e.d.Pool, func(tx pgx.Tx) (int, error) {
				return RemoveUnlessActive(e.ctxA, tx, tc.newStatus, p[1])
			})
			if err != nil {
				t.Fatalf("RemoveUnlessActive: %v", err)
			}

			want := 0
			if tc.wantGone {
				want = 1
			}
			if removed != want {
				t.Fatalf("removed = %d, want %d", removed, want)
			}

			list, err := e.store.List(e.ctxA)
			if err != nil {
				t.Fatalf("list: %v", err)
			}
			if tc.wantGone {
				assertOrder(t, list, []uuid.UUID{p[0], p[2]})
				// It RECOMPACTS: the remaining stored positions are 0 and 1, not
				// 0 and 2.
				stored := e.storedPositions(t, e.seed.A.ID)
				if stored[p[0]] != 0 || stored[p[2]] != 1 {
					t.Fatalf("stored positions = %v, want dense 0,1 after removal", stored)
				}
			} else {
				assertOrder(t, list, p)
			}
		})
	}
}

// The bulk path passes the WHOLE batch before the per-item loop, so the seam has
// to handle many ids — including ids that are not curated and ids that are not in
// the tenant. Those are silently skipped, not errors.
func TestRemoveUnlessActiveBulk(t *testing.T) {
	e := newEnv(t)
	p := e.seedProducts(t, e.seed.A.ID, "BULK", 5)
	uncurated := e.seedProduct(t, e.seed.A.ID, "Uncurated", "BULK-UNCUR", "active")
	foreign := e.seedProduct(t, e.seed.B.ID, "Foreign", "BULK-FOREIGN", "active")
	if _, err := e.d.AdminPool.Exec(context.Background(), `
		insert into product_curations (organization_id, product_id, position)
		values ($1, $2, 0)`, e.seed.B.ID, foreign); err != nil {
		t.Fatalf("feature org B's product: %v", err)
	}
	if _, err := e.store.Replace(e.ctxA, p); err != nil {
		t.Fatalf("feature five: %v", err)
	}

	batch := []uuid.UUID{p[0], p[2], p[4], uncurated, foreign, uuid.New()}
	removed, err := db.WithTenantTx(e.ctxA, e.d.Pool, func(tx pgx.Tx) (int, error) {
		return RemoveUnlessActive(e.ctxA, tx, "archived", batch...)
	})
	if err != nil {
		t.Fatalf("RemoveUnlessActive: %v", err)
	}
	if removed != 3 {
		t.Fatalf("removed = %d, want 3 (uncurated, foreign and unknown ids are skipped)", removed)
	}

	list, err := e.store.List(e.ctxA)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	assertOrder(t, list, []uuid.UUID{p[1], p[3]})

	// Org B's curation row is untouched: the DELETE is RLS-scoped.
	var n int
	if err := e.d.AdminPool.QueryRow(context.Background(),
		`select count(*) from product_curations where organization_id = $1`,
		e.seed.B.ID).Scan(&n); err != nil {
		t.Fatalf("count B: %v", err)
	}
	if n != 1 {
		t.Fatalf("org B has %d curation rows, want 1 — the removal crossed a tenant", n)
	}
}

// ---------------------------------------------------------------------------
// CUR-T07 — the sort=featured fragments
// ---------------------------------------------------------------------------

// The product package owns the statement builders, but the FRAGMENTS are this
// package's contract. They are asserted here against real SQL, so the product
// agent inherits something that is known to compile and to order correctly.
func TestSortAndFilterFragmentsAgainstRealSQL(t *testing.T) {
	e := newEnv(t)
	curated := e.seedProducts(t, e.seed.A.ID, "SORT-C", 3)
	uncurated := e.seedProducts(t, e.seed.A.ID, "SORT-U", 2)
	// Curated order is deliberately NOT id order.
	order := []uuid.UUID{curated[2], curated[0], curated[1]}
	if _, err := e.store.Replace(e.ctxA, order); err != nil {
		t.Fatalf("feature three: %v", err)
	}

	run := func(t *testing.T, sql string, args ...any) []uuid.UUID {
		t.Helper()
		out, err := db.WithTenantTx(e.ctxA, e.d.Pool, func(tx pgx.Tx) ([]uuid.UUID, error) {
			rows, err := tx.Query(e.ctxA, sql, args...)
			if err != nil {
				return nil, err
			}
			defer rows.Close()
			var ids []uuid.UUID
			for rows.Next() {
				var id uuid.UUID
				if err := rows.Scan(&id); err != nil {
					return nil, err
				}
				ids = append(ids, id)
			}
			return ids, rows.Err()
		})
		if err != nil {
			t.Fatalf("query: %v\n%s", err, sql)
		}
		return out
	}

	t.Run("sort=featured puts the curated block first, in curated order", func(t *testing.T) {
		sql := "SELECT p.id FROM products p\n" + SortJoin("p") +
			"\nORDER BY " + SortOrderBy("ASC")
		got := run(t, sql)
		if len(got) < len(order) {
			t.Fatalf("got %d rows", len(got))
		}
		for i := range order {
			if got[i] != order[i] {
				t.Fatalf("row %d = %s, want %s", i, got[i], order[i])
			}
		}
		// Everything after the curated block is uncurated.
		tail := map[uuid.UUID]bool{}
		for _, id := range got[len(order):] {
			tail[id] = true
		}
		for _, id := range uncurated {
			if !tail[id] {
				t.Errorf("uncurated product %s did not land after the curated block", id)
			}
		}
	})

	t.Run("sort=-featured keeps NULLS LAST, so curated stays first", func(t *testing.T) {
		// NULLS LAST in BOTH directions: the descending form changes only the final
		// tie breaker, so the curated block is still first and still in curated
		// order (design open question 5).
		sql := "SELECT p.id FROM products p\n" + SortJoin("p") +
			"\nORDER BY " + SortOrderBy("DESC")
		got := run(t, sql)
		for i := range order {
			if got[i] != order[i] {
				t.Fatalf("row %d = %s, want %s", i, got[i], order[i])
			}
		}
	})

	t.Run("?featured= filters both ways from one predicate", func(t *testing.T) {
		base := "SELECT p.id FROM products p WHERE true" + FilterSQL("p", 1)

		all := run(t, base, (*bool)(nil))
		yes := true
		no := false
		onlyCurated := run(t, base, &yes)
		onlyUncurated := run(t, base, &no)

		if len(onlyCurated) != 3 {
			t.Errorf("featured=true returned %d rows, want 3", len(onlyCurated))
		}
		if len(all) != len(onlyCurated)+len(onlyUncurated) {
			t.Errorf("the two halves (%d + %d) do not partition the whole (%d)",
				len(onlyCurated), len(onlyUncurated), len(all))
		}
		for _, id := range onlyUncurated {
			for _, c := range curated {
				if id == c {
					t.Errorf("featured=false returned a curated product %s", id)
				}
			}
		}
	})
}

// ---------------------------------------------------------------------------
// CUR-T08 — the dashboard strip
// ---------------------------------------------------------------------------

func TestStripReturnsTheTopEightInCuratedOrder(t *testing.T) {
	e := newEnv(t)
	p := e.seedProducts(t, e.seed.A.ID, "STRIP", 12)
	// A non-sequential curated order, so a strip that accidentally orders by id or
	// by created_at cannot pass.
	order := make([]uuid.UUID, 0, len(p))
	for i := len(p) - 1; i >= 0; i-- {
		order = append(order, p[i])
	}
	if _, err := e.store.Replace(e.ctxA, order); err != nil {
		t.Fatalf("feature twelve: %v", err)
	}

	strip, err := db.WithTenantTx(e.ctxA, e.d.Pool,
		func(tx pgx.Tx) ([]StripItem, error) { return Strip(e.ctxA, tx, 8) })
	if err != nil {
		t.Fatalf("strip: %v", err)
	}
	if len(strip) != 8 {
		t.Fatalf("strip has %d items, want 8", len(strip))
	}
	for i, item := range strip {
		if item.ID != order[i] {
			t.Fatalf("strip[%d] = %s, want %s", i, item.ID, order[i])
		}
		if item.Position != i {
			t.Fatalf("strip[%d].position = %d, want %d", i, item.Position, i)
		}
	}

	// An empty list is an empty slice, never nil: the dashboard contract is
	// "absent when the module is off, [] when on and empty".
	if _, err := e.store.Replace(e.ctxA, nil); err != nil {
		t.Fatalf("clear: %v", err)
	}
	strip, err = db.WithTenantTx(e.ctxA, e.d.Pool,
		func(tx pgx.Tx) ([]StripItem, error) { return Strip(e.ctxA, tx, 8) })
	if err != nil {
		t.Fatalf("strip empty: %v", err)
	}
	if strip == nil {
		t.Fatal("Strip returned nil; it must return an empty slice")
	}
	raw, _ := json.Marshal(strip)
	if string(raw) != "[]" {
		t.Fatalf("empty strip marshals to %s, want []", raw)
	}
}

// ---------------------------------------------------------------------------
// The thumbnail projection
// ---------------------------------------------------------------------------

func TestThumbnailIsTheSortOrderZeroImage(t *testing.T) {
	e := newEnv(t)
	p := e.seedProducts(t, e.seed.A.ID, "IMG", 2)
	ctx := context.Background()

	// Two images on p[0], deliberately inserted out of slot order.
	for _, im := range []struct {
		slot  int
		thumb string
	}{{1, "https://cdn.example.test/second/200.webp"}, {0, "https://cdn.example.test/first/200.webp"}} {
		if _, err := e.d.AdminPool.Exec(ctx, `
			insert into product_images
			    (organization_id, product_id, storage_key, url, thumb_url, sort_order)
			values ($1, $2, $3, $4, $5, $6)`,
			e.seed.A.ID, p[0], fmt.Sprintf("k/%s/%d", p[0], im.slot),
			"https://cdn.example.test/orig.jpg", im.thumb, im.slot); err != nil {
			t.Fatalf("seed image: %v", err)
		}
	}

	got, err := e.store.Replace(e.ctxA, []uuid.UUID{p[0], p[1]})
	if err != nil {
		t.Fatalf("replace: %v", err)
	}
	if got[0].Product.Image == nil {
		t.Fatal("p0 has images but image is null")
	}
	if got[0].Product.Image.ThumbURL != "https://cdn.example.test/first/200.webp" {
		t.Fatalf("thumb = %s, want the sort_order = 0 image", got[0].Product.Image.ThumbURL)
	}
	if got[1].Product.Image != nil {
		t.Fatalf("p1 has no images but image = %v", got[1].Product.Image)
	}

	// Only thumb_url is projected. A full image object would invite the screen to
	// render an original.
	raw, _ := json.Marshal(got[0].Product.Image)
	if string(raw) != `{"thumb_url":"https://cdn.example.test/first/200.webp"}` {
		t.Fatalf("image projection = %s", raw)
	}
}

// ---------------------------------------------------------------------------
// Activity log
// ---------------------------------------------------------------------------

func TestActivityLog(t *testing.T) {
	e := newEnv(t)
	p := e.seedProducts(t, e.seed.A.ID, "ACT", 3)

	count := func() int {
		var n int
		if err := e.d.AdminPool.QueryRow(context.Background(), `
			select count(*) from activity_logs
			 where organization_id = $1 and entity_type = 'organization'
			   and action = 'updated' and diff ? 'featured'`, e.seed.A.ID).Scan(&n); err != nil {
			t.Fatalf("count activity: %v", err)
		}
		return n
	}

	if _, err := e.store.Replace(e.ctxA, p); err != nil {
		t.Fatalf("first: %v", err)
	}
	if got := count(); got != 1 {
		t.Fatalf("%d entries after the first write, want 1 — one per REQUEST, not one per product", got)
	}

	// A no-op PUT — the client re-sending the same order after a failed optimistic
	// move — must not fill the feed.
	if _, err := e.store.Replace(e.ctxA, p); err != nil {
		t.Fatalf("no-op: %v", err)
	}
	if got := count(); got != 1 {
		t.Fatalf("%d entries after a no-op PUT, want 1", got)
	}

	// A reorder IS a change.
	if _, err := e.store.Replace(e.ctxA, []uuid.UUID{p[2], p[1], p[0]}); err != nil {
		t.Fatalf("reorder: %v", err)
	}
	if got := count(); got != 2 {
		t.Fatalf("%d entries after a reorder, want 2", got)
	}

	// The diff carries ONLY ids, in order — no names, no prices, no secrets.
	var diff []byte
	if err := e.d.AdminPool.QueryRow(context.Background(), `
		select diff from activity_logs
		 where organization_id = $1 and diff ? 'featured'
		 order by created_at desc limit 1`, e.seed.A.ID).Scan(&diff); err != nil {
		t.Fatalf("read diff: %v", err)
	}
	var parsed struct {
		Featured struct {
			Old []string `json:"old"`
			New []string `json:"new"`
		} `json:"featured"`
	}
	if err := json.Unmarshal(diff, &parsed); err != nil {
		t.Fatalf("parse diff %s: %v", diff, err)
	}
	if len(parsed.Featured.Old) != 3 || parsed.Featured.Old[0] != p[0].String() {
		t.Fatalf("old = %v, want the previous order", parsed.Featured.Old)
	}
	if len(parsed.Featured.New) != 3 || parsed.Featured.New[0] != p[2].String() {
		t.Fatalf("new = %v, want the new order", parsed.Featured.New)
	}
	// Nothing else in the diff.
	var keys map[string]json.RawMessage
	_ = json.Unmarshal(diff, &keys)
	if len(keys) != 1 {
		t.Fatalf("diff has %d keys, want only `featured`: %s", len(keys), diff)
	}
}

// A rolled-back PUT leaves no log entry: activity.Record runs in the same
// transaction as the mutation.
func TestRejectedPUTLeavesNoActivityEntry(t *testing.T) {
	e := newEnv(t)
	draft := e.seedProduct(t, e.seed.A.ID, "Draft", "ACT-DRAFT", "draft")
	if _, err := e.store.Replace(e.ctxA, []uuid.UUID{draft}); err == nil {
		t.Fatal("a draft product was accepted")
	}
	var n int
	if err := e.d.AdminPool.QueryRow(context.Background(),
		`select count(*) from activity_logs where diff ? 'featured'`).Scan(&n); err != nil {
		t.Fatalf("count: %v", err)
	}
	if n != 0 {
		t.Fatalf("%d log entries after a rolled-back PUT, want 0", n)
	}
}

// ---------------------------------------------------------------------------
// The index really serves the ordering
// ---------------------------------------------------------------------------

// idx_curations_org (organization_id, position) must be able to serve
// ORDER BY c.position as an ordered range scan, with NO sort node. The planner
// will still choose a seq scan on a fifty-row table, so seqscan is disabled for
// the probe: the claim under test is that the INDEX CAN serve the ordering, which
// is what stops the read degrading on a real table.
func TestListPlanUsesTheOrderedIndexAndSortsNothing(t *testing.T) {
	e := newEnv(t)
	p := e.seedProducts(t, e.seed.A.ID, "PLAN", MaxFeatured)
	if _, err := e.store.Replace(e.ctxA, p); err != nil {
		t.Fatalf("fill: %v", err)
	}

	// FORMAT JSON returns the whole plan tree as ONE row. FORMAT TEXT returns one
	// row per line, and QueryRow would silently assert on the first line only.
	plan, err := db.WithTenantTx(e.ctxA, e.d.Pool, func(tx pgx.Tx) (string, error) {
		if _, err := tx.Exec(e.ctxA, `set local enable_seqscan = off`); err != nil {
			return "", err
		}
		var out []byte
		err := tx.QueryRow(e.ctxA,
			`EXPLAIN (FORMAT JSON) `+listSQL(false), MaxFeatured).Scan(&out)
		return string(out), err
	})
	if err != nil {
		t.Fatalf("explain: %v", err)
	}
	if !strings.Contains(plan, "idx_curations_org") {
		t.Errorf("plan does not use idx_curations_org:\n%s", plan)
	}
	if strings.Contains(plan, `"Node Type": "Sort"`) {
		t.Errorf("plan contains a Sort node; the index should supply the order:\n%s", plan)
	}
}

// idx_curations_product is what makes a product delete — and the `?featured=`
// EXISTS subquery — an index lookup rather than a full scan of every tenant's
// rows. The PRIMARY KEY leads with organization_id and cannot serve it.
func TestProductIDLookupHasItsOwnIndex(t *testing.T) {
	e := newEnv(t)
	p := e.seedProducts(t, e.seed.A.ID, "IDX", 3)
	if _, err := e.store.Replace(e.ctxA, p); err != nil {
		t.Fatalf("fill: %v", err)
	}
	var plan string
	if err := e.d.AdminPool.QueryRow(context.Background(), `
		EXPLAIN (FORMAT TEXT)
		SELECT 1 FROM product_curations WHERE product_id = $1`, p[0]).Scan(&plan); err != nil {
		t.Fatalf("explain: %v", err)
	}
	// With seqscan enabled a three-row table is still a seq scan, so assert on the
	// catalogue instead: the index must EXIST with product_id leading.
	var exists bool
	if err := e.d.AdminPool.QueryRow(context.Background(), `
		select exists (
		  select 1 from pg_indexes
		   where tablename = 'product_curations'
		     and indexname = 'idx_curations_product'
		     and indexdef like '%(product_id)%')`).Scan(&exists); err != nil {
		t.Fatalf("probe index: %v", err)
	}
	if !exists {
		t.Fatal("idx_curations_product (product_id) is missing; every product delete " +
			"would sequentially scan product_curations across every organization")
	}
}

// There is deliberately NO updated_at column and therefore no set_updated_at
// trigger. Asserted so a later "consistency" edit has to argue with a test.
func TestNoUpdatedAtColumnAndNoTriggers(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	var n int
	if err := e.d.AdminPool.QueryRow(ctx, `
		select count(*) from information_schema.columns
		 where table_name = 'product_curations' and column_name = 'updated_at'`).Scan(&n); err != nil {
		t.Fatalf("probe column: %v", err)
	}
	if n != 0 {
		t.Error("product_curations grew an updated_at column")
	}
	if err := e.d.AdminPool.QueryRow(ctx, `
		select count(*) from pg_trigger t
		  join pg_class c on c.oid = t.tgrelid
		 where c.relname = 'product_curations' and not t.tgisinternal`).Scan(&n); err != nil {
		t.Fatalf("probe triggers: %v", err)
	}
	if n != 0 {
		t.Errorf("product_curations has %d user triggers; the cap and the ordering are "+
			"declarative by design", n)
	}
}

// This feature adds NO SECURITY DEFINER function: every write path is a request
// that has already proven a tenant, so there is no sweeper and no untenanted work.
//
// The assertion is scoped to product_curations rather than to a global register of
// definer names — the platform layer (0009) owns several of its own, and a global
// count here would fail for a reason that has nothing to do with curation. The
// property that matters is that NOTHING reaches this table with RLS bypassed.
func TestNoSecurityDefinerFunctionTouchesProductCurations(t *testing.T) {
	e := newEnv(t)
	rows, err := e.d.AdminPool.Query(context.Background(), `
		select p.proname from pg_proc p
		  join pg_namespace n on n.oid = p.pronamespace
		 where n.nspname = 'public' and p.prosecdef
		   and pg_get_functiondef(p.oid) ilike '%product_curations%'
		 order by 1`)
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatalf("scan: %v", err)
		}
		t.Errorf("SECURITY DEFINER function %q reads or writes product_curations; "+
			"ADR 0025 requires a written review in the migration and a register update", name)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows: %v", err)
	}
}
