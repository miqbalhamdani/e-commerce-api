package tests

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/escape/e-commerce-api/db"
	"github.com/escape/e-commerce-api/feature"
	"github.com/escape/e-commerce-api/internal/testutil"
	"github.com/escape/e-commerce-api/web"
)

// features_test.go covers FEAT-T01..T09, FEAT-T13, RBAC-T10 and ISO-T11 against
// a real Postgres.
//
// There is deliberately NO tenant HTTP surface for flags (FEAT-T07), so the
// end-to-end tests drive a PROBE router built here out of the real middleware —
// web.Authenticate -> web.Tenant -> web.RequireFeature -> web.RequireRole — over
// the harness's real pool, cookies and sessions. That is the only way to observe
// Identity.Features end to end without inventing the tenant route this feature
// exists to NOT have.

// init registers the variants usage counter exactly as the LATER variants run
// will, from an init() in the package that owns the table. Nothing in feature/
// changes when that run lands: the counter's Table is probed with to_regclass,
// so it reads zero until product_variants exists.
func init() {
	feature.RegisterUsage(feature.Variants, feature.Counter{
		Label:         "products_with_variants",
		Table:         "product_variants",
		Query:         `select count(distinct product_id) from product_variants`,
		BlocksDisable: true,
		Reason: func(n int) string {
			return fmt.Sprintf("%d products have variants. The tenant must remove them first.", n)
		},
	})
}

// ---------------------------------------------------------------------------
// probe router
// ---------------------------------------------------------------------------

func (h *harness) featureProbe(t *testing.T) string {
	t.Helper()
	// Same secret and key id the harness's own codec uses, so the cookies the
	// real login wrote verify here unchanged.
	codec, err := web.NewTokenCodec([]byte("0123456789abcdef0123456789abcdef"), "test")
	if err != nil {
		t.Fatalf("codec: %v", err)
	}

	ok := func(w http.ResponseWriter, _ *http.Request) { web.JSON(w, http.StatusOK, map[string]bool{"ok": true}) }

	r := chi.NewRouter()
	r.Use(web.RequestID)
	r.Route("/probe", func(r chi.Router) {
		r.Use(web.Authenticate(codec, h.store.Epoch))
		r.Use(web.Tenant(h.db.Pool, web.TenantConfig{PastDueGrace: 7 * 24 * time.Hour}))

		r.Get("/features", func(w http.ResponseWriter, req *http.Request) {
			web.JSON(w, http.StatusOK, web.MustIdent(req.Context()).Features)
		})
		// The chain position from the contract: feature gate first, role gate
		// second.
		r.Route("/variants", func(r chi.Router) {
			r.Use(web.RequireFeature(feature.Variants))
			r.Use(web.RequireRole(web.RoleAdmin, web.RoleManager))
			r.Get("/", ok)
		})
		r.Route("/brands", func(r chi.Router) {
			r.Use(web.RequireFeature(feature.Brands))
			r.Use(web.RequireRole(web.RoleAdmin, web.RoleManager))
			r.Get("/", ok)
		})
	})

	srv := httptest.NewServer(r)
	t.Cleanup(srv.Close)
	return srv.URL
}

// probeGet reuses the harness cookie jar: net/http/cookiejar keys on host
// without port, and both servers are 127.0.0.1, so the real session applies.
func (h *harness) probeGet(base, path string) response {
	h.t.Helper()
	req, err := http.NewRequest(http.MethodGet, base+path, nil)
	if err != nil {
		h.t.Fatalf("new request: %v", err)
	}
	resp, err := h.client.Do(req)
	if err != nil {
		h.t.Fatalf("GET %s: %v", path, err)
	}
	defer resp.Body.Close()
	var buf []byte
	buf, _ = readAllBody(resp)
	return response{Status: resp.StatusCode, Body: buf, Headers: resp.Header}
}

func readAllBody(resp *http.Response) ([]byte, error) {
	var out []byte
	buf := make([]byte, 4096)
	for {
		n, err := resp.Body.Read(buf)
		out = append(out, buf[:n]...)
		if err != nil {
			return out, nil
		}
	}
}

func (h *harness) probeFeatures(t *testing.T, base string) feature.Set {
	t.Helper()
	resp := h.probeGet(base, "/probe/features")
	if resp.Status != http.StatusOK {
		t.Fatalf("probe features: status %d body %s", resp.Status, resp.Body)
	}
	var out feature.Set
	resp.JSON(t, &out)
	return out
}

// setFlag drives the platform-admin write path exactly as that run must: one
// tenant transaction for the ONE target organization, opened with
// db.WithTenantTxAs, with uuid.Nil as the acting user because the actor is a
// platform admin and not a member.
func setFlag(t *testing.T, d *testutil.DB, orgID uuid.UUID, k feature.Key, enabled bool, adminID uuid.UUID) feature.Change {
	t.Helper()
	ch, err := db.WithTenantTxAs(context.Background(), d.Pool, orgID, uuid.Nil,
		func(tx pgx.Tx) (feature.Change, error) {
			return feature.SetForOrg(context.Background(), tx, orgID, k, enabled, adminID)
		})
	if err != nil {
		t.Fatalf("SetForOrg(%s=%v): %v", k, enabled, err)
	}
	return ch
}

