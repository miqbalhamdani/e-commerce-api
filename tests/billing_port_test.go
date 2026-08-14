package tests

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/escape/e-commerce-api/billing"
	"github.com/escape/e-commerce-api/billing/conformance"
	"github.com/escape/e-commerce-api/internal/testutil"
	"github.com/escape/e-commerce-api/plan"
	"github.com/escape/e-commerce-api/web"
)

// ---------------------------------------------------------------------------
// Wire shape — hand-written, matching billing-port-contract.md exactly, so a
// rename in billing/types.go that would break the frontend fails HERE.
// ---------------------------------------------------------------------------

type billingPortSummaryBody struct {
	Plan              string     `json:"plan"`
	Status            string     `json:"status"`
	Provider          string     `json:"provider"`
	Purchasable       bool       `json:"purchasable"`
	CurrentPeriodEnd  *time.Time `json:"current_period_end"`
	CancelAtPeriodEnd bool       `json:"cancel_at_period_end"`
	PastDueSince      *time.Time `json:"past_due_since"`
	GraceEndsAt       *time.Time `json:"grace_ends_at"`
	HasStripeCustomer bool       `json:"has_stripe_customer"`
	Usage             struct {
		Products   usageEntryBody `json:"products"`
		Categories usageEntryBody `json:"categories"`
		Users      usageEntryBody `json:"users"`
	} `json:"usage"`
}

// assignmentRow is the attribution written by AssignPlan, read with the ADMIN
// pool so the assertion sees exactly what was stored.
type assignmentRow struct {
	Provider   string
	Plan       string
	Status     string
	AdminID    *uuid.UUID
	Reason     *string
	AssignedAt *time.Time
	CustomerID *string
	SubID      *string
	PriceID    *string
	PeriodEnd  *time.Time
}

// key is a canonical, comparable rendering. assignmentRow holds pointers, so
// `==` would compare ADDRESSES and every "nothing changed" assertion would fail
// spuriously — or, worse, pass vacuously.
func (r assignmentRow) key() string {
	str := func(p *string) string {
		if p == nil {
			return "<nil>"
		}
		return *p
	}
	id := func(p *uuid.UUID) string {
		if p == nil {
			return "<nil>"
		}
		return p.String()
	}
	tim := func(p *time.Time) string {
		if p == nil {
			return "<nil>"
		}
		return p.UTC().Format(time.RFC3339Nano)
	}
	return strings.Join([]string{
		r.Provider, r.Plan, r.Status, id(r.AdminID), str(r.Reason), tim(r.AssignedAt),
		str(r.CustomerID), str(r.SubID), str(r.PriceID), tim(r.PeriodEnd),
	}, "|")
}

func (h *harness) assignmentOf(t *testing.T, orgID uuid.UUID) assignmentRow {
	t.Helper()
	var r assignmentRow
	if err := h.db.AdminPool.QueryRow(context.Background(), `
		select provider, plan::text, status::text, assigned_by_admin_id, assigned_reason,
		       assigned_at, stripe_customer_id, stripe_subscription_id, stripe_price_id,
		       current_period_end
		  from subscriptions where organization_id = $1`, orgID).
		Scan(&r.Provider, &r.Plan, &r.Status, &r.AdminID, &r.Reason, &r.AssignedAt,
			&r.CustomerID, &r.SubID, &r.PriceID, &r.PeriodEnd); err != nil {
		t.Fatalf("read assignment for %s: %v", orgID, err)
	}
	return r
}

func (h *harness) portSummary(t *testing.T) billingPortSummaryBody {
	t.Helper()
	resp := h.do(http.MethodGet, "/v1/billing", nil)
	if resp.Status != http.StatusOK {
		t.Fatalf("GET /billing: status %d body %s", resp.Status, resp.Body)
	}
	if cc := resp.Headers.Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("GET /billing Cache-Control = %q, want no-store", cc)
	}
	var out billingPortSummaryBody
	resp.JSON(t, &out)
	return out
}

func supportAssignment() billing.Assignment {
	return billing.Assignment{AdminID: uuid.New(), Reason: "support grant"}
}

