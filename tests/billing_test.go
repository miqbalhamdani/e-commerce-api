package tests

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/escape/e-commerce-api/auth"
	"github.com/escape/e-commerce-api/billing"
	"github.com/escape/e-commerce-api/db"
	"github.com/escape/e-commerce-api/internal/testutil"
	"github.com/escape/e-commerce-api/plan"
	"github.com/escape/e-commerce-api/web"
)

// ---------------------------------------------------------------------------
// Wire shapes — hand-written, matching the contract exactly. The tests decode
// into these rather than into the Go structs, so a rename in billing/types.go
// that would break the frontend fails here.
// ---------------------------------------------------------------------------

type usageEntryBody struct {
	Used  int  `json:"used"`
	Limit *int `json:"limit"`
}

type billingSummaryBody struct {
	Plan              string     `json:"plan"`
	Status            string     `json:"status"`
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

type checkoutBody struct {
	CheckoutURL string `json:"checkout_url"`
	Mode        string `json:"mode"`
}

type downgradeBlockedBody struct {
	Issue      string `json:"issue"`
	TargetPlan string `json:"target_plan"`
	Blocking   []struct {
		Resource string `json:"resource"`
		Used     int    `json:"used"`
		Limit    int    `json:"limit"`
	} `json:"blocking"`
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

const webhookPath = "/v1/billing/webhooks/stripe"

// billingFixture loads a RECORDED Stripe event body and substitutes the ids the
// test cares about. The fixtures live in billing/testdata and are posted
// through the real, unmodified verification path.
func billingFixture(t *testing.T, name string, subs map[string]string) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(testutil.RepoRoot(), "billing", "testdata", name))
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	out := string(raw)
	for k, v := range subs {
		out = strings.ReplaceAll(out, "{{"+k+"}}", v)
	}
	if strings.Contains(out, "{{") {
		t.Fatalf("fixture %s has unsubstituted placeholders:\n%s", name, out)
	}
	return []byte(out)
}

// webhook posts a correctly signed event, exactly as Stripe would: no cookies,
// no Origin, no CSRF header.
func (h *harness) webhook(body []byte) response {
	h.t.Helper()
	return h.postRaw(webhookPath, body, map[string]string{
		"Stripe-Signature": billing.SignPayload(body, h.billingSecret, time.Now()),
	})
}

func (h *harness) billingSummary(t *testing.T) billingSummaryBody {
	t.Helper()
	resp := h.do(http.MethodGet, "/v1/billing", nil)
	if resp.Status != http.StatusOK {
		t.Fatalf("GET /billing: status %d body %s", resp.Status, resp.Body)
	}
	var out billingSummaryBody
	resp.JSON(t, &out)
	return out
}

// subRow is the raw projection, read with the ADMIN pool so an assertion can
// see exactly what was (or was not) written.
type subRow struct {
	Plan              string
	Status            string
	CurrentPeriodEnd  *time.Time
	PastDueSince      *time.Time
	CancelAtPeriodEnd bool
	CustomerID        *string
	SubscriptionID    *string
	PriceID           *string
	LastSyncedAt      *time.Time
}

// key is a canonical, comparable rendering. subRow holds pointers, so `==`
// would compare addresses and every "nothing changed" assertion would pass
// vacuously — or fail spuriously.
func (r subRow) key() string {
	str := func(p *string) string {
		if p == nil {
			return "<nil>"
		}
		return *p
	}
	tim := func(p *time.Time) string {
		if p == nil {
			return "<nil>"
		}
		return p.UTC().Format(time.RFC3339Nano)
	}
	return fmt.Sprintf("plan=%s status=%s period_end=%s past_due=%s cancel=%t customer=%s sub=%s price=%s synced=%s",
		r.Plan, r.Status, tim(r.CurrentPeriodEnd), tim(r.PastDueSince), r.CancelAtPeriodEnd,
		str(r.CustomerID), str(r.SubscriptionID), str(r.PriceID), tim(r.LastSyncedAt))
}

func (h *harness) subRowOf(t *testing.T, orgID uuid.UUID) subRow {
	t.Helper()
	var r subRow
	err := h.db.AdminPool.QueryRow(context.Background(), `
		select plan::text, status::text, current_period_end, past_due_since,
		       cancel_at_period_end, stripe_customer_id, stripe_subscription_id,
		       stripe_price_id, last_synced_at
		  from subscriptions where organization_id = $1`, orgID).
		Scan(&r.Plan, &r.Status, &r.CurrentPeriodEnd, &r.PastDueSince, &r.CancelAtPeriodEnd,
			&r.CustomerID, &r.SubscriptionID, &r.PriceID, &r.LastSyncedAt)
	if err != nil {
		t.Fatalf("read subscriptions for %s: %v", orgID, err)
	}
	return r
}

func (h *harness) countRows(t *testing.T, sql string, args ...any) int {
	t.Helper()
	var n int
	if err := h.db.AdminPool.QueryRow(context.Background(), sql, args...).Scan(&n); err != nil {
		t.Fatalf("count %q: %v", sql, err)
	}
	return n
}

// checkLimit runs the REAL enforcement seam inside a tenant transaction. This
// is the assertion BIL-T01 needs: not "the row says starter", but "the thing
// that blocks creation now permits it", with no cache to flush.
func (h *harness) checkLimit(t *testing.T, orgID, userID uuid.UUID, r plan.Resource) error {
	t.Helper()
	_, err := db.WithTenantTxAs(context.Background(), h.db.Pool, orgID, userID,
		func(tx pgx.Tx) (struct{}, error) {
			return struct{}{}, plan.CheckLimit(context.Background(), tx, r)
		})
	return err
}

func (h *harness) planUsage(t *testing.T, orgID, userID uuid.UUID) map[plan.Resource]plan.UsageEntry {
	t.Helper()
	out, err := db.WithTenantTxAs(context.Background(), h.db.Pool, orgID, userID,
		func(tx pgx.Tx) (map[plan.Resource]plan.UsageEntry, error) {
			return plan.Usage(context.Background(), tx)
		})
	if err != nil {
		t.Fatalf("plan.Usage: %v", err)
	}
	return out
}

// seedProducts inserts n products for org, using the admin pool.
func (h *harness) seedProducts(t *testing.T, orgID, userID uuid.UUID, n int, prefix string) {
	t.Helper()
	if _, err := h.db.AdminPool.Exec(context.Background(), `
		insert into products (organization_id, name, sku, price, status, created_by)
		select $1, $2 || i::text, $3 || i::text, 9.99, 'active', $4
		  from generate_series(1, $5) i`,
		orgID, prefix+" ", strings.ToUpper(prefix)+"-", userID, n); err != nil {
		t.Fatalf("seed %d products: %v", n, err)
	}
}