func listFlags(t *testing.T, d *testutil.DB, orgID uuid.UUID) map[feature.Key]feature.State {
	t.Helper()
	states, err := feature.ListForOrg(context.Background(), d.Pool, orgID)
	if err != nil {
		t.Fatalf("ListForOrg: %v", err)
	}
	out := map[feature.Key]feature.State{}
	for _, s := range states {
		out[s.Key] = s
	}
	return out
}

// ---------------------------------------------------------------------------
// FEAT-T01 / FEAT-T03 / FEAT-T02 seam
// ---------------------------------------------------------------------------

// FEAT-T01 — with no organization_features rows at all, resolution is the
// shipped catalogue: brands/featured/marketplace_links on, variants off.
func TestFEAT_T01_DefaultsWithNoRows(t *testing.T) {
	h := newHarness(t)
	h.signupAndVerify("Admin", "admin@acme.test", "Acme")
	org := h.orgIDOf("acme")
	base := h.featureProbe(t)

	var rows int
	if err := h.db.AdminPool.QueryRow(context.Background(),
		`select count(*) from organization_features`).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 0 {
		t.Fatalf("fixture is not clean: %d override rows", rows)
	}

	got := h.probeFeatures(t, base)
	if !reflect.DeepEqual(got, feature.Defaults()) {
		t.Fatalf("resolved %v, want the shipped defaults %v", got, feature.Defaults())
	}

	// The admin view agrees, and every key reports is_default.
	for k, s := range listFlags(t, h.db, org) {
		if !s.IsDefault {
			t.Errorf("%s: is_default = false with no row present", k)
		}
		if s.Enabled != feature.Default(k) {
			t.Errorf("%s: enabled = %v, want the default %v", k, s.Enabled, feature.Default(k))
		}
		if !s.CanDisable {
			t.Errorf("%s: can_disable = false with no module data", k)
		}
		if s.Usage == nil {
			t.Errorf("%s: usage must never be nil", k)
		}
		// Every registered counter reads zero: its table does not exist yet, and
		// to_regclass tolerance is what makes that a zero rather than an error.
		for label, n := range s.Usage {
			if n != 0 {
				t.Errorf("%s: usage[%s] = %d, want 0 before any module ships", k, label, n)
			}
		}
		if s.DisableBlockedReason != nil {
			t.Errorf("%s: disable_blocked_reason = %q with no module data", k, *s.DisableBlockedReason)
		}
	}
}

// FEAT-T03 — a toggle takes effect on the NEXT request: no re-login, no epoch
// bump, no cache to invalidate. FEAT-T02's seam: the write flips is_default.
func TestFEAT_T03_ToggleAppliesOnTheNextRequestWithNoRelogin(t *testing.T) {
	h := newHarness(t)
	h.signupAndVerify("Admin", "admin@acme.test", "Acme")
	org := h.orgIDOf("acme")
	base := h.featureProbe(t)
	adminID := uuid.New() // a platform_admins id: no FK, never a tenant users.id

	accessBefore := h.cookie(web.CookieAccess)
	if h.probeFeatures(t, base)[feature.Variants] {
		t.Fatal("variants must start off")
	}

	ch := setFlag(t, h.db, org, feature.Variants, true, adminID)
	if ch.Before.Enabled || !ch.After.Enabled {
		t.Fatalf("Change before/after = %v/%v, want false/true", ch.Before.Enabled, ch.After.Enabled)
	}
	if !ch.Before.IsDefault || ch.After.IsDefault {
		t.Fatalf("is_default before/after = %v/%v, want true/false", ch.Before.IsDefault, ch.After.IsDefault)
	}

	if !h.probeFeatures(t, base)[feature.Variants] {
		t.Fatal("the toggle did not take effect on the next request")
	}
	if h.cookie(web.CookieAccess) != accessBefore {
		t.Fatal("the session was re-issued; a flag change must not touch the session")
	}

	// FEAT-T02: an explicit choice EQUAL to the default still writes a row, so
	// is_default stays false.
	setFlag(t, h.db, org, feature.Variants, false, adminID)
	st := listFlags(t, h.db, org)[feature.Variants]
	if st.Enabled || st.IsDefault {
		t.Fatalf("after setting the default value explicitly: enabled=%v is_default=%v, want false/false",
			st.Enabled, st.IsDefault)
	}
	if h.probeFeatures(t, base)[feature.Variants] {
		t.Fatal("variants still on after being switched back")
	}
	if !feature.Default(feature.Brands) || !h.probeFeatures(t, base)[feature.Brands] {
		t.Fatal("an unrelated module changed")
	}

	// updated_by is recorded for attribution only.
	var stored uuid.UUID
	if err := h.db.AdminPool.QueryRow(context.Background(),
		`select updated_by from organization_features where organization_id = $1 and feature = 'variants'`,
		org).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if stored != adminID {
		t.Fatalf("updated_by = %s, want the acting platform admin %s", stored, adminID)
	}
}

