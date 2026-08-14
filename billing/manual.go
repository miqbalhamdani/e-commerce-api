package billing

import (
	"context"
	"net/http"

	"github.com/escape/e-commerce-api/plan"
)

// manualProvider is the only adapter reachable in the default deployment.
//
// It is a USEFUL adapter, not a stub: SetPlan and Cancel are the whole billing
// surface while the platform is free. What it does not do, it refuses loudly
// with ErrUnsupported and no side effects at all.
type manualProvider struct {
	store *Store
}

func (p *manualProvider) Name() string { return ProviderManual }

// Capabilities is written as the ZERO VALUE literally, not field-by-field, so
// adding a capability field later cannot silently flip manual on. (BILL-T01)
func (p *manualProvider) Capabilities() Caps { return Caps{} }

// StartCheckout is unsupported: no side effects, no DB call, no log line.
func (p *manualProvider) StartCheckout(_ context.Context, _ OrgRef, _ plan.Code) (string, error) {
	return "", ErrUnsupported
}

// PortalURL is unsupported, for the same reason and in the same way.
func (p *manualProvider) PortalURL(_ context.Context, _ OrgRef) (string, error) {
	return "", ErrUnsupported
}

// ParseWebhook reads NOTHING from r — not even the body. The parameter is
// deliberately unnamed so no future edit can start touching it without
// noticing. (conformance C5, §S3)
func (p *manualProvider) ParseWebhook(_ *http.Request) (Event, error) {
	return Event{}, ErrUnsupported
}

// SetPlan is supported. It writes the projection plus the attribution columns
// inside one transaction, as app_rw with app.current_org pinned to the target
// organization.
func (p *manualProvider) SetPlan(ctx context.Context, org OrgRef, code plan.Code, by Assignment) (SetPlanResult, error) {
	return assignPlan(ctx, p.store, p.Name(), org, code, StatusSubActive, by)
}

// Cancel is SetPlan(free) with a terminal status. With no payment there is
// nothing to cancel at a provider, but a canceled subscription still reverts to
// Free limits with data retained (TDD §4.7), so the state transition is real.
func (p *manualProvider) Cancel(ctx context.Context, org OrgRef, by Assignment) (SetPlanResult, error) {
	return assignPlan(ctx, p.store, p.Name(), org, plan.CodeFree, StatusSubCanceled, by)
}

var _ Provider = (*manualProvider)(nil)

// assignPlan is the shared body of SetPlan/Cancel for every adapter that has no
// provider-side plan concept. Validation happens BEFORE any SQL.
func assignPlan(ctx context.Context, store *Store, provider string, org OrgRef,
	code plan.Code, status SubscriptionStatus, by Assignment) (SetPlanResult, error) {
	if err := ValidateAssignment(by); err != nil {
		return SetPlanResult{}, err
	}
	if !knownPlan(code) {
		return SetPlanResult{}, errUnsupportedPlan(code)
	}
	return store.AssignPlan(ctx, org.ID, code, status, by, provider)
}

func knownPlan(code plan.Code) bool {
	for _, p := range plan.All() {
		if p.ID == code {
			return true
		}
	}
	return false
}
