package media

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/escape/e-commerce-api/activity"
	"github.com/escape/e-commerce-api/db"
	"github.com/escape/e-commerce-api/web"
)

// Store owns every SQL statement in the media feature. It never touches an
// http.ResponseWriter, and every method runs inside db.WithTenantTx, so RLS
// scopes each statement. A foreign org's row is invisible rather than
// forbidden, which is why a cross-tenant id answers 404 and not 403.
type Store struct {
	pool *pgxpool.Pool
}

// NewStore builds the store.
func NewStore(pool *pgxpool.Pool) *Store { return &Store{pool: pool} }

const imageColumns = `id, product_id, url, thumb_url, alt_text, sort_order, created_at`

func scanImage(row pgx.Row) (Image, error) {
	var img Image
	err := row.Scan(&img.ID, &img.ProductID, &img.URL, &img.ThumbURL,
		&img.AltText, &img.SortOrder, &img.CreatedAt)
	return img, err
}

// RegisterRow is everything the store needs to create a row. The handler has
// already sniffed, promoted and computed the CDN URL by the time it calls this.
type RegisterRow struct {
	ProductID  *uuid.UUID
	StorageKey string
	URL        string
	AltText    *string
}

// Register creates the image row, allocating the lowest free slot.
//
// The product row lock is what makes the count correct: two concurrent
// registers for the same product would each see nine images under READ
// COMMITTED and both insert. Locking one product row for microseconds
// serializes them. The DEFERRABLE UNIQUE (product_id, sort_order) constraint is
// the backstop if this rule is ever bypassed — it raises 23505, which is mapped
// back to the same friendly 409 rather than leaking a 500.
//
// Lowest-free-slot rather than max+1 keeps slots dense after a delete and keeps
// sort_order inside the 0..9 CHECK without ever renumbering on insert.
func (s *Store) Register(ctx context.Context, in RegisterRow) (Image, error) {
	return db.WithTenantTx(ctx, s.pool, func(tx pgx.Tx) (Image, error) {
		slot := 0
		if in.ProductID != nil {
			var id uuid.UUID
			err := tx.QueryRow(ctx,
				`SELECT id FROM products WHERE id = $1 FOR UPDATE`, *in.ProductID).Scan(&id)
			if errors.Is(err, pgx.ErrNoRows) {
				return Image{}, web.NotFound("product")
			}
			if err != nil {
				return Image{}, err
			}

			var count int
			var free *int
			if err := tx.QueryRow(ctx, `
				SELECT (SELECT count(*) FROM product_images WHERE product_id = $1),
				       (SELECT min(s.n) FROM generate_series(0, $2::int) AS s(n)
				         WHERE NOT EXISTS (SELECT 1 FROM product_images
				                            WHERE product_id = $1 AND sort_order = s.n))`,
				*in.ProductID, MaxImagesPerProduct-1).Scan(&count, &free); err != nil {
				return Image{}, err
			}
			if count >= MaxImagesPerProduct || free == nil {
				return Image{}, ErrImageLimit()
			}
			slot = *free
		}

		img, err := scanImage(tx.QueryRow(ctx, `
			INSERT INTO product_images
			    (organization_id, product_id, storage_key, url, alt_text, sort_order)
			VALUES ((SELECT app_current_org()), $1, $2, $3, $4, $5)
			RETURNING `+imageColumns,
			in.ProductID, in.StorageKey, in.URL, in.AltText, slot))
		if err != nil {
			if db.IsUniqueViolation(err, "uq_images_product_sort") {
				return Image{}, ErrImageLimit()
			}
			if db.IsCheckViolation(err) && db.ConstraintName(err) == "product_images_sort_range" {
				return Image{}, ErrImageLimit()
			}
			return Image{}, err
		}
		if err := activity.Record(ctx, tx, activity.EntityMedia, img.ID,
			activity.ActionCreated, nil); err != nil {
			return Image{}, err
		}
		return img, nil
	})
}

