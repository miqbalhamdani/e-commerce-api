// Package conformance is the shared suite every billing.Provider must pass.
//
// It is an importable package rather than a _test-only one so an adapter
// written in another module can run it (open question Q8). Nothing under cmd/
// imports it, and every entry point takes a *testing.T, so it cannot be invoked
// from production code by accident.
package conformance

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"testing"

	"github.com/escape/e-commerce-api/billing"
	"github.com/escape/e-commerce-api/plan"
)

// Target is one adapter under test, plus the tenant fixture it may mutate.
//
// The TDD sketch's `func(t, Caps) Provider` cannot express which organization
// the SetPlan assertions operate on, so the factory returns this instead. That
// is the only shape change; every assertion below is as designed.
type Target struct {
	// Provider is the adapter under test. Its Capabilities() must equal the
	// Caps the factory was asked for.
	Provider billing.Provider

	// Org is an organization the adapter may mutate freely. It must exist.
	Org billing.OrgRef

	// OverLimit, when non-empty, names a plan whose limits Org's CURRENT usage
	// already exceeds. C9 is skipped when it is empty, so an in-memory fake
	// with no usage model can still run the rest of the suite.
	OverLimit plan.Code

	// StartPlan is the plan Org is on when the factory returns. Defaults to
	// free.
	StartPlan plan.Code

	// SignedWebhook, when set, returns a request carrying a CORRECTLY SIGNED
	// event plus its raw body, so C11 exercises the adapter's real, unmodified
	// verification path and can replay it byte-for-byte. It is a field rather
	// than an interface on Provider so no production adapter has to import
	// `testing`. C11's replay assertion is skipped when it is nil.
	SignedWebhook func(t *testing.T) (*http.Request, []byte)
}

// Factory builds one Target with the requested capabilities.
type Factory func(t *testing.T, c billing.Caps) Target

var nameRE = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)

