package product

// variants.go is the whole variant write and read path, plus the two derived
// columns it owns (products.price when has_variants, products.variant_index).
//
// THE INVARIANT THAT LIVES HERE INSTEAD OF IN A CONSTRAINT:
//
//	cardinality(option_values) == cardinality(products.option_names)
//
// is a CROSS-ROW condition, and a CHECK cannot see it. docs/02 §3.6b chose this
// store chokepoint over a CONSTRAINT TRIGGER and over denormalising option_names
// onto every variant. That choice is sound ONLY while product_variants has exactly
// one write path, which is why:
//
//   - Store.ReplaceVariants is the only EXPORTED method that writes the table;
//   - copyVariants is package-private, is an INSERT … SELECT from an
//     already-valid set, and copies option_names in the same transaction, so it
//     cannot produce a mismatch by construction;
//   - TestSingleVariantWritePath asserts both mechanically, so the decay of a
//     code-shaped control is loud rather than silent.
//
// ADDING A THIRD WRITER REQUIRES PROMOTING THE INVARIANT TO A CONSTRAINT TRIGGER
// FIRST. See migrations/0011_product_variants.sql and variants-contract.md §9.

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/escape/e-commerce-api/activity"
	"github.com/escape/e-commerce-api/db"
	"github.com/escape/e-commerce-api/feature"
)

func init() {
	// VARIANTS IS THE ONLY MODULE SETTING BlocksDisable (docs/02 §6). Everything
	// else hides freely; a product whose price is DERIVED would start lying the
	// moment the module vanished, so the platform admin gets a
	// 409 FEATURE_IN_USE instead (FEAT-T05).
	//
	// The Table probe means this is correct on a schema without 0011: an absent
	// table counts as zero, so disabling succeeds, and blocking starts the moment
	// the migration and this init() land — with no edit to feature/.
	feature.RegisterUsage(feature.Variants, feature.Counter{
		Label:         "products_with_variants",
		Table:         "product_variants",
		Query:         `select count(distinct product_id) from product_variants`,
		BlocksDisable: true,
		Reason: func(n int) string {
			return fmt.Sprintf("%d products still have variants. "+
				"Remove their variants before turning this module off.", n)
		},
	})

	// NO plan.RegisterCount and NO plan.Resource. Variants never touch the plan
	// quota (VAR-09, VAR-T15): plan.RegisterCount(ResourceProducts, …) counts
	// `products` rows only, so an org at its product limit can still add variants.
	// There is no plan.CheckLimit call anywhere in this file, deliberately.
}

// ---------------------------------------------------------------------------
// Read
// ---------------------------------------------------------------------------

// GetVariants returns one product's option names and its variant set, ordered by
// position.
//
// Visibility of the PRODUCT is checked first: without it a cross-tenant id would
// be probeable (an empty set versus a 404) even though RLS empties the result.
// Store.Activity uses the same pattern.
func (s *Store) GetVariants(ctx context.Context, productID uuid.UUID) (VariantSet, error) {
	return db.WithTenantTx(ctx, s.pool, func(tx pgx.Tx) (VariantSet, error) {
		if err := requireVisible(ctx, tx, productID); err != nil {
			return VariantSet{}, err
		}
		return readVariantSet(ctx, tx, productID)
	})
}

