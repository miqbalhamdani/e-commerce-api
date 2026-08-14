// Package billing owns plan STATE: the Stripe subscription lifecycle projected
// onto the subscriptions row, the webhook that keeps the projection honest, and
// the grace-period clock.
//
// It does NOT own plan enforcement (plan.CheckLimit), plan limits
// (plan/plans.json), the read-only guard (web.ReadOnlyGuard) or the 402 modal.
// All four already exist and are consumed here, not reimplemented.
//
// The one decision everything else follows from: Stripe is the source of truth
// for the subscription lifecycle; the subscriptions row is a projection of it,
// and is the source of truth for what the application enforces right now.
package billing

import (
	"context"
	"errors"
	"fmt"
	"time"

	stripe "github.com/stripe/stripe-go/v82"
	billingportalsession "github.com/stripe/stripe-go/v82/billingportal/session"
	checkoutsession "github.com/stripe/stripe-go/v82/checkout/session"
	stripeclient "github.com/stripe/stripe-go/v82/client"
	stripesub "github.com/stripe/stripe-go/v82/subscription"

	"github.com/escape/e-commerce-api/plan"
)

// ---------------------------------------------------------------------------
// Narrow domain types
//
// These are billing's own structs, not *stripe.Subscription. Keeping stripe-go
// types out of store.go and out of the test fixtures means a library upgrade
// touches this file and nothing else.
// ---------------------------------------------------------------------------

// Status is the subset of Stripe subscription statuses this feature reasons
// about. Every value Stripe can send is represented; the transition table in
// ApplySubscription is total over them.
type Status string

const (
	StatusActive            Status = "active"
	StatusTrialing          Status = "trialing"
	StatusPastDue           Status = "past_due"
	StatusUnpaid            Status = "unpaid"
	StatusPaused            Status = "paused"
	StatusIncomplete        Status = "incomplete"
	StatusIncompleteExpired Status = "incomplete_expired"
	StatusCanceled          Status = "canceled"
)

// Subscription is the authoritative Stripe state, reduced to the fields that
// drive our projection.
type Subscription struct {
	ID                string
	CustomerID        string
	PriceID           string
	Status            Status
	CurrentPeriodEnd  *time.Time
	CancelAtPeriodEnd bool
	Metadata          map[string]string
}

// CheckoutSession is a completed Stripe Checkout Session, reduced likewise.
type CheckoutSession struct {
	ID                string
	Mode              string // "subscription" | "payment" | "setup"
	PaymentStatus     string // "paid" | "unpaid" | "no_payment_required"
	CustomerID        string
	SubscriptionID    string
	ClientReferenceID string
	Metadata          map[string]string
}

// CheckoutParams is everything the caller may influence about a Checkout
// Session. Note what is absent: no price, no amount, no return URL. The client
// sends a plan enum and nothing else, so there is nothing to tamper with.
type CheckoutParams struct {
	OrgID      string
	Plan       plan.Code
	PriceID    string
	CustomerID string // empty when the org has never paid
	Email      string // used only when CustomerID is empty
	SuccessURL string
	CancelURL  string
}

// PortalParams drives both portal flavours. When UpdatePriceID and
// SubscriptionID are set the session is a deep-linked
// subscription_update_confirm flow for exactly that price; otherwise it is the
// plain "manage payment & invoices" portal.
type PortalParams struct {
	CustomerID     string
	ReturnURL      string
	SubscriptionID string
	UpdatePriceID  string
}

// Client is the only seam between billing and Stripe. Four methods, defined and
// consumed inside this package, never exported as a shared abstraction. The
// second implementation is not hypothetical: the webhook re-fetches the object
// from Stripe (see events.go), so every integration test must stub
// GetSubscription.
type Client interface {
	CreateCheckoutSession(ctx context.Context, p CheckoutParams) (string, error)
	CreatePortalSession(ctx context.Context, p PortalParams) (string, error)
	GetSubscription(ctx context.Context, id string) (Subscription, error)
	GetCheckoutSession(ctx context.Context, id string) (CheckoutSession, error)
	ListSubscriptions(ctx context.Context, limit int) ([]Subscription, error)
}

// ErrStripeUnavailable is what a store returns when Stripe cannot be reached.
// The handler renders it as 503 UNAVAILABLE.
var ErrStripeUnavailable = errors.New("billing: stripe unavailable")

// ---------------------------------------------------------------------------
// Price map
// ---------------------------------------------------------------------------