// Get reads one image. Invisible under RLS => pgx.ErrNoRows => 404.
func (s *Store) Get(ctx context.Context, id uuid.UUID) (Image, error) {
	return db.WithTenantTx(ctx, s.pool, func(tx pgx.Tx) (Image, error) {
		img, err := scanImage(tx.QueryRow(ctx,
			`SELECT `+imageColumns+` FROM product_images WHERE id = $1`, id))
		if errors.Is(err, pgx.ErrNoRows) {
			return Image{}, web.NotFound("image")
		}
		return img, err
	})
}

// ListByProduct returns a product's images in slot order.
func (s *Store) ListByProduct(ctx context.Context, productID uuid.UUID) ([]Image, error) {
	return db.WithTenantTx(ctx, s.pool, func(tx pgx.Tx) ([]Image, error) {
		return listImages(ctx, tx, productID)
	})
}

func listImages(ctx context.Context, tx pgx.Tx, productID uuid.UUID) ([]Image, error) {
	rows, err := tx.Query(ctx,
		`SELECT `+imageColumns+` FROM product_images WHERE product_id = $1 ORDER BY sort_order`,
		productID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]Image, 0, MaxImagesPerProduct)
	for rows.Next() {
		img, err := scanImage(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, img)
	}
	return out, rows.Err()
}

// DeleteResult carries the outbox rows the delete created, so the handler can
// enqueue a purge after — never inside — the transaction.
type DeleteResult struct {
	DeletionIDs []int64
}

// Delete removes the row and durably records the intent to delete the objects.
//
// This is the "DB deleted, S3 didn't" failure mode MED-T04 cares about. Three
// orderings were considered:
//
//	S3 first, then DB          a failed DB delete leaves a row pointing at a 404
//	                           object — a broken image on every product page.
//	DB first, S3 fire-and-forget  a failed S3 delete orphans objects that are
//	                           billed forever and never noticed.
//	DB + outbox in one tx, S3 asynchronously with retries   <- chosen.
//
// The row and the intent-to-delete commit atomically. After that, deleting from
// storage is a retryable background obligation that cannot be lost: if the
// enqueue fails, the process crashes, or storage is down for an hour, the
// five-minute sweeper re-enqueues any media_deletions row that is still there.
//
// The outbox rows are written by the AFTER DELETE trigger, not here, because
// ON DELETE CASCADE from products and organizations fires without any Go code
// running. Deleting a product must not silently orphan its objects.
func (s *Store) Delete(ctx context.Context, id uuid.UUID) (DeleteResult, error) {
	return db.WithTenantTx(ctx, s.pool, func(tx pgx.Tx) (DeleteResult, error) {
		var productID *uuid.UUID
		var slot int
		err := tx.QueryRow(ctx,
			`SELECT product_id, sort_order FROM product_images WHERE id = $1 FOR UPDATE`,
			id).Scan(&productID, &slot)
		if errors.Is(err, pgx.ErrNoRows) {
			return DeleteResult{}, web.NotFound("image")
		}
		if err != nil {
			return DeleteResult{}, err
		}

		// bigserial is monotonic, so anything above the current high-water mark
		// was written by our trigger. A concurrent delete could interleave an id
		// here; enqueuing someone else's purge is harmless — the task is
		// idempotent and the sweeper would have picked it up anyway.
		var highWater int64
		if err := tx.QueryRow(ctx,
			`SELECT coalesce(max(id), 0) FROM media_deletions`).Scan(&highWater); err != nil {
			return DeleteResult{}, err
		}

		if _, err := tx.Exec(ctx, `DELETE FROM product_images WHERE id = $1`, id); err != nil {
			return DeleteResult{}, err
		}

		// Compact the remaining slots so sort_order stays dense from 0. The
		// constraint is deferred because decrementing row by row transiently
		// collides with the row above.
		if productID != nil {
			if _, err := tx.Exec(ctx,
				`SET CONSTRAINTS uq_images_product_sort DEFERRED`); err != nil {
				return DeleteResult{}, err
			}
			if _, err := tx.Exec(ctx, `
				UPDATE product_images SET sort_order = sort_order - 1
				 WHERE product_id = $1 AND sort_order > $2`, *productID, slot); err != nil {
				return DeleteResult{}, err
			}
		}

		rows, err := tx.Query(ctx,
			`SELECT id FROM media_deletions WHERE id > $1 ORDER BY id`, highWater)
		if err != nil {
			return DeleteResult{}, err
		}
		defer rows.Close()
		var res DeleteResult
		for rows.Next() {
			var did int64
			if err := rows.Scan(&did); err != nil {
				return DeleteResult{}, err
			}
			res.DeletionIDs = append(res.DeletionIDs, did)
		}
		if err := rows.Err(); err != nil {
			return DeleteResult{}, err
		}

		if err := activity.Record(ctx, tx, activity.EntityMedia, id,
			activity.ActionDeleted, nil); err != nil {
			return DeleteResult{}, err
		}
		return res, nil
	})
}

