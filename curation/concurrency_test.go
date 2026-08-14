package curation

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/escape/e-commerce-api/db"
)

// concurrency_test.go is the tier nobody else can verify for this feature: the
// GLOBAL LOCK ORDER. Every assertion here needs two real transactions against a
// real Postgres, and every one of them passes vacuously in a single-threaded
// suite.
//
// The invariant under test, restated: THE CURATION ADVISORY LOCK IS ACQUIRED
// BEFORE ANY `products` ROW LOCK, IN EVERY WRITE PATH.

const deadlockSQLState = "40P01"

func isDeadlock(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == deadlockSQLState
}

// archiveCorrectOrder is the product-side archive path as consumer contract §B.4
// specifies it: RemoveUnlessActive FIRST, before the FOR UPDATE that
// product.loadForUpdate takes.
func archiveCorrectOrder(ctx context.Context, tx pgx.Tx, id uuid.UUID) error {
	if _, err := RemoveUnlessActive(ctx, tx, "archived", id); err != nil {
		return err
	}
	var got uuid.UUID
	if err := tx.QueryRow(ctx,
		`SELECT id FROM products WHERE id = $1 FOR UPDATE`, id).Scan(&got); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `UPDATE products SET status = 'archived' WHERE id = $1`, id)
	return err
}

// ---------------------------------------------------------------------------
// The hazard is REAL — the inverted order deadlocks
// ---------------------------------------------------------------------------

// This test exists to prove the invariant is load-bearing rather than decorative.
// It drives the two transactions into the exact interleaving the design warns
// about, with a channel handshake so the outcome is deterministic rather than
// timing-dependent:
//
//	T1 (a PUT):     advisory lock  -> wants the product row
//	T2 (an archive
//	    written the
//	    WRONG way): product row     -> wants the advisory lock
//
// Postgres' deadlock detector resolves it by killing one transaction with 40P01.
// If this test ever stops seeing a deadlock, either the lock order changed or one
// of the two locks stopped being taken — both of which are the failure this suite
// is guarding.
func TestInvertedLockOrderDeadlocks(t *testing.T) {
	e := newEnv(t)
	p := e.seedProducts(t, e.seed.A.ID, "DLK", 1)
	target := p[0]
	// A curation row so the DELETE in RemoveUnlessActive has something to do; the
	// lock is taken either way.
	e.seedCuration(t, e.seed.A.ID, target, 0)

	holdsCuration := make(chan struct{})
	holdsProduct := make(chan struct{})
	errs := make(chan error, 2)
	var wg sync.WaitGroup
	wg.Add(2)

	// T1 — the correct order: curation lock first, then the product row.
	go func() {
		defer wg.Done()
		_, err := db.WithTenantTx(e.ctxA, e.d.Pool, func(tx pgx.Tx) (struct{}, error) {
			if err := lockCuration(e.ctxA, tx); err != nil {
				return struct{}{}, err
			}
			close(holdsCuration)
			<-holdsProduct
			var id uuid.UUID
			err := tx.QueryRow(e.ctxA,
				`SELECT id FROM products WHERE id = $1 FOR UPDATE`, target).Scan(&id)
			return struct{}{}, err
		})
		errs <- err
	}()

	// T2 — the INVERTED order: the product row first, then the curation lock.
	// This is the mistake §B.4 forbids.
	go func() {
		defer wg.Done()
		_, err := db.WithTenantTx(e.ctxA, e.d.Pool, func(tx pgx.Tx) (struct{}, error) {
			var id uuid.UUID
			if err := tx.QueryRow(e.ctxA,
				`SELECT id FROM products WHERE id = $1 FOR UPDATE`, target).Scan(&id); err != nil {
				return struct{}{}, err
			}
			close(holdsProduct)
			<-holdsCuration
			return struct{}{}, lockCuration(e.ctxA, tx)
		})
		errs <- err
	}()

	wg.Wait()
	close(errs)

	sawDeadlock := false
	for err := range errs {
		if isDeadlock(err) {
			sawDeadlock = true
		}
	}
	if !sawDeadlock {
		t.Fatal("no deadlock: the inverted lock order was expected to produce SQLSTATE 40P01. " +
			"Either a lock is no longer taken, or the hazard this feature's lock order " +
			"exists to prevent has quietly disappeared — investigate before relaxing §B.4")
	}
}