// ---------------------------------------------------------------------------
// BILL-T03 / BIL-T06 — the route table under `manual`
// ---------------------------------------------------------------------------

// BIL-T06 is a negative test over the LIVE ROUTE TABLE, not over the source
// tree: the assertion is what chi answers, so it stays true no matter what the
// handlers contain.
func TestBILL_T03_BIL_T06_NoPurchaseRouteIsMountedUnderManual(t *testing.T) {
	h := newHarness(t, harnessOpts{withBilling: true, billingProvider: billing.ProviderManual})
	h.freeOrg(t, "manual-routes@example.test", "Manual Routes Co", "manual-routes-co")

	// BILL-T03: the public webhook is gone. Posted exactly as Stripe would —
	// no cookies, no Origin, no CSRF — and correctly SIGNED, so the 404 cannot
	// be mistaken for a signature rejection.
	body := billingFixture(t, "sub_updated.json", map[string]string{
		"SUB_ID": "sub_manual", "CUSTOMER_ID": "cus_manual", "ORG_ID": uuid.New().String(),
		"PRICE_ID": testPricePro, "EVENT_ID": "evt_manual_1",
	})
	resp := h.postRaw(webhookPath, body, map[string]string{
		"Stripe-Signature": billing.SignPayload(body, testWebhookSecret, time.Now()),
	})
	if resp.Status != http.StatusNotFound {
		t.Fatalf("POST %s under manual: status %d body %s", webhookPath, resp.Status, resp.Body)
	}
	assertGeneric404(t, resp)

	// BIL-T06: neither purchase route is mounted, on any method.
	for _, path := range []string{"/v1/billing/checkout", "/v1/billing/portal"} {
		for _, method := range []string{http.MethodPost, http.MethodGet, http.MethodPut} {
			r := h.do(method, path, map[string]string{"plan": "pro"})
			if r.Status != http.StatusNotFound && r.Status != http.StatusMethodNotAllowed {
				t.Fatalf("%s %s under manual: status %d body %s", method, path, r.Status, r.Body)
			}
			if r.Status == http.StatusNotFound {
				assertGeneric404(t, r)
			}
		}
	}

	// GET /billing is UNCONDITIONAL: it is the endpoint that tells the client
	// this deployment does not sell, so it can never be the thing that is
	// missing.
	if got := h.portSummary(t); got.Purchasable {
		t.Fatal("purchasable must be false under manual")
	}
}

// assertGeneric404 pins §S3: the 404 must not say "billing is disabled" and
// must never name the adapter — the "route not mounted" and "adapter says no"
// answers have to be indistinguishable to an unauthenticated prober.
//
// The body is chi's own not-found response, because the router registers no
// custom NotFound handler; that is pre-existing behaviour for every unmounted
// path in the API and is identical here. See billing-port-contract.md §11.
func assertGeneric404(t *testing.T, resp response) {
	t.Helper()
	lower := strings.ToLower(string(resp.Body))
	for _, leak := range []string{"stripe", "manual", "provider", "billing", "disabled"} {
		if strings.Contains(lower, leak) {
			t.Fatalf("404 body %q leaks the deployment's billing configuration", resp.Body)
		}
	}
}

// ---------------------------------------------------------------------------
// BILL-T04 — GET /billing under `manual`
// ---------------------------------------------------------------------------