// Reorder applies a complete permutation in one UPDATE.
//
// The DEFERRABLE constraint is what allows a single statement: swapping slots 0
// and 1 transiently duplicates a sort_order mid-statement and would otherwise
// raise 23505. The alternatives — offset by 1000 then rewrite, or delete and
// reinsert — cost two extra statements and two extra index churns for nothing.
//
// WITH ORDINALITY takes the position from the array itself, so there are no
// client-computed indices to trust.
func (s *Store) Reorder(ctx context.Context, productID uuid.UUID, ids []uuid.UUID) ([]Image, error) {
	return db.WithTenantTx(ctx, s.pool, func(tx pgx.Tx) ([]Image, error) {
		var pid uuid.UUID
		err := tx.QueryRow(ctx,
			`SELECT id FROM products WHERE id = $1 FOR UPDATE`, productID).Scan(&pid)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, web.NotFound("product")
		}
		if err != nil {
			return nil, err
		}

		current, err := listImages(ctx, tx, productID)
		if err != nil {
			return nil, err
		}
		if err := sameSet(current, ids); err != nil {
			return nil, err
		}

		if _, err := tx.Exec(ctx, `SET CONSTRAINTS uq_images_product_sort DEFERRED`); err != nil {
			return nil, err
		}
		tag, err := tx.Exec(ctx, `
			UPDATE product_images AS pi
			   SET sort_order = v.ord - 1
			  FROM (SELECT * FROM unnest($2::uuid[]) WITH ORDINALITY) AS v(id, ord)
			 WHERE pi.id = v.id AND pi.product_id = $1`, productID, ids)
		if err != nil {
			return nil, err
		}
		if int(tag.RowsAffected()) != len(ids) {
			return nil, ErrInvalidImageSet(len(current))
		}

		out, err := listImages(ctx, tx, productID)
		if err != nil {
			return nil, err
		}
		if err := activity.Record(ctx, tx, activity.EntityMedia, productID,
			activity.ActionUpdated, activity.Diff{
				"images": activity.Change{Old: orderOf(current), New: orderOf(out)},
			}); err != nil {
			return nil, err
		}
		return out, nil
	})
}

func orderOf(images []Image) string {
	out := ""
	for i, img := range images {
		if i > 0 {
			out += ","
		}
		out += img.ID.String()
	}
	return out
}

// sameSet rejects anything that is not exactly the current set, once each:
// missing, extra, duplicated, or an id belonging to another product.
func sameSet(current []Image, ids []uuid.UUID) error {
	if len(ids) != len(current) {
		return ErrInvalidImageSet(len(current))
	}
	have := make(map[uuid.UUID]bool, len(current))
	for _, img := range current {
		have[img.ID] = true
	}
	seen := make(map[uuid.UUID]bool, len(ids))
	for _, id := range ids {
		if !have[id] || seen[id] {
			return ErrInvalidImageSet(len(current))
		}
		seen[id] = true
	}
	return nil
}

// ---------------------------------------------------------------------------
// Worker-side
// ---------------------------------------------------------------------------