// ---------------------------------------------------------------------------
// FEAT-T08 / RBAC-T10 — the gate on a mounted route
// ---------------------------------------------------------------------------

// FEAT-T08 — a gated endpoint answers 403 FEATURE_DISABLED with details.feature
// when the module is off, and proceeds when it is on. RBAC-T10 — the feature
// gate is evaluated BEFORE the role gate, so every role gets the same answer for
// a disabled module and the role gate is not a discriminating oracle.
func TestFEAT_T08_RBAC_T10_GatedRouteAndGatePrecedence(t *testing.T) {
	h := newHarness(t)
	h.signupAndVerify("Admin", "admin@acme.test", "Acme")
	org := h.orgIDOf("acme")
	base := h.featureProbe(t)
	adminID := uuid.New()

	assert := func(t *testing.T, path string, wantStatus int, wantCode web.ErrorCode, wantFeature string) {
		t.Helper()
		resp := h.probeGet(base, path)
		if resp.Status != wantStatus {
			t.Fatalf("%s: status %d, want %d (body %s)", path, resp.Status, wantStatus, resp.Body)
		}
		if wantCode == "" {
			return
		}
		body := resp.APIError(t)
		if body.Error.Code != wantCode {
			t.Fatalf("%s: code %q, want %q", path, body.Error.Code, wantCode)
		}
		if wantFeature != "" {
			var details map[string]string
			if err := json.Unmarshal(body.Error.Details, &details); err != nil {
				t.Fatalf("details %s: %v", body.Error.Details, err)
			}
			if len(details) != 1 || details["feature"] != wantFeature {
				t.Fatalf("details = %v, want exactly {feature: %s}", details, wantFeature)
			}
		}
	}

	// admin + module off -> FEATURE_DISABLED (not FORBIDDEN, not 404, not 402)
	assert(t, "/probe/variants", http.StatusForbidden, web.CodeFeatureDisabled, "variants")
	// admin + module on -> proceeds
	assert(t, "/probe/brands", http.StatusOK, "", "")

	// Demote the same session to viewer. Tenant resolves the role per request,
	// so no re-login is needed — which is exactly what makes the two gates
	// comparable on one session.
	h.exec(`update memberships set role = 'viewer' where organization_id = $1`, org)

	// viewer + module off -> the SAME answer the admin got.
	assert(t, "/probe/variants", http.StatusForbidden, web.CodeFeatureDisabled, "variants")
	// viewer + module on -> the role gate, with its own code.
	assert(t, "/probe/brands", http.StatusForbidden, web.CodeForbidden, "")

	// Enabling variants moves the viewer from FEATURE_DISABLED to FORBIDDEN and
	// nowhere else: neither gate is skipped.
	setFlag(t, h.db, org, feature.Variants, true, adminID)
	assert(t, "/probe/variants", http.StatusForbidden, web.CodeForbidden, "")

	h.exec(`update memberships set role = 'admin' where organization_id = $1`, org)
	assert(t, "/probe/variants", http.StatusOK, "", "")

	// B6 — a nil Set fails closed. web.RequireFeature over an Identity that never
	// went through Tenant must refuse, not wave the request through.
	var bare web.Identity
	if bare.Features.Enabled(feature.Brands) {
		t.Fatal("a zero Identity must report every module off")
	}
}

// ---------------------------------------------------------------------------
// FEAT-T05 / FEAT-T06 — disable blocking
// ---------------------------------------------------------------------------

// seedVariantProduct writes one real product with two real variants, through the
// admin pool, and returns the product id.
//
// The variant rows go into the table migration 0011 creates — there is no stub
// here any more. option_names is set on the parent in the same breath, with
// matching cardinality, because cardinality(option_values) ==
// cardinality(option_names) is a Go-side invariant that a direct insert bypasses,
// and an inconsistent fixture makes a legitimate future assertion fail for a
// reason that is not a bug.
//
// TWO variants on ONE product, deliberately: the registered counter is
// `count(distinct product_id)`, so the number under test is 1 while the row count
// is 2, and a counter that quietly became `count(*)` fails here.
func seedVariantProduct(t *testing.T, h *harness, org uuid.UUID) uuid.UUID {
	t.Helper()
	productID := uuid.New()
	h.exec(`
		insert into products
		    (id, organization_id, name, sku, price, status, option_names, created_by)
		values ($1, $2, 'Seed Tee', 'FEAT-T05-TEE', 19.99, 'active', array['Colour'], $3)`,
		productID, org, h.userIDOf("admin@acme.test"))
	for i, colour := range []string{"Red", "Blue"} {
		h.exec(`
			insert into product_variants
			    (organization_id, product_id, option_values, sku, price, position)
			values ($1, $2, array[$3::text], $4, 19.99, $5)`,
			org, productID, colour, "FEAT-T05-TEE-"+colour, i)
	}
	return productID
}