// linkStripe gives an organization the Stripe correlation keys it would have
// after a first successful Checkout.
func (h *harness) linkStripe(t *testing.T, orgID uuid.UUID, customer, sub, planCode string) {
	t.Helper()
	h.exec(`update subscriptions
	           set stripe_customer_id = $2, stripe_subscription_id = $3,
	               plan = $4::plan_code, status = 'active'
	         where organization_id = $1`, orgID, customer, sub, planCode)
}

// loginSeeded logs in one of the SeedTwoOrgs users, whose password is set here
// because the fixture deliberately seeds no password hash.
func (h *harness) loginSeeded(t *testing.T, u testutil.User) {
	t.Helper()
	hash, err := auth.HashPassword(testutil.SeedPassword)
	if err != nil {
		t.Fatalf("hash password: %v", err)
	}
	testutil.SetPassword(t, h.db, u.ID, hash)
	h.clearCookies()
	resp := h.do(http.MethodPost, "/v1/auth/login",
		map[string]string{"email": u.Email, "password": testutil.SeedPassword})
	if resp.Status != http.StatusOK {
		t.Fatalf("login %s: status %d body %s", u.Email, resp.Status, resp.Body)
	}
}

// freeOrg creates a verified, logged-in admin on a brand-new Free organization.
func (h *harness) freeOrg(t *testing.T, email, orgName, slug string) (uuid.UUID, uuid.UUID) {
	t.Helper()
	h.clearCookies()
	h.signupAndVerify("Owner "+orgName, email, orgName)
	return h.orgIDOf(slug), h.userIDOf(email)
}

// ---------------------------------------------------------------------------
// GET /billing + RBAC
// ---------------------------------------------------------------------------

func TestBillingSummaryShape(t *testing.T) {
	h := newHarness(t, harnessOpts{withBilling: true})
	orgID, userID := h.freeOrg(t, "billing-shape@example.test", "Shape Co", "shape-co")

	got := h.billingSummary(t)
	if got.Plan != "free" || got.Status != "active" {
		t.Fatalf("plan/status = %q/%q, want free/active", got.Plan, got.Status)
	}
	if got.CurrentPeriodEnd != nil || got.PastDueSince != nil || got.GraceEndsAt != nil {
		t.Errorf("a Free organization must have no dates: %+v", got)
	}
	if got.CancelAtPeriodEnd {
		t.Error("cancel_at_period_end must default to false")
	}
	if got.HasStripeCustomer {
		t.Error("a Free organization has no Stripe customer")
	}
	// Free: 50 products, 10 categories, 1 user.
	if got.Usage.Products.Limit == nil || *got.Usage.Products.Limit != 50 {
		t.Errorf("products limit = %v, want 50", got.Usage.Products.Limit)
	}
	if got.Usage.Users.Used != 1 {
		t.Errorf("users used = %d, want 1", got.Usage.Users.Used)
	}

	// The response must never leak Stripe correlation keys.
	raw := h.do(http.MethodGet, "/v1/billing", nil).Body
	for _, forbidden := range []string{"stripe_customer_id", "stripe_subscription_id", "stripe_price_id"} {
		if strings.Contains(string(raw), forbidden) {
			t.Errorf("GET /billing leaked %s: %s", forbidden, raw)
		}
	}
	_ = orgID
	_ = userID
}

func TestBillingIsAdminOnly(t *testing.T) {
	h := newHarness(t, harnessOpts{withBilling: true})
	seed := testutil.SeedTwoOrgs(t, h.db)

	routes := []struct {
		method, path string
		body         any
	}{
		{http.MethodGet, "/v1/billing", nil},
		{http.MethodPost, "/v1/billing/checkout", map[string]string{"plan": "pro"}},
		{http.MethodPost, "/v1/billing/portal", map[string]any{}},
	}

	for _, u := range []testutil.User{seed.A.Manager, seed.A.Viewer} {
		h.loginSeeded(t, u)
		for _, r := range routes {
			resp := h.do(r.method, r.path, r.body)
			if resp.Status != http.StatusForbidden {
				t.Fatalf("%s %s as %s: status %d body %s", r.method, r.path, u.Role, resp.Status, resp.Body)
			}
			body := resp.APIError(t)
			if body.Error.Code != web.CodeForbidden {
				t.Errorf("%s %s as %s: code %q", r.method, r.path, u.Role, body.Error.Code)
			}
			var details struct {
				RequiredRoles []string `json:"required_roles"`
			}
			if err := json.Unmarshal(body.Error.Details, &details); err == nil {
				if len(details.RequiredRoles) != 1 || details.RequiredRoles[0] != "admin" {
					t.Errorf("%s %s: required_roles = %v", r.method, r.path, details.RequiredRoles)
				}
			}
		}
	}

	// The admin is not blocked by RBAC.
	h.loginSeeded(t, seed.A.Admin)
	if resp := h.do(http.MethodGet, "/v1/billing", nil); resp.Status != http.StatusOK {
		t.Fatalf("admin GET /billing: status %d body %s", resp.Status, resp.Body)
	}
}

// ---------------------------------------------------------------------------
// BIL-T01 — upgrade activates the new limits immediately
// ---------------------------------------------------------------------------

