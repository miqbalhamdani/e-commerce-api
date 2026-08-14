package billing

import (
	"time"

	"github.com/escape/e-commerce-api/plan"
)

// UsageEntry is one metered resource. limit == nil means unlimited. It mirrors
// plan.UsageEntry on the wire; the alias exists so the contract file can name a
// billing type without the frontend needing to know about the plan package.
type UsageEntry struct {
	Used  int  `json:"used"`
	Limit *int `json:"limit"`
}

// Usage is the usage block of GET /billing. Keys are fixed, not a map, so the
// generated TypeScript is a struct rather than an index signature.
type Usage struct {
	Products   UsageEntry `json:"products"`
	Categories UsageEntry `json:"categories"`
	Users      UsageEntry `json:"users"`
}

// Summary is the 200 body of GET /billing.
//
// Never returned: stripe_customer_id, stripe_subscription_id, stripe_price_id.
// They are internal correlation keys; the browser has no use for them and they
// are useful to an attacker probing the Stripe account.
// Two fields are additive (wave 3b, billing-port):
//
//   - provider is PER-ROW: it names the adapter whose identifier columns are
//     authoritative for this subscription, and can legitimately read "stripe"
//     on an old row while the deployment runs "manual". Informational only —
//     never branch on it.
//   - purchasable is PER-DEPLOYMENT: it is Purchasable(provider.Capabilities()),
//     stamped on by Handler.Get, and it is the client's single switch. It is
//     never read from the database and never cached separately from the body it
//     arrives in.
type Summary struct {
	Plan              plan.Code  `json:"plan"`
	Status            string     `json:"status"`
	Provider          string     `json:"provider"`
	Purchasable       bool       `json:"purchasable"`
	CurrentPeriodEnd  *time.Time `json:"current_period_end"`
	CancelAtPeriodEnd bool       `json:"cancel_at_period_end"`
	PastDueSince      *time.Time `json:"past_due_since"`
	GraceEndsAt       *time.Time `json:"grace_ends_at"`
	HasStripeCustomer bool       `json:"has_stripe_customer"`
	Usage             Usage      `json:"usage"`
}

// CheckoutInput is the ENTIRE accepted body of POST /billing/checkout.
// web.Decode rejects unknown fields, so there is nothing else to send: no
// price, no amount, no customer id, no org id, no return URL. That is the
// price-tampering defence stated as a rule rather than a validation.
type CheckoutInput struct {
	Plan string `json:"plan" validate:"required"`
}

// CheckoutResponse is the 201 body. The field name stays checkout_url even when
// the URL is a Billing Portal deep link; mode disambiguates.
type CheckoutResponse struct {
	CheckoutURL string `json:"checkout_url"`
	Mode        string `json:"mode"` // "checkout" | "portal_update"
}

const (
	ModeCheckout     = "checkout"
	ModePortalUpdate = "portal_update"
)

// PortalResponse is the 201 body of POST /billing/portal.
type PortalResponse struct {
	PortalURL string `json:"portal_url"`
}

// BlockingResource is one row of the downgrade-blocked 409 details.
type BlockingResource struct {
	Resource string `json:"resource"`
	Used     int    `json:"used"`
	Limit    int    `json:"limit"`
}

// DowngradeBlocked is the 409 CONFLICT details object for BIL-T02.
//
// Deliberately 409, not 402: a 402 is routed by the frontend straight into the
// shared upgrade modal, which would tell a user trying to spend LESS to spend
// more. It is also semantically wrong — nothing was created and no quota was
// consumed.
type DowngradeBlocked struct {
	Issue      string             `json:"issue"` // always "usage_exceeds_target_plan"
	TargetPlan string             `json:"target_plan"`
	Blocking   []BlockingResource `json:"blocking"`
}

// WebhookAck is the 200 body of the webhook route, for every outcome that is
// not a signature failure or a server error.
type WebhookAck struct {
	Received bool `json:"received"`
}
