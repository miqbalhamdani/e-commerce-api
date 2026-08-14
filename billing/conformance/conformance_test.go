package conformance_test

import (
	"fmt"
	"testing"

	"github.com/google/uuid"

	"github.com/escape/e-commerce-api/billing"
	"github.com/escape/e-commerce-api/billing/conformance"
)

// TestBILL_T07_FakeAdapterPassesEveryCapabilityCombination is the proof that
// the port is not shaped around Stripe: the fake is exercised across all 32
// Caps combinations, including the ones neither shipped adapter has (webhooks
// with no portal, a portal with no checkout, and so on).
func TestBILL_T07_FakeAdapterPassesEveryCapabilityCombination(t *testing.T) {
	for _, caps := range conformance.AllCapCombinations() {
		name := fmt.Sprintf("checkout=%t/portal=%t/webhooks=%t/proration=%t/trials=%t",
			caps.HostedCheckout, caps.HostedPortal, caps.Webhooks, caps.Proration, caps.Trials)
		t.Run(name, func(t *testing.T) {
			conformance.Run(t, func(t *testing.T, c billing.Caps) conformance.Target {
				f := conformance.NewFake(c)
				return conformance.Target{
					Provider:      f,
					Org:           billing.OrgRef{ID: uuid.New()},
					SignedWebhook: f.SignedWebhook,
				}
			}, caps)
		})
	}
}