func TestBIL_T01_UpgradeActivatesNewLimitsImmediately(t *testing.T) {
	h := newHarness(t, harnessOpts{withBilling: true})
	orgID, userID := h.freeOrg(t, "upgrade@example.test", "Upgrade Co", "upgrade-co")

	// A Free organization at its 50-product ceiling.
	h.seedProducts(t, orgID, userID, 50, "up")
	if err := h.checkLimit(t, orgID, userID, plan.ResourceProducts); err == nil {
		t.Fatal("expected the 51st product to be blocked on Free")
	} else {
		var apiErr *web.APIError
		if !asAPIError(err, &apiErr) || apiErr.Status != http.StatusPaymentRequired {
			t.Fatalf("expected 402 PLAN_LIMIT_REACHED, got %v", err)
		}
	}

	// The user completes Checkout. Stripe's event is a TRIGGER: the handler
	// re-fetches the authoritative objects, which the stub provides.
	periodEnd := time.Now().Add(30 * 24 * time.Hour).UTC().Truncate(time.Second)
	h.stripe.SetSession(billing.CheckoutSession{
		ID: "cs_up_1", Mode: "subscription", PaymentStatus: "paid",
		CustomerID: "cus_up_1", SubscriptionID: "sub_up_1",
	})
	h.stripe.SetSubscription(billing.Subscription{
		ID: "sub_up_1", CustomerID: "cus_up_1", PriceID: testPriceStarter,
		Status: billing.StatusActive, CurrentPeriodEnd: &periodEnd,
	})

	body := billingFixture(t, "checkout_completed.json", map[string]string{
		"EVENT_ID": "evt_up_1", "SESSION_ID": "cs_up_1", "SUB_ID": "sub_up_1",
		"CUSTOMER_ID": "cus_up_1", "ORG_ID": orgID.String(),
	})
	if resp := h.webhook(body); resp.Status != http.StatusOK {
		t.Fatalf("webhook: status %d body %s", resp.Status, resp.Body)
	}

	row := h.subRowOf(t, orgID)
	if row.Plan != "starter" || row.Status != "active" {
		t.Fatalf("projection = %s/%s, want starter/active", row.Plan, row.Status)
	}
	if row.CustomerID == nil || *row.CustomerID != "cus_up_1" {
		t.Errorf("stripe_customer_id = %v", row.CustomerID)
	}
	if row.PriceID == nil || *row.PriceID != testPriceStarter {
		t.Errorf("stripe_price_id = %v", row.PriceID)
	}
	if row.LastSyncedAt == nil {
		t.Error("last_synced_at must be set by every apply")
	}

	// THE assertion: the enforcement seam permits, immediately, what it refused
	// one statement earlier. No cache flush anywhere.
	if err := h.checkLimit(t, orgID, userID, plan.ResourceProducts); err != nil {
		t.Fatalf("Starter must permit a 51st product immediately: %v", err)
	}

	got := h.billingSummary(t)
	if got.Plan != "starter" || !got.HasStripeCustomer {
		t.Fatalf("GET /billing = %+v", got)
	}
	if got.CurrentPeriodEnd == nil || !got.CurrentPeriodEnd.Equal(periodEnd) {
		t.Errorf("current_period_end = %v, want %v", got.CurrentPeriodEnd, periodEnd)
	}

	// And now Starter -> Pro, through the portal_update branch, because a live
	// subscription exists: a second Checkout Session would create a SECOND
	// subscription and double-bill.
	resp := h.do(http.MethodPost, "/v1/billing/checkout", map[string]string{"plan": "pro"})
	if resp.Status != http.StatusCreated {
		t.Fatalf("checkout to pro: status %d body %s", resp.Status, resp.Body)
	}
	var out checkoutBody
	resp.JSON(t, &out)
	if out.Mode != "portal_update" {
		t.Errorf("mode = %q, want portal_update", out.Mode)
	}
	if len(h.stripe.CheckoutCalls) != 0 {
		t.Errorf("an org with a live subscription must not get a Checkout Session: %+v", h.stripe.CheckoutCalls)
	}
	last := h.stripe.PortalCalls[len(h.stripe.PortalCalls)-1]
	if last.UpdatePriceID != testPricePro || last.SubscriptionID != "sub_up_1" {
		t.Errorf("portal flow = %+v", last)
	}

	// Stripe confirms, and the projection follows.
	h.stripe.SetSubscription(billing.Subscription{
		ID: "sub_up_1", CustomerID: "cus_up_1", PriceID: testPricePro,
		Status: billing.StatusActive, CurrentPeriodEnd: &periodEnd,
	})
	body = billingFixture(t, "sub_updated.json", map[string]string{
		"EVENT_ID": "evt_up_2", "SUB_ID": "sub_up_1",
		"CUSTOMER_ID": "cus_up_1", "ORG_ID": orgID.String(),
	})
	if resp := h.webhook(body); resp.Status != http.StatusOK {
		t.Fatalf("webhook: status %d body %s", resp.Status, resp.Body)
	}
	if row := h.subRowOf(t, orgID); row.Plan != "pro" {
		t.Fatalf("plan = %q, want pro", row.Plan)
	}
}

func TestCheckoutRejectsUnpurchasablePlans(t *testing.T) {
	h := newHarness(t, harnessOpts{withBilling: true})
	h.freeOrg(t, "reject@example.test", "Reject Co", "reject-co")

	for _, bad := range []string{"free", "", "enterprise", "PRO"} {
		resp := h.do(http.MethodPost, "/v1/billing/checkout", map[string]string{"plan": bad})
		if resp.Status != http.StatusBadRequest {
			t.Fatalf("plan=%q: status %d body %s", bad, resp.Status, resp.Body)
		}
		body := resp.APIError(t)
		if body.Error.Code != web.CodeValidation {
			t.Errorf("plan=%q: code %q, want VALIDATION_ERROR", bad, body.Error.Code)
		}
		var issues []web.FieldIssue
		if err := json.Unmarshal(body.Error.Details, &issues); err != nil || len(issues) == 0 {
			t.Fatalf("plan=%q: details = %s", bad, body.Error.Details)
		}
		if issues[0].Field != "plan" {
			t.Errorf("plan=%q: field = %q", bad, issues[0].Field)
		}
	}
	if h.stripe.Calls() != 0 {
		t.Errorf("a rejected plan must reach Stripe zero times, got %d", h.stripe.Calls())
	}

	// The body accepts exactly one field. There is nothing to tamper with.
	resp := h.do(http.MethodPost, "/v1/billing/checkout",
		map[string]any{"plan": "pro", "price_id": "price_attacker", "amount": 1})
	if resp.Status != http.StatusBadRequest {
		t.Fatalf("unknown fields must be rejected: status %d body %s", resp.Status, resp.Body)
	}
}

// ---------------------------------------------------------------------------
// BIL-T02 — downgrade blocked while usage exceeds the target plan
// ---------------------------------------------------------------------------