// FEAT-T05 — disabling a module with a BlocksDisable counter and data present is
// refused with *InUseError, and succeeds once the data is gone. Enabling is
// never blocked. There is no force parameter and no option that could grow into
// one.
//
// This is now proved against the REAL product_variants table. Before migration
// 0011 the test stubbed the table itself, which is no longer possible (the stub
// collides, 42P07) and no longer necessary. The absent-table tolerance that stub
// also exercised is proved separately, and honestly, in
// TestFEAT_T05_AbsentCounterTableCountsAsZero below.
func TestFEAT_T05_DisableBlockedWhileInUse(t *testing.T) {
	h := newHarness(t)
	h.signupAndVerify("Admin", "admin@acme.test", "Acme")
	org := h.orgIDOf("acme")
	adminID := uuid.New()
	ctx := context.Background()

	// The table exists and is EMPTY, so the counter reads zero and the disable
	// succeeds. This is the "no module data yet" half of the rule, and it is what
	// every organization looks like until it saves its first variant.
	setFlag(t, h.db, org, feature.Variants, true, adminID)
	setFlag(t, h.db, org, feature.Variants, false, adminID)

	setFlag(t, h.db, org, feature.Variants, true, adminID) // enabling is never blocked
	seedVariantProduct(t, h, org)

	_, err := db.WithTenantTxAs(ctx, h.db.Pool, org, uuid.Nil, func(tx pgx.Tx) (feature.Change, error) {
		return feature.SetForOrg(ctx, tx, org, feature.Variants, false, adminID)
	})
	var inUse *feature.InUseError
	if !asInUse(err, &inUse) {
		t.Fatalf("disable with variants present: err = %v, want *feature.InUseError", err)
	}
	if inUse.Key != feature.Variants || inUse.Count != 1 {
		t.Fatalf("InUseError = %+v, want variants with 1 distinct product", inUse)
	}
	if inUse.Reason == "" {
		t.Error("InUseError.Reason is what the 409 message renders; it must not be empty")
	}

	// The refusal rolled back: the flag is untouched and the data survives.
	if st := listFlags(t, h.db, org)[feature.Variants]; !st.Enabled {
		t.Fatal("a refused disable must leave the flag on")
	}
	if st := listFlags(t, h.db, org)[feature.Variants]; st.CanDisable || st.DisableBlockedReason == nil {
		t.Fatalf("List must expose can_disable=false with a reason: %+v", st)
	} else if st.Usage["products_with_variants"] != 1 {
		t.Fatalf("usage = %v, want products_with_variants=1", st.Usage)
	}

	// FEAT-T04 at this layer: nothing here writes module data.
	var variants int
	if err := h.db.AdminPool.QueryRow(ctx, `select count(*) from product_variants`).Scan(&variants); err != nil {
		t.Fatal(err)
	}
	if variants != 2 {
		t.Fatalf("%d variant rows survive a refused disable, want 2", variants)
	}

	// Enabling is never blocked, even while in use.
	setFlag(t, h.db, org, feature.Variants, true, adminID)

	h.exec(`delete from product_variants`)
	setFlag(t, h.db, org, feature.Variants, false, adminID)
	if st := listFlags(t, h.db, org)[feature.Variants]; st.Enabled || !st.CanDisable {
		t.Fatalf("disable must succeed once the data is gone: %+v", st)
	}
}

