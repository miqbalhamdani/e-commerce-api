package billing

import (
	"testing"
	"time"

	"github.com/escape/e-commerce-api/plan"
)

func testPrices(t *testing.T) *PriceMap {
	t.Helper()
	m, err := NewPriceMap(map[plan.Code]string{
		plan.CodeStarter: "price_starter",
		plan.CodePro:     "price_pro",
	})
	if err != nil {
		t.Fatalf("NewPriceMap: %v", err)
	}
	return m
}

func TestNewPriceMapRefusesAMissingPrice(t *testing.T) {
	if _, err := NewPriceMap(map[plan.Code]string{plan.CodeStarter: "price_starter"}); err == nil {
		t.Fatal("expected NewPriceMap to fail when a non-free plan has no price id")
	}
	if _, err := NewPriceMap(map[plan.Code]string{
		plan.CodeStarter: "price_starter", plan.CodePro: "",
	}); err == nil {
		t.Fatal("expected an empty price id to count as missing")
	}
}

func TestPriceMapRoundTrips(t *testing.T) {
	m := testPrices(t)
	if id, ok := m.PriceFor(plan.CodePro); !ok || id != "price_pro" {
		t.Fatalf("PriceFor(pro) = %q,%v", id, ok)
	}
	if _, ok := m.PriceFor(plan.CodeFree); ok {
		t.Fatal("Free must have no Stripe price")
	}
	if code, ok := m.PlanFor("price_starter"); !ok || code != plan.CodeStarter {
		t.Fatalf("PlanFor = %q,%v", code, ok)
	}
	// An unknown price must NOT be silently trusted.
	if code, ok := m.PlanFor("price_from_another_account"); ok || code != plan.CodeFree {
		t.Fatalf("unknown price should resolve to free/false, got %q,%v", code, ok)
	}
}

// TestProjectTransitionTable is the transition table of the design's §6.2,
// asserted directly. The three rules it exists to protect are called out by
// name in the case comments.
func TestProjectTransitionTable(t *testing.T) {
	now := time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)
	earlier := now.Add(-4 * 24 * time.Hour)
	periodEnd := now.Add(20 * 24 * time.Hour)

	s := &Store{prices: testPrices(t), grace: 7 * 24 * time.Hour, now: func() time.Time { return now }}

	activeStarter := row{Plan: "starter", Status: "active"}
	pastDuePro := row{Plan: "pro", Status: "past_due", PastDueSince: &earlier}

	tests := []struct {
		name             string
		cur              row
		sub              Subscription
		wantPlan         string
		wantStatus       string
		wantPastDueSince *time.Time
		wantPeriodEnd    *time.Time
	}{
		{
			name:     "active on the pro price upgrades the plan",
			cur:      activeStarter,
			sub:      Subscription{ID: "sub_1", PriceID: "price_pro", Status: StatusActive, CurrentPeriodEnd: &periodEnd},
			wantPlan: "pro", wantStatus: "active",
			wantPastDueSince: nil, wantPeriodEnd: &periodEnd,
		},
		{
			name:     "trialing counts as active",
			cur:      activeStarter,
			sub:      Subscription{ID: "sub_1", PriceID: "price_starter", Status: StatusTrialing, CurrentPeriodEnd: &periodEnd},
			wantPlan: "starter", wantStatus: "active",
			wantPastDueSince: nil, wantPeriodEnd: &periodEnd,
		},
		{
			// Rule 3: past_due does NOT change the plan. The org has paid for
			// this period and is being given a chance to fix its card.
			name:     "past_due keeps the paid plan and starts the clock",
			cur:      row{Plan: "pro", Status: "active"},
			sub:      Subscription{ID: "sub_1", PriceID: "price_pro", Status: StatusPastDue, CurrentPeriodEnd: &periodEnd},
			wantPlan: "pro", wantStatus: "past_due",
			wantPastDueSince: &now, wantPeriodEnd: &periodEnd,
		},
		{
			// Rule 1: COALESCE(past_due_since, now()), never now(). Stripe
			// retries a failed invoice up to four times over ~two weeks; writing
			// now() on each one restarts the 7-day clock forever and the org
			// never goes read-only.
			name:     "a second failure does NOT restart the grace clock",
			cur:      pastDuePro,
			sub:      Subscription{ID: "sub_1", PriceID: "price_pro", Status: StatusPastDue, CurrentPeriodEnd: &periodEnd},
			wantPlan: "pro", wantStatus: "past_due",
			wantPastDueSince: &earlier, wantPeriodEnd: &periodEnd,
		},
		{
			name:     "unpaid maps to past_due",
			cur:      row{Plan: "pro", Status: "active"},
			sub:      Subscription{ID: "sub_1", PriceID: "price_pro", Status: StatusUnpaid, CurrentPeriodEnd: &periodEnd},
			wantPlan: "pro", wantStatus: "past_due",
			wantPastDueSince: &now, wantPeriodEnd: &periodEnd,
		},
		{
			name:     "paused maps to past_due",
			cur:      row{Plan: "pro", Status: "active"},
			sub:      Subscription{ID: "sub_1", PriceID: "price_pro", Status: StatusPaused, CurrentPeriodEnd: &periodEnd},
			wantPlan: "pro", wantStatus: "past_due",
			wantPastDueSince: &now, wantPeriodEnd: &periodEnd,
		},
		{
			// Rule 2: past_due_since = NULL on recovery, ALWAYS. Forgetting this
			// makes the NEXT failure inherit an expired clock and the org goes
			// read-only instantly, with no grace at all.
			name:     "recovery clears the grace clock",
			cur:      pastDuePro,
			sub:      Subscription{ID: "sub_1", PriceID: "price_pro", Status: StatusActive, CurrentPeriodEnd: &periodEnd},
			wantPlan: "pro", wantStatus: "active",
			wantPastDueSince: nil, wantPeriodEnd: &periodEnd,
		},
		{
			name:     "canceled reverts to free with no period end",
			cur:      row{Plan: "pro", Status: "active", CurrentPeriodEnd: &periodEnd},
			sub:      Subscription{ID: "sub_1", PriceID: "price_pro", Status: StatusCanceled},
			wantPlan: "free", wantStatus: "canceled",
			wantPastDueSince: nil, wantPeriodEnd: nil,
		},
		{
			name:     "incomplete_expired reverts to free",
			cur:      row{Plan: "pro", Status: "active", CurrentPeriodEnd: &periodEnd},
			sub:      Subscription{ID: "sub_1", PriceID: "price_pro", Status: StatusIncompleteExpired},
			wantPlan: "free", wantStatus: "canceled",
			wantPastDueSince: nil, wantPeriodEnd: nil,
		},
		{
			name:     "incomplete changes nothing the user can feel",
			cur:      row{Plan: "starter", Status: "active", CurrentPeriodEnd: &periodEnd},
			sub:      Subscription{ID: "sub_1", PriceID: "price_pro", Status: StatusIncomplete},
			wantPlan: "starter", wantStatus: "active",
			wantPastDueSince: nil, wantPeriodEnd: &periodEnd,
		},
		{
			name:     "an unknown price keeps the current plan rather than trusting it",
			cur:      row{Plan: "pro", Status: "active"},
			sub:      Subscription{ID: "sub_1", PriceID: "price_from_another_account", Status: StatusActive, CurrentPeriodEnd: &periodEnd},
			wantPlan: "pro", wantStatus: "active",
			wantPastDueSince: nil, wantPeriodEnd: &periodEnd,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := s.project(tc.cur, tc.sub, now)
			if got.Plan != tc.wantPlan {
				t.Errorf("plan = %q, want %q", got.Plan, tc.wantPlan)
			}
			if got.Status != tc.wantStatus {
				t.Errorf("status = %q, want %q", got.Status, tc.wantStatus)
			}
			if !sameTime(got.PastDueSince, tc.wantPastDueSince) {
				t.Errorf("past_due_since = %v, want %v", got.PastDueSince, tc.wantPastDueSince)
			}
			if !sameTime(got.CurrentPeriodEnd, tc.wantPeriodEnd) {
				t.Errorf("current_period_end = %v, want %v", got.CurrentPeriodEnd, tc.wantPeriodEnd)
			}
		})
	}
}

