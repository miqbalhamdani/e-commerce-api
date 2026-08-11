package media

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/escape/e-commerce-api/db"
	"github.com/escape/e-commerce-api/internal/testutil"
	"github.com/escape/e-commerce-api/web"
)

type fixture struct {
	t     *testing.T
	d     *testutil.DB
	seed  testutil.Seed
	store *Store
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	d := testutil.NewDB(t)
	return &fixture{t: t, d: d, seed: testutil.SeedTwoOrgs(t, d), store: NewStore(d.Pool)}
}

// ctxFor builds the tenant context the middleware would otherwise supply.
func (f *fixture) ctxFor(org testutil.Org) context.Context {
	return db.WithOrg(context.Background(), org.ID, org.Admin.ID)
}

func (f *fixture) newProduct(org testutil.Org, sku string) uuid.UUID {
	f.t.Helper()
	var id uuid.UUID
	if err := f.d.AdminPool.QueryRow(context.Background(), `
		insert into products (organization_id, name, sku, price, status, created_by)
		values ($1, $2, $3, 1.00, 'active', $4) returning id`,
		org.ID, "Product "+sku, sku, org.Admin.ID).Scan(&id); err != nil {
		f.t.Fatalf("new product: %v", err)
	}
	return id
}

func (f *fixture) register(org testutil.Org, productID *uuid.UUID, n int) (Image, error) {
	f.t.Helper()
	token, _ := NewToken()
	key := ImageKey(org.ID, token, "jpg")
	return f.store.Register(f.ctxFor(org), RegisterRow{
		ProductID: productID, StorageKey: key,
		URL: "https://cdn.example.test/" + key,
		AltText: func() *string {
			s := fmt.Sprintf("image %d", n)
			return &s
		}(),
	})
}

func (f *fixture) slots(productID uuid.UUID) []int {
	f.t.Helper()
	rows, err := f.d.AdminPool.Query(context.Background(),
		`select sort_order from product_images where product_id = $1 order by sort_order`, productID)
	if err != nil {
		f.t.Fatalf("slots: %v", err)
	}
	defer rows.Close()
	var out []int
	for rows.Next() {
		var n int
		if err := rows.Scan(&n); err != nil {
			f.t.Fatalf("scan: %v", err)
		}
		out = append(out, n)
	}
	return out
}

func apiError(t *testing.T, err error) *web.APIError {
	t.Helper()
	var api *web.APIError
	if !errors.As(err, &api) {
		t.Fatalf("error %v is not a *web.APIError", err)
	}
	return api
}

// ---------------------------------------------------------------------------

func TestRegisterAllocatesTheLowestFreeSlot(t *testing.T) {
	f := newFixture(t)
	org := f.seed.A
	pid := f.newProduct(org, "SLOT-1")

	for i := 0; i < 4; i++ {
		img, err := f.register(org, &pid, i)
		if err != nil {
			t.Fatalf("register %d: %v", i, err)
		}
		if img.SortOrder != i {
			t.Fatalf("image %d landed in slot %d", i, img.SortOrder)
		}
	}

	// Delete the middle one; the store compacts, so the next insert appends.
	images, err := f.store.ListByProduct(f.ctxFor(org), pid)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if _, err := f.store.Delete(f.ctxFor(org), images[1].ID); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if got := f.slots(pid); len(got) != 3 || got[0] != 0 || got[1] != 1 || got[2] != 2 {
		t.Fatalf("slots after delete = %v, want dense [0 1 2]", got)
	}

	img, err := f.register(org, &pid, 9)
	if err != nil {
		t.Fatalf("register after delete: %v", err)
	}
	if img.SortOrder != 3 {
		t.Fatalf("slot = %d, want 3", img.SortOrder)
	}
}

func TestRegisterWithoutAProductIsDetached(t *testing.T) {
	f := newFixture(t)
	org := f.seed.A

	// The products feature uploads before the product exists and attaches later
	// via image_ids, so product_id is nullable and detached rows must not
	// contend for a slot with each other.
	for i := 0; i < 3; i++ {
		img, err := f.register(org, nil, i)
		if err != nil {
			t.Fatalf("register %d: %v", i, err)
		}
		if img.ProductID != nil {
			t.Fatalf("image %d has a product", i)
		}
	}
}

