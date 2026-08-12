package billing

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	stripe "github.com/stripe/stripe-go/v82"
	"github.com/stripe/stripe-go/v82/webhook"
)

// SignatureTolerance bounds how old a signed payload may be. It is one half of
// the replay defence; the billing_events primary key is the other. Neither
// alone is sufficient: the tolerance permits a five-minute replay, and the key
// cannot help if the body is genuinely new to us.
const SignatureTolerance = 5 * time.Minute

// MaxWebhookBody caps the request body on the public webhook route. A signed
// Stripe event is a few kilobytes; 256 KiB is generous and bounds the work an
// unsigned flood can cost us to one HMAC comparison.
const MaxWebhookBody int64 = 256 << 10

// ErrBadSignature is returned when verification fails for any reason: missing
// header, wrong secret, malformed header, stale timestamp, unparseable body.
// The handler renders it as 400 with zero database statements executed.
var ErrBadSignature = errors.New("billing: invalid stripe signature")

// Webhook event types this feature consumes. Anything else is acknowledged with
// 200 and no work.
const (
	EventCheckoutCompleted  = "checkout.session.completed"
	EventSubscriptionUpdate = "customer.subscription.updated"
	EventSubscriptionDelete = "customer.subscription.deleted"
	EventInvoiceFailed      = "invoice.payment_failed"
)

// intentKind is what an event tells us to do. It is deliberately tiny: the
// event body is a TRIGGER, not a payload, so the only decisions taken here are
// "which object do we re-fetch" and "which write path".
type intentKind int

const (
	intentIgnore intentKind = iota
	// intentSyncSubscription: re-fetch the subscription from Stripe and run
	// ApplySubscription. Covers plan change, renewal, recovery from past_due,
	// cancel_at_period_end toggles and payment failure.
	intentSyncSubscription
	// intentSyncCheckout: re-fetch the checkout session, store the customer id,
	// then re-fetch and apply its subscription.
	intentSyncCheckout
	// intentCancel: terminal and unambiguous. No re-fetch needed.
	intentCancel
)

// intent is a verified event reduced to what the write path needs.
type intent struct {
	Kind      intentKind
	EventID   string
	Type      string
	CreatedAt time.Time
	Digest    string

	// Tenant resolution inputs, in precedence order. The first that yields a
	// uuid wins; when more than one resolves they must AGREE (see store.go).
	MetadataOrg  string
	ClientRefOrg string
	CustomerID   string

	SubscriptionID    string
	CheckoutSessionID string
}

// VerifyAndParse is the first thing the handler does after reading the body.
// There is no branch that skips it — not for APP_ENV=development, not for a
// "test mode" flag. An unverified request never reaches a database call.
//
// secrets is a list so that rotating STRIPE_WEBHOOK_SECRET is a deploy rather
// than an outage: during the overlap both the old and the new endpoint secret
// verify.
func VerifyAndParse(body []byte, sigHeader string, secrets []string) (intent, error) {
	if len(secrets) == 0 {
		return intent{}, fmt.Errorf("%w: no webhook secret configured", ErrBadSignature)
	}
	var ev stripe.Event
	var lastErr error
	verified := false
	for _, secret := range secrets {
		if secret == "" {
			continue
		}
		// IgnoreAPIVersionMismatch is deliberate. We never trust the numbers in
		// the event body for state — §1: the event is a trigger and the object
		// is re-fetched — so a version-specific deserialization of the body is
		// irrelevant to correctness. What IS relevant is that an account-level
		// Stripe API version bump must not take the money path offline until we
		// ship an SDK upgrade.
		e, err := webhook.ConstructEventWithOptions(body, sigHeader, secret,
			webhook.ConstructEventOptions{
				Tolerance:                SignatureTolerance,
				IgnoreAPIVersionMismatch: true,
			})
		if err != nil {
			lastErr = err
			continue
		}
		ev, verified = e, true
		break
	}
	if !verified {
		return intent{}, fmt.Errorf("%w: %v", ErrBadSignature, lastErr)
	}
	return parseEvent(ev, body)
}

// eventObject is the union of the fields we read off any of the four event
// types. Everything else in the body is deliberately ignored.
type eventObject struct {
	ID                string            `json:"id"`
	Object            string            `json:"object"`
	Customer          json.RawMessage   `json:"customer"`
	Subscription      json.RawMessage   `json:"subscription"`
	ClientReferenceID string            `json:"client_reference_id"`
	Mode              string            `json:"mode"`
	PaymentStatus     string            `json:"payment_status"`
	Metadata          map[string]string `json:"metadata"`
}

func parseEvent(ev stripe.Event, body []byte) (intent, error) {
	digest := sha256.Sum256(body)
	in := intent{
		Kind:      intentIgnore,
		EventID:   ev.ID,
		Type:      string(ev.Type),
		CreatedAt: time.Unix(ev.Created, 0).UTC(),
		Digest:    hex.EncodeToString(digest[:]),
	}
	if in.EventID == "" {
		return in, fmt.Errorf("%w: event has no id", ErrBadSignature)
	}

	var obj eventObject
	if ev.Data != nil && len(ev.Data.Raw) > 0 {
		if err := json.Unmarshal(ev.Data.Raw, &obj); err != nil {
			return in, fmt.Errorf("%w: unparseable event object: %v", ErrBadSignature, err)
		}
	}

	in.MetadataOrg = obj.Metadata["organization_id"]
	in.CustomerID = idOf(obj.Customer)

	switch ev.Type {
	case EventCheckoutCompleted:
		in.ClientRefOrg = obj.ClientReferenceID
		in.CheckoutSessionID = obj.ID
		in.SubscriptionID = idOf(obj.Subscription)
		// Ignore anything that is not a settled subscription checkout. A
		// one-off payment or an abandoned session must not touch plan state.
		if obj.Mode == "subscription" &&
			(obj.PaymentStatus == "paid" || obj.PaymentStatus == "no_payment_required") {
			in.Kind = intentSyncCheckout
		}
	case EventSubscriptionUpdate:
		in.SubscriptionID = obj.ID
		in.Kind = intentSyncSubscription
	case EventSubscriptionDelete:
		in.SubscriptionID = obj.ID
		in.Kind = intentCancel
	case EventInvoiceFailed:
		// The invoice is NOT trusted to set past_due on its own: Stripe may
		// already have retried successfully by the time we process this, in
		// which case re-fetching the subscription correctly leaves the org
		// active. The invoice only tells us to go and look.
		in.SubscriptionID = idOf(obj.Subscription)
		if in.SubscriptionID != "" {
			in.Kind = intentSyncSubscription
		}
	}
	return in, nil
}

// idOf reads a Stripe reference that may be either a bare id string or an
// expanded object.
func idOf(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s
	}
	var o struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(raw, &o); err == nil {
		return o.ID
	}
	return ""
}