func TestCanceledProjectionIsExplicitlyFree(t *testing.T) {
	end := time.Now()
	n := canceledProjection(row{Plan: "pro", Status: "past_due", CurrentPeriodEnd: &end})
	if n.Plan != "free" || n.Status != "canceled" {
		t.Fatalf("got plan=%q status=%q", n.Plan, n.Status)
	}
	if n.PastDueSince != nil || n.CurrentPeriodEnd != nil {
		t.Fatal("cancel must clear both clocks")
	}
}

func TestGraceEndsAt(t *testing.T) {
	since := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	grace := 7 * 24 * time.Hour

	if got := GraceEndsAt("active", &since, grace); got != nil {
		t.Fatalf("active must have no grace deadline, got %v", got)
	}
	if got := GraceEndsAt("past_due", nil, grace); got != nil {
		t.Fatalf("past_due with no clock must have no deadline, got %v", got)
	}
	got := GraceEndsAt("past_due", &since, grace)
	if got == nil || !got.Equal(since.Add(grace)) {
		t.Fatalf("grace_ends_at = %v, want %v", got, since.Add(grace))
	}
}

func TestOverLimitNamesEveryBlockingResource(t *testing.T) {
	n := func(i int) *int { return &i }
	usage := map[plan.Resource]plan.UsageEntry{
		plan.ResourceProducts:   {Used: 1240, Limit: n(10000)},
		plan.ResourceCategories: {Used: 400, Limit: nil},
		plan.ResourceUsers:      {Used: 8, Limit: n(10)},
	}

	// Pro -> Starter: products 1240 > 1000 AND users 8 > 3. Both must appear,
	// because the dialog names all of them.
	blocked := overLimit(plan.CodeStarter, usage)
	if len(blocked) != 2 {
		t.Fatalf("expected 2 blocking resources, got %+v", blocked)
	}
	seen := map[string]BlockingResource{}
	for _, b := range blocked {
		seen[b.Resource] = b
	}
	if b := seen["products"]; b.Used != 1240 || b.Limit != 1000 {
		t.Errorf("products = %+v", b)
	}
	if b := seen["users"]; b.Used != 8 || b.Limit != 3 {
		t.Errorf("users = %+v", b)
	}
	// Starter has unlimited categories, so 400 categories must never block.
	if _, ok := seen["categories"]; ok {
		t.Error("an unlimited resource must never block a plan change")
	}

	// Staying on Pro blocks nothing.
	if got := overLimit(plan.CodePro, usage); len(got) != 0 {
		t.Fatalf("expected no blocking resources on pro, got %+v", got)
	}
}