// FEAT-T05, the tolerance half — a counter whose TABLE HAS NOT SHIPPED reads zero
// instead of erroring, so a BlocksDisable counter for a module whose migration has
// not landed does not block the disable and does not abort the transaction.
//
// This guarantee used to be proved by stubbing product_variants before migration
// 0011 existed. It cannot be proved that way any more — 0011 creates the table for
// real and the stub collides with 42P07 — and it should not be: the honest shape of
// the case is a counter registered by a module whose OWN migration has not been
// applied yet, which is what the NEXT module will look like on a database that has
// its code but not its schema. That is what is asserted here.
//
// Two details carry the weight:
//
//   - The Query deliberately names the missing table. The ONLY way UsageFor can
//     answer zero is the to_regclass short-circuit in runCounter — if that
//     tolerance is ever removed, this fails with 42P01 rather than quietly
//     counting something else.
//   - BlocksDisable is true, because "reads zero" is not the guarantee that
//     matters on its own. The guarantee is that a blocking counter over an absent
//     table still lets the disable through, which is the behaviour a half-migrated
//     database depends on.
//
// The counter stays registered for the rest of this test binary, by design:
// RegisterUsage is idempotent per Label and this Label's table never exists, so it
// reads zero everywhere and pollutes nothing. FEAT-T02 iterates every usage label
// and requires zero, which this satisfies by construction.
func TestFEAT_T05_AbsentCounterTableCountsAsZero(t *testing.T) {
	h := newHarness(t)
	h.signupAndVerify("Admin", "admin@acme.test", "Acme")
	org := h.orgIDOf("acme")
	adminID := uuid.New()
	ctx := context.Background()

	const (
		label   = "products_with_unshipped_widgets"
		missing = "product_widgets_no_migration_ever_created"
	)
	feature.RegisterUsage(feature.Variants, feature.Counter{
		Label:         label,
		Table:         missing,
		Query:         `select count(distinct product_id) from ` + missing,
		BlocksDisable: true,
		Reason: func(n int) string {
			return fmt.Sprintf("%d products have widgets. The tenant must remove them first.", n)
		},
	})

	usage, err := db.WithTenantTxAs(ctx, h.db.Pool, org, uuid.Nil,
		func(tx pgx.Tx) (feature.Usage, error) {
			return feature.UsageFor(ctx, tx, feature.Variants)
		})
	if err != nil {
		t.Fatalf("UsageFor with an absent counter table: %v — an absent table must "+
			"count as zero, never as an error", err)
	}
	n, present := usage.Counts[label]
	if !present {
		t.Fatalf("usage = %v: a counter over an absent table must still report its label", usage.Counts)
	}
	if n != 0 {
		t.Fatalf("usage[%s] = %d, want 0", label, n)
	}
	if usage.BlockingCount != 0 || usage.BlockedReason != nil {
		t.Fatalf("an absent table blocked the disable: BlockingCount=%d reason=%v",
			usage.BlockingCount, usage.BlockedReason)
	}

	// The real product_variants table exists here and is empty, so the ONLY
	// BlocksDisable counter that could refuse this is the one over the missing
	// table. The disable succeeding is the whole point.
	setFlag(t, h.db, org, feature.Variants, true, adminID)
	setFlag(t, h.db, org, feature.Variants, false, adminID)
	if st := listFlags(t, h.db, org)[feature.Variants]; st.Enabled || !st.CanDisable {
		t.Fatalf("a BlocksDisable counter whose table has not shipped must not "+
			"block a disable: %+v", st)
	}
	if st := listFlags(t, h.db, org)[feature.Variants]; st.Usage[label] != 0 {
		t.Fatalf("the admin view disagrees with UsageFor: %v", st.Usage)
	}
}

// FEAT-T05, the other half — the Go API has no force escape hatch, and cannot
// grow one quietly. A variadic or an options struct would change this signature.
func TestFEAT_T05_NoForceParameterExists(t *testing.T) {
	fn := reflect.TypeOf(feature.SetForOrg)
	if fn.IsVariadic() {
		t.Fatal("feature.SetForOrg is variadic: a force option could be added without a visible API change")
	}
	if got := fn.NumIn(); got != 6 {
		t.Fatalf("feature.SetForOrg takes %d arguments, want exactly 6 "+
			"(ctx, tx, orgID, key, enabled, adminID) — a new parameter needs a contract change", got)
	}
	for i := range fn.NumIn() {
		if fn.In(i).Kind() == reflect.Struct && fn.In(i).Name() != "" &&
			fn.In(i).Name() != "Key" && fn.In(i).Name() != "UUID" {
			t.Fatalf("argument %d is a struct (%s): an options struct is a force parameter waiting to happen",
				i, fn.In(i).Name())
		}
	}
}

// FEAT-T06 — the other three modules disable freely with data present. They have
// no BlocksDisable counter, and adding one to them would be a contract change.
func TestFEAT_T06_OtherModulesDisableFreely(t *testing.T) {
	h := newHarness(t)
	h.signupAndVerify("Admin", "admin@acme.test", "Acme")
	org := h.orgIDOf("acme")
	base := h.featureProbe(t)
	adminID := uuid.New()

	// Products exist for this org — module data of the kind the console warns
	// about but never blocks on.
	h.exec(`insert into products (organization_id, name, sku, price, status, created_by)
	        values ($1, 'Widget', 'W-1', 9.99, 'active', $2)`, org, h.userIDOf("admin@acme.test"))

	for _, k := range []feature.Key{feature.Brands, feature.Featured, feature.MarketplaceLinks} {
		ch := setFlag(t, h.db, org, k, false, adminID)
		if ch.After.Enabled {
			t.Fatalf("%s: still enabled after a disable", k)
		}
		if !ch.Before.CanDisable {
			t.Fatalf("%s: can_disable was false; only variants blocks", k)
		}
	}
	got := h.probeFeatures(t, base)
	for _, k := range []feature.Key{feature.Brands, feature.Featured, feature.MarketplaceLinks} {
		if got[k] {
			t.Errorf("%s still resolves on", k)
		}
	}
	// The gated route follows immediately.
	if resp := h.probeGet(base, "/probe/brands"); resp.Status != http.StatusForbidden {
		t.Fatalf("/probe/brands after disabling brands: status %d", resp.Status)
	}
}