func TestBIL_T02_DowngradeBlockedWhileOverTargetPlan(t *testing.T) {
	h := newHarness(t, harnessOpts{withBilling: true})
	seed := testutil.SeedTwoOrgs(t, h.db)
	orgA, adminA := seed.A.ID, seed.A.Admin.ID
	h.loginSeeded(t, seed.A.Admin)
	h.linkStripe(t, orgA, "cus_t02", "sub_t02", "pro")

	// A seat is a member OR a live invitation (team-settings registers that
	// count on plan.ResourceUsers), and SeedTwoOrgs gives every org three
	// members plus one pending invitation — four seats against Starter's three.
	// Drop the invitation so this test keeps asserting what it is about:
	// PRODUCTS alone blocking the downgrade.
	h.exec(`delete from invitations where organization_id = $1`, orgA)

	// SeedTwoOrgs inserts FIVE products per org (one plus the four the featured
	// fixture needs for its non-sequential order); top up to 1240 total. The
	// asserted number below is 1240 and stays 1240 — the top-up absorbs the
	// fixture change rather than the expectation moving.
	h.seedProducts(t, orgA, adminA, 1235, "t02")

	resp := h.do(http.MethodPost, "/v1/billing/checkout", map[string]string{"plan": "starter"})
	if resp.Status != http.StatusConflict {
		t.Fatalf("expected 409, got %d body %s", resp.Status, resp.Body)
	}
	body := resp.APIError(t)
	if body.Error.Code != web.CodeConflict {
		t.Fatalf("code = %q, want CONFLICT", body.Error.Code)
	}
	var details downgradeBlockedBody
	if err := json.Unmarshal(body.Error.Details, &details); err != nil {
		t.Fatalf("details = %s: %v", body.Error.Details, err)
	}
	if details.Issue != "usage_exceeds_target_plan" || details.TargetPlan != "starter" {
		t.Fatalf("details = %+v", details)
	}
	if len(details.Blocking) != 1 || details.Blocking[0].Resource != "products" {
		t.Fatalf("blocking = %+v", details.Blocking)
	}
	if details.Blocking[0].Used != 1240 || details.Blocking[0].Limit != 1000 {
		t.Fatalf("blocking[0] = %+v, want used=1240 limit=1000", details.Blocking[0])
	}

	// The guard runs BEFORE any Stripe call, so a blocked downgrade costs
	// nothing.
	if h.stripe.Calls() != 0 {
		t.Fatalf("a blocked downgrade must make no Stripe call, got %d", h.stripe.Calls())
	}

	// Archive 300 products. The registered quota query is status-based, so
	// archiving is what frees quota — there is no soft-delete column.
	h.exec(`update products set status = 'archived'
	         where organization_id = $1 and id in (
	             select id from products where organization_id = $1 limit 300)`, orgA)

	resp = h.do(http.MethodPost, "/v1/billing/checkout", map[string]string{"plan": "starter"})
	if resp.Status != http.StatusCreated {
		t.Fatalf("expected 201 after archiving, got %d body %s", resp.Status, resp.Body)
	}
	if h.stripe.Calls() == 0 {
		t.Fatal("an allowed downgrade must reach Stripe")
	}
}

func TestCheckoutRejectsTheCurrentPlan(t *testing.T) {
	h := newHarness(t, harnessOpts{withBilling: true})
	seed := testutil.SeedTwoOrgs(t, h.db)
	h.loginSeeded(t, seed.A.Admin) // seeded orgs are on pro/active

	resp := h.do(http.MethodPost, "/v1/billing/checkout", map[string]string{"plan": "pro"})
	if resp.Status != http.StatusConflict {
		t.Fatalf("expected 409, got %d body %s", resp.Status, resp.Body)
	}
	var details struct {
		Issue string `json:"issue"`
		Plan  string `json:"plan"`
	}
	if err := json.Unmarshal(resp.APIError(t).Error.Details, &details); err != nil {
		t.Fatalf("details: %v", err)
	}
	if details.Issue != "already_on_plan" || details.Plan != "pro" {
		t.Fatalf("details = %+v", details)
	}
}

func TestPortalRequiresAStripeCustomer(t *testing.T) {
	h := newHarness(t, harnessOpts{withBilling: true})
	h.freeOrg(t, "noportal@example.test", "No Portal", "no-portal")

	resp := h.do(http.MethodPost, "/v1/billing/portal", map[string]any{})
	if resp.Status != http.StatusConflict {
		t.Fatalf("expected 409, got %d body %s", resp.Status, resp.Body)
	}
	var details struct {
		Issue string `json:"issue"`
	}
	if err := json.Unmarshal(resp.APIError(t).Error.Details, &details); err != nil {
		t.Fatalf("details: %v", err)
	}
	if details.Issue != "no_stripe_customer" {
		t.Fatalf("issue = %q", details.Issue)
	}
	if h.stripe.Calls() != 0 {
		t.Error("no Stripe call should be made without a customer")
	}
}

// ---------------------------------------------------------------------------
// BIL-T03 — signature verification and idempotency
// ---------------------------------------------------------------------------

func TestBIL_T03a_InvalidSignatureChangesNothing(t *testing.T) {
	h := newHarness(t, harnessOpts{withBilling: true})
	orgID, _ := h.freeOrg(t, "sig@example.test", "Sig Co", "sig-co")

	before := h.subRowOf(t, orgID)
	eventsBefore := h.countRows(t, `select count(*) from billing_events`)

	h.stripe.SetSession(billing.CheckoutSession{
		ID: "cs_sig", Mode: "subscription", PaymentStatus: "paid",
		CustomerID: "cus_sig", SubscriptionID: "sub_sig",
	})
	h.stripe.SetSubscription(billing.Subscription{
		ID: "sub_sig", CustomerID: "cus_sig", PriceID: testPricePro, Status: billing.StatusActive,
	})
	body := billingFixture(t, "checkout_completed.json", map[string]string{
		"EVENT_ID": "evt_sig", "SESSION_ID": "cs_sig", "SUB_ID": "sub_sig",
		"CUSTOMER_ID": "cus_sig", "ORG_ID": orgID.String(),
	})

	tampered := map[string]string{
		"no signature header": "",
		"garbage header":      "t=1,v1=deadbeef",
		"wrong secret":        billing.SignPayload(body, "whsec_attacker", time.Now()),
		"stale signature":     billing.SignPayload(body, testWebhookSecret, time.Now().Add(-time.Hour)),
	}
	for name, header := range tampered {
		t.Run(name, func(t *testing.T) {
			headers := map[string]string{}
			if header != "" {
				headers["Stripe-Signature"] = header
			}
			resp := h.postRaw(webhookPath, body, headers)
			if resp.Status != http.StatusBadRequest {
				t.Fatalf("status %d, want 400; body %s", resp.Status, resp.Body)
			}
			apiErr := resp.APIError(t)
			if apiErr.Error.Code != web.CodeValidation {
				t.Errorf("code = %q", apiErr.Error.Code)
			}
			var issues []web.FieldIssue
			if err := json.Unmarshal(apiErr.Error.Details, &issues); err != nil ||
				len(issues) != 1 || issues[0].Field != "signature" ||
				issues[0].Issue != "invalid_signature" {
				t.Errorf("details = %s", apiErr.Error.Details)
			}
		})
	}

	// A signature-tampered body signed with the RIGHT secret but for different
	// content must also fail.
	resp := h.postRaw(webhookPath, append(body, ' '), map[string]string{
		"Stripe-Signature": billing.SignPayload(body, testWebhookSecret, time.Now()),
	})
	if resp.Status != http.StatusBadRequest {
		t.Fatalf("mutated body: status %d body %s", resp.Status, resp.Body)
	}

	// Zero state change, and zero Stripe calls: an unverified request never
	// reaches a database call or an API call.
	if got := h.countRows(t, `select count(*) from billing_events`); got != eventsBefore {
		t.Fatalf("billing_events = %d, want %d", got, eventsBefore)
	}
	after := h.subRowOf(t, orgID)
	if after.key() != before.key() {
		t.Fatalf("subscriptions changed:\nbefore %s\nafter  %s", before.key(), after.key())
	}
	if h.stripe.Calls() != 0 {
		t.Fatalf("an unverified request must make no Stripe call, got %d", h.stripe.Calls())
	}
}