// MED-T03 — a product holds at most ten images, and the eleventh is a friendly
// 409, not a constraint violation leaking a 500.
func TestMED_T03_EleventhImageIsRejected(t *testing.T) {
	f := newFixture(t)
	org := f.seed.A
	pid := f.newProduct(org, "CAP-1")

	for i := 0; i < MaxImagesPerProduct; i++ {
		if _, err := f.register(org, &pid, i); err != nil {
			t.Fatalf("register %d: %v", i, err)
		}
	}
	_, err := f.register(org, &pid, 10)
	if err == nil {
		t.Fatal("the eleventh image was accepted")
	}
	api := apiError(t, err)
	if api.Status != 409 || api.Code != CodeImageLimit {
		t.Fatalf("error = %d %s, want 409 IMAGE_LIMIT_REACHED", api.Status, api.Code)
	}
	details, ok := api.Details.(map[string]any)
	if !ok || details["limit"] != MaxImagesPerProduct {
		t.Fatalf("details = %#v, want {limit: 10}", api.Details)
	}
	if n := len(f.slots(pid)); n != MaxImagesPerProduct {
		t.Fatalf("%d rows, want %d", n, MaxImagesPerProduct)
	}
}

// The cap has to hold under concurrency, which a bare SELECT count(*) does not:
// under READ COMMITTED two racing inserts both see nine. The product-row lock
// serializes them, and the slot constraint is the backstop.
func TestMED_T03_ConcurrentRegistersCapAtTen(t *testing.T) {
	f := newFixture(t)
	org := f.seed.A
	pid := f.newProduct(org, "CAP-RACE")

	const attempts = 15
	var wg sync.WaitGroup
	errs := make([]error, attempts)
	wg.Add(attempts)
	for i := 0; i < attempts; i++ {
		go func(i int) {
			defer wg.Done()
			_, errs[i] = f.register(org, &pid, i)
		}(i)
	}
	wg.Wait()

	ok, limited := 0, 0
	for _, err := range errs {
		switch {
		case err == nil:
			ok++
		case apiErrorCode(err) == CodeImageLimit:
			limited++
		default:
			t.Fatalf("unexpected error: %v", err)
		}
	}
	if ok != MaxImagesPerProduct || limited != attempts-MaxImagesPerProduct {
		t.Fatalf("%d succeeded and %d were capped, want %d/%d",
			ok, limited, MaxImagesPerProduct, attempts-MaxImagesPerProduct)
	}
	if n := len(f.slots(pid)); n != MaxImagesPerProduct {
		t.Fatalf("%d rows survived, want exactly %d", n, MaxImagesPerProduct)
	}
}

func apiErrorCode(err error) web.ErrorCode {
	var api *web.APIError
	if errors.As(err, &api) {
		return api.Code
	}
	return ""
}

// MED-T04, first half — a permutation persists, and anything that is not
// exactly the current set is refused.
func TestMED_T04_Reorder(t *testing.T) {
	f := newFixture(t)
	org := f.seed.A
	pid := f.newProduct(org, "ORDER-1")

	var ids []uuid.UUID
	for i := 0; i < 4; i++ {
		img, err := f.register(org, &pid, i)
		if err != nil {
			t.Fatalf("register: %v", err)
		}
		ids = append(ids, img.ID)
	}

	t.Run("a full permutation persists", func(t *testing.T) {
		want := []uuid.UUID{ids[3], ids[0], ids[2], ids[1]}
		out, err := f.store.Reorder(f.ctxFor(org), pid, want)
		if err != nil {
			t.Fatalf("reorder: %v", err)
		}
		for i, img := range out {
			if img.ID != want[i] || img.SortOrder != i {
				t.Fatalf("position %d = %s slot %d, want %s slot %d", i, img.ID, img.SortOrder, want[i], i)
			}
		}
		// Re-read: the deferred constraint was satisfied at COMMIT.
		again, err := f.store.ListByProduct(f.ctxFor(org), pid)
		if err != nil {
			t.Fatalf("list: %v", err)
		}
		for i, img := range again {
			if img.ID != want[i] {
				t.Fatalf("after refetch position %d = %s, want %s", i, img.ID, want[i])
			}
		}
	})

	t.Run("a straight swap of adjacent slots", func(t *testing.T) {
		current, _ := f.store.ListByProduct(f.ctxFor(org), pid)
		want := []uuid.UUID{current[1].ID, current[0].ID, current[2].ID, current[3].ID}
		if _, err := f.store.Reorder(f.ctxFor(org), pid, want); err != nil {
			t.Fatalf("swap: %v", err)
		}
	})

	other := f.newProduct(org, "ORDER-2")
	foreign, err := f.register(org, &other, 0)
	if err != nil {
		t.Fatalf("register foreign: %v", err)
	}

	bad := []struct {
		name string
		ids  []uuid.UUID
	}{
		{"missing an id", ids[:3]},
		{"a duplicated id", []uuid.UUID{ids[0], ids[0], ids[1], ids[2]}},
		{"an extra id", append(append([]uuid.UUID{}, ids...), uuid.New())},
		{"an id from another product", []uuid.UUID{ids[0], ids[1], ids[2], foreign.ID}},
		{"an unknown id", []uuid.UUID{uuid.New(), ids[1], ids[2], ids[3]}},
		{"empty", nil},
	}
	for _, tt := range bad {
		t.Run(tt.name, func(t *testing.T) {
			_, err := f.store.Reorder(f.ctxFor(org), pid, tt.ids)
			if err == nil {
				t.Fatal("the partial list was accepted")
			}
			api := apiError(t, err)
			if api.Status != 422 || api.Code != CodeInvalidImageSet {
				t.Fatalf("error = %d %s, want 422 INVALID_IMAGE_SET", api.Status, api.Code)
			}
		})
	}
}