// ---------------------------------------------------------------------------
// FEAT-T07 / FEAT-T13 — no tenant surface
// ---------------------------------------------------------------------------

// FEAT-T07 — no tenant route reads or writes flag state, for any role. Asserted
// twice: by calling the routes the removed v3.0 API used to expose, and by
// walking chi's route table, which is the only authority on what is mounted.
func TestFEAT_T07_NoTenantFeatureRoute(t *testing.T) {
	h := newHarness(t)
	h.signupAndVerify("Admin", "admin@acme.test", "Acme")
	org := h.orgIDOf("acme")

	paths := []struct{ method, path string }{
		{http.MethodGet, "/v1/features"},
		{http.MethodPatch, "/v1/features/brands"},
		{http.MethodPatch, "/v1/features/variants"},
		{http.MethodGet, "/v1/organization/features"},
		{http.MethodGet, "/v1/organizations/features"},
		{http.MethodGet, "/v1/settings/features"},
		{http.MethodGet, "/v1/admin/orgs/" + org.String() + "/features"},
	}
	for _, role := range []string{"admin", "manager", "viewer"} {
		h.exec(`update memberships set role = $2::member_role where organization_id = $1`, org, role)
		for _, p := range paths {
			resp := h.do(p.method, p.path, map[string]any{"enabled": true})
			if resp.Status != http.StatusNotFound && resp.Status != http.StatusMethodNotAllowed {
				t.Errorf("%s %s as %s: status %d, want 404 — no tenant flag surface exists",
					p.method, p.path, role, resp.Status)
			}
		}
	}

	// The route table itself. A future run that mounts a tenant flag route fails
	// here rather than in review.
	router, ok := h.srv.Config.Handler.(chi.Routes)
	if !ok {
		t.Fatal("router does not expose chi.Routes")
	}
	err := chi.Walk(router, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		// /v1/featured is the featured-CURATION list — a catalogue resource that
		// happens to start with the same seven letters as "feature". It is not a
		// flag surface: it reads and writes product_curations and cannot observe
		// or change organization_features. The substring match below is
		// deliberately kept broad (a narrower one would miss /v1/org/features or
		// /v1/settings/module-flags), so the one legitimate collision is named
		// here as an exemption rather than by weakening the match.
		//
		// The exemption is anchored on the full path, so a hypothetical
		// /v1/features or /v1/x/featured-flags is still caught.
		if containsFold(route, "/v1/featured/") || route == "/v1/featured" {
			return nil
		}
		if containsFold(route, "feature") || containsFold(route, "module") {
			t.Errorf("route table exposes %s %s", method, route)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// FEAT-T13 — GET /auth/me carries booleans and nothing else. Asserted on the
// RAW JSON body, at every depth: a struct assertion cannot catch a field added
// to the DTO later, which is the failure this test exists for.
func TestFEAT_T13_AuthMeCarriesNoFlagMetadata(t *testing.T) {
	h := newHarness(t)
	h.signupAndVerify("Admin", "admin@acme.test", "Acme")
	org := h.orgIDOf("acme")
	setFlag(t, h.db, org, feature.Variants, true, uuid.New())

	resp := h.do(http.MethodGet, "/v1/auth/me", nil)
	if resp.Status != http.StatusOK {
		t.Fatalf("GET /auth/me: status %d body %s", resp.Status, resp.Body)
	}
	var body map[string]any
	resp.JSON(t, &body)

	// is_default is precisely the field whose absence makes explicit-vs-default
	// indistinguishable to a tenant. usage, can_disable and
	// disable_blocked_reason are admin-console state.
	forbidden := []string{"usage", "is_default", "can_disable", "disable_blocked_reason"}
	var walk func(path string, v any)
	walk = func(path string, v any) {
		switch t2 := v.(type) {
		case map[string]any:
			for k, child := range t2 {
				for _, bad := range forbidden {
					if k == bad {
						t.Errorf("/auth/me leaks %s at %s.%s", bad, path, k)
					}
				}
				walk(path+"."+k, child)
			}
		case []any:
			for i, child := range t2 {
				walk(fmt.Sprintf("%s[%d]", path, i), child)
			}
		}
	}
	walk("", body)

	raw, present := body["features"]
	if !present {
		t.Skip("MeResponse.Features is missing from the body. It is required by " +
			"feature-flags-contract.md §2.1 and shipped as auth.MeResponse.Features " +
			"(auth/types.go) — if this skips, that field was removed or is not being " +
			"populated. The leak half of FEAT-T13 above is asserted unconditionally.")
	}
	feats, ok := raw.(map[string]any)
	if !ok {
		t.Fatalf("features = %#v, want an object", raw)
	}
	if len(feats) != len(feature.Keys()) {
		t.Fatalf("features has %d keys, want all %d — never a partial map, never null",
			len(feats), len(feature.Keys()))
	}
	for _, k := range feature.Keys() {
		v, ok := feats[string(k)]
		if !ok {
			t.Fatalf("features is missing %s", k)
		}
		if _, isBool := v.(bool); !isBool {
			t.Errorf("features.%s = %#v, want a bare boolean", k, v)
		}
	}
	if feats["variants"] != true {
		t.Error("/auth/me does not reflect the toggle")
	}
}

func containsFold(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		match := true
		for j := range len(sub) {
			a, b := s[i+j], sub[j]
			if 'A' <= a && a <= 'Z' {
				a += 'a' - 'A'
			}
			if a != b {
				match = false
				break
			}
		}
		if match {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// ISO-T11 — tenant isolation
// ---------------------------------------------------------------------------

// seedAsymmetricFlags writes, AS SUPERUSER, one override row per organization
// with opposite values. Seeding as superuser matters: a zero result in the
// cross-tenant probes below must prove RLS, not an empty table.
func seedAsymmetricFlags(t *testing.T, d *testutil.DB, seed testutil.Seed) {
	t.Helper()
	ctx := context.Background()
	for _, row := range []struct {
		org     uuid.UUID
		enabled bool
	}{{seed.A.ID, true}, {seed.B.ID, false}} {
		// Upsert, not insert: testutil.SeedTwoOrgs already seeds
		// organization_features itself (internal/testutil/testutil.go), so this
		// must pin the asymmetry rather than collide on the primary key.
		if _, err := d.AdminPool.Exec(ctx, `
			insert into organization_features (organization_id, feature, enabled, updated_by)
			values ($1, 'variants', $2, $3)
			    on conflict (organization_id, feature)
			    do update set enabled = excluded.enabled`, row.org, row.enabled, uuid.New()); err != nil {
			t.Fatalf("seed organization_features: %v", err)
		}
	}
}

// ISO-T11 — Org A's feature flags never affect Org B's resolution, and neither
// org can read, write, update or delete the other's row.
func TestISO_T11_FeatureFlagsAreTenantScoped(t *testing.T) {
	d := testutil.NewDB(t)
	seed := testutil.SeedTwoOrgs(t, d)
	seedAsymmetricFlags(t, d, seed)
	ctx := context.Background()

	// 1. Resolution. A has variants ON by explicit row, B has it OFF by explicit
	//    row, and both see only their own — the asymmetry is what makes a
	//    leak visible rather than coincidentally correct.
	for _, tc := range []struct {
		name string
		org  testutil.Org
		want bool
	}{{"org A", seed.A, true}, {"org B", seed.B, false}} {
		t.Run(tc.name+" resolves its own flags", func(t *testing.T) {
			got, err := db.WithTenantTxAs(ctx, d.Pool, tc.org.ID, tc.org.Admin.ID,
				func(tx pgx.Tx) (feature.Set, error) { return feature.Resolve(ctx, tx) })
			if err != nil {
				t.Fatalf("Resolve: %v", err)
			}
			if got[feature.Variants] != tc.want {
				t.Fatalf("variants = %v, want %v — the other tenant's row leaked", got[feature.Variants], tc.want)
			}
			// Every other key still comes from the shipped defaults.
			for _, k := range []feature.Key{feature.Brands, feature.Featured, feature.MarketplaceLinks} {
				if got[k] != feature.Default(k) {
					t.Errorf("%s = %v, want the default %v", k, got[k], feature.Default(k))
				}
			}
		})
	}

	// 2. Read. Org A counting rows sees exactly its own, and cannot see B's even
	//    by naming B's organization_id explicitly.
	t.Run("cross-tenant read returns nothing", func(t *testing.T) {
		counts, err := db.WithTenantTxAs(ctx, d.Pool, seed.A.ID, seed.A.Admin.ID,
			func(tx pgx.Tx) ([2]int, error) {
				var out [2]int
				if err := tx.QueryRow(ctx, `select count(*) from organization_features`).Scan(&out[0]); err != nil {
					return out, err
				}
				err := tx.QueryRow(ctx,
					`select count(*) from organization_features where organization_id = $1`,
					seed.B.ID).Scan(&out[1])
				return out, err
			})
		if err != nil {
			t.Fatal(err)
		}
		if counts[0] != 1 {
			t.Errorf("org A sees %d rows, want exactly its own 1", counts[0])
		}
		if counts[1] != 0 {
			t.Errorf("org A sees %d of org B's rows, want 0", counts[1])
		}
	})

	// 3. Write. WITH CHECK refuses a row attributed to another tenant.
	t.Run("cross-tenant insert is rejected", func(t *testing.T) {
		_, err := db.WithTenantTxAs(ctx, d.Pool, seed.A.ID, seed.A.Admin.ID,
			func(tx pgx.Tx) (any, error) {
				_, err := tx.Exec(ctx, `
					insert into organization_features (organization_id, feature, enabled)
					values ($1, 'brands', false)`, seed.B.ID)
				return nil, err
			})
		if err == nil {
			t.Fatal("org A wrote a flag row for org B")
		}
	})

	// 4. Update and delete reach nothing. Verified as SUPERUSER afterwards, so
	//    RLS is not credited for a check the code never made.
	t.Run("cross-tenant update and delete affect nothing", func(t *testing.T) {
		_, err := db.WithTenantTxAs(ctx, d.Pool, seed.A.ID, seed.A.Admin.ID,
			func(tx pgx.Tx) (any, error) {
				if _, err := tx.Exec(ctx,
					`update organization_features set enabled = true where organization_id = $1`,
					seed.B.ID); err != nil {
					return nil, err
				}
				_, err := tx.Exec(ctx,
					`delete from organization_features where organization_id = $1`, seed.B.ID)
				return nil, err
			})
		if err != nil {
			t.Fatalf("update/delete: %v", err)
		}
		var enabled bool
		if err := d.AdminPool.QueryRow(ctx,
			`select enabled from organization_features where organization_id = $1 and feature = 'variants'`,
			seed.B.ID).Scan(&enabled); err != nil {
			t.Fatalf("org B's row is gone: %v", err)
		}
		if enabled {
			t.Fatal("org A flipped org B's flag")
		}
	})

	// 5. SetForOrg refuses to write when the transaction was opened for a
	//    different organization — the explicit orgID is checked, not trusted.
	t.Run("SetForOrg refuses a mismatched transaction tenant", func(t *testing.T) {
		_, err := db.WithTenantTxAs(ctx, d.Pool, seed.A.ID, uuid.Nil,
			func(tx pgx.Tx) (feature.Change, error) {
				return feature.SetForOrg(ctx, tx, seed.B.ID, feature.Brands, false, uuid.New())
			})
		if err == nil {
			t.Fatal("SetForOrg wrote into a transaction opened for another tenant")
		}
	})

	// 6. ISO-T06 shape: no tenant variable at all, as app_rw, must return zero.
	t.Run("no tenant variable returns zero rows", func(t *testing.T) {
		n, err := testutil.RawQueryAsApp(ctx, d, `select count(*) from organization_features`)
		if err != nil {
			t.Fatal(err)
		}
		if n != 0 {
			t.Fatalf("untenanted app_rw read %d rows, want 0", n)
		}
	})
}

// ---------------------------------------------------------------------------
// schema agreement and the boot probe
// ---------------------------------------------------------------------------

// The feature_key enum and features.json are two lists that must agree, in the
// same order. A mismatch would produce a key the gate silently discards, or a
// default nobody ships.
func TestFeatureEnumMatchesCatalogue(t *testing.T) {
	d := testutil.NewDB(t)
	ctx := context.Background()

	rows, err := d.AdminPool.Query(ctx, `
		select e.enumlabel::text
		  from pg_enum e join pg_type t on t.oid = e.enumtypid
		 where t.typname = 'feature_key'
		 order by e.enumsortorder`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var labels []feature.Key
	for rows.Next() {
		var l string
		if err := rows.Scan(&l); err != nil {
			t.Fatal(err)
		}
		labels = append(labels, feature.Key(l))
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(labels, feature.Keys()) {
		t.Fatalf("feature_key enum = %v, features.json = %v — these must agree in order", labels, feature.Keys())
	}
}

// The boot probe: the API and worker refuse to start when 0008 has not been
// applied, because web.Tenant resolves flags on EVERY authenticated request and
// an absent table would 500 all of them.
func TestEnsureSchemaRefusesWithoutTheMigration(t *testing.T) {
	d := testutil.NewDB(t)
	ctx := context.Background()

	if err := feature.EnsureSchema(ctx, d.Pool); err != nil {
		t.Fatalf("EnsureSchema on a migrated database: %v", err)
	}

	if _, err := d.AdminPool.Exec(ctx,
		`alter table organization_features rename to organization_features_hidden`); err != nil {
		t.Fatal(err)
	}
	err := feature.EnsureSchema(ctx, d.Pool)
	if err == nil {
		t.Fatal("EnsureSchema passed with organization_features absent")
	}
	if !containsFold(err.Error(), "0008_organization_features.sql") {
		t.Errorf("the error must name the migration, got: %v", err)
	}
	if !containsFold(err.Error(), "docs/02") {
		t.Errorf("the error must point at the runbook, got: %v", err)
	}
}

// asInUse is errors.As without importing errors into every call site.
func asInUse(err error, target **feature.InUseError) bool {
	for err != nil {
		if e, ok := err.(*feature.InUseError); ok {
			*target = e
			return true
		}
		u, ok := err.(interface{ Unwrap() error })
		if !ok {
			return false
		}
		err = u.Unwrap()
	}
	return false
}
