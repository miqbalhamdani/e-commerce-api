package billing

import (
	"context"
	"io"
	"net/http"
	"strings"

	"github.com/google/uuid"

	"github.com/escape/e-commerce-api/plan"
)

// stripeProvider wraps the existing Client and Store behind Provider.
//
// It is RETAINED AND DORMANT under BILLING_PROVIDER=manual: nothing here is
// deleted, and BILL-T09 proves the whole Stripe surface comes back by
// configuration alone. Every Stripe primitive it uses — Client, PriceMap,
// VerifyAndParse, the recorded testdata fixtures — is untouched.
type stripeProvider struct {
	store   *Store
	client  Client
	prices  *PriceMap
	baseURL string
	secrets []string
}

func (p *stripeProvider) Name() string { return ProviderStripe }

// Capabilities describes what the Stripe integration in this repository
// actually implements — not what Stripe as a company can do. Trials is false
// because no code path configures a trial period; declaring it would make C12
// (a declared capability must not answer ErrUnsupported) a lie.
func (p *stripeProvider) Capabilities() Caps {
	return Caps{
		HostedCheckout: true,
		HostedPortal:   true,
		Webhooks:       true,
		Proration:      true,
		Trials:         false,
	}
}

// StartCheckout mints a hosted Checkout Session for org.
//
// The client sends a plan enum and nothing else: no price, no amount, no return
// URL. That is the price-tampering defence stated as a rule rather than a
// validation.
func (p *stripeProvider) StartCheckout(ctx context.Context, org OrgRef, code plan.Code) (string, error) {
	if code == plan.CodeFree {
		// Downgrading to Free means cancelling, which is a Portal action.
		return "", errUnsupportedPlan(code)
	}
	priceID, ok := p.prices.PriceFor(code)
	if !ok {
		return "", errUnsupportedPlan(code)
	}
	customerID, _, err := p.store.StripeKeysFor(ctx, org.ID)
	if err != nil {
		return "", err
	}
	return p.client.CreateCheckoutSession(ctx, CheckoutParams{
		OrgID:      org.ID.String(),
		Plan:       code,
		PriceID:    priceID,
		CustomerID: customerID,
		Email:      org.Email,
		SuccessURL: p.returnURL("checkout=success"),
		CancelURL:  p.returnURL("checkout=cancelled"),
	})
}

// PortalURL opens the plain "manage payment & invoices" portal.
func (p *stripeProvider) PortalURL(ctx context.Context, org OrgRef) (string, error) {
	customerID, _, err := p.store.StripeKeysFor(ctx, org.ID)
	if err != nil {
		return "", err
	}
	if customerID == "" {
		return "", ErrNoBillingAccount
	}
	return p.client.CreatePortalSession(ctx, PortalParams{
		CustomerID: customerID,
		ReturnURL:  p.returnURL(""),
	})
}

// SetPlan and Cancel take the SAME path as manual's: a platform admin's
// assignment is a statement about OUR projection, not about Stripe's state. It
// deliberately leaves stripe_customer_id, stripe_subscription_id and
// stripe_price_id untouched.
func (p *stripeProvider) SetPlan(ctx context.Context, org OrgRef, code plan.Code, by Assignment) (SetPlanResult, error) {
	return assignPlan(ctx, p.store, p.Name(), org, code, StatusSubActive, by)
}

func (p *stripeProvider) Cancel(ctx context.Context, org OrgRef, by Assignment) (SetPlanResult, error) {
	return assignPlan(ctx, p.store, p.Name(), org, plan.CodeFree, StatusSubCanceled, by)
}

// ParseWebhook verifies the Stripe signature and normalizes the event.
//
// Verification is unconditional and first. There is no manual-mode branch and
// no APP_ENV skip — the same rule that governs Handler.StripeWebhook, which is
// the shipped request path and stays exactly as it is.
func (p *stripeProvider) ParseWebhook(r *http.Request) (Event, error) {
	if r == nil || r.Body == nil {
		return Event{}, ErrBadSignature
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, MaxWebhookBody))
	if err != nil {
		return Event{}, ErrBadSignature
	}
	in, err := VerifyAndParse(body, r.Header.Get("Stripe-Signature"), p.secrets)
	if err != nil {
		return Event{}, err
	}
	out := Event{IdempotencyKey: in.EventID}
	if id, err := uuid.Parse(firstNonEmpty(in.MetadataOrg, in.ClientRefOrg)); err == nil {
		out.OrgID = id
	}
	switch {
	case in.Kind == intentCancel:
		out.Type = EventSubscriptionCanceled
		out.Plan = plan.CodeFree
		out.Status = StatusSubCanceled
	case in.Type == EventInvoiceFailed:
		out.Type = EventPaymentFailed
		out.Status = StatusSubPastDue
	case in.Kind == intentSyncCheckout:
		out.Type = EventSubscriptionActivated
		out.Status = StatusSubActive
	default:
		out.Type = EventSubscriptionUpdated
		out.Status = StatusSubActive
	}
	return out, nil
}

func (p *stripeProvider) returnURL(query string) string {
	base := strings.TrimSuffix(p.baseURL, "/") + "/settings/billing"
	if query == "" {
		return base
	}
	return base + "?" + query
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

var _ Provider = (*stripeProvider)(nil)
