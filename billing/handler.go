package billing

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/escape/e-commerce-api/plan"
	"github.com/escape/e-commerce-api/web"
)

// Config is everything the handler needs from the environment.
type Config struct {
	// AppBaseURL is the ONLY source of Stripe return URLs. No client-supplied
	// URL is accepted anywhere in this feature, so there is no open redirect.
	AppBaseURL string
	// WebhookSecrets is a list so that rotation is a deploy, not an outage.
	WebhookSecrets []string
	// OrgRateLimit is the per-organization ceiling on session creation. Each
	// call hits Stripe's API and mints a URL, so this is a cost and abuse
	// control on top of the 100/min/user limiter.
	OrgRateLimit int
}

// Handler holds the three authenticated routes and the one public one. It never
// writes SQL.
type Handler struct {
	store  *Store
	client Client
	prices *PriceMap
	// provider is the configured adapter. Its Caps decide which routes are
	// registered at all, and Purchasable(Caps) is what GET /billing reports.
	provider Provider
	cfg      Config
	limiter  *web.Limiter
}

// NewHandler builds the handler.
//
// client may be nil (there is no Stripe client under BILLING_PROVIDER=manual);
// every use of it lives inside Checkout, Portal and fetch, none of which are
// mounted when the provider declares no hosted flow and no webhooks. Nothing
// here dereferences it.
func NewHandler(store *Store, client Client, prices *PriceMap, provider Provider,
	cfg Config, limiter *web.Limiter) *Handler {
	if cfg.OrgRateLimit <= 0 {
		cfg.OrgRateLimit = 10
	}
	if prices == nil {
		prices = EmptyPriceMap()
	}
	return &Handler{store: store, client: client, prices: prices, provider: provider,
		cfg: cfg, limiter: limiter}
}

// Capabilities exposes the configured adapter's capabilities, so server.New can
// pin auth's session-level `purchasable` from the SAME value GET /billing
// reports. Pinning it in one place is what stops the session and the billing
// screen disagreeing.
func (h *Handler) Capabilities() Caps {
	if h.provider == nil {
		return Caps{}
	}
	return h.provider.Capabilities()
}

// MountPublic registers the webhook route.
//
// It is registered as a SEPARATE ROUTE, outside the authenticated group — not
// as an exemption inside any middleware. Why that distinction is the whole
// security argument:
//
//  1. There is no bypass predicate. Nowhere does any middleware contain
//     `if strings.HasPrefix(path, "/billing/webhooks")`. That pattern is the
//     classic auth-bypass bug class: it is defeated by //billing/webhooks/stripe,
//     /billing/webhooks/../webhooks/stripe, %2f encoding, a trailing ';', or a
//     case difference, because the router and the string check normalise
//     differently. Here chi's route table is the only thing deciding, and the
//     router's own normalisation selects the handler — the same normalisation
//     for everyone.
//
//  2. The exempt route is ONE exact path with ONE exact method. GET on it 404s.
//     There is no wildcard and no /billing/webhooks/*.
//
//  3. Verification is unconditional and first. There is no branch that skips it.
//
//  4. Tenant comes only from the signed payload, applied through
//     db.WithTenantTxAs, so RLS is enforced on the webhook's writes identically
//     to a normal request.
//
//  5. CSRF is irrelevant and its absence is not a hole: CSRF protects
//     cookie-authenticated requests, and this route ignores cookies entirely. A
//     forged browser request gains nothing because it fails verification.
//
//  6. No rate limiter, deliberately. web.RateLimitIP FAILS CLOSED, so a Redis
//     blip would drop legitimate payment events — and a dropped
//     invoice.payment_failed means an org silently keeps paid limits it is not
//     paying for. The cost of not limiting is bounded: an unsigned flood costs
//     one HMAC comparison and zero database work, and the body is capped at
//     256 KiB with a 10s handler timeout. Volumetric protection belongs at the
//     edge, not in a fail-closed limiter in front of the money path.
//
//  7. It is CAPABILITY-GATED (wave 3b). An adapter that declares no webhooks
//     gets no route at all: no handler, no body read, no HMAC comparison, no
//     database statement. Spoofing, tampering and DoS against this path all
//     resolve to a 404 produced by the router before any billing code runs —
//     a strict reduction in surface, not a weakening.
//
//     The path is a LITERAL built from a validated name (^[a-z][a-z0-9_]{0,31}$,
//     enforced in NewProvider and again in config.Load), never a chi URL
//     parameter. Do not write "/billing/webhooks/{provider}" and dispatch on
//     chi.URLParam: that turns one exact path into a wildcard that accepts
//     every provider name, including ones with no configured secret, and
//     reintroduces exactly the normalisation-mismatch class point 1 above
//     eliminates. API Spec §8 writes {provider} as documentation notation for
//     "one path per adapter", not as a routing wildcard.
//
//     The gate is a REGISTRATION-time decision, not a request-time string
//     comparison, so it cannot be defeated by `//`, `%2f`, `..`, a trailing `;`
//     or a case difference — it never inspects a path at all.
func (h *Handler) MountPublic(r chi.Router) {
	if !h.Capabilities().Webhooks {
		return
	}
	// Under `stripe` this is "/billing/webhooks/stripe" — byte-identical to the
	// route this feature has always registered.
	r.Post("/billing/webhooks/"+h.provider.Name(), h.StripeWebhook)
}