func readVariantSet(ctx context.Context, tx pgx.Tx, productID uuid.UUID) (VariantSet, error) {
	out := VariantSet{OptionNames: []string{}, Data: []Variant{}}

	if err := tx.QueryRow(ctx,
		`SELECT option_names FROM products WHERE id = $1`, productID).Scan(&out.OptionNames); err != nil {
		return VariantSet{}, err
	}
	if out.OptionNames == nil {
		out.OptionNames = []string{}
	}

	rows, err := tx.Query(ctx, `
		SELECT id, option_values, sku::text, price::text, compare_at_price::text,
		       weight_grams, image_id, is_active, position
		  FROM product_variants
		 WHERE product_id = $1
		 ORDER BY position`, productID)
	if err != nil {
		return VariantSet{}, fmt.Errorf("product: read variants: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var v Variant
		if err := rows.Scan(&v.ID, &v.OptionValues, &v.SKU, &v.Price, &v.CompareAtPrice,
			&v.WeightGrams, &v.ImageID, &v.IsActive, &v.Position); err != nil {
			return VariantSet{}, err
		}
		if v.OptionValues == nil {
			v.OptionValues = []string{}
		}
		out.Data = append(out.Data, v)
	}
	return out, rows.Err()
}

// ---------------------------------------------------------------------------
// ReplaceVariants — the one write path
// ---------------------------------------------------------------------------

// ReplaceVariants replaces a product's entire variant set and its option names,
// atomically, then recomputes the derived from-price and variant_index.
//
// ONE db.WithTenantTx, in this order:
//
//  0. Claim every submitted SKU with a per-(org, lower(sku)) advisory lock.
//  1. Lock the parent products row FOR UPDATE.
//  2. Validate everything that is not a database constraint, against the LOCKED
//     state: arity, duplicate combinations, image ownership, SKU namespace.
//  3. DELETE then INSERT the whole set, and write option_names.
//  4. Recompute price and variant_index.
//  5. ONE activity entry against the PRODUCT, never per variant.
//
// LOCK ORDER. Step 0 precedes step 1 deliberately — see lockSKUNamespace. The
// CURATION advisory lock is not taken here at all: this path never reads or writes
// product_curations, so it cannot be the second half of a cycle with
// PUT /featured, which takes curation-then-products. The paths of this package
// that DO touch both (Store.Update, Store.Bulk) take the curation lock first, per
// the one global lock order in curation/seam.go.
//
// LAST WRITER WINS on the whole set, which is the documented semantics of a PUT.
// A second concurrent replace blocks at step 1, then re-reads and re-validates
// against the first's committed set. A blocked wait that exceeds
// statement_timeout surfaces as 503 UNAVAILABLE, not 409: nothing conflicted, the
// caller was queued.
//
// NO ON CONFLICT anywhere: an upsert would mask exactly the
// duplicate-combination case VAR-T03 wants reported as a 409.
func (s *Store) ReplaceVariants(ctx context.Context, productID uuid.UUID,
	in ReplaceVariantsInput) (ReplaceResult, error) {

	names := derefSlice(in.OptionNames)
	inputs := derefSlice(in.Variants)

	return db.WithTenantTx(ctx, s.pool, func(tx pgx.Tx) (ReplaceResult, error) {
		// --- 0. SKU namespace claims, BEFORE any row lock ------------------
		if err := lockSKUNamespace(ctx, tx, submittedSKUs(inputs)); err != nil {
			return ReplaceResult{}, err
		}

		// --- 1. Lock the parent -------------------------------------------
		var locked uuid.UUID
		if err := tx.QueryRow(ctx,
			`SELECT id FROM products WHERE id = $1 FOR UPDATE`, productID).Scan(&locked); err != nil {
			// Outside the tenant it is invisible under RLS and surfaces as
			// pgx.ErrNoRows, which the handler maps to 404 — never 403.
			return ReplaceResult{}, err
		}

		before, err := readVariantSet(ctx, tx, productID)
		if err != nil {
			return ReplaceResult{}, err
		}
		var beforePrice string
		if err := tx.QueryRow(ctx,
			`SELECT price::text FROM products WHERE id = $1`, productID).Scan(&beforePrice); err != nil {
			return ReplaceResult{}, err
		}

		// --- 2. Validate against the locked state -------------------------
		// The handler ran the same arity check as a fast fail; THIS one is the
		// invariant, and it is the copy that matters.
		if err := checkArity(names, inputs); err != nil {
			return ReplaceResult{}, err
		}
		if err := checkDuplicateCombinations(inputs); err != nil {
			return ReplaceResult{}, err
		}
		imageIDs, err := verifyVariantImages(ctx, tx, productID, inputs)
		if err != nil {
			return ReplaceResult{}, err
		}
		if err := checkSKUNamespace(ctx, tx, productID, submittedSKUs(inputs)); err != nil {
			return ReplaceResult{}, err
		}

		// --- 3. Delete and reinsert ---------------------------------------
		// At <=100 rows this beats a three-way diff and makes the arity invariant
		// trivially true after every write.
		if _, err := tx.Exec(ctx,
			`DELETE FROM product_variants WHERE product_id = $1`, productID); err != nil {
			return ReplaceResult{}, fmt.Errorf("product: clear variants: %w", err)
		}
		if err := insertVariants(ctx, tx, productID, inputs, imageIDs); err != nil {
			return ReplaceResult{}, err
		}
		if _, err := tx.Exec(ctx,
			`UPDATE products SET option_names = $2, updated_at = now() WHERE id = $1`,
			productID, names); err != nil {
			return ReplaceResult{}, fmt.Errorf("product: write option names: %w", err)
		}

		// --- 4. Recompute the derived columns ------------------------------
		if err := recomputeFromPrice(ctx, tx, []uuid.UUID{productID}); err != nil {
			return ReplaceResult{}, err
		}

		after, err := readVariantSet(ctx, tx, productID)
		if err != nil {
			return ReplaceResult{}, err
		}
		var afterPrice string
		var hasVariants bool
		if err := tx.QueryRow(ctx,
			`SELECT price::text, has_variants FROM products WHERE id = $1`,
			productID).Scan(&afterPrice, &hasVariants); err != nil {
			return ReplaceResult{}, err
		}

		// --- 5. One activity entry, against the product -------------------
		// The variant payload is NOT logged: 100 rows of tenant text per save, and
		// the log is not a version store and must not become a second copy of
		// tenant data with different access rules.
		diff := activity.Diff{}
		if strings.Join(before.OptionNames, "|") != strings.Join(after.OptionNames, "|") {
			diff["option_names"] = activity.Change{
				Old: strings.Join(before.OptionNames, ","),
				New: strings.Join(after.OptionNames, ","),
			}
		}
		if len(before.Data) != len(after.Data) {
			diff["variant_count"] = activity.Change{Old: len(before.Data), New: len(after.Data)}
		}
		if beforePrice != afterPrice {
			diff["price"] = activity.Change{Old: beforePrice, New: afterPrice}
		}
		if len(diff) > 0 {
			if err := activity.Record(ctx, tx, activity.EntityProduct, productID,
				activity.ActionUpdated, diff); err != nil {
				return ReplaceResult{}, err
			}
		}

		out := ReplaceResult{VariantSet: after}
		out.Product.ID = productID
		out.Product.Price = afterPrice
		out.Product.PriceIsFrom = hasVariants
		return out, nil
	})

	// NO dashboard.InvalidateCounts. totals.products, products_by_status and the
	// category counts are all counts of `products` ROWS, and a variant save moves
	// none of them. This is the one exception in this package and it is stated so
	// nobody "fixes" it later.
}

// ---------------------------------------------------------------------------
// Step 0 — the SKU namespace lock (VAR-04, security pass §4)
// ---------------------------------------------------------------------------

// lockSKUNamespace takes one transaction-scoped advisory lock per claimed SKU,
// keyed on (organization, lower(sku)).
//
// WHY. VAR-04 requires a variant SKU to be unique per tenant ACROSS products AND
// variants. That spans two tables, so no single constraint can express it, and the
// store's cross-table probe is a READ: ReplaceVariants holds product A's row lock
// while a concurrent POST /products claiming the same SKU holds nothing A cares
// about. Both checks pass, both commit, and the tenant ends up with a product SKU
// equal to a variant SKU. THE ADVISORY LOCK IS SHIPPED (design open question 2,
// resolved yes) rather than accepting the residual: it is the only mechanism that
// closes the window, it is cheap (in-memory, released on COMMIT and on ROLLBACK),
// and insertProduct takes the identical lock for its one SKU.
//
// ORDERING. Keys are acquired in ascending numeric order, so two transactions
// claiming overlapping SKU SETS can never take them in opposite orders. The locks
// are taken BEFORE any products row lock, which keeps one global order for this
// pair too: sku keys -> products rows. They never co-occur with the curation
// advisory lock — no path takes both — so this introduces no interaction with the
// global curation-before-products order.
//
// The key is resolved in a SEPARATE statement rather than inlined, for the same
// reason curation does it: pg_advisory_xact_lock is STRICT, so with no tenant set
// the whole expression is NULL, the function is never called, and it would take NO
// LOCK AT ALL while reporting success.
func lockSKUNamespace(ctx context.Context, tx pgx.Tx, skus []string) error {
	if len(skus) == 0 {
		return nil
	}
	rows, err := tx.Query(ctx, `
		SELECT hashtextextended('sku:' || app_current_org()::text || ':' || lower(s), 0)
		  FROM unnest($1::text[]) AS s`, skus)
	if err != nil {
		return fmt.Errorf("product: resolve sku lock keys: %w", err)
	}
	var keys []int64
	for rows.Next() {
		var key *int64
		if err := rows.Scan(&key); err != nil {
			rows.Close()
			return err
		}
		if key == nil {
			rows.Close()
			return db.ErrNoTenant
		}
		keys = append(keys, *key)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })
	for _, key := range keys {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, key); err != nil {
			return fmt.Errorf("product: sku advisory lock: %w", err)
		}
	}
	return nil
}

