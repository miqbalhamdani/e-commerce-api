package billing

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/stripe/stripe-go/v82/webhook"
)

// StubClient is the second implementation of Client, and it is not optional:
// the webhook re-fetches the authoritative object from Stripe (§1), so an
// integration test that feeds a recorded event fixture MUST stub
// GetSubscription or it would need a live Stripe account.
//
// It is exported for the same reason auth.RecordingMailer is: the integration
// suite lives in package tests, outside billing.
//
// Every call is recorded so a test can assert the NEGATIVE — BIL-T02 requires
// that a blocked downgrade makes no Stripe call at all.
type StubClient struct {
	mu sync.Mutex

	// Canned responses.
	CheckoutURL   string
	PortalURL     string
	Subscriptions map[string]Subscription
	Sessions      map[string]CheckoutSession
	Listed        []Subscription

	// Injected failures.
	FailCheckout error
	FailPortal   error
	FailGetSub   error
	FailList     error

	// Recorded calls.
	CheckoutCalls []CheckoutParams
	PortalCalls   []PortalParams
	GetSubCalls   []string
	GetSessCalls  []string
	ListCalls     int
}

// NewStubClient returns a stub with sensible canned URLs.
func NewStubClient() *StubClient {
	return &StubClient{
		CheckoutURL:   "https://checkout.stripe.com/c/pay/cs_test_stub",
		PortalURL:     "https://billing.stripe.com/p/session/stub",
		Subscriptions: map[string]Subscription{},
		Sessions:      map[string]CheckoutSession{},
	}
}

// SetSubscription registers the authoritative state GetSubscription will return.
func (c *StubClient) SetSubscription(s Subscription) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.Subscriptions[s.ID] = s
}

// SetSession registers a checkout session.
func (c *StubClient) SetSession(s CheckoutSession) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.Sessions[s.ID] = s
}

// Calls returns the total number of Stripe calls made.
func (c *StubClient) Calls() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.CheckoutCalls) + len(c.PortalCalls) + len(c.GetSubCalls) +
		len(c.GetSessCalls) + c.ListCalls
}

func (c *StubClient) CreateCheckoutSession(_ context.Context, p CheckoutParams) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.CheckoutCalls = append(c.CheckoutCalls, p)
	if c.FailCheckout != nil {
		return "", c.FailCheckout
	}
	return c.CheckoutURL, nil
}

func (c *StubClient) CreatePortalSession(_ context.Context, p PortalParams) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.PortalCalls = append(c.PortalCalls, p)
	if c.FailPortal != nil {
		return "", c.FailPortal
	}
	return c.PortalURL, nil
}

func (c *StubClient) GetSubscription(_ context.Context, id string) (Subscription, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.GetSubCalls = append(c.GetSubCalls, id)
	if c.FailGetSub != nil {
		return Subscription{}, c.FailGetSub
	}
	s, ok := c.Subscriptions[id]
	if !ok {
		return Subscription{}, errors.New("billing: stub has no subscription " + id)
	}
	return s, nil
}

func (c *StubClient) GetCheckoutSession(_ context.Context, id string) (CheckoutSession, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.GetSessCalls = append(c.GetSessCalls, id)
	s, ok := c.Sessions[id]
	if !ok {
		return CheckoutSession{}, errors.New("billing: stub has no session " + id)
	}
	return s, nil
}

func (c *StubClient) ListSubscriptions(_ context.Context, _ int) ([]Subscription, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ListCalls++
	if c.FailList != nil {
		return nil, c.FailList
	}
	return append([]Subscription(nil), c.Listed...), nil
}

var _ Client = (*StubClient)(nil)

// SignPayload produces a valid Stripe-Signature header for body. It exists so
// the integration suite can post the RECORDED event fixtures in testdata/
// through the real, unmodified verification path — there is no test-only branch
// that skips verification, so a test must sign exactly as Stripe does.
func SignPayload(body []byte, secret string, at time.Time) string {
	sig := webhook.ComputeSignature(at, body, secret)
	return fmt.Sprintf("t=%d,v1=%s", at.Unix(), hex.EncodeToString(sig))
}