func TestBIL_T03b_DuplicateEventIsIdempotent(t *testing.T) {
	h := newHarness(t, harnessOpts{withBilling: true})
	orgID, _ := h.freeOrg(t, "dup@example.test", "Dup Co", "dup-co")

	h.stripe.SetSession(billing.CheckoutSession{
		ID: "cs_dup", Mode: "subscription", PaymentStatus: "paid",
		CustomerID: "cus_dup", SubscriptionID: "sub_dup",
	})
	h.stripe.SetSubscription(billing.Subscription{
		ID: "sub_dup", CustomerID: "cus_dup", PriceID: testPriceStarter, Status: billing.StatusActive,
	})
	body := billingFixture(t, "checkout_completed.json", map[string]string{
		"EVENT_ID": "evt_dup", "SESSION_ID": "cs_dup", "SUB_ID": "sub_dup",
		"CUSTOMER_ID": "cus_dup", "ORG_ID": orgID.String(),
	})

	for i := 0; i < 3; i++ {
		if resp := h.webhook(body); resp.Status != http.StatusOK {
			t.Fatalf("delivery %d: status %d body %s", i, resp.Status, resp.Body)
		}
	}

	if got := h.countRows(t,
		`select count(*) from billing_events where event_id = 'evt_dup'`); got != 1 {
		t.Fatalf("billing_events rows = %d, want 1", got)
	}
	if got := h.countRows(t, `
		select count(*) from activity_logs
		 where organization_id = $1 and entity_type = 'organization' and action = 'updated'`,
		orgID); got != 1 {
		t.Fatalf("activity_logs entries = %d, want 1", got)
	}
	if row := h.subRowOf(t, orgID); row.Plan != "starter" {
		t.Fatalf("plan = %q", row.Plan)
	}

	// The ledger records what was applied, for drift forensics.
	var appliedPlan, appliedStatus, digest string
	if err := h.db.AdminPool.QueryRow(context.Background(), `
		select applied_plan::text, applied_status::text, payload_digest
		  from billing_events where event_id = 'evt_dup'`).
		Scan(&appliedPlan, &appliedStatus, &digest); err != nil {
		t.Fatalf("read ledger: %v", err)
	}
	if appliedPlan != "starter" || appliedStatus != "active" {
		t.Errorf("ledger says %s/%s", appliedPlan, appliedStatus)
	}
	if len(digest) != 64 {
		t.Errorf("payload_digest = %q, want 64 hex chars", digest)
	}
	// The digest, never the body: no customer data is stored.
	if strings.Contains(digest, "cus_") {
		t.Error("payload_digest must be a hash, not content")
	}
}

func TestBIL_T03c_ConcurrentDeliveriesSerialiseOnThePrimaryKey(t *testing.T) {
	h := newHarness(t, harnessOpts{withBilling: true})
	orgID, _ := h.freeOrg(t, "race@example.test", "Race Co", "race-co")

	h.stripe.SetSession(billing.CheckoutSession{
		ID: "cs_race", Mode: "subscription", PaymentStatus: "paid",
		CustomerID: "cus_race", SubscriptionID: "sub_race",
	})
	h.stripe.SetSubscription(billing.Subscription{
		ID: "sub_race", CustomerID: "cus_race", PriceID: testPricePro, Status: billing.StatusActive,
	})
	body := billingFixture(t, "checkout_completed.json", map[string]string{
		"EVENT_ID": "evt_race", "SESSION_ID": "cs_race", "SUB_ID": "sub_race",
		"CUSTOMER_ID": "cus_race", "ORG_ID": orgID.String(),
	})

	const n = 8
	statuses := make([]int, n)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			statuses[i] = h.webhook(body).Status
		}(i)
	}
	close(start)
	wg.Wait()

	for i, s := range statuses {
		if s != http.StatusOK {
			t.Errorf("goroutine %d: status %d", i, s)
		}
	}
	if got := h.countRows(t,
		`select count(*) from billing_events where event_id = 'evt_race'`); got != 1 {
		t.Fatalf("billing_events rows = %d, want exactly 1", got)
	}
	if got := h.countRows(t, `
		select count(*) from activity_logs
		 where organization_id = $1 and entity_type = 'organization'`, orgID); got != 1 {
		t.Fatalf("activity_logs entries = %d, want 1", got)
	}
}

// ---------------------------------------------------------------------------
// BIL-T04 — the grace-period state machine
// ---------------------------------------------------------------------------