// submittedSKUs is the de-duplicated, case-folded list of SKUs a request claims.
func submittedSKUs(inputs []VariantInput) []string {
	seen := map[string]struct{}{}
	out := make([]string, 0, len(inputs))
	for _, v := range inputs {
		if v.SKU == nil || *v.SKU == "" {
			continue
		}
		key := strings.ToLower(*v.SKU)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, *v.SKU)
	}
	return out
}

// ---------------------------------------------------------------------------
// Step 2 — validation against the locked state
// ---------------------------------------------------------------------------

func checkArity(names []string, inputs []VariantInput) error {
	// Dropping the axes while keeping rows is the one shape the arity rule cannot
	// describe, so it is named separately.
	if len(names) == 0 && len(inputs) > 0 {
		return fieldIssue("variants", "arity_mismatch")
	}
	for i, v := range inputs {
		if len(v.OptionValues) != len(names) {
			return fieldIssue(fmt.Sprintf("variants.%d.option_values", i), "arity_mismatch")
		}
	}
	return nil
}

// checkDuplicateCombinations compares combinations CASE-INSENSITIVELY.
//
// uq_variants_combo is over text[], so ["Red"] and ["red"] are distinct rows to
// Postgres while users read them as one variant. Detecting here makes the stricter
// rule effective and leaves the constraint as the backstop (design open question
// 11, resolved: case-insensitive is intended).
func checkDuplicateCombinations(inputs []VariantInput) error {
	seen := map[string]struct{}{}
	for _, v := range inputs {
		folded := make([]string, len(v.OptionValues))
		for i, s := range v.OptionValues {
			folded[i] = strings.ToLower(s)
		}
		key := strings.Join(folded, "\x1f")
		if _, dup := seen[key]; dup {
			return &ErrVariantCombo{OptionValues: v.OptionValues}
		}
		seen[key] = struct{}{}
	}
	return nil
}