func TestBILL_T04_SummaryIsAdditiveAndNotPurchasable(t *testing.T) {
	h := newHarness(t, harnessOpts{withBilling: true, billingProvider: billing.ProviderManual})
	orgID, _ := h.freeOrg(t, "manual-summary@example.test", "Manual Summary Co", "manual-summary-co")

	got := h.portSummary(t)
	if got.Purchasable {
		t.Fatal("purchasable = true under manual")
	}
	if got.Provider != "manual" {
		t.Fatalf("provider = %q, want manual", got.Provider)
	}
	// Every shipped field survives, with identical names and types. Additive
	// only — billing-contract.md §3 is a shipped contract.
	if got.Plan != "free" || got.Status != "active" {
		t.Fatalf("plan/status = %q/%q", got.Plan, got.Status)
	}
	if got.CancelAtPeriodEnd || got.HasStripeCustomer ||
		got.CurrentPeriodEnd != nil || got.PastDueSince != nil || got.GraceEndsAt != nil {
		t.Fatalf("shipped fields changed shape: %+v", got)
	}
	if got.Usage.Products.Limit == nil || *got.Usage.Products.Limit != 50 {
		t.Fatalf("usage.products.limit = %v, want the Free ceiling", got.Usage.Products.Limit)
	}

	// `provider` is PER-ROW. A row carrying a Stripe correlation key reads
	// "stripe" even while the deployment runs "manual" — that combination is
	// exactly what the discriminator exists to express — while `purchasable`
	// stays false, because it is a property of the DEPLOYMENT.
	h.exec(`update subscriptions set provider = 'stripe', stripe_customer_id = 'cus_legacy'
	         where organization_id = $1`, orgID)
	got = h.portSummary(t)
	if got.Provider != "stripe" {
		t.Fatalf("provider = %q, want the per-row value stripe", got.Provider)
	}
	if got.Purchasable {
		t.Fatal("purchasable must follow the deployment's Caps, not the row's provider")
	}
	if !got.HasStripeCustomer {
		t.Fatal("has_stripe_customer must still work")
	}
}

// ---------------------------------------------------------------------------
// BILL-T05 — enforcement with no payment provider present
// ---------------------------------------------------------------------------

func TestBILL_T05_PlanLimitsAreEnforcedWithNoProvider(t *testing.T) {
	h := newHarness(t, harnessOpts{withBilling: true, billingProvider: billing.ProviderManual})
	orgID, userID := h.freeOrg(t, "manual-limits@example.test", "Manual Limits Co", "manual-limits-co")

	// Free: 50 products, 10 categories, 1 user. The org already holds its one
	// membership, so users is at the ceiling on a brand-new signup.
	h.seedProducts(t, orgID, userID, 50, "limit")
	for i := 0; i < 10; i++ {
		suffix := uuid.New().String()[:8]
		h.exec(`insert into categories (organization_id, name, slug, depth, sort_order)
		        values ($1, $2, $3, 0, $4)`,
			orgID, "Cat "+suffix, "cat-"+suffix, i)
	}

	for _, r := range []plan.Resource{plan.ResourceProducts, plan.ResourceCategories, plan.ResourceUsers} {
		err := h.checkLimit(t, orgID, userID, r)
		if err == nil {
			t.Fatalf("plan.CheckLimit(%s) allowed a create past the Free ceiling", r)
		}
		var apiErr *web.APIError
		if !asAPIError(err, &apiErr) || apiErr.Status != http.StatusPaymentRequired {
			t.Fatalf("plan.CheckLimit(%s) = %v, want a 402", r, err)
		}
		if apiErr.Code != web.CodePlanLimit {
			t.Fatalf("plan.CheckLimit(%s) code = %q, want PLAN_LIMIT_REACHED", r, apiErr.Code)
		}
	}

	// The 402 travels the real HTTP path too, with no provider anywhere.
	resp := h.do(http.MethodPost, "/v1/products", map[string]any{
		"name": "Over the line", "sku": "OVER-1", "price": "1.00", "status": "active",
	})
	if resp.Status != http.StatusPaymentRequired {
		t.Fatalf("POST /products at the ceiling: status %d body %s", resp.Status, resp.Body)
	}
	if code := resp.APIError(t).Error.Code; code != web.CodePlanLimit {
		t.Fatalf("402 code = %q", code)
	}
}

// ---------------------------------------------------------------------------
// BILL-T06 / BIL-T07 — SetPlan takes effect immediately
// ---------------------------------------------------------------------------