// Deletion is one outbox row.
type Deletion struct {
	ID         int64
	StorageKey string
}

// LoadDeletions reads a bounded batch of outbox rows.
//
// media_deletions is deliberately not tenant-scoped (§3.2 of the design): the
// purge worker is triggered by a sweeper, not by a request, so it has no tenant
// to assume, and the rows hold nothing but opaque storage keys. This is the one
// place in media that uses db.WithTx rather than db.WithTenantTx.
func (s *Store) LoadDeletions(ctx context.Context, ids []int64) ([]Deletion, error) {
	return db.WithTx(ctx, s.pool, func(tx pgx.Tx) ([]Deletion, error) {
		rows, err := tx.Query(ctx,
			`SELECT id, storage_key FROM media_deletions WHERE id = ANY($1::bigint[])`, ids)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var out []Deletion
		for rows.Next() {
			var d Deletion
			if err := rows.Scan(&d.ID, &d.StorageKey); err != nil {
				return nil, err
			}
			out = append(out, d)
		}
		return out, rows.Err()
	})
}

// ClearDeletions drops outbox rows whose objects are gone. Called only after
// the storage delete returned success for that key.
func (s *Store) ClearDeletions(ctx context.Context, ids []int64) error {
	_, err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) (struct{}, error) {
		_, err := tx.Exec(ctx, `DELETE FROM media_deletions WHERE id = ANY($1::bigint[])`, ids)
		return struct{}{}, err
	})
	return err
}

// FailDeletion records an attempt so the sweeper can back off and so a
// permanently stuck delete becomes visible rather than silently dropped.
func (s *Store) FailDeletion(ctx context.Context, id int64, cause string) error {
	_, err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) (struct{}, error) {
		_, err := tx.Exec(ctx, `
			UPDATE media_deletions
			   SET attempts = attempts + 1, last_error = $2, enqueued_at = now()
			 WHERE id = $1`, id, cause)
		return struct{}{}, err
	})
	return err
}

// DueDeletions is the sweeper query: the backstop that makes the delete path
// lossless when the enqueue itself is lost. Rows at attempts >= 10 stay in the
// table and are alerted on — a permanently stuck delete is an operational
// problem, not something to drop.
func (s *Store) DueDeletions(ctx context.Context, olderThan string, limit int) ([]int64, error) {
	return db.WithTx(ctx, s.pool, func(tx pgx.Tx) ([]int64, error) {
		rows, err := tx.Query(ctx, `
			SELECT id FROM media_deletions
			 WHERE enqueued_at < now() - $1::interval AND attempts < 10
			 ORDER BY enqueued_at
			 LIMIT $2`, olderThan, limit)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var out []int64
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				return nil, err
			}
			out = append(out, id)
		}
		return out, rows.Err()
	})
}

// ThumbTarget is what the thumbnail task needs to do its work.
type ThumbTarget struct {
	StorageKey string
}

// LoadForThumbnail reads the image inside the caller's tenant transaction.
// Returns pgx.ErrNoRows when the row has gone — a product deleted mid-flight —
// which the task treats as non-retryable.
func LoadForThumbnail(ctx context.Context, tx pgx.Tx, imageID uuid.UUID) (ThumbTarget, error) {
	var t ThumbTarget
	err := tx.QueryRow(ctx,
		`SELECT storage_key FROM product_images WHERE id = $1`, imageID).Scan(&t.StorageKey)
	return t, err
}

// SetThumbURL writes the finished thumbnail URL, RLS-scoped. Idempotent: a
// retry overwrites the same two objects and rewrites the same URL.
func SetThumbURL(ctx context.Context, tx pgx.Tx, imageID uuid.UUID, thumbURL string) error {
	tag, err := tx.Exec(ctx,
		`UPDATE product_images SET thumb_url = $2 WHERE id = $1`, imageID, thumbURL)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("media: image %s is gone: %w", imageID, pgx.ErrNoRows)
	}
	return nil
}
