package conformance

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/escape/e-commerce-api/billing"
	"github.com/escape/e-commerce-api/plan"
)

// conformanceAdmin is the stand-in platform_admins.id every assertion attributes
// its writes to. It is a constant so a failure names an obvious fixture rather
// than a random uuid.
var conformanceAdmin = uuid.MustParse("00000000-0000-4000-8000-00000c0f0000")

func adminID() uuid.UUID { return conformanceAdmin }

// Fake is an in-memory Provider with configurable capabilities.
//
// It is what proves the port is not shaped around Stripe: it covers the
// capability combinations neither shipped adapter has (webhooks without a
// portal, a portal without checkout, and so on). It stores plan state in a map
// and touches no database.
type Fake struct {
	name string
	caps billing.Caps

	mu    sync.Mutex
	state map[uuid.UUID]billing.PlanState
}

// NewFake builds a Fake with the given capabilities.
func NewFake(caps billing.Caps) *Fake {
	return &Fake{name: "fake", caps: caps, state: map[uuid.UUID]billing.PlanState{}}
}

func (f *Fake) Name() string               { return f.name }
func (f *Fake) Capabilities() billing.Caps { return f.caps }

func (f *Fake) StartCheckout(_ context.Context, org billing.OrgRef, code plan.Code) (string, error) {
	if !f.caps.HostedCheckout {
		return "", billing.ErrUnsupported
	}
	return fmt.Sprintf("https://fake.test/checkout/%s/%s", org.ID, code), nil
}

func (f *Fake) PortalURL(_ context.Context, org billing.OrgRef) (string, error) {
	if !f.caps.HostedPortal {
		return "", billing.ErrUnsupported
	}
	return "https://fake.test/portal/" + org.ID.String(), nil
}

func (f *Fake) SetPlan(_ context.Context, org billing.OrgRef, code plan.Code,
	by billing.Assignment) (billing.SetPlanResult, error) {
	return f.assign(org, code, billing.StatusSubActive, by)
}

func (f *Fake) Cancel(_ context.Context, org billing.OrgRef,
	by billing.Assignment) (billing.SetPlanResult, error) {
	return f.assign(org, plan.CodeFree, billing.StatusSubCanceled, by)
}

func (f *Fake) assign(org billing.OrgRef, code plan.Code, status billing.SubscriptionStatus,
	by billing.Assignment) (billing.SetPlanResult, error) {
	if err := billing.ValidateAssignment(by); err != nil {
		return billing.SetPlanResult{}, err
	}
	if org.ID == uuid.Nil {
		return billing.SetPlanResult{}, billing.ErrOrgNotFound
	}
	f.mu.Lock()
	defer f.mu.Unlock()

	before, ok := f.state[org.ID]
	if !ok {
		before = billing.PlanState{
			Plan: plan.CodeFree, Status: billing.StatusSubActive, Provider: f.name,
		}
	}
	after := billing.PlanState{Plan: code, Status: status, Provider: f.name}
	f.state[org.ID] = after

	return billing.SetPlanResult{
		Before:     before,
		After:      after,
		AssignedAt: time.Now().UTC(),
		Warnings:   []billing.Warning{}, // never nil
	}, nil
}

// fakeSecret signs the fixture C11 replays. The fake verifies it rather than
// accepting anything, so C6's "garbage is rejected" is a real assertion.
const fakeSecret = "conformance-fake-secret"

type fakeEvent struct {
	ID     string `json:"id"`
	Type   string `json:"type"`
	Org    string `json:"organization_id"`
	Plan   string `json:"plan"`
	Status string `json:"status"`
}

// FakeSignature is the header name the fake verifies.
const FakeSignature = "X-Fake-Signature"

func (f *Fake) ParseWebhook(r *http.Request) (billing.Event, error) {
	if !f.caps.Webhooks {
		// Reads NOTHING from r, not even the body.
		return billing.Event{}, billing.ErrUnsupported
	}
	if r == nil || r.Body == nil {
		return billing.Event{}, errors.New("conformance: no body")
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 256<<10))
	if err != nil {
		return billing.Event{}, err
	}
	if !hmac.Equal([]byte(r.Header.Get(FakeSignature)), []byte(signFake(body))) {
		return billing.Event{}, errors.New("conformance: invalid fake signature")
	}
	var ev fakeEvent
	if err := json.Unmarshal(body, &ev); err != nil {
		return billing.Event{}, err
	}
	if strings.TrimSpace(ev.ID) == "" {
		return billing.Event{}, errors.New("conformance: event has no id")
	}
	out := billing.Event{
		Type:           billing.EventType(ev.Type),
		Plan:           plan.Code(ev.Plan),
		Status:         billing.SubscriptionStatus(ev.Status),
		IdempotencyKey: ev.ID,
	}
	if id, err := uuid.Parse(ev.Org); err == nil {
		out.OrgID = id
	}
	return out, nil
}

// SignedWebhook fills Target.SignedWebhook so C11 exercises the real
// verification path rather than a bypass.
func (f *Fake) SignedWebhook(t *testing.T) (*http.Request, []byte) {
	t.Helper()
	body, err := json.Marshal(fakeEvent{
		ID:     "evt_conformance_1",
		Type:   string(billing.EventSubscriptionUpdated),
		Org:    uuid.NewSHA1(uuid.Nil, []byte("conformance-org")).String(),
		Plan:   string(plan.CodePro),
		Status: string(billing.StatusSubActive),
	})
	if err != nil {
		t.Fatalf("conformance: marshal fixture: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/billing/webhooks/fake",
		strings.NewReader(string(body)))
	req.Header.Set(FakeSignature, signFake(body))
	return req, body
}

func signFake(body []byte) string {
	mac := hmac.New(sha256.New, []byte(fakeSecret))
	mac.Write(body)
	return hex.EncodeToString(mac.Sum(nil))
}

var _ billing.Provider = (*Fake)(nil)

// AllCapCombinations enumerates every Caps value, so BILL-T07 covers the
// combinations the two shipped adapters do not have.
func AllCapCombinations() []billing.Caps {
	out := make([]billing.Caps, 0, 32)
	for i := 0; i < 32; i++ {
		out = append(out, billing.Caps{
			HostedCheckout: i&1 != 0,
			HostedPortal:   i&2 != 0,
			Webhooks:       i&4 != 0,
			Proration:      i&8 != 0,
			Trials:         i&16 != 0,
		})
	}
	return out
}