func TestBILL_T06_BIL_T07_SetPlanTakesEffectOnTheTenantsNextRequest(t *testing.T) {
	h := newHarness(t, harnessOpts{withBilling: true, billingProvider: billing.ProviderManual})
	orgID, userID := h.freeOrg(t, "manual-setplan@example.test", "SetPlan Co", "setplan-co")

	// At the Free ceiling: creation is blocked right now.
	h.seedProducts(t, orgID, userID, 50, "setplan")
	if err := h.checkLimit(t, orgID, userID, plan.ResourceProducts); err == nil {
		t.Fatal("precondition: the org should be at the Free product ceiling")
	}

	by := supportAssignment()
	res, err := h.billingProvider.SetPlan(context.Background(),
		billing.OrgRef{ID: orgID}, plan.CodePro, by)
	if err != nil {
		t.Fatalf("SetPlan: %v", err)
	}

	// The result carries BEFORE and AFTER, which is what platform_audit_logs
	// needs (AUD-T01) and what an error-only return cannot express.
	if res.Before.Plan != plan.CodeFree || res.Before.Status != billing.StatusSubActive {
		t.Fatalf("Before = %+v, want free/active", res.Before)
	}
	if res.After.Plan != plan.CodePro || res.After.Status != billing.StatusSubActive {
		t.Fatalf("After = %+v, want pro/active", res.After)
	}
	if res.After.Provider != "manual" {
		t.Fatalf("After.Provider = %q", res.After.Provider)
	}
	if !res.Changed() {
		t.Fatal("Changed() = false on a real plan move")
	}
	if res.Warnings == nil || len(res.Warnings) != 0 {
		t.Fatalf("Warnings = %+v, want an empty non-nil slice", res.Warnings)
	}
	if res.AssignedAt.IsZero() {
		t.Fatal("AssignedAt is zero")
	}

	// BIL-T07: the enforcement seam itself now permits the create. There is no
	// cache to flush — plan.CheckLimit reads subscriptions inside every
	// mutating transaction.
	if err := h.checkLimit(t, orgID, userID, plan.ResourceProducts); err != nil {
		t.Fatalf("plan.CheckLimit after SetPlan: %v", err)
	}
	resp := h.do(http.MethodPost, "/v1/products", map[string]any{
		"name": "Now allowed", "sku": "ALLOWED-1", "price": "1.00", "status": "active",
	})
	if resp.Status != http.StatusCreated {
		t.Fatalf("POST /products after SetPlan: status %d body %s", resp.Status, resp.Body)
	}
	if got := h.portSummary(t); got.Plan != "pro" {
		t.Fatalf("GET /billing plan = %q after SetPlan", got.Plan)
	}

	// Attribution is stored; the Stripe correlation columns are NOT touched —
	// a manual assignment is not a statement about a payment provider's state.
	row := h.assignmentOf(t, orgID)
	if row.AdminID == nil || *row.AdminID != by.AdminID {
		t.Fatalf("assigned_by_admin_id = %v, want %s", row.AdminID, by.AdminID)
	}
	if row.Reason == nil || *row.Reason != "support grant" {
		t.Fatalf("assigned_reason = %v", row.Reason)
	}
	if row.AssignedAt == nil {
		t.Fatal("assigned_at was not written")
	}
	if row.Provider != "manual" {
		t.Fatalf("provider = %q", row.Provider)
	}
	if row.CustomerID != nil || row.SubID != nil || row.PriceID != nil || row.PeriodEnd != nil {
		t.Fatalf("a manual assignment wrote payment-provider state: %+v", row)
	}

	// The tenant-visible audit trail is written in the SAME transaction.
	if n := h.countRows(t, `select count(*) from activity_logs
	     where organization_id = $1 and entity_type = 'organization'
	       and action = 'updated' and diff->'plan'->>'new' = 'pro'`, orgID); n != 1 {
		t.Fatalf("activity_logs rows for the assignment = %d, want 1", n)
	}

	// Idempotent: the same plan again is a success with NO diff and no second
	// activity row, and it is not a 409.
	again, err := h.billingProvider.SetPlan(context.Background(),
		billing.OrgRef{ID: orgID}, plan.CodePro, by)
	if err != nil {
		t.Fatalf("idempotent SetPlan: %v", err)
	}
	if again.Changed() {
		t.Fatalf("re-assigning pro reported a change: %+v -> %+v", again.Before, again.After)
	}
	if n := h.countRows(t, `select count(*) from activity_logs
	     where organization_id = $1 and entity_type = 'organization' and action = 'updated'`,
		orgID); n != 1 {
		t.Fatalf("activity_logs rows after an idempotent re-assign = %d, want 1", n)
	}
}