// PriceMap maps our plan enum to Stripe price ids and back. plans.json must not
// contain price ids: it is byte-mirrored into the public web app and rendered by
// the landing page, while price ids are environment-specific (test vs live)
// account metadata. Putting them there would make the mirror
// environment-dependent and break TestWebMirrorIsIdentical.
type PriceMap struct {
	toPrice map[plan.Code]string
	toPlan  map[string]plan.Code
}

// NewPriceMap validates at construction: every non-free plan in plan.All() must
// have a price id or this fails. A missing price id discovered at 2am during a
// checkout is a worse failure than a failed deploy.
func NewPriceMap(prices map[plan.Code]string) (*PriceMap, error) {
	m := &PriceMap{
		toPrice: make(map[plan.Code]string, len(prices)),
		toPlan:  make(map[string]plan.Code, len(prices)),
	}
	for code, id := range prices {
		if id == "" {
			continue
		}
		m.toPrice[code] = id
		m.toPlan[id] = code
	}
	var missing []plan.Code
	for _, p := range plan.All() {
		if p.ID == plan.CodeFree {
			continue
		}
		if _, ok := m.toPrice[p.ID]; !ok {
			missing = append(missing, p.ID)
		}
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("billing: no Stripe price id configured for plan(s) %v", missing)
	}
	return m, nil
}

// EmptyPriceMap returns a valid, empty PriceMap.
//
// It exists because NewPriceMap fails CLOSED by design — it errors when any
// non-free plan lacks a price id — and calling it in a deployment that sells
// nothing would make a free platform refuse to boot. Store.project dereferences
// s.prices, so a literal nil *PriceMap must never be passed to NewStore: with
// this constructor an unknown price id is a lookup MISS, and PlanFor correctly
// returns (free, false).
func EmptyPriceMap() *PriceMap {
	return &PriceMap{toPrice: map[plan.Code]string{}, toPlan: map[string]plan.Code{}}
}

// PriceFor returns the Stripe price id for a plan code.
func (m *PriceMap) PriceFor(code plan.Code) (string, bool) {
	id, ok := m.toPrice[code]
	return id, ok
}

// PlanFor is the reverse map: it turns a Stripe subscription back into our enum.
// An unknown price id resolves to Free with ok=false, which the caller logs as
// drift rather than silently trusting.
func (m *PriceMap) PlanFor(priceID string) (plan.Code, bool) {
	code, ok := m.toPlan[priceID]
	if !ok {
		return plan.CodeFree, false
	}
	return code, true
}

// ---------------------------------------------------------------------------
// Live implementation — the ONLY code in the module that talks to Stripe
// ---------------------------------------------------------------------------

type liveClient struct {
	api *stripeclient.API
}

// NewClient builds the live Stripe client. The key must be a test-mode key in
// every non-production environment; no live key exists anywhere else.
func NewClient(secretKey string) (Client, error) {
	if secretKey == "" {
		return nil, errors.New("billing: STRIPE_SECRET_KEY is required")
	}
	return &liveClient{api: stripeclient.New(secretKey, nil)}, nil
}

func (c *liveClient) CreateCheckoutSession(ctx context.Context, p CheckoutParams) (string, error) {
	params := &stripe.CheckoutSessionParams{
		Mode: stripe.String(string(stripe.CheckoutSessionModeSubscription)),
		LineItems: []*stripe.CheckoutSessionLineItemParams{
			{Price: stripe.String(p.PriceID), Quantity: stripe.Int64(1)},
		},
		// The tenant bootstrap: this is the only signal that can arrive before
		// stripe_customer_id has ever been stored.
		ClientReferenceID:   stripe.String(p.OrgID),
		SuccessURL:          stripe.String(p.SuccessURL),
		CancelURL:           stripe.String(p.CancelURL),
		AllowPromotionCodes: stripe.Bool(false),
		SubscriptionData: &stripe.CheckoutSessionSubscriptionDataParams{
			// Rides along onto the Subscription object, so every later
			// customer.subscription.* event carries its own tenant.
			Metadata: map[string]string{"organization_id": p.OrgID, "plan": string(p.Plan)},
		},
	}
	params.Metadata = map[string]string{"organization_id": p.OrgID, "plan": string(p.Plan)}
	if p.CustomerID != "" {
		params.Customer = stripe.String(p.CustomerID)
	} else if p.Email != "" {
		params.CustomerEmail = stripe.String(p.Email)
	}
	params.Context = ctx

	s, err := c.api.CheckoutSessions.New(params)
	if err != nil {
		return "", fmt.Errorf("%w: create checkout session: %v", ErrStripeUnavailable, err)
	}
	return s.URL, nil
}