// verifyVariantImages resolves every non-nil image_id against THIS product's
// images and returns the verified ids, positionally aligned with inputs.
//
// THE THREAT IS NOT THE OBVIOUS ONE. variants_image_same_org_fkey stops a
// CROSS-TENANT image_id at the database. It does NOT stop a SAME-TENANT,
// WRONG-PRODUCT image_id: the row's organization_id is written server-side from
// app_current_org(), the referenced image is in the same org, so both the FK and
// the RLS WITH CHECK pass. A manager could point product A's variant at product
// B's image — not a tenancy breach, but a data-integrity break that survives every
// constraint, and VAR-05/VAR-T10 require it be refused.
//
// The insert then binds only ids that came back from this query — the
// linkCategories pattern: never insert a client-supplied id directly, insert what
// an RLS-scoped SELECT returned. The composite FK stays as the backstop for the
// cross-tenant case, so a bypass of this check still cannot cross a tenant
// boundary.
func verifyVariantImages(ctx context.Context, tx pgx.Tx, productID uuid.UUID,
	inputs []VariantInput) ([]*uuid.UUID, error) {

	out := make([]*uuid.UUID, len(inputs))
	// NORMALISE nil TO EMPTY. pgx sends a nil slice as SQL NULL, and
	// `id = ANY(NULL)` is NULL for every row — the curation run shipped a
	// clear-the-list DELETE that matched nothing for exactly this reason.
	want := []uuid.UUID{}
	for _, v := range inputs {
		if v.ImageID != nil {
			want = append(want, *v.ImageID)
		}
	}
	if len(want) == 0 {
		return out, nil
	}

	present, err := hasProductImages(ctx, tx)
	if err != nil {
		return nil, err
	}
	if !present {
		return nil, &ErrVariantImage{}
	}

	rows, err := tx.Query(ctx,
		`SELECT id FROM product_images WHERE product_id = $1 AND id = ANY($2::uuid[])`,
		productID, want)
	if err != nil {
		return nil, fmt.Errorf("product: verify variant images: %w", err)
	}
	defer rows.Close()
	found := map[uuid.UUID]uuid.UUID{}
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		found[id] = id
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	for i, v := range inputs {
		if v.ImageID == nil {
			continue
		}
		verified, ok := found[*v.ImageID]
		if !ok {
			// Identical answer whether the id belongs to another product in this
			// tenant, to another tenant, or to nothing.
			return nil, &ErrVariantImage{}
		}
		out[i] = &verified
	}
	return out, nil
}