// Mount registers the authenticated routes, gated on the adapter's Caps.
//
// GET /billing is UNCONDITIONAL. It is the endpoint that tells the client this
// deployment does not sell, so it can never be the thing that is missing.
// Checkout and Portal exist only where the adapter declares a hosted flow;
// otherwise they are absent from chi's route table and answer the standard 404,
// whose message must stay generic — it must not say "billing is disabled" and
// must never name the provider.
//
// web.ReadOnlyGuard is deliberately NOT mounted: a past-due organization must be
// able to pay its way out. RBAC is admin-only — a flat allowlist with no
// hierarchy, per the contract's RBAC matrix.
func (h *Handler) Mount(r chi.Router) {
	caps := h.Capabilities()
	r.With(web.RequireRole(web.RoleAdmin)).Get("/billing", h.Get)
	if caps.HostedCheckout {
		r.With(web.RequireRole(web.RoleAdmin)).Post("/billing/checkout", h.Checkout)
	}
	if caps.HostedPortal {
		r.With(web.RequireRole(web.RoleAdmin)).Post("/billing/portal", h.Portal)
	}
}

// Get renders GET /billing.
//
// `usage` is uncached and computed in the read's own transaction; `purchasable`
// is stamped on here from the adapter's Caps and must never be cached
// separately from the body it arrives in — hence no-store. The only cached plan
// artefact remains GET /v1/plans, which is the price catalogue and carries no
// `purchasable`.
func (h *Handler) Get(w http.ResponseWriter, r *http.Request) {
	out, err := h.store.Snapshot(r.Context())
	if err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	out.Purchasable = Purchasable(h.Capabilities())
	w.Header().Set("Cache-Control", "no-store")
	web.JSON(w, http.StatusOK, out)
}

// Checkout starts or changes a paid subscription.
//
// Two internal branches, one response shape. Creating a second Checkout Session
// for an org that already has a live subscription would create a SECOND
// subscription and double-bill, so the branch is not a convenience.
func (h *Handler) Checkout(w http.ResponseWriter, r *http.Request) {
	ident := web.MustIdent(r.Context())

	var in CheckoutInput
	if err := web.Decode(r, &in); err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	target := plan.Code(strings.TrimSpace(in.Plan))
	if target != plan.CodeStarter && target != plan.CodePro {
		// free is rejected: downgrading to Free means cancelling, which is a
		// Portal action.
		web.ErrorFrom(w, r, web.Validation("That plan cannot be purchased.",
			web.FieldIssue{Field: "plan", Issue: "unsupported_value"}))
		return
	}
	priceID, ok := h.prices.PriceFor(target)
	if !ok {
		web.ErrorFrom(w, r, web.Validation("That plan cannot be purchased.",
			web.FieldIssue{Field: "plan", Issue: "unsupported_value"}))
		return
	}
	if !h.allowOrg(r, ident.OrgID, w) {
		return
	}

	// The guard runs BEFORE any Stripe call, so a blocked downgrade costs us
	// nothing and BIL-T02 can assert on the stub that no call was made.
	pc, err := h.store.PrecheckPlanChange(r.Context(), target)
	if err != nil {
		web.ErrorFrom(w, r, err)
		return
	}

	if pc.SubscriptionID != "" && pc.CustomerID != "" {
		// Already paying: a deep-linked portal flow for exactly the target
		// price, which has now passed the downgrade guard.
		url, err := h.client.CreatePortalSession(r.Context(), PortalParams{
			CustomerID:     pc.CustomerID,
			ReturnURL:      h.returnURL("checkout=success"),
			SubscriptionID: pc.SubscriptionID,
			UpdatePriceID:  priceID,
		})
		if err != nil {
			h.stripeError(w, r, err)
			return
		}
		web.JSON(w, http.StatusCreated, CheckoutResponse{CheckoutURL: url, Mode: ModePortalUpdate})
		return
	}

	url, err := h.client.CreateCheckoutSession(r.Context(), CheckoutParams{
		OrgID:      ident.OrgID.String(),
		Plan:       target,
		PriceID:    priceID,
		CustomerID: pc.CustomerID,
		Email:      ident.Email,
		SuccessURL: h.returnURL("checkout=success"),
		CancelURL:  h.returnURL("checkout=cancelled"),
	})
	if err != nil {
		h.stripeError(w, r, err)
		return
	}
	web.JSON(w, http.StatusCreated, CheckoutResponse{CheckoutURL: url, Mode: ModeCheckout})
}