func TestBIL_T04_GracePeriodStateMachine(t *testing.T) {
	h := newHarness(t, harnessOpts{withBilling: true})
	orgID, _ := h.freeOrg(t, "grace@example.test", "Grace Co", "grace-co")
	h.linkStripe(t, orgID, "cus_grace", "sub_grace", "pro")

	failing := billing.Subscription{
		ID: "sub_grace", CustomerID: "cus_grace", PriceID: testPricePro,
		Status: billing.StatusPastDue,
	}
	h.stripe.SetSubscription(failing)

	// First payment failure.
	body := billingFixture(t, "invoice_payment_failed.json", map[string]string{
		"EVENT_ID": "evt_fail_1", "SUB_ID": "sub_grace", "CUSTOMER_ID": "cus_grace",
		"ORG_ID": orgID.String(),
	})
	if resp := h.webhook(body); resp.Status != http.StatusOK {
		t.Fatalf("first failure: status %d body %s", resp.Status, resp.Body)
	}
	row := h.subRowOf(t, orgID)
	if row.Status != "past_due" || row.PastDueSince == nil {
		t.Fatalf("after failure: %+v", row)
	}
	// Rule 3: the paid plan is kept during grace.
	if row.Plan != "pro" {
		t.Fatalf("past_due must not change the plan, got %q", row.Plan)
	}
	firstClock := *row.PastDueSince

	// Writes still work during grace.
	if resp := h.do(http.MethodPost, "/v1/products", map[string]any{}); resp.Status == http.StatusForbidden {
		if strings.Contains(string(resp.Body), "org_read_only") {
			t.Fatal("an org inside its grace window must still be able to write")
		}
	}

	// Four days later, Stripe retries the invoice and it fails again.
	h.billingNow.Advance(4 * 24 * time.Hour)
	body = billingFixture(t, "invoice_payment_failed.json", map[string]string{
		"EVENT_ID": "evt_fail_2", "SUB_ID": "sub_grace", "CUSTOMER_ID": "cus_grace",
		"ORG_ID": orgID.String(),
	})
	if resp := h.webhook(body); resp.Status != http.StatusOK {
		t.Fatalf("second failure: status %d body %s", resp.Status, resp.Body)
	}
	row = h.subRowOf(t, orgID)
	if row.PastDueSince == nil || !row.PastDueSince.Equal(firstClock) {
		t.Fatalf("the grace clock RESTARTED: %v -> %v", firstClock, row.PastDueSince)
	}

	// grace_ends_at is rendered from the clock, on both surfaces, from the same
	// constant — the banner renders for every role, the page for admins only.
	summary := h.billingSummary(t)
	if summary.GraceEndsAt == nil || !summary.GraceEndsAt.Equal(firstClock.Add(7*24*time.Hour)) {
		t.Fatalf("GET /billing grace_ends_at = %v, want %v",
			summary.GraceEndsAt, firstClock.Add(7*24*time.Hour))
	}
	me := h.do(http.MethodGet, "/v1/auth/me", nil)
	var meBody struct {
		Subscription struct {
			Status      string     `json:"status"`
			GraceEndsAt *time.Time `json:"grace_ends_at"`
		} `json:"subscription"`
	}
	me.JSON(t, &meBody)
	if meBody.Subscription.Status != "past_due" {
		t.Fatalf("/auth/me status = %q", meBody.Subscription.Status)
	}
	if meBody.Subscription.GraceEndsAt == nil ||
		!meBody.Subscription.GraceEndsAt.Equal(*summary.GraceEndsAt) {
		t.Fatalf("/auth/me grace_ends_at = %v, /billing = %v",
			meBody.Subscription.GraceEndsAt, summary.GraceEndsAt)
	}

	// Past the grace window, the foundation's read-only guard engages. It reads
	// the wall clock, so the stored clock is what has to move.
	h.exec(`update subscriptions set past_due_since = now() - interval '8 days'
	         where organization_id = $1`, orgID)

	resp := h.do(http.MethodPost, "/v1/products", map[string]any{"name": "Blocked", "sku": "BLOCKED-1", "price": "1.00"})
	if resp.Status != http.StatusForbidden {
		t.Fatalf("expected 403 after grace, got %d body %s", resp.Status, resp.Body)
	}
	if !strings.Contains(string(resp.Body), "org_read_only") {
		t.Fatalf("expected org_read_only, got %s", resp.Body)
	}
	// Reads still work — data is retained and readable.
	if resp := h.do(http.MethodGet, "/v1/products", nil); resp.Status != http.StatusOK {
		t.Fatalf("reads must keep working when read-only: status %d body %s", resp.Status, resp.Body)
	}
	// And billing itself is reachable: a past-due org must be able to pay its
	// way out, which is why ReadOnlyGuard is not mounted on /billing*.
	if resp := h.do(http.MethodPost, "/v1/billing/portal", map[string]any{}); resp.Status != http.StatusCreated {
		t.Fatalf("POST /billing/portal while read-only: status %d body %s", resp.Status, resp.Body)
	}

	// Recovery. Rule 2: the clock must be cleared, or the NEXT failure would go
	// read-only instantly.
	h.stripe.SetSubscription(billing.Subscription{
		ID: "sub_grace", CustomerID: "cus_grace", PriceID: testPricePro,
		Status: billing.StatusActive,
	})
	body = billingFixture(t, "sub_updated.json", map[string]string{
		"EVENT_ID": "evt_recover", "SUB_ID": "sub_grace", "CUSTOMER_ID": "cus_grace",
		"ORG_ID": orgID.String(),
	})
	if resp := h.webhook(body); resp.Status != http.StatusOK {
		t.Fatalf("recovery: status %d body %s", resp.Status, resp.Body)
	}
	row = h.subRowOf(t, orgID)
	if row.Status != "active" || row.PastDueSince != nil {
		t.Fatalf("after recovery: %+v", row)
	}
	if got := h.billingSummary(t); got.GraceEndsAt != nil {
		t.Fatalf("grace_ends_at must be null once recovered, got %v", got.GraceEndsAt)
	}
	// Writes are restored (a validation error, not a read-only refusal).
	resp = h.do(http.MethodPost, "/v1/products", map[string]any{})
	if resp.Status == http.StatusForbidden && strings.Contains(string(resp.Body), "org_read_only") {
		t.Fatal("writes must be restored after recovery")
	}
}

func TestCancellationRevertsToFreeAndRetainsData(t *testing.T) {
	h := newHarness(t, harnessOpts{withBilling: true})
	orgID, userID := h.freeOrg(t, "cancel@example.test", "Cancel Co", "cancel-co")
	h.linkStripe(t, orgID, "cus_cancel", "sub_cancel", "pro")
	h.seedProducts(t, orgID, userID, 120, "cancel")

	body := billingFixture(t, "sub_deleted.json", map[string]string{
		"EVENT_ID": "evt_cancel", "SUB_ID": "sub_cancel", "CUSTOMER_ID": "cus_cancel",
		"ORG_ID": orgID.String(),
	})
	if resp := h.webhook(body); resp.Status != http.StatusOK {
		t.Fatalf("cancel: status %d body %s", resp.Status, resp.Body)
	}
	// Terminal and unambiguous: no re-fetch is needed for a deletion.
	if len(h.stripe.GetSubCalls) != 0 {
		t.Errorf("subscription.deleted must not re-fetch: %v", h.stripe.GetSubCalls)
	}

	row := h.subRowOf(t, orgID)
	if row.Plan != "free" || row.Status != "canceled" {
		t.Fatalf("after cancel: %+v", row)
	}
	if row.CurrentPeriodEnd != nil || row.PastDueSince != nil {
		t.Errorf("cancel must clear both clocks: %+v", row)
	}

	// Data is RETAINED...
	if got := h.countRows(t, `select count(*) from products where organization_id = $1`, orgID); got != 120 {
		t.Fatalf("products = %d, want 120 retained", got)
	}
	// ...and creation past the Free limits is blocked.
	if err := h.checkLimit(t, orgID, userID, plan.ResourceProducts); err == nil {
		t.Fatal("a canceled subscription must enforce Free limits")
	}
}

// ---------------------------------------------------------------------------
// BIL-T05 — usage bars match actual counts
// ---------------------------------------------------------------------------