// The SAME interleaving, with BOTH sides taking the curation lock first, must NOT
// deadlock. This is the invariant, stated positively.
func TestCorrectLockOrderNeverDeadlocks(t *testing.T) {
	e := newEnv(t)
	p := e.seedProducts(t, e.seed.A.ID, "OKL", 1)
	target := p[0]
	e.seedCuration(t, e.seed.A.ID, target, 0)

	// The barrier is BEFORE the lock, not after it: a handshake that waits after
	// acquiring the advisory lock would be a Go-level deadlock, because the loser
	// of the race never reaches the signal. Both transactions are open, then both
	// race for the lock, then each takes the product row second.
	ready := make(chan struct{}, 2)
	start := make(chan struct{})
	errs := make(chan error, 2)
	var wg sync.WaitGroup
	wg.Add(2)

	run := func() {
		defer wg.Done()
		_, err := db.WithTenantTx(e.ctxA, e.d.Pool, func(tx pgx.Tx) (struct{}, error) {
			ready <- struct{}{}
			<-start
			if err := lockCuration(e.ctxA, tx); err != nil {
				return struct{}{}, err
			}
			var id uuid.UUID
			err := tx.QueryRow(e.ctxA,
				`SELECT id FROM products WHERE id = $1 FOR UPDATE`, target).Scan(&id)
			return struct{}{}, err
		})
		errs <- err
	}
	go run()
	go run()

	<-ready
	<-ready
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("correct lock order produced an error: %v", err)
		}
	}
}

// ---------------------------------------------------------------------------
// Hazard B — an archive racing a PUT, under real concurrency
// ---------------------------------------------------------------------------

// The invariant CUR-06 protects: a product that is not `active` is never left in
// the featured list, in EITHER interleaving. Run repeatedly, unsynchronised, so
// both orderings occur.
func TestArchiveRacingPUTKeepsTheInvariantAndNeverDeadlocks(t *testing.T) {
	e := newEnv(t)
	const rounds = 12

	for i := 0; i < rounds; i++ {
		target := e.seedProduct(t, e.seed.A.ID,
			"RACE", "RACE-"+uuid.NewString()[:8], "active")

		var wg sync.WaitGroup
		wg.Add(2)
		var putErr, archErr error

		go func() {
			defer wg.Done()
			_, putErr = e.store.Replace(e.ctxA, []uuid.UUID{target})
		}()
		go func() {
			defer wg.Done()
			_, archErr = db.WithTenantTx(e.ctxA, e.d.Pool, func(tx pgx.Tx) (struct{}, error) {
				return struct{}{}, archiveCorrectOrder(e.ctxA, tx, target)
			})
		}()
		wg.Wait()

		if isDeadlock(putErr) || isDeadlock(archErr) {
			t.Fatalf("round %d deadlocked: put=%v archive=%v", i, putErr, archErr)
		}
		if archErr != nil {
			t.Fatalf("round %d: archive failed: %v", i, archErr)
		}
		// The PUT either succeeded (and the archive then removed the row) or lost
		// the race and answered 409 not_active. Nothing else is acceptable.
		if putErr != nil && !strings.Contains(putErr.Error(), "not_active") &&
			!strings.Contains(putErr.Error(), "Only active products") {
			t.Fatalf("round %d: unexpected PUT error: %v", i, putErr)
		}

		var status string
		if err := e.d.AdminPool.QueryRow(context.Background(),
			`select status::text from products where id = $1`, target).Scan(&status); err != nil {
			t.Fatalf("read status: %v", err)
		}
		if status != "archived" {
			t.Fatalf("round %d: status = %s, want archived", i, status)
		}

		var curated int
		if err := e.d.AdminPool.QueryRow(context.Background(),
			`select count(*) from product_curations where product_id = $1`,
			target).Scan(&curated); err != nil {
			t.Fatalf("count: %v", err)
		}
		if curated != 0 {
			t.Fatalf("round %d: an ARCHIVED product is still featured — the "+
				"archive-races-PUT window is open", i)
		}

		// Clean up so the next round starts from an empty list.
		if _, err := e.store.Replace(e.ctxA, []uuid.UUID{}); err != nil {
			t.Fatalf("round %d cleanup: %v", i, err)
		}
	}
}