// Portal opens the plain "manage payment & invoices" portal.
//
// The Stripe Billing Portal configuration used here MUST have
// subscription_update DISABLED — that is a security control, not a setting. If
// it is left enabled a user reaches the portal via "Manage payment & invoices"
// and downgrades there, walking straight past the guard in Checkout. It belongs
// in the environment setup checklist, not a runbook nobody reads.
func (h *Handler) Portal(w http.ResponseWriter, r *http.Request) {
	ident := web.MustIdent(r.Context())
	if !h.allowOrg(r, ident.OrgID, w) {
		return
	}

	customerID, err := h.store.PortalContext(r.Context())
	if err != nil {
		web.ErrorFrom(w, r, err)
		return
	}
	url, err := h.client.CreatePortalSession(r.Context(), PortalParams{
		CustomerID: customerID,
		ReturnURL:  h.returnURL(""),
	})
	if err != nil {
		h.stripeError(w, r, err)
		return
	}
	web.JSON(w, http.StatusCreated, PortalResponse{PortalURL: url})
}

// ---------------------------------------------------------------------------
// The webhook
// ---------------------------------------------------------------------------

// StripeWebhook is the public, unauthenticated, signature-verified route.
func (h *Handler) StripeWebhook(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	r = r.WithContext(ctx)

	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, MaxWebhookBody))
	if err != nil {
		h.rejectSignature(w, r, err)
		return
	}

	// Unconditional, first, no env-based skip. An unverified request never
	// reaches a database call.
	in, err := VerifyAndParse(body, r.Header.Get("Stripe-Signature"), h.cfg.WebhookSecrets)
	if err != nil {
		h.rejectSignature(w, r, err)
		return
	}

	if in.Kind == intentIgnore {
		logOutcome(ctx, in, uuid.Nil, OutcomeUnhandled)
		web.JSON(w, http.StatusOK, WebhookAck{Received: true})
		return
	}

	orgID, err := h.store.ResolveOrg(ctx, in)
	switch {
	case errors.Is(err, ErrTenantMismatch):
		// Either a Stripe-side data error or an attempt to bind another org's
		// customer. Not applied; retrying will not fix a mismatch, so 200.
		logOutcome(ctx, in, uuid.Nil, OutcomeMismatch, "error", err.Error())
		web.JSON(w, http.StatusOK, WebhookAck{Received: true})
		return
	case errors.Is(err, ErrTenantUnresolved):
		// A 4xx here makes Stripe retry for three days and then alert, and a
		// customer we cannot map will never become mappable. Logged and
		// metered instead.
		logOutcome(ctx, in, uuid.Nil, OutcomeUnresolved)
		web.JSON(w, http.StatusOK, WebhookAck{Received: true})
		return
	case err != nil:
		logOutcome(ctx, in, uuid.Nil, OutcomeRejected, "error", err.Error())
		web.ErrorFrom(w, r, err)
		return
	}

	// The re-fetch happens BEFORE the transaction, never inside it: a network
	// call inside a transaction holds a pooled connection open for a Stripe
	// round-trip and can trip idle_in_transaction_session_timeout (30s on
	// app_rw). The cost is one wasted Stripe read on a duplicate event.
	// Correctness over one API call.
	var sub *Subscription
	if in.Kind != intentCancel {
		fetched, err := h.fetch(ctx, &in)
		if err != nil {
			logOutcome(ctx, in, orgID, OutcomeRejected, "error", err.Error())
			// 500: Stripe retries with backoff for three days, and the
			// reconciler catches it within the hour regardless.
			web.Error(w, r, http.StatusInternalServerError, err)
			return
		}
		if fetched == nil {
			logOutcome(ctx, in, orgID, OutcomeUnhandled)
			web.JSON(w, http.StatusOK, WebhookAck{Received: true})
			return
		}
		sub = fetched
	}

	outcome, err := h.store.Apply(ctx, orgID, in, sub)
	if err != nil {
		logOutcome(ctx, in, orgID, OutcomeRejected, "error", err.Error())
		web.Error(w, r, http.StatusInternalServerError, err)
		return
	}
	logOutcome(ctx, in, orgID, outcome)
	web.JSON(w, http.StatusOK, WebhookAck{Received: true})
}