// MED-T04, second half — deleting a row commits the intent to delete the
// objects in the same transaction, so the storage delete can never be lost.
func TestDeleteWritesTheOutboxAtomically(t *testing.T) {
	f := newFixture(t)
	org := f.seed.A
	pid := f.newProduct(org, "DEL-1")

	img, err := f.register(org, &pid, 0)
	if err != nil {
		t.Fatalf("register: %v", err)
	}
	key := f.storageKeyOf(img.ID)

	res, err := f.store.Delete(f.ctxFor(org), img.ID)
	if err != nil {
		t.Fatalf("delete: %v", err)
	}
	if len(res.DeletionIDs) != 1 {
		t.Fatalf("deletion ids = %v, want one", res.DeletionIDs)
	}
	if got := f.deletionKeys(); len(got) != 1 || got[0] != key {
		t.Fatalf("outbox = %v, want [%s]", got, key)
	}

	rows, err := f.store.LoadDeletions(context.Background(), res.DeletionIDs)
	if err != nil {
		t.Fatalf("load deletions: %v", err)
	}
	// The purge task drops everything under the original's directory, so the
	// variant extension never has to be reproduced in SQL.
	if len(rows) != 1 || DirOf(rows[0].StorageKey) != DirOf(key) {
		t.Fatalf("rows = %+v", rows)
	}
}

// The trigger, not the store, is what catches this: ON DELETE CASCADE from
// products fires without any Go code running. Without it, deleting a product
// silently orphans every one of its objects.
func TestProductDeleteCascadeStillEnqueuesTheOutbox(t *testing.T) {
	f := newFixture(t)
	org := f.seed.A
	pid := f.newProduct(org, "CASCADE-1")

	for i := 0; i < 3; i++ {
		if _, err := f.register(org, &pid, i); err != nil {
			t.Fatalf("register: %v", err)
		}
	}
	before := len(f.deletionKeys())

	if _, err := f.d.AdminPool.Exec(context.Background(),
		`delete from products where id = $1`, pid); err != nil {
		t.Fatalf("delete product: %v", err)
	}
	if got := len(f.deletionKeys()) - before; got != 3 {
		t.Fatalf("cascade enqueued %d deletions, want 3", got)
	}
}

// POST /products/{id}/duplicate copies image REFERENCES: two rows, one object.
// Deleting one copy must not delete the object the other still points at.
func TestSharedStorageKeyIsNotPurgedWhileReferenced(t *testing.T) {
	f := newFixture(t)
	org := f.seed.A
	src := f.newProduct(org, "DUP-SRC")
	dst := f.newProduct(org, "DUP-DST")

	img, err := f.register(org, &src, 0)
	if err != nil {
		t.Fatalf("register: %v", err)
	}
	key := f.storageKeyOf(img.ID)

	// Exactly what product/store.go's copyImages does.
	var copyID uuid.UUID
	if err := f.d.AdminPool.QueryRow(context.Background(), `
		insert into product_images (organization_id, product_id, storage_key, url, sort_order)
		values ($1, $2, $3, $4, 0) returning id`,
		org.ID, dst, key, img.URL).Scan(&copyID); err != nil {
		t.Fatalf("copy image: %v", err)
	}

	before := len(f.deletionKeys())
	if _, err := f.store.Delete(f.ctxFor(org), img.ID); err != nil {
		t.Fatalf("delete original: %v", err)
	}
	if got := len(f.deletionKeys()); got != before {
		t.Fatalf("the shared object was enqueued for deletion while still referenced (%d -> %d)", before, got)
	}

	if _, err := f.store.Delete(f.ctxFor(org), copyID); err != nil {
		t.Fatalf("delete copy: %v", err)
	}
	if got := len(f.deletionKeys()); got != before+1 {
		t.Fatalf("the last reference did not enqueue a deletion (%d -> %d)", before, got)
	}
}