func TestBIL_T05_UsageMatchesPlanUsageAndDirectCounts(t *testing.T) {
	h := newHarness(t, harnessOpts{withBilling: true})
	orgID, userID := h.freeOrg(t, "usage@example.test", "Usage Co", "usage-co")
	h.linkStripe(t, orgID, "cus_usage", "sub_usage", "pro")
	h.seedProducts(t, orgID, userID, 30, "usage")

	assertMatches := func(label string) {
		t.Helper()
		summary := h.billingSummary(t)
		usage := h.planUsage(t, orgID, userID)

		if summary.Usage.Products.Used != usage[plan.ResourceProducts].Used {
			t.Fatalf("%s: GET /billing products=%d, plan.Usage=%d",
				label, summary.Usage.Products.Used, usage[plan.ResourceProducts].Used)
		}
		// The registered quota query is status-based: archived products do not
		// consume quota.
		direct := h.countRows(t,
			`select count(*) from products where organization_id = $1 and status <> 'archived'`, orgID)
		if summary.Usage.Products.Used != direct {
			t.Fatalf("%s: GET /billing products=%d, direct count=%d",
				label, summary.Usage.Products.Used, direct)
		}
		cats := h.countRows(t, `select count(*) from categories where organization_id = $1`, orgID)
		if summary.Usage.Categories.Used != cats {
			t.Fatalf("%s: categories %d vs %d", label, summary.Usage.Categories.Used, cats)
		}
		members := h.countRows(t, `select count(*) from memberships where organization_id = $1`, orgID)
		if summary.Usage.Users.Used != members {
			t.Fatalf("%s: users %d vs %d", label, summary.Usage.Users.Used, members)
		}
	}

	assertMatches("baseline")

	// Archiving is this schema's soft delete. The quota number must drop.
	h.exec(`update products set status = 'archived'
	         where organization_id = $1 and id in (
	             select id from products where organization_id = $1 limit 12)`, orgID)
	assertMatches("after archiving")

	summary := h.billingSummary(t)
	if summary.Usage.Products.Used != 18 {
		t.Fatalf("products used = %d, want 18 after archiving 12 of 30", summary.Usage.Products.Used)
	}
	// Pro: unlimited categories renders as a null limit, never as a number.
	if summary.Usage.Categories.Limit != nil {
		t.Errorf("Pro categories limit = %v, want null (unlimited)", summary.Usage.Categories.Limit)
	}
}

// ---------------------------------------------------------------------------
// Cross-tenant
// ---------------------------------------------------------------------------

func TestAdminOfOrgACanNeverGetASessionForOrgB(t *testing.T) {
	h := newHarness(t, harnessOpts{withBilling: true})
	seed := testutil.SeedTwoOrgs(t, h.db)
	h.linkStripe(t, seed.A.ID, "cus_A", "sub_A", "starter")
	h.linkStripe(t, seed.B.ID, "cus_B", "sub_B", "pro")

	h.loginSeeded(t, seed.A.Admin)

	// There is no org id, customer id or price in the body — only a plan enum.
	if resp := h.do(http.MethodPost, "/v1/billing/checkout",
		map[string]string{"plan": "pro"}); resp.Status != http.StatusCreated {
		t.Fatalf("checkout: status %d body %s", resp.Status, resp.Body)
	}
	if resp := h.do(http.MethodPost, "/v1/billing/portal",
		map[string]any{}); resp.Status != http.StatusCreated {
		t.Fatalf("portal: status %d body %s", resp.Status, resp.Body)
	}

	for _, call := range h.stripe.PortalCalls {
		if call.CustomerID != "cus_A" {
			t.Fatalf("org A's admin obtained a session for customer %q", call.CustomerID)
		}
		if call.SubscriptionID != "" && call.SubscriptionID != "sub_A" {
			t.Fatalf("org A's admin obtained a session for subscription %q", call.SubscriptionID)
		}
	}
	for _, call := range h.stripe.CheckoutCalls {
		if call.OrgID != seed.A.ID.String() || call.CustomerID == "cus_B" {
			t.Fatalf("checkout leaked another tenant: %+v", call)
		}
	}

	// Org B's projection is untouched.
	if row := h.subRowOf(t, seed.B.ID); row.Plan != "pro" ||
		row.CustomerID == nil || *row.CustomerID != "cus_B" {
		t.Fatalf("org B changed: %+v", row)
	}
}

func TestWebhookTenantMismatchIsNotApplied(t *testing.T) {
	h := newHarness(t, harnessOpts{withBilling: true})
	seed := testutil.SeedTwoOrgs(t, h.db)
	h.linkStripe(t, seed.A.ID, "cus_mm_A", "sub_mm_A", "starter")
	h.linkStripe(t, seed.B.ID, "cus_mm_B", "sub_mm_B", "starter")

	beforeA := h.subRowOf(t, seed.A.ID)
	beforeB := h.subRowOf(t, seed.B.ID)

	h.stripe.SetSubscription(billing.Subscription{
		ID: "sub_mm_B", CustomerID: "cus_mm_B", PriceID: testPricePro,
		Status: billing.StatusActive,
	})

	// Metadata claims org A; the customer belongs to org B. They disagree, so
	// nothing is applied.
	body := billingFixture(t, "sub_updated.json", map[string]string{
		"EVENT_ID": "evt_mismatch", "SUB_ID": "sub_mm_B", "CUSTOMER_ID": "cus_mm_B",
		"ORG_ID": seed.A.ID.String(),
	})
	resp := h.webhook(body)
	if resp.Status != http.StatusOK {
		t.Fatalf("a mismatch must be acknowledged, not retried: status %d body %s", resp.Status, resp.Body)
	}

	if got := h.subRowOf(t, seed.A.ID); got.key() != beforeA.key() {
		t.Fatalf("org A changed: %s -> %s", beforeA.key(), got.key())
	}
	if got := h.subRowOf(t, seed.B.ID); got.key() != beforeB.key() {
		t.Fatalf("org B changed: %s -> %s", beforeB.key(), got.key())
	}
	if got := h.countRows(t, `select count(*) from billing_events where event_id = 'evt_mismatch'`); got != 0 {
		t.Fatalf("a mismatched event must not be recorded, got %d rows", got)
	}
}

func TestUnresolvableCustomerIsAcknowledgedNotRetried(t *testing.T) {
	h := newHarness(t, harnessOpts{withBilling: true})
	testutil.SeedTwoOrgs(t, h.db)

	body := billingFixture(t, "sub_updated.json", map[string]string{
		"EVENT_ID": "evt_unknown", "SUB_ID": "sub_unknown", "CUSTOMER_ID": "cus_unknown",
		"ORG_ID": "",
	})
	// Blank the metadata org so nothing resolves.
	body = []byte(strings.Replace(string(body), `"organization_id": ""`, `"organization_id": ""`, 1))

	resp := h.webhook(body)
	if resp.Status != http.StatusOK {
		t.Fatalf("status %d body %s", resp.Status, resp.Body)
	}
	if got := h.countRows(t, `select count(*) from billing_events where event_id = 'evt_unknown'`); got != 0 {
		t.Fatalf("nothing should be recorded, got %d", got)
	}
	if h.stripe.Calls() != 0 {
		t.Fatalf("an unresolvable customer must not cost a Stripe call, got %d", h.stripe.Calls())
	}
}