// fetch re-fetches the authoritative object. A nil result with a nil error
// means "nothing to apply" (e.g. a completed session that carries no
// subscription).
func (h *Handler) fetch(ctx context.Context, in *intent) (*Subscription, error) {
	subID := in.SubscriptionID
	if in.Kind == intentSyncCheckout {
		sess, err := h.client.GetCheckoutSession(ctx, in.CheckoutSessionID)
		if err != nil {
			return nil, err
		}
		if sess.CustomerID != "" {
			in.CustomerID = sess.CustomerID
		}
		if sess.SubscriptionID != "" {
			subID = sess.SubscriptionID
		}
	}
	if subID == "" {
		return nil, nil
	}
	sub, err := h.client.GetSubscription(ctx, subID)
	if err != nil {
		return nil, err
	}
	// checkout.session.completed is the only event that can arrive before
	// stripe_customer_id has ever been stored, so carry the session's customer
	// onto the subscription when Stripe did not expand it.
	if sub.CustomerID == "" && in.CustomerID != "" {
		sub.CustomerID = in.CustomerID
	}
	return &sub, nil
}

// rejectSignature answers 400 with zero database statements executed.
func (h *Handler) rejectSignature(w http.ResponseWriter, r *http.Request, cause error) {
	slog.WarnContext(r.Context(), "billing_webhook_signature_invalid",
		"request_id", web.RequestIDOf(r.Context()), "error", cause.Error())
	web.ErrorFrom(w, r, web.Validation("Invalid webhook signature.",
		web.FieldIssue{Field: "signature", Issue: "invalid_signature"}))
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

func (h *Handler) returnURL(query string) string {
	base := strings.TrimSuffix(h.cfg.AppBaseURL, "/") + "/settings/billing"
	if query == "" {
		return base
	}
	return base + "?" + query
}

// allowOrg applies the 10/min/org ceiling and the double-click collapse. Both
// fail OPEN: Redis being down must not stop a past-due organization from paying.
func (h *Handler) allowOrg(r *http.Request, orgID uuid.UUID, w http.ResponseWriter) bool {
	if h.limiter == nil {
		return true
	}
	ok, retryAfter, err := h.limiter.Allow(r.Context(),
		"rl:billing:"+orgID.String(), h.cfg.OrgRateLimit, time.Minute)
	if err != nil {
		return true // fail open
	}
	if !ok {
		web.ErrorFrom(w, r, web.RateLimited(retryAfter))
		return false
	}
	return true
}

func (h *Handler) stripeError(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, ErrUnsupported) {
		// Defence in depth for the case where a future adapter declares a
		// capability it does not implement. The "route not mounted" answer and
		// the "adapter says no" answer must be INDISTINGUISHABLE: distinguishing
		// them tells a prober which adapter is configured. Never 500/501/503 —
		// this is not transient and must not invite a retry — and the provider
		// name never appears in the body.
		slog.WarnContext(r.Context(), "billing_provider_unsupported",
			"request_id", web.RequestIDOf(r.Context()),
			"provider", h.provider.Name(), "op", r.URL.Path)
		web.ErrorFrom(w, r, web.NotFound("Resource"))
		return
	}
	if errors.Is(err, ErrNoBillingAccount) {
		web.ErrorFrom(w, r, web.Conflict("There is no billing account to manage yet.",
			map[string]string{"issue": "no_stripe_customer"}))
		return
	}
	if errors.Is(err, ErrStripeUnavailable) {
		slog.ErrorContext(r.Context(), "billing_stripe_unavailable",
			"request_id", web.RequestIDOf(r.Context()), "error", err.Error())
		web.ErrorFrom(w, r, web.Unavailable())
		return
	}
	web.ErrorFrom(w, r, err)
}