// ---------------------------------------------------------------------------
// BIL-T08 — a downgrade below usage warns, keeps data, blocks only new creates
// ---------------------------------------------------------------------------

func TestBIL_T08_DowngradeBelowUsageKeepsDataAndOnlyBlocksNewCreates(t *testing.T) {
	h := newHarness(t, harnessOpts{withBilling: true, billingProvider: billing.ProviderManual})
	orgID, userID := h.freeOrg(t, "manual-downgrade@example.test", "Downgrade Co", "downgrade-co")

	by := supportAssignment()
	if _, err := h.billingProvider.SetPlan(context.Background(),
		billing.OrgRef{ID: orgID}, plan.CodePro, by); err != nil {
		t.Fatalf("SetPlan(pro): %v", err)
	}
	h.seedProducts(t, orgID, userID, 60, "down")

	res, err := h.billingProvider.SetPlan(context.Background(),
		billing.OrgRef{ID: orgID}, plan.CodeFree, by)
	if err != nil {
		t.Fatalf("SetPlan(free) below usage must SUCCEED: %v", err)
	}
	if res.After.Plan != plan.CodeFree {
		t.Fatalf("After.Plan = %q, want free — the downgrade must apply", res.After.Plan)
	}
	var products *billing.Warning
	for i := range res.Warnings {
		if res.Warnings[i].Resource == string(plan.ResourceProducts) {
			products = &res.Warnings[i]
		}
	}
	if products == nil {
		t.Fatalf("no products warning in %+v", res.Warnings)
	}
	if products.Code != billing.WarningUsageExceedsLimit {
		t.Fatalf("warning code = %q", products.Code)
	}
	if products.Used != 60 || products.Limit != 50 {
		t.Fatalf("warning = %+v, want used 60 / limit 50", *products)
	}
	if products.Message == "" {
		t.Fatal("warning has no message")
	}

	// Nothing was deleted or hidden.
	if n := h.countRows(t, `select count(*) from products where organization_id = $1`, orgID); n != 60 {
		t.Fatalf("products after the downgrade = %d, want all 60 retained", n)
	}
	// Only SUBSEQUENT creates are blocked, through the untouched 402 path.
	resp := h.do(http.MethodPost, "/v1/products", map[string]any{
		"name": "One too many", "sku": "TOOMANY-1", "price": "1.00", "status": "active",
	})
	if resp.Status != http.StatusPaymentRequired {
		t.Fatalf("POST /products after the downgrade: status %d body %s", resp.Status, resp.Body)
	}
	// The existing rows are still readable and editable.
	list := h.do(http.MethodGet, "/v1/products?page=1&limit=100", nil)
	if list.Status != http.StatusOK {
		t.Fatalf("GET /products after the downgrade: status %d", list.Status)
	}
}

// ---------------------------------------------------------------------------
// SetPlan — the privilege boundary and enumeration behaviour
// ---------------------------------------------------------------------------

func TestSetPlanRefusesUnattributedAndUnknownOrganizations(t *testing.T) {
	h := newHarness(t, harnessOpts{withBilling: true, billingProvider: billing.ProviderManual})
	orgID, _ := h.freeOrg(t, "manual-guard@example.test", "Guard Co", "guard-co")
	ctx := context.Background()

	// A zero Assignment is refused BEFORE any SQL: nothing is written.
	if _, err := h.billingProvider.SetPlan(ctx, billing.OrgRef{ID: orgID},
		plan.CodePro, billing.Assignment{}); err == nil {
		t.Fatal("SetPlan accepted a zero Assignment")
	}
	if got := h.assignmentOf(t, orgID); got.Plan != "free" || got.AdminID != nil {
		t.Fatalf("a refused assignment wrote state: %+v", got)
	}

	// An unknown organization is ErrOrgNotFound — which the caller renders as
	// 404, identical to the 404 for an org the admin may not touch. It must not
	// be a 403 and must not differ in message.
	if _, err := h.billingProvider.SetPlan(ctx, billing.OrgRef{ID: uuid.New()},
		plan.CodePro, supportAssignment()); err == nil {
		t.Fatal("SetPlan succeeded on a nonexistent organization")
	} else if !isOrgNotFound(err) {
		t.Fatalf("SetPlan on a nonexistent org = %v, want ErrOrgNotFound", err)
	}

	// An org that EXISTS but has no subscriptions row is upserted, so "no
	// subscription" is never distinguishable from "Free subscription".
	h.exec(`delete from subscriptions where organization_id = $1`, orgID)
	if _, err := h.billingProvider.SetPlan(ctx, billing.OrgRef{ID: orgID},
		plan.CodeStarter, supportAssignment()); err != nil {
		t.Fatalf("SetPlan on an org with no subscriptions row: %v", err)
	}
	if got := h.assignmentOf(t, orgID); got.Plan != "starter" {
		t.Fatalf("upsert did not create the row: %+v", got)
	}
}