// ISO — billing_org_for_customer is a RESOLVER, not a data leak.
func TestBillingOrgForCustomerResolvesButYieldsNoReadableRow(t *testing.T) {
	h := newHarness(t, harnessOpts{withBilling: true})
	seed := testutil.SeedTwoOrgs(t, h.db)

	ctx := context.Background()
	type probe struct {
		resolved   *uuid.UUID
		bEvents    int
		bSubsCount int
	}
	got, err := db.WithTenantTxAs(ctx, h.db.Pool, seed.A.ID, seed.A.Admin.ID,
		func(tx pgx.Tx) (probe, error) {
			var p probe
			if err := tx.QueryRow(ctx,
				`select billing_org_for_customer($1)`, "cus_seed_org-b").Scan(&p.resolved); err != nil {
				return p, err
			}
			if err := tx.QueryRow(ctx,
				`select count(*) from billing_events where organization_id = $1`,
				seed.B.ID).Scan(&p.bEvents); err != nil {
				return p, err
			}
			if err := tx.QueryRow(ctx,
				`select count(*) from subscriptions where organization_id = $1`,
				seed.B.ID).Scan(&p.bSubsCount); err != nil {
				return p, err
			}
			return p, nil
		})
	if err != nil {
		t.Fatalf("probe: %v", err)
	}

	// It returns B's id — that is its entire job, and it is what makes the
	// webhook work at all.
	if got.resolved == nil || *got.resolved != seed.B.ID {
		t.Fatalf("billing_org_for_customer = %v, want %s", got.resolved, seed.B.ID)
	}
	// Knowing the id grants NOTHING: RLS still filters every row.
	if got.bEvents != 0 {
		t.Fatalf("org A read %d of org B's billing_events", got.bEvents)
	}
	if got.bSubsCount != 0 {
		t.Fatalf("org A read %d of org B's subscriptions", got.bSubsCount)
	}

	// An unknown customer resolves to NULL rather than to anything.
	var none *uuid.UUID
	if err := h.db.Pool.QueryRow(ctx,
		`select billing_org_for_customer($1)`, "cus_does_not_exist").Scan(&none); err != nil {
		t.Fatalf("unknown customer: %v", err)
	}
	if none != nil {
		t.Fatalf("unknown customer resolved to %v", none)
	}
}

// ---------------------------------------------------------------------------
// Route shape
// ---------------------------------------------------------------------------

func TestWebhookRouteIsExactlyOneMethodAndPath(t *testing.T) {
	h := newHarness(t, harnessOpts{withBilling: true})

	// One method: GET must not reach the handler.
	req, _ := http.NewRequest(http.MethodGet, h.srv.URL+webhookPath, nil)
	resp, err := (&http.Client{}).Do(req)
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusOK {
		t.Fatalf("GET %s returned 200; the route must be POST-only", webhookPath)
	}

	// No wildcard beneath it.
	sub := h.postRaw(webhookPath+"/anything", []byte(`{}`), nil)
	if sub.Status != http.StatusNotFound && sub.Status != http.StatusMethodNotAllowed {
		t.Fatalf("POST %s/anything: status %d, expected no wildcard route",
			webhookPath, sub.Status)
	}

	// And it is genuinely public: no cookies, no Origin, no CSRF header, and it
	// still reaches verification rather than 401/403.
	resp2 := h.postRaw(webhookPath, []byte(`{"id":"evt_x"}`), nil)
	if resp2.Status != http.StatusBadRequest {
		t.Fatalf("unsigned POST: status %d body %s, want 400 from verification",
			resp2.Status, resp2.Body)
	}
}

// ---------------------------------------------------------------------------
// Reconciliation
// ---------------------------------------------------------------------------

func TestReconcileConvergesWhenEveryWebhookIsLost(t *testing.T) {
	h := newHarness(t, harnessOpts{withBilling: true})
	orgID, _ := h.freeOrg(t, "reconcile@example.test", "Reconcile Co", "reconcile-co")
	h.linkStripe(t, orgID, "cus_rec", "sub_rec", "starter")

	// Stripe says Pro and past_due; we never received a single event.
	periodEnd := time.Now().Add(10 * 24 * time.Hour).UTC().Truncate(time.Second)
	h.stripe.Listed = []billing.Subscription{{
		ID: "sub_rec", CustomerID: "cus_rec", PriceID: testPricePro,
		Status: billing.StatusPastDue, CurrentPeriodEnd: &periodEnd,
		Metadata: map[string]string{"organization_id": orgID.String()},
	}}

	res, err := h.billingWorker.Reconcile(context.Background())
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if res.Visited != 1 || res.Applied != 1 {
		t.Fatalf("result = %+v", res)
	}
	if res.Drifted == 0 {
		t.Error("a plan+status disagreement must be reported as drift")
	}

	row := h.subRowOf(t, orgID)
	if row.Plan != "pro" || row.Status != "past_due" || row.PastDueSince == nil {
		t.Fatalf("did not converge: %+v", row)
	}
	// Reconciliation writes no ledger row: there was no event.
	if got := h.countRows(t, `select count(*) from billing_events where organization_id = $1`, orgID); got != 0 {
		t.Fatalf("reconcile wrote %d ledger rows, want 0", got)
	}

	// A second sweep is a no-op on the state and reports no drift.
	res2, err := h.billingWorker.Reconcile(context.Background())
	if err != nil {
		t.Fatalf("second reconcile: %v", err)
	}
	if res2.Drifted != 0 {
		t.Fatalf("converged state must report no drift, got %+v", res2)
	}
}

func TestReconcileSkipsSubscriptionsItCannotMap(t *testing.T) {
	h := newHarness(t, harnessOpts{withBilling: true})
	testutil.SeedTwoOrgs(t, h.db)

	h.stripe.Listed = []billing.Subscription{{
		ID: "sub_orphan", CustomerID: "cus_orphan", PriceID: testPricePro,
		Status: billing.StatusActive,
	}}
	res, err := h.billingWorker.Reconcile(context.Background())
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if res.Unmapped != 1 || res.Applied != 0 {
		t.Fatalf("result = %+v", res)
	}
}

// asAPIError is errors.As without importing errors into every call site.
func asAPIError(err error, target **web.APIError) bool {
	for err != nil {
		if e, ok := err.(*web.APIError); ok {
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