// ---------------------------------------------------------------------------
// Hazard A — two concurrent PUTs for the same organization
// ---------------------------------------------------------------------------

// Positions are unique per ORGANIZATION, so two managers reordering
// simultaneously contend on the whole list, not on a row. Without the advisory
// lock the collision surfaces at COMMIT as a 23505 that web.ErrorFrom renders as a
// bare 409 — a confusing answer to a legal request. With it, both succeed and the
// second simply wins (last-writer-wins is accepted, design open question 3).
func TestConcurrentPUTsAreSerialisedNotRejected(t *testing.T) {
	e := newEnv(t)
	p := e.seedProducts(t, e.seed.A.ID, "CPUT", 6)
	orderX := []uuid.UUID{p[0], p[1], p[2]}
	orderY := []uuid.UUID{p[3], p[4], p[5]}

	const rounds = 8
	for i := 0; i < rounds; i++ {
		var wg sync.WaitGroup
		wg.Add(2)
		errs := make([]error, 2)
		go func() { defer wg.Done(); _, errs[0] = e.store.Replace(e.ctxA, orderX) }()
		go func() { defer wg.Done(); _, errs[1] = e.store.Replace(e.ctxA, orderY) }()
		wg.Wait()

		for j, err := range errs {
			if err != nil {
				t.Fatalf("round %d writer %d failed: %v (a 23505 here means the "+
					"advisory lock is not serialising concurrent PUTs)", i, j, err)
			}
		}

		// Exactly one of the two orders won, in full, with dense positions.
		got, err := e.store.List(e.ctxA)
		if err != nil {
			t.Fatalf("list: %v", err)
		}
		ids := idsOf(got)
		if len(ids) != 3 {
			t.Fatalf("round %d: list has %d entries, want 3 — the two writes interleaved",
				i, len(ids))
		}
		matches := func(want []uuid.UUID) bool {
			for k := range want {
				if ids[k] != want[k] {
					return false
				}
			}
			return true
		}
		if !matches(orderX) && !matches(orderY) {
			t.Fatalf("round %d: list = %v, which is neither writer's order", i, ids)
		}
		stored := e.storedPositions(t, e.seed.A.ID)
		for k, id := range ids {
			if stored[id] != k {
				t.Fatalf("round %d: stored position of %s = %d, want %d", i, id, stored[id], k)
			}
		}
	}
}

// Two PUTs in DIFFERENT organizations must not contend at all: the lock key
// carries the org id, so one tenant can never serialise — or block — another.
func TestConcurrentPUTsInDifferentOrgsDoNotBlockEachOther(t *testing.T) {
	e := newEnv(t)
	pa := e.seedProducts(t, e.seed.A.ID, "XORG-A", 2)
	pb := e.seedProducts(t, e.seed.B.ID, "XORG-B", 2)

	// Org A holds its lock for the whole window; org B must still complete.
	holding := make(chan struct{})
	release := make(chan struct{})
	done := make(chan error, 1)

	go func() {
		_, err := db.WithTenantTx(e.ctxA, e.d.Pool, func(tx pgx.Tx) (struct{}, error) {
			if err := lockCuration(e.ctxA, tx); err != nil {
				return struct{}{}, err
			}
			close(holding)
			<-release
			return struct{}{}, nil
		})
		done <- err
	}()

	<-holding
	if _, err := e.store.Replace(e.ctxB, pb); err != nil {
		close(release)
		t.Fatalf("org B blocked behind org A's lock: %v", err)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatalf("org A: %v", err)
	}

	// And org A's own list is still writable afterwards.
	if _, err := e.store.Replace(e.ctxA, pa); err != nil {
		t.Fatalf("org A after release: %v", err)
	}
}