// Release-blocking tenant isolation: AssignPlan runs as app_rw inside
// WithTenantTxAs with app.current_org pinned to ONE organization. It can write
// exactly that organization and RLS enforces it — no application check can be
// forgotten. Proven as SUPERUSER, so the assertion sees every tenant's rows.
func TestSetPlanWritesExactlyOneOrganization(t *testing.T) {
	h := newHarness(t, harnessOpts{withBilling: true, billingProvider: billing.ProviderManual})
	seed := testutil.SeedTwoOrgs(t, h.db)

	beforeB := h.assignmentOf(t, seed.B.ID)
	logsB := h.countRows(t, `select count(*) from activity_logs where organization_id = $1`, seed.B.ID)

	if _, err := h.billingProvider.SetPlan(context.Background(),
		billing.OrgRef{ID: seed.A.ID}, plan.CodeStarter, supportAssignment()); err != nil {
		t.Fatalf("SetPlan(A): %v", err)
	}

	if got := h.assignmentOf(t, seed.A.ID); got.Plan != "starter" {
		t.Fatalf("org A plan = %q, want starter", got.Plan)
	}
	if afterB := h.assignmentOf(t, seed.B.ID); afterB.key() != beforeB.key() {
		t.Fatalf("org B changed:\n  before %s\n  after  %s", beforeB.key(), afterB.key())
	}
	if n := h.countRows(t, `select count(*) from activity_logs where organization_id = $1`,
		seed.B.ID); n != logsB {
		t.Fatalf("org B gained activity rows: %d -> %d", logsB, n)
	}
	// The whole database holds exactly one attribution.
	if n := h.countRows(t, `select count(*) from subscriptions where assigned_at is not null`); n != 1 {
		t.Fatalf("attributed subscriptions rows = %d, want exactly 1", n)
	}
}

// ---------------------------------------------------------------------------
// BILL-T08 — the migration
// ---------------------------------------------------------------------------