// checkSKUNamespace enforces VAR-04's cross-table uniqueness.
//
// The probe is RLS-scoped, so it can never report a collision with another
// tenant's SKU — a collision message that could would be a membership oracle at
// 100 probes per request. This product's own about-to-be-deleted variant rows are
// excluded, so a no-op re-save of the same set is not a conflict with itself.
func checkSKUNamespace(ctx context.Context, tx pgx.Tx, productID uuid.UUID, skus []string) error {
	if len(skus) == 0 {
		return nil
	}
	var clash *string
	err := tx.QueryRow(ctx, `
		SELECT sku::text FROM products         WHERE sku = ANY($1::citext[])
		 UNION
		SELECT sku::text FROM product_variants WHERE sku = ANY($1::citext[])
		                                         AND product_id <> $2
		 LIMIT 1`, skus, productID).Scan(&clash)
	switch {
	case db.IsNoRows(err):
		return nil
	case err != nil:
		return fmt.Errorf("product: probe variant sku namespace: %w", err)
	}
	if clash != nil {
		return &ErrVariantSKU{SKU: *clash}
	}
	return nil
}

// ---------------------------------------------------------------------------
// Step 3 — the insert
// ---------------------------------------------------------------------------

// insertVariants writes the whole set in ONE statement, with position from the
// array index.
//
// organization_id comes from app_current_org() inside the statement — never from
// the request and never from the parent row read earlier in the transaction.
// image_id comes from imageIDs, i.e. from what the RLS- and product-scoped SELECT
// returned, never from the body.
func insertVariants(ctx context.Context, tx pgx.Tx, productID uuid.UUID,
	inputs []VariantInput, imageIDs []*uuid.UUID) error {

	if len(inputs) == 0 {
		return nil
	}
	type wire struct {
		OptionValues   []string   `json:"option_values"`
		SKU            *string    `json:"sku"`
		Price          string     `json:"price"`
		CompareAtPrice *string    `json:"compare_at_price"`
		WeightGrams    *int       `json:"weight_grams"`
		ImageID        *uuid.UUID `json:"image_id"`
		IsActive       bool       `json:"is_active"`
		Position       int        `json:"position"`
	}
	payload := make([]wire, 0, len(inputs))
	for i, v := range inputs {
		active := true
		if v.IsActive != nil {
			active = *v.IsActive
		}
		payload = append(payload, wire{
			OptionValues: v.OptionValues, SKU: v.SKU, Price: v.Price,
			CompareAtPrice: v.CompareAtPrice, WeightGrams: v.WeightGrams,
			ImageID: imageIDs[i], IsActive: active, Position: i,
		})
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}

	if _, err := tx.Exec(ctx, `
		INSERT INTO product_variants
		      (organization_id, product_id, option_values, sku, price, compare_at_price,
		       weight_grams, image_id, is_active, position)
		SELECT (SELECT app_current_org()), $2, t.option_values, t.sku, t.price,
		       t.compare_at_price, t.weight_grams, t.image_id, t.is_active, t.position
		  FROM jsonb_to_recordset($1::jsonb) AS t(
		       option_values text[], sku citext, price numeric, compare_at_price numeric,
		       weight_grams integer, image_id uuid, is_active boolean, position smallint)`,
		raw, productID); err != nil {
		if db.IsUniqueViolation(err, "uq_variants_org_sku") {
			return &ErrVariantSKU{SKU: firstSKU(inputs)}
		}
		if db.IsUniqueViolation(err, "uq_variants_combo") {
			return &ErrVariantCombo{OptionValues: inputs[0].OptionValues}
		}
		return fmt.Errorf("product: insert variants: %w", err)
	}
	return nil
}

func firstSKU(inputs []VariantInput) string {
	for _, v := range inputs {
		if v.SKU != nil && *v.SKU != "" {
			return *v.SKU
		}
	}
	return ""
}