// The products feature attaches images by setting product_id and neither knows
// nor should know about sort_order. The trigger allocates the free slot, so
// that path cannot collide with the unique constraint.
func TestAttachingViaProductIDAllocatesFreeSlots(t *testing.T) {
	f := newFixture(t)
	org := f.seed.A
	pid := f.newProduct(org, "ATTACH-1")

	var detached []uuid.UUID
	for i := 0; i < 3; i++ {
		img, err := f.register(org, nil, i)
		if err != nil {
			t.Fatalf("register: %v", err)
		}
		detached = append(detached, img.ID)
	}
	// All three sit in slot 0 while detached.
	if _, err := f.d.AdminPool.Exec(context.Background(),
		`update product_images set product_id = $1 where id = any($2::uuid[])`,
		pid, detached); err != nil {
		t.Fatalf("attach: %v", err)
	}
	got := f.slots(pid)
	if len(got) != 3 || got[0] != 0 || got[1] != 1 || got[2] != 2 {
		t.Fatalf("slots after attach = %v, want [0 1 2]", got)
	}
}

// Cross-tenant ids are 404, never 403: RLS makes the row invisible, so "not
// found" is the literal truth and leaks no existence information.
func TestCrossTenantAccessIs404(t *testing.T) {
	f := newFixture(t)
	pidA := f.newProduct(f.seed.A, "TEN-A")
	imgA, err := f.register(f.seed.A, &pidA, 0)
	if err != nil {
		t.Fatalf("register: %v", err)
	}

	ctxB := f.ctxFor(f.seed.B)

	tests := []struct {
		name string
		run  func() error
	}{
		{"get", func() error { _, err := f.store.Get(ctxB, imgA.ID); return err }},
		{"delete", func() error { _, err := f.store.Delete(ctxB, imgA.ID); return err }},
		{"reorder another org's product", func() error {
			_, err := f.store.Reorder(ctxB, pidA, []uuid.UUID{imgA.ID})
			return err
		}},
		{"register onto another org's product", func() error {
			_, err := f.register(f.seed.B, &pidA, 0)
			return err
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.run()
			if err == nil {
				t.Fatal("org B reached org A's row")
			}
			api := apiError(t, err)
			if api.Status != 404 || api.Code != web.CodeNotFound {
				t.Fatalf("error = %d %s, want 404 NOT_FOUND (never 403)", api.Status, api.Code)
			}
		})
	}

	// Org A's row is untouched.
	if _, err := f.store.Get(f.ctxFor(f.seed.A), imgA.ID); err != nil {
		t.Fatalf("org A lost its own image: %v", err)
	}
}

func TestSetThumbURLIsTenantScoped(t *testing.T) {
	f := newFixture(t)
	pidA := f.newProduct(f.seed.A, "THUMB-A")
	img, err := f.register(f.seed.A, &pidA, 0)
	if err != nil {
		t.Fatalf("register: %v", err)
	}
	if img.ThumbURL != nil {
		t.Fatal("thumb_url is not null immediately after register")
	}

	// The worker rebuilds tenant context from the task payload; a task carrying
	// the wrong org finds nothing rather than touching another tenant.
	_, err = db.WithTenantTxAs(context.Background(), f.d.Pool, f.seed.B.ID, f.seed.B.Admin.ID,
		func(tx pgx.Tx) (struct{}, error) {
			return struct{}{}, SetThumbURL(context.Background(), tx, img.ID, "https://evil.test/x.jpg")
		})
	if err == nil {
		t.Fatal("org B updated org A's image")
	}

	_, err = db.WithTenantTxAs(context.Background(), f.d.Pool, f.seed.A.ID, f.seed.A.Admin.ID,
		func(tx pgx.Tx) (struct{}, error) {
			return struct{}{}, SetThumbURL(context.Background(), tx, img.ID, "https://cdn.example.test/200.jpg")
		})
	if err != nil {
		t.Fatalf("set thumb: %v", err)
	}
	got, err := f.store.Get(f.ctxFor(f.seed.A), img.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.ThumbURL == nil || *got.ThumbURL != "https://cdn.example.test/200.jpg" {
		t.Fatalf("thumb_url = %v", got.ThumbURL)
	}
}

// ---------------------------------------------------------------------------

func (f *fixture) storageKeyOf(id uuid.UUID) string {
	f.t.Helper()
	var key string
	if err := f.d.AdminPool.QueryRow(context.Background(),
		`select storage_key from product_images where id = $1`, id).Scan(&key); err != nil {
		f.t.Fatalf("storage key: %v", err)
	}
	return key
}

func (f *fixture) deletionKeys() []string {
	f.t.Helper()
	rows, err := f.d.AdminPool.Query(context.Background(),
		`select storage_key from media_deletions order by id`)
	if err != nil {
		f.t.Fatalf("deletion keys: %v", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			f.t.Fatalf("scan: %v", err)
		}
		out = append(out, k)
	}
	return out
}