func TestBILL_T08_MigrationAddsProviderAndKeepsTheStripeColumns(t *testing.T) {
	h := newHarness(t, harnessOpts{withBilling: true, billingProvider: billing.ProviderManual})
	ctx := context.Background()

	// provider exists, is NOT NULL and defaults to 'manual'.
	var dataType, isNullable string
	var def *string
	if err := h.db.AdminPool.QueryRow(ctx, `
		select data_type, is_nullable, column_default
		  from information_schema.columns
		 where table_name = 'subscriptions' and column_name = 'provider'`).
		Scan(&dataType, &isNullable, &def); err != nil {
		t.Fatalf("probe subscriptions.provider: %v", err)
	}
	if dataType != "text" || isNullable != "NO" {
		t.Fatalf("provider is %s / nullable=%s", dataType, isNullable)
	}
	if def == nil || !strings.Contains(*def, "'manual'") {
		t.Fatalf("provider default = %v, want 'manual'", def)
	}

	// The three Stripe columns still exist, with unchanged types. They are KEPT,
	// not renamed.
	for _, col := range []string{"stripe_customer_id", "stripe_subscription_id", "stripe_price_id"} {
		var typ string
		if err := h.db.AdminPool.QueryRow(ctx, `
			select data_type from information_schema.columns
			 where table_name = 'subscriptions' and column_name = $1`, col).Scan(&typ); err != nil {
			t.Fatalf("column %s is missing after 0007: %v", col, err)
		}
		if typ != "text" {
			t.Fatalf("column %s is %s, want text", col, typ)
		}
	}

	// The attribution columns exist and the all-or-nothing constraint holds: a
	// half-written attribution reads as an audited action with the actor
	// missing, which is worse than no attribution.
	orgID, _ := h.freeOrg(t, "migration-0007@example.test", "Migration Co", "migration-co")
	if _, err := h.db.AdminPool.Exec(ctx,
		`update subscriptions set assigned_at = now() where organization_id = $1`, orgID); err == nil {
		t.Fatal("subscriptions_assignment_ck accepted assigned_at with no admin and no reason")
	}
	if _, err := h.db.AdminPool.Exec(ctx, `
		update subscriptions set assigned_at = now(), assigned_by_admin_id = $2,
		       assigned_reason = 'ok' where organization_id = $1`, orgID, uuid.New()); err != nil {
		t.Fatalf("a complete attribution was rejected: %v", err)
	}
	// provider is constrained to be non-empty.
	if _, err := h.db.AdminPool.Exec(ctx,
		`update subscriptions set provider = '' where organization_id = $1`, orgID); err == nil {
		t.Fatal("subscriptions_provider_ck accepted an empty provider")
	}

	// The backfill predicate, executed VERBATIM from the migration file rather
	// than from a copy of it. In this deployment it matches zero rows at
	// migration time; the assertion exists because "there is no data yet" stops
	// being true silently.
	h.exec(`update subscriptions set provider = 'manual', stripe_customer_id = 'cus_preexisting'
	         where organization_id = $1`, orgID)
	if _, err := h.db.AdminPool.Exec(ctx, backfillStatement(t)); err != nil {
		t.Fatalf("run the 0007 backfill: %v", err)
	}
	var provider string
	if err := h.db.AdminPool.QueryRow(ctx,
		`select provider from subscriptions where organization_id = $1`, orgID).Scan(&provider); err != nil {
		t.Fatalf("read provider: %v", err)
	}
	if provider != "stripe" {
		t.Fatalf("a pre-existing row carrying a Stripe key backfilled to %q, want stripe", provider)
	}
}

// backfillStatement extracts section 2 of the migration so the test runs the
// SHIPPED predicate, not a hand-copied one that could drift from it.
func backfillStatement(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(testutil.MigrationsDir(), "0007_billing_provider.sql"))
	if err != nil {
		t.Fatalf("read 0007: %v", err)
	}
	body := string(raw)
	start := strings.Index(body, "UPDATE subscriptions")
	if start < 0 {
		t.Fatal("0007 has no backfill UPDATE")
	}
	end := strings.Index(body[start:], ";")
	if end < 0 {
		t.Fatal("0007's backfill UPDATE is unterminated")
	}
	return body[start : start+end+1]
}

// ---------------------------------------------------------------------------
// BILL-T09 — the Stripe adapter is dormant, not deleted
// ---------------------------------------------------------------------------

