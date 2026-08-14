package billing

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/escape/e-commerce-api/plan"
	"github.com/escape/e-commerce-api/web"
)

// ---------------------------------------------------------------------------
// The port
//
// Provider is the vocabulary-neutral seam ABOVE Client. Client stays the
// Stripe-shaped seam it has always been; nothing about it moves. A deployment
// selects exactly one Provider at startup, and its Caps decide which routes are
// registered at all.
// ---------------------------------------------------------------------------

// OrgRef is a tenant, named in our vocabulary. It is a struct rather than a
// bare uuid.UUID so an adapter that needs an email or a display name later does
// not force a signature change on every caller.
type OrgRef struct {
	ID    uuid.UUID
	Email string // billing contact; empty is legal and every adapter must cope
}

// Provider is the billing port.
type Provider interface {
	Name() string
	Capabilities() Caps

	// StartCheckout and PortalURL return ErrUnsupported where Caps says so.
	// Callers must handle that; they must not assume a hosted flow exists.
	StartCheckout(ctx context.Context, org OrgRef, code plan.Code) (redirectURL string, err error)
	PortalURL(ctx context.Context, org OrgRef) (string, error)

	// SetPlan and Cancel are supported by EVERY adapter. They are the whole
	// billing surface while the platform is free.
	SetPlan(ctx context.Context, org OrgRef, code plan.Code, by Assignment) (SetPlanResult, error)
	Cancel(ctx context.Context, org OrgRef, by Assignment) (SetPlanResult, error)

	// ParseWebhook normalizes a provider webhook into our own event, or
	// returns ErrUnsupported. An adapter without Caps.Webhooks must NOT read
	// r.Body: reading an attacker-controlled body in a method that is going to
	// refuse anyway is unbounded work for an unauthenticated caller.
	ParseWebhook(r *http.Request) (Event, error)
}

// Caps is what a deployment's adapter can actually do. It is the only input to
// route registration and to `purchasable`.
type Caps struct {
	HostedCheckout bool
	HostedPortal   bool
	Webhooks       bool
	Proration      bool
	Trials         bool
}

// Purchasable is true when the configured adapter can actually sell something.
// It is derived from Caps, NOT from `provider == "manual"`, so the day a
// payment adapter is added the frontend follows with no redeploy. It is a
// property of the DEPLOYMENT, not of a subscriptions row.
func Purchasable(c Caps) bool { return c.HostedCheckout }

// Event is deliberately not a provider's event shape.
type Event struct {
	Type           EventType
	OrgID          uuid.UUID
	Plan           plan.Code
	Status         SubscriptionStatus
	PeriodEnd      *time.Time
	IdempotencyKey string // dedupe key, provider-supplied
}

// EventType is our own normalized event vocabulary.
type EventType string

const (
	EventSubscriptionActivated EventType = "subscription_activated"
	EventSubscriptionUpdated   EventType = "subscription_updated"
	EventSubscriptionCanceled  EventType = "subscription_canceled"
	EventPaymentFailed         EventType = "payment_failed"
)

// SubscriptionStatus is our own three-value enum, matching the Postgres
// subscription_status type exactly. It is NOT billing.Status (stripe.go), which
// is Stripe's eight-value set and stays where it is.
type SubscriptionStatus string

const (
	StatusSubActive   SubscriptionStatus = "active"
	StatusSubPastDue  SubscriptionStatus = "past_due"
	StatusSubCanceled SubscriptionStatus = "canceled"
)

// ErrUnsupported is returned for any capability the adapter does not declare.
// It is a sentinel; always test with errors.Is, never by string.
//
// It must never render the provider name to a client and must map to 404
// NOT_FOUND, never 500/501/503 — "the route is not mounted" and "the adapter
// says no" have to be indistinguishable to an unauthenticated prober.
var ErrUnsupported = errors.New("billing: operation not supported by this provider")

// ErrOrgNotFound is returned by SetPlan/Cancel when the organization does not
// exist. It exists so the admin handler can render 404 without inspecting SQL.
var ErrOrgNotFound = errors.New("billing: organization not found")

// ---------------------------------------------------------------------------
// Attribution
// ---------------------------------------------------------------------------

// Assignment is the attribution every plan mutation carries. Both fields are
// MANDATORY and validated inside SetPlan/Cancel before any SQL runs.
//
// The awkward argument IS the fence: a tenant-side handler has no
// platform_admins.id to supply, so a plan change cannot be added to a tenant
// route by accident — the call does not compile into anything that works.
type Assignment struct {
	AdminID uuid.UUID // platform_admins.id — never a tenant users.id
	Reason  string    // free text, 1..500 chars after TrimSpace
}

// MaxAssignmentReason bounds the stored reason.
const MaxAssignmentReason = 500