func (c *liveClient) CreatePortalSession(ctx context.Context, p PortalParams) (string, error) {
	params := &stripe.BillingPortalSessionParams{
		Customer:  stripe.String(p.CustomerID),
		ReturnURL: stripe.String(p.ReturnURL),
	}
	if p.UpdatePriceID != "" && p.SubscriptionID != "" {
		params.FlowData = &stripe.BillingPortalSessionFlowDataParams{
			Type: stripe.String("subscription_update_confirm"),
			SubscriptionUpdateConfirm: &stripe.BillingPortalSessionFlowDataSubscriptionUpdateConfirmParams{
				Subscription: stripe.String(p.SubscriptionID),
				Items: []*stripe.BillingPortalSessionFlowDataSubscriptionUpdateConfirmItemParams{
					{Price: stripe.String(p.UpdatePriceID), Quantity: stripe.Int64(1)},
				},
			},
		}
	}
	params.Context = ctx

	s, err := c.api.BillingPortalSessions.New(params)
	if err != nil {
		return "", fmt.Errorf("%w: create portal session: %v", ErrStripeUnavailable, err)
	}
	return s.URL, nil
}

func (c *liveClient) GetSubscription(ctx context.Context, id string) (Subscription, error) {
	params := &stripe.SubscriptionParams{}
	params.Context = ctx
	s, err := c.api.Subscriptions.Get(id, params)
	if err != nil {
		return Subscription{}, fmt.Errorf("%w: get subscription %s: %v", ErrStripeUnavailable, id, err)
	}
	return fromStripeSubscription(s), nil
}

func (c *liveClient) GetCheckoutSession(ctx context.Context, id string) (CheckoutSession, error) {
	params := &stripe.CheckoutSessionParams{}
	params.Context = ctx
	s, err := c.api.CheckoutSessions.Get(id, params)
	if err != nil {
		return CheckoutSession{}, fmt.Errorf("%w: get checkout session %s: %v", ErrStripeUnavailable, id, err)
	}
	return fromStripeCheckoutSession(s), nil
}

func (c *liveClient) ListSubscriptions(ctx context.Context, limit int) ([]Subscription, error) {
	if limit <= 0 || limit > 100 {
		limit = 100
	}
	params := &stripe.SubscriptionListParams{Status: stripe.String("all")}
	params.Limit = stripe.Int64(int64(limit))
	params.Context = ctx

	it := stripesub.List(params)
	out := make([]Subscription, 0, limit)
	for it.Next() {
		out = append(out, fromStripeSubscription(it.Subscription()))
		if len(out) >= limit {
			break
		}
	}
	if err := it.Err(); err != nil {
		return nil, fmt.Errorf("%w: list subscriptions: %v", ErrStripeUnavailable, err)
	}
	return out, nil
}

// unused reference keeps the direct package imports honest if the client struct
// is ever swapped for the package-level API.
var _ = checkoutsession.Get
var _ = billingportalsession.New

func fromStripeSubscription(s *stripe.Subscription) Subscription {
	out := Subscription{
		ID:                s.ID,
		Status:            Status(s.Status),
		CancelAtPeriodEnd: s.CancelAtPeriodEnd,
		Metadata:          s.Metadata,
	}
	if s.Customer != nil {
		out.CustomerID = s.Customer.ID
	}
	// In the Basil API version current_period_end lives on the subscription
	// ITEM, not the subscription. We bill a single item per subscription.
	if s.Items != nil && len(s.Items.Data) > 0 {
		item := s.Items.Data[0]
		if item.Price != nil {
			out.PriceID = item.Price.ID
		}
		if item.CurrentPeriodEnd > 0 {
			t := time.Unix(item.CurrentPeriodEnd, 0).UTC()
			out.CurrentPeriodEnd = &t
		}
	}
	return out
}

func fromStripeCheckoutSession(s *stripe.CheckoutSession) CheckoutSession {
	out := CheckoutSession{
		ID:                s.ID,
		Mode:              string(s.Mode),
		PaymentStatus:     string(s.PaymentStatus),
		ClientReferenceID: s.ClientReferenceID,
		Metadata:          s.Metadata,
	}
	if s.Customer != nil {
		out.CustomerID = s.Customer.ID
	}
	if s.Subscription != nil {
		out.SubscriptionID = s.Subscription.ID
	}
	return out
}