// Every route comes back by CONFIGURATION ALONE. The rest of BILL-T09 — "the
// shipped Stripe suite still passes" — is discharged by tests/billing_test.go,
// which runs against this same default.
func TestBILL_T09_StripeProviderRemountsEveryRoute(t *testing.T) {
	h := newHarness(t, harnessOpts{withBilling: true, billingProvider: billing.ProviderStripe})
	orgID, _ := h.freeOrg(t, "stripe-remount@example.test", "Remount Co", "remount-co")

	got := h.portSummary(t)
	if !got.Purchasable {
		t.Fatal("purchasable must be true under stripe")
	}
	if got.Provider != "manual" {
		t.Fatalf("a never-touched row's provider = %q, want the column default", got.Provider)
	}

	resp := h.do(http.MethodPost, "/v1/billing/checkout", map[string]string{"plan": "pro"})
	if resp.Status != http.StatusCreated {
		t.Fatalf("POST /billing/checkout under stripe: status %d body %s", resp.Status, resp.Body)
	}
	h.linkStripe(t, orgID, "cus_remount", "sub_remount", "pro")
	if r := h.do(http.MethodPost, "/v1/billing/portal", nil); r.Status != http.StatusCreated {
		t.Fatalf("POST /billing/portal under stripe: status %d body %s", r.Status, r.Body)
	}

	// The webhook path is byte-identical to the one this feature has always
	// registered, and an UNSIGNED body is still rejected by the unmodified
	// verification path — the route came back, the gate did not move.
	bad := h.postRaw(webhookPath, []byte(`{"id":"evt_x"}`), nil)
	if bad.Status != http.StatusBadRequest {
		t.Fatalf("unsigned webhook under stripe: status %d body %s", bad.Status, bad.Body)
	}

	// Store.Apply labels the rows it owns, so a Stripe-owned row is labelled by
	// the code that owns it rather than by the migration alone.
	h.stripe.SetSubscription(billing.Subscription{
		ID: "sub_remount", CustomerID: "cus_remount", PriceID: testPricePro,
		Status: billing.StatusActive,
	})
	body := billingFixture(t, "sub_updated.json", map[string]string{
		"SUB_ID": "sub_remount", "CUSTOMER_ID": "cus_remount", "ORG_ID": orgID.String(),
		"PRICE_ID": testPricePro, "EVENT_ID": "evt_remount_1",
	})
	if r := h.webhook(body); r.Status != http.StatusOK {
		t.Fatalf("signed webhook under stripe: status %d body %s", r.Status, r.Body)
	}
	if got := h.assignmentOf(t, orgID); got.Provider != "stripe" {
		t.Fatalf("provider after a Stripe webhook = %q, want stripe", got.Provider)
	}
}

// ---------------------------------------------------------------------------
// BILL-T07 — the conformance suite against the two SHIPPED adapters
// ---------------------------------------------------------------------------

func TestBILL_T07_ShippedAdaptersPassTheConformanceSuite(t *testing.T) {
	t.Run("manual", func(t *testing.T) {
		h := newHarness(t, harnessOpts{withBilling: true, billingProvider: billing.ProviderManual})
		conformance.Run(t, conformanceTarget(h, "conf-manual"), billing.Caps{})
	})
	t.Run("stripe", func(t *testing.T) {
		h := newHarness(t, harnessOpts{withBilling: true, billingProvider: billing.ProviderStripe})
		base := conformanceTarget(h, "conf-stripe")
		conformance.Run(t, func(t *testing.T, c billing.Caps) conformance.Target {
			tgt := base(t, c)
			// C11 posts a RECORDED fixture through the real, unmodified
			// verification path — SignPayload signs exactly as Stripe does, and
			// there is no test-only branch that skips verification.
			tgt.SignedWebhook = func(t *testing.T) (*http.Request, []byte) {
				body := billingFixture(t, "sub_updated.json", map[string]string{
					"SUB_ID": "sub_conf", "CUSTOMER_ID": "cus_conf",
					"ORG_ID": tgt.Org.ID.String(), "EVENT_ID": "evt_conf_1",
				})
				req := httptest.NewRequest(http.MethodPost, webhookPath, bytes.NewReader(body))
				req.Header.Set("Stripe-Signature",
					billing.SignPayload(body, testWebhookSecret, time.Now()))
				return req, body
			}
			return tgt
		}, billing.Caps{
			HostedCheckout: true, HostedPortal: true, Webhooks: true, Proration: true,
		})
	})
}

// conformanceTarget builds a real, database-backed fixture: an organization
// with 60 products, so C9's "a downgrade below usage warns" is a real
// assertion rather than a skipped one.
func conformanceTarget(h *harness, slug string) conformance.Factory {
	return func(t *testing.T, _ billing.Caps) conformance.Target {
		t.Helper()
		orgID, userID := h.freeOrg(t, slug+"@example.test", slug+" Co", slug+"-co")
		h.seedProducts(t, orgID, userID, 60, slug)
		return conformance.Target{
			Provider:  h.billingProvider,
			Org:       billing.OrgRef{ID: orgID},
			OverLimit: plan.CodeFree, // 60 products > the Free ceiling of 50
			StartPlan: plan.CodeFree,
		}
	}
}

// ---------------------------------------------------------------------------

func isOrgNotFound(err error) bool { return errors.Is(err, billing.ErrOrgNotFound) }