// ValidateAssignment is the structural privilege control of §S5, exported so
// every adapter — including one written outside this package — applies exactly
// the same rule. It returns a ready 400 *web.APIError.
func ValidateAssignment(by Assignment) error {
	if by.AdminID == uuid.Nil {
		return web.Validation("A platform admin is required.",
			web.FieldIssue{Field: "assigned_by_admin_id", Issue: "required"})
	}
	reason := strings.TrimSpace(by.Reason)
	if reason == "" {
		return web.Validation("A reason is required.",
			web.FieldIssue{Field: "reason", Issue: "required"})
	}
	if len(reason) > MaxAssignmentReason {
		return web.Validation("A reason is required.",
			web.FieldIssue{Field: "reason", Issue: "too_long"})
	}
	return nil
}

// errUnsupportedPlan is the 400 for a plan code that is not in plans.json. The
// caller validates against plan.All() first (§C1 precondition 2); this is the
// backstop so a bad code can never reach the plan_code enum as a raw SQL error.
func errUnsupportedPlan(code plan.Code) error {
	return web.Validation("That plan does not exist.",
		web.FieldIssue{Field: "plan", Issue: "unsupported_value"})
}

// PlanState is the plan-bearing state of a subscriptions row at one instant.
// SetPlanResult carries one before and one after so platform_admin can populate
// platform_audit_logs.before / .after without a second read (AUD-T01).
type PlanState struct {
	Plan     plan.Code          `json:"plan"`
	Status   SubscriptionStatus `json:"status"`
	Provider string             `json:"provider"`
}

// SetPlanResult is the outcome of a plan mutation.
//
// Before and After are captured in the SAME transaction as the write, so they
// are a true before/after pair and not two racing reads.
type SetPlanResult struct {
	Before     PlanState
	After      PlanState
	AssignedAt time.Time
	// Warnings is never nil; it is an empty slice when clean.
	Warnings []Warning
}

// Changed reports whether the assignment actually moved the row.
func (r SetPlanResult) Changed() bool {
	return r.Before.Plan != r.After.Plan || r.Before.Status != r.After.Status
}

// WarningUsageExceedsLimit is the only warning code this release emits.
const WarningUsageExceedsLimit = "USAGE_EXCEEDS_LIMIT"

// Warning is a non-blocking observation. A downgrade below current usage
// SUCCEEDS and warns: nothing is deleted or hidden, and plan.CheckLimit blocks
// subsequent creates through the untouched 402 path.
type Warning struct {
	Code     string `json:"code"`
	Resource string `json:"resource"`
	Used     int    `json:"used"`
	Limit    int    `json:"limit"`
	Message  string `json:"message"`
}

// ---------------------------------------------------------------------------
// Construction
// ---------------------------------------------------------------------------

// Provider names this build can construct.
const (
	ProviderManual = "manual"
	ProviderStripe = "stripe"
)

// providerNamePattern is the elevation-of-privilege control of §S2.
//
// MountPublic builds a route path by string concatenation from Name(). A value
// like `*`, `{p}`, `../admin` or `x/{id}` would register a chi PATTERN — a
// wildcard or a URL parameter where the security argument requires one exact
// literal segment. Anything outside this pattern is a boot refusal, never a
// fallback.
var providerNamePattern = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)

// ValidProviderName reports whether name is safe to concatenate into a route.
func ValidProviderName(name string) bool { return providerNamePattern.MatchString(name) }

// ProviderConfig is everything NewProvider needs from the environment.
type ProviderConfig struct {
	// Name is BILLING_PROVIDER. Empty means "manual".
	Name string
	// AppBaseURL is the ONLY source of return URLs. No client-supplied URL is
	// accepted anywhere in this feature, so there is no open redirect.
	AppBaseURL string
	// WebhookSecrets is a list so rotation is a deploy, not an outage.
	WebhookSecrets []string
	// Prices is the plan -> price id map. EmptyPriceMap() under manual.
	Prices *PriceMap
}

// NewProvider is the single construction point. Called once, at startup.
//
// An unknown name is an ERROR, never a silent fallback to manual: a typo
// (`stipe`) must not quietly disable billing.
func NewProvider(cfg ProviderConfig, store *Store, client Client) (Provider, error) {
	name := strings.TrimSpace(cfg.Name)
	if name == "" {
		name = ProviderManual
	}
	if !ValidProviderName(name) {
		return nil, fmt.Errorf("billing: BILLING_PROVIDER must match %s", providerNamePattern.String())
	}
	if store == nil {
		return nil, errors.New("billing: NewProvider requires a store")
	}
	switch name {
	case ProviderManual:
		return &manualProvider{store: store}, nil
	case ProviderStripe:
		if client == nil {
			return nil, errors.New("billing: the stripe provider requires a Stripe client")
		}
		if cfg.Prices == nil {
			return nil, errors.New("billing: the stripe provider requires a price map")
		}
		return &stripeProvider{
			store:   store,
			client:  client,
			prices:  cfg.Prices,
			baseURL: cfg.AppBaseURL,
			secrets: cfg.WebhookSecrets,
		}, nil
	default:
		return nil, fmt.Errorf("billing: unknown BILLING_PROVIDER %q (known: %s, %s)",
			name, ProviderManual, ProviderStripe)
	}
}