// Run asserts everything a Provider must do, whatever its Caps. Any new adapter
// is done when it passes.
func Run(t *testing.T, newTarget Factory, caps billing.Caps) {
	t.Helper()
	ctx := context.Background()

	tgt := newTarget(t, caps)
	p := tgt.Provider
	if p == nil {
		t.Fatal("conformance: factory returned a nil Provider")
	}
	by := billing.Assignment{AdminID: adminID(), Reason: "conformance suite"}

	// C1 — Capabilities is stable across calls and matches what was requested.
	t.Run("C1_capabilities_are_stable_and_as_requested", func(t *testing.T) {
		first := p.Capabilities()
		if first != p.Capabilities() {
			t.Fatal("Capabilities() is not stable across calls")
		}
		if first != caps {
			t.Fatalf("Capabilities() = %+v, requested %+v", first, caps)
		}
	})

	// C2 — Name is non-empty and safe to concatenate into a route path.
	t.Run("C2_name_is_route_safe", func(t *testing.T) {
		name := p.Name()
		if name == "" {
			t.Fatal("Name() is empty")
		}
		if !nameRE.MatchString(name) {
			t.Fatalf("Name() = %q, which does not match %s", name, nameRE)
		}
		if !billing.ValidProviderName(name) {
			t.Fatalf("billing.ValidProviderName(%q) is false", name)
		}
	})

	// C3 — no hosted checkout ⇒ ErrUnsupported and an empty URL.
	t.Run("C3_start_checkout_matches_caps", func(t *testing.T) {
		url, err := p.StartCheckout(ctx, tgt.Org, plan.CodePro)
		if caps.HostedCheckout {
			// C12 — a DECLARED capability must never answer ErrUnsupported.
			if errors.Is(err, billing.ErrUnsupported) {
				t.Fatal("HostedCheckout is declared but StartCheckout returned ErrUnsupported")
			}
			return
		}
		if !errors.Is(err, billing.ErrUnsupported) {
			t.Fatalf("StartCheckout err = %v, want ErrUnsupported", err)
		}
		if url != "" {
			t.Fatalf("StartCheckout url = %q, want empty", url)
		}
	})

	// C4 — same for the portal.
	t.Run("C4_portal_url_matches_caps", func(t *testing.T) {
		url, err := p.PortalURL(ctx, tgt.Org)
		if caps.HostedPortal {
			if errors.Is(err, billing.ErrUnsupported) {
				t.Fatal("HostedPortal is declared but PortalURL returned ErrUnsupported")
			}
			return
		}
		if !errors.Is(err, billing.ErrUnsupported) {
			t.Fatalf("PortalURL err = %v, want ErrUnsupported", err)
		}
		if url != "" {
			t.Fatalf("PortalURL url = %q, want empty", url)
		}
	})

	// C5 — no webhooks ⇒ ErrUnsupported WITHOUT reading the body. Reading an
	// attacker-controlled body in a method that is going to refuse anyway is
	// unbounded work for an unauthenticated caller.
	t.Run("C5_parse_webhook_does_not_read_the_body_when_unsupported", func(t *testing.T) {
		if caps.Webhooks {
			t.Skip("adapter declares webhooks")
		}
		body := &explodingReader{t: t}
		req := httptest.NewRequest(http.MethodPost, "/billing/webhooks/x", body)
		ev, err := p.ParseWebhook(req)
		if !errors.Is(err, billing.ErrUnsupported) {
			t.Fatalf("ParseWebhook err = %v, want ErrUnsupported", err)
		}
		if ev != (billing.Event{}) {
			t.Fatalf("ParseWebhook returned %+v with an error", ev)
		}
		if body.read {
			t.Fatal("ParseWebhook read r.Body while refusing the request")
		}
	})

	// C6 — webhooks declared ⇒ garbage is a non-nil error, never a zero-value
	// Event treated as valid.
	t.Run("C6_unsigned_webhook_is_rejected", func(t *testing.T) {
		if !caps.Webhooks {
			t.Skip("adapter declares no webhooks")
		}
		req := httptest.NewRequest(http.MethodPost, "/billing/webhooks/x",
			bytes.NewReader([]byte(`{"not":"an event"}`)))
		ev, err := p.ParseWebhook(req)
		if err == nil {
			t.Fatalf("ParseWebhook accepted an unsigned body and returned %+v", ev)
		}
		if errors.Is(err, billing.ErrUnsupported) {
			t.Fatal("Webhooks is declared but ParseWebhook returned ErrUnsupported")
		}
	})

	// C7 — SetPlan is supported by every adapter, and a zero Assignment is
	// rejected before anything is written.
	t.Run("C7_set_plan_requires_attribution", func(t *testing.T) {
		if _, err := p.SetPlan(ctx, tgt.Org, plan.CodePro, billing.Assignment{}); err == nil {
			t.Fatal("SetPlan accepted a zero Assignment")
		}
		if _, err := p.SetPlan(ctx, tgt.Org, plan.CodePro,
			billing.Assignment{AdminID: adminID(), Reason: "   "}); err == nil {
			t.Fatal("SetPlan accepted a blank reason")
		}
		if _, err := p.SetPlan(ctx, tgt.Org, plan.CodePro,
			billing.Assignment{Reason: "no admin"}); err == nil {
			t.Fatal("SetPlan accepted a nil admin id")
		}
		res, err := p.SetPlan(ctx, tgt.Org, plan.CodePro, by)
		if err != nil {
			t.Fatalf("SetPlan: %v", err)
		}
		if errors.Is(err, billing.ErrUnsupported) {
			t.Fatal("SetPlan must be supported by every adapter")
		}
		if res.After.Plan != plan.CodePro {
			t.Fatalf("After.Plan = %q, want pro", res.After.Plan)
		}
		if res.After.Provider != p.Name() {
			t.Fatalf("After.Provider = %q, want %q", res.After.Provider, p.Name())
		}
		if res.Warnings == nil {
			t.Fatal("Warnings is nil; it must be an empty slice when clean")
		}
		if res.AssignedAt.IsZero() {
			t.Fatal("AssignedAt is zero")
		}
	})

	// C8 — SetPlan is idempotent: the same (org, plan) twice reaches the same
	// terminal state with no error, and the before/after pair reports it.
	t.Run("C8_set_plan_is_idempotent", func(t *testing.T) {
		if _, err := p.SetPlan(ctx, tgt.Org, plan.CodeStarter, by); err != nil {
			t.Fatalf("first SetPlan: %v", err)
		}
		second, err := p.SetPlan(ctx, tgt.Org, plan.CodeStarter, by)
		if err != nil {
			t.Fatalf("second SetPlan: %v", err)
		}
		if second.After.Plan != plan.CodeStarter || second.After.Status != billing.StatusSubActive {
			t.Fatalf("second SetPlan After = %+v", second.After)
		}
		if second.Changed() {
			t.Fatalf("re-assigning the same plan reported a change: %+v -> %+v",
				second.Before, second.After)
		}
	})

	// C9 — a downgrade below current usage SUCCEEDS and warns.
	t.Run("C9_downgrade_below_usage_warns_and_succeeds", func(t *testing.T) {
		if tgt.OverLimit == "" {
			t.Skip("target declares no over-limit plan")
		}
		res, err := p.SetPlan(ctx, tgt.Org, tgt.OverLimit, by)
		if err != nil {
			t.Fatalf("SetPlan(%s): %v", tgt.OverLimit, err)
		}
		if len(res.Warnings) == 0 {
			t.Fatalf("SetPlan(%s) below usage returned no warnings", tgt.OverLimit)
		}
		for _, w := range res.Warnings {
			if w.Code != billing.WarningUsageExceedsLimit {
				t.Fatalf("warning code = %q, want %q", w.Code, billing.WarningUsageExceedsLimit)
			}
			if w.Used <= w.Limit {
				t.Fatalf("warning %+v does not describe an exceeded limit", w)
			}
			if w.Message == "" {
				t.Fatalf("warning %+v has no message", w)
			}
		}
		if res.After.Plan != tgt.OverLimit {
			t.Fatalf("After.Plan = %q, want %q — the downgrade must APPLY",
				res.After.Plan, tgt.OverLimit)
		}
	})

	// C10 — Cancel leaves the org on free/canceled and is idempotent.
	t.Run("C10_cancel_is_terminal_and_idempotent", func(t *testing.T) {
		first, err := p.Cancel(ctx, tgt.Org, by)
		if err != nil {
			t.Fatalf("Cancel: %v", err)
		}
		if first.After.Plan != plan.CodeFree || first.After.Status != billing.StatusSubCanceled {
			t.Fatalf("Cancel After = %+v, want free/canceled", first.After)
		}
		second, err := p.Cancel(ctx, tgt.Org, by)
		if err != nil {
			t.Fatalf("second Cancel: %v", err)
		}
		if second.After != first.After {
			t.Fatalf("Cancel is not idempotent: %+v then %+v", first.After, second.After)
		}
		if second.Changed() {
			t.Fatal("re-cancelling reported a change")
		}
		if _, err := p.Cancel(ctx, tgt.Org, billing.Assignment{}); err == nil {
			t.Fatal("Cancel accepted a zero Assignment")
		}
	})

	// C11 — replaying an Event with the same IdempotencyKey applies once.
	t.Run("C11_webhook_events_carry_a_dedupe_key", func(t *testing.T) {
		if !caps.Webhooks {
			t.Skip("adapter declares no webhooks")
		}
		req, body := signedRequest(t, tgt)
		if req == nil {
			t.Skip("target supplies no signed webhook fixture")
		}
		first, err := p.ParseWebhook(req)
		if err != nil {
			t.Fatalf("ParseWebhook: %v", err)
		}
		if first.IdempotencyKey == "" {
			t.Fatal("Event.IdempotencyKey is empty; replay cannot be detected")
		}
		if first.Type == "" {
			t.Fatal("Event.Type is empty")
		}
		replay := httptest.NewRequest(http.MethodPost, req.URL.Path, bytes.NewReader(body))
		replay.Header = req.Header.Clone()
		second, err := p.ParseWebhook(replay)
		if err != nil {
			t.Fatalf("ParseWebhook replay: %v", err)
		}
		if second.IdempotencyKey != first.IdempotencyKey {
			t.Fatalf("replay produced a different dedupe key: %q vs %q",
				second.IdempotencyKey, first.IdempotencyKey)
		}
	})
}

// ---------------------------------------------------------------------------
// Fixtures the suite needs from the target
// ---------------------------------------------------------------------------

func signedRequest(t *testing.T, tgt Target) (*http.Request, []byte) {
	t.Helper()
	if tgt.SignedWebhook == nil {
		return nil, nil
	}
	return tgt.SignedWebhook(t)
}

// explodingReader fails the test if anything reads from it. It is how C5 proves
// "reads nothing from r, not even the body" rather than assuming it.
type explodingReader struct {
	t    *testing.T
	read bool
}

func (r *explodingReader) Read([]byte) (int, error) {
	r.read = true
	r.t.Error("conformance: ParseWebhook read the request body while refusing it")
	return 0, io.EOF
}
