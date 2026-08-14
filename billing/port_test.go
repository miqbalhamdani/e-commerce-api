package billing

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/escape/e-commerce-api/plan"
	"github.com/escape/e-commerce-api/web"
)

// unitStore is a Store with no live pool. Every assertion below stops before
// any SQL runs, which is the point: the validation and capability rules are
// structural, not database behaviour.
func unitStore() *Store { return NewStore((*pgxpool.Pool)(nil), EmptyPriceMap(), 0) }

func manualForTest(t *testing.T) Provider {
	t.Helper()
	p, err := NewProvider(ProviderConfig{Name: ProviderManual}, unitStore(), nil)
	if err != nil {
		t.Fatalf("NewProvider(manual): %v", err)
	}
	return p
}

// BILL-T01.
func TestBILL_T01_ManualCapabilitiesAreAllFalse(t *testing.T) {
	p := manualForTest(t)
	if got := p.Capabilities(); got != (Caps{}) {
		t.Fatalf("manual Capabilities() = %+v, want the zero value", got)
	}
	if p.Name() != "manual" {
		t.Fatalf("Name() = %q, want manual", p.Name())
	}
	if Purchasable(p.Capabilities()) {
		t.Fatal("manual must not be purchasable")
	}
}

// BILL-T02: the hosted flows refuse with ErrUnsupported, no panic, no 500, and
// ParseWebhook reads nothing at all.
func TestBILL_T02_ManualRefusesHostedFlowsWithoutSideEffects(t *testing.T) {
	p := manualForTest(t)
	ctx := context.Background()
	org := OrgRef{ID: uuid.New()}

	if url, err := p.StartCheckout(ctx, org, plan.CodePro); !errors.Is(err, ErrUnsupported) || url != "" {
		t.Fatalf("StartCheckout = %q, %v", url, err)
	}
	if url, err := p.PortalURL(ctx, org); !errors.Is(err, ErrUnsupported) || url != "" {
		t.Fatalf("PortalURL = %q, %v", url, err)
	}

	body := &failReader{t: t}
	req := httptest.NewRequest(http.MethodPost, "/billing/webhooks/stripe", body)
	ev, err := p.ParseWebhook(req)
	if !errors.Is(err, ErrUnsupported) {
		t.Fatalf("ParseWebhook err = %v, want ErrUnsupported", err)
	}
	if ev != (Event{}) {
		t.Fatalf("ParseWebhook returned %+v alongside an error", ev)
	}
	if body.read {
		t.Fatal("ParseWebhook read the request body while refusing it")
	}

	// The sentinel must never carry the provider name to a client.
	if got := ErrUnsupported.Error(); containsAny(got, "manual", "stripe") {
		t.Fatalf("ErrUnsupported message names an adapter: %q", got)
	}
}

// §S2: the provider name is concatenated into a route path, so a value that
// would register a chi PATTERN rather than one literal segment must refuse
// construction. It must never fall back to manual.
func TestNewProviderRefusesUnsafeAndUnknownNames(t *testing.T) {
	for _, name := range []string{
		"*", "{p}", "../admin", "x/{id}", "Stripe", "stripe ", "st-ripe", "1stripe",
		"a_very_long_provider_name_that_exceeds_the_cap_by_far",
		"stipe", "manual2", "/", "billing/webhooks",
	} {
		t.Run(name, func(t *testing.T) {
			p, err := NewProvider(ProviderConfig{Name: name}, unitStore(), nil)
			if err == nil {
				t.Fatalf("NewProvider(%q) succeeded and returned %v", name, p)
			}
			if p != nil {
				t.Fatalf("NewProvider(%q) returned a provider alongside an error", name)
			}
		})
	}
}

func TestNewProviderDefaultsToManualOnlyForAnEmptyName(t *testing.T) {
	p, err := NewProvider(ProviderConfig{Name: ""}, unitStore(), nil)
	if err != nil {
		t.Fatalf("NewProvider(\"\"): %v", err)
	}
	if p.Name() != ProviderManual {
		t.Fatalf("empty BILLING_PROVIDER = %q, want manual", p.Name())
	}
}

func TestStripeProviderRequiresAClientAndPrices(t *testing.T) {
	if _, err := NewProvider(ProviderConfig{Name: ProviderStripe}, unitStore(), nil); err == nil {
		t.Fatal("the stripe provider was constructed with a nil Client")
	}
	if _, err := NewProvider(ProviderConfig{Name: ProviderStripe}, unitStore(),
		NewStubClient()); err == nil {
		t.Fatal("the stripe provider was constructed with a nil PriceMap")
	}
	p, err := NewProvider(ProviderConfig{
		Name: ProviderStripe, Prices: testPrices(t), AppBaseURL: "https://app.test",
	}, unitStore(), NewStubClient())
	if err != nil {
		t.Fatalf("NewProvider(stripe): %v", err)
	}
	caps := p.Capabilities()
	if !caps.HostedCheckout || !caps.HostedPortal || !caps.Webhooks {
		t.Fatalf("stripe Capabilities() = %+v", caps)
	}
	if !Purchasable(caps) {
		t.Fatal("stripe must be purchasable")
	}
}