// ---------------------------------------------------------------------------
// Step 4 — the derived columns
// ---------------------------------------------------------------------------

// recomputeFromPriceSQL is the ONLY writer of products.price for a product with
// variants, and the only writer of products.variant_index anywhere.
//
// Two details on top of docs/02 §5, both load-bearing:
//
//   - ORDER BY v.position INSIDE string_agg IS MANDATORY. docs/02 §5 omitted it,
//     corrected this run. Without an ordering string_agg is free to vary its output
//     between executions, which makes variant_index — and therefore the GENERATED
//     search_vector and its GIN entries — churn on every save that changed nothing,
//     bloating the index and bumping updated_at on a no-op. With it, a no-op
//     replace writes an identical string.
//
//   - min() IS OVER is_active ONLY. Product STATUS is not in the predicate, so a
//     product status change cannot affect the from-price and needs no recompute
//     hook. When every variant is inactive min() is NULL and COALESCE retains the
//     previous price — an all-inactive product keeps showing its last known
//     from-price rather than appearing free (VAR-T07).
const recomputeFromPriceSQL = `
UPDATE products p
   SET price = COALESCE(
         (SELECT min(v.price) FROM product_variants v
           WHERE v.product_id = p.id AND v.is_active), p.price),
       variant_index = COALESCE(
         (SELECT string_agg(
                   concat_ws(' ', v.sku::text, array_to_string(v.option_values, ' ')),
                   ' ' ORDER BY v.position)
            FROM product_variants v WHERE v.product_id = p.id), ''),
       updated_at = now()
 WHERE p.id = ANY($1::uuid[])`

func recomputeFromPrice(ctx context.Context, tx pgx.Tx, ids []uuid.UUID) error {
	if len(ids) == 0 {
		return nil
	}
	// ids is never nil here, but the = ANY($1) form is one nil away from matching
	// nothing while returning success, so the guard above is the guard.
	if _, err := tx.Exec(ctx, recomputeFromPriceSQL, ids); err != nil {
		return fmt.Errorf("product: recompute from-price: %w", err)
	}
	return nil
}

// ---------------------------------------------------------------------------
// copyVariants — the Duplicate path
// ---------------------------------------------------------------------------

// copyVariants copies a variant set onto a duplicated product with EMPTY SKUs
// (docs/01 §4.2a, VAR-T14).
//
// image_id is REMAPPED to the duplicate's OWN copied image at the same
// sort_order. copyImages creates new product_images rows, so a verbatim image_id
// would point a variant of the copy at an image of the original — same org, wrong
// product, which is precisely the state verifyVariantImages refuses on the write
// path.
//
// Guarded by a to_regclass probe, so it is a no-op before 0011 exactly as
// copyImages is before 0004. Duplicate is deliberately NOT gated on the variants
// feature: a tenant whose module was switched off still owns its variant rows, and
// a duplicate that silently dropped them would be data loss performed by a flag.
func copyVariants(ctx context.Context, tx pgx.Tx, src, dst uuid.UUID) error {
	present, err := hasProductVariants(ctx, tx)
	if err != nil || !present {
		return err
	}
	_, err = tx.Exec(ctx, `
		INSERT INTO product_variants
		      (organization_id, product_id, option_values, sku, price, compare_at_price,
		       weight_grams, image_id, is_active, position)
		SELECT (SELECT app_current_org()), $2, v.option_values, NULL, v.price,
		       v.compare_at_price, v.weight_grams, ni.id, v.is_active, v.position
		  FROM product_variants v
		  LEFT JOIN product_images oi ON oi.id = v.image_id
		  LEFT JOIN product_images ni ON ni.product_id = $2 AND ni.sort_order = oi.sort_order
		 WHERE v.product_id = $1`, src, dst)
	if err != nil {
		return fmt.Errorf("product: copy variants: %w", err)
	}
	return nil
}

// ---------------------------------------------------------------------------
// Small helpers
// ---------------------------------------------------------------------------

// derefSlice turns *[]T into []T, nil into an empty slice. The pointer carries
// "absent versus present-but-empty"; past validation only the values matter.
func derefSlice[T any](p *[]T) []T {
	if p == nil {
		return []T{}
	}
	if *p == nil {
		return []T{}
	}
	return *p
}