// purchasable follows Caps.HostedCheckout, NOT the provider name, so the day a
// payment adapter is added the frontend follows with no redeploy.
func TestPurchasableFollowsHostedCheckoutAlone(t *testing.T) {
	if Purchasable(Caps{}) {
		t.Fatal("Caps{} must not be purchasable")
	}
	if !Purchasable(Caps{HostedCheckout: true}) {
		t.Fatal("HostedCheckout must make a deployment purchasable")
	}
	if Purchasable(Caps{HostedPortal: true, Webhooks: true, Proration: true, Trials: true}) {
		t.Fatal("purchasable must depend on HostedCheckout and nothing else")
	}
}

// §S4 hazard 1: NewPriceMap fails closed by design, so a free deployment needs
// a constructor that does not validate.
func TestEmptyPriceMapDoesNotBrickAFreeBoot(t *testing.T) {
	m := EmptyPriceMap()
	if m == nil {
		t.Fatal("EmptyPriceMap returned nil")
	}
	if id, ok := m.PriceFor(plan.CodePro); ok || id != "" {
		t.Fatalf("PriceFor(pro) = %q,%v on an empty map", id, ok)
	}
	// §S4 hazard 2: Store.project dereferences s.prices. An empty map must be a
	// lookup MISS, not a nil-map panic, and must resolve to (free, false).
	code, ok := m.PlanFor("price_anything")
	if ok || code != plan.CodeFree {
		t.Fatalf("PlanFor on an empty map = %q,%v", code, ok)
	}
}

// §S5: the mandatory attribution is the elevation-of-privilege control.
func TestValidateAssignmentIsMandatoryAndBounded(t *testing.T) {
	admin := uuid.New()
	long := make([]byte, MaxAssignmentReason+1)
	for i := range long {
		long[i] = 'x'
	}
	cases := []struct {
		name string
		in   Assignment
		want bool // true = valid
	}{
		{"zero", Assignment{}, false},
		{"no admin", Assignment{Reason: "because"}, false},
		{"no reason", Assignment{AdminID: admin}, false},
		{"blank reason", Assignment{AdminID: admin, Reason: "   \t\n "}, false},
		{"too long", Assignment{AdminID: admin, Reason: string(long)}, false},
		{"ok", Assignment{AdminID: admin, Reason: "support grant"}, true},
		{"ok trimmed", Assignment{AdminID: admin, Reason: "  support grant  "}, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := ValidateAssignment(c.in)
			if c.want && err != nil {
				t.Fatalf("ValidateAssignment(%+v) = %v, want nil", c.in, err)
			}
			if !c.want {
				if err == nil {
					t.Fatalf("ValidateAssignment(%+v) = nil, want a 400", c.in)
				}
				var apiErr *web.APIError
				if !errors.As(err, &apiErr) || apiErr.Status != http.StatusBadRequest {
					t.Fatalf("ValidateAssignment(%+v) = %v, want a 400 *web.APIError", c.in, err)
				}
			}
		})
	}
}

// A zero Assignment must be refused BEFORE any SQL. unitStore has a nil pool,
// so a validation that ran late would panic instead of returning.
func TestSetPlanValidatesBeforeAnySQL(t *testing.T) {
	p := manualForTest(t)
	if _, err := p.SetPlan(context.Background(), OrgRef{ID: uuid.New()},
		plan.CodePro, Assignment{}); err == nil {
		t.Fatal("SetPlan accepted a zero Assignment")
	}
	if _, err := p.Cancel(context.Background(), OrgRef{ID: uuid.New()},
		Assignment{}); err == nil {
		t.Fatal("Cancel accepted a zero Assignment")
	}
	// An unknown plan code is a 400, never a raw plan_code enum error.
	if _, err := p.SetPlan(context.Background(), OrgRef{ID: uuid.New()},
		plan.Code("enterprise"), Assignment{AdminID: uuid.New(), Reason: "x"}); err == nil {
		t.Fatal("SetPlan accepted a plan code that is not in plans.json")
	}
}

func TestValidProviderNameMatchesTheDocumentedPattern(t *testing.T) {
	for _, ok := range []string{"manual", "stripe", "a", "x_9", "paddle_v2"} {
		if !ValidProviderName(ok) {
			t.Fatalf("ValidProviderName(%q) = false", ok)
		}
	}
	for _, bad := range []string{"", "A", "9x", "x-y", "x y", "x/y", "{p}", "*"} {
		if ValidProviderName(bad) {
			t.Fatalf("ValidProviderName(%q) = true", bad)
		}
	}
}

// ---------------------------------------------------------------------------

type failReader struct {
	t    *testing.T
	read bool
}

func (r *failReader) Read([]byte) (int, error) {
	r.read = true
	r.t.Error("ParseWebhook read the request body")
	return 0, io.EOF
}

func containsAny(s string, subs ...string) bool {
	for _, sub := range subs {
		for i := 0; i+len(sub) <= len(s); i++ {
			if s[i:i+len(sub)] == sub {
				return true
			}
		}
	}
	return false
}
