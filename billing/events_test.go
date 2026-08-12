package billing

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const testSecret = "whsec_test_secret_value"

func fixture(t *testing.T, name string, subs map[string]string) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	out := string(raw)
	for k, v := range subs {
		out = strings.ReplaceAll(out, "{{"+k+"}}", v)
	}
	return []byte(out)
}

func TestVerifyAndParseRejectsEveryBadSignature(t *testing.T) {
	body := fixture(t, "sub_updated.json", map[string]string{
		"EVENT_ID": "evt_1", "SUB_ID": "sub_1",
		"CUSTOMER_ID": "cus_1", "ORG_ID": "11111111-1111-1111-1111-111111111111",
	})
	valid := SignPayload(body, testSecret, time.Now())

	tests := []struct {
		name    string
		body    []byte
		header  string
		secrets []string
	}{
		{"missing header", body, "", []string{testSecret}},
		{"wrong secret", body, SignPayload(body, "whsec_other", time.Now()), []string{testSecret}},
		{"tampered body", append(body, ' '), valid, []string{testSecret}},
		{"malformed header", body, "not-a-signature", []string{testSecret}},
		{"stale timestamp", body, SignPayload(body, testSecret, time.Now().Add(-time.Hour)), []string{testSecret}},
		{"no configured secret", body, valid, nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := VerifyAndParse(tc.body, tc.header, tc.secrets); !errors.Is(err, ErrBadSignature) {
				t.Fatalf("expected ErrBadSignature, got %v", err)
			}
		})
	}
}

// Rotating STRIPE_WEBHOOK_SECRET must be a deploy, not an outage: during the
// overlap both the old and the new endpoint secret have to verify.
func TestVerifyAndParseAcceptsAnyConfiguredSecret(t *testing.T) {
	body := fixture(t, "sub_updated.json", map[string]string{
		"EVENT_ID": "evt_rot", "SUB_ID": "sub_1",
		"CUSTOMER_ID": "cus_1", "ORG_ID": "11111111-1111-1111-1111-111111111111",
	})
	for _, secret := range []string{"whsec_old", "whsec_new"} {
		header := SignPayload(body, secret, time.Now())
		in, err := VerifyAndParse(body, header, []string{"whsec_old", "whsec_new"})
		if err != nil {
			t.Fatalf("secret %s: %v", secret, err)
		}
		if in.EventID != "evt_rot" {
			t.Fatalf("event id = %q", in.EventID)
		}
	}
}

func TestParseEventIntents(t *testing.T) {
	org := "22222222-2222-2222-2222-222222222222"

	tests := []struct {
		name     string
		file     string
		wantKind intentKind
		wantSub  string
		check    func(t *testing.T, in intent)
	}{
		{
			name: "checkout completed carries the bootstrap client_reference_id",
			file: "checkout_completed.json", wantKind: intentSyncCheckout, wantSub: "sub_1",
			check: func(t *testing.T, in intent) {
				if in.ClientRefOrg != org {
					t.Errorf("client_reference_id = %q", in.ClientRefOrg)
				}
				if in.MetadataOrg != org {
					t.Errorf("metadata org = %q", in.MetadataOrg)
				}
				if in.CheckoutSessionID != "cs_1" {
					t.Errorf("session id = %q", in.CheckoutSessionID)
				}
			},
		},
		{
			name: "subscription updated syncs", file: "sub_updated.json",
			wantKind: intentSyncSubscription, wantSub: "sub_1",
		},
		{
			name: "subscription deleted cancels without a re-fetch",
			file: "sub_deleted.json", wantKind: intentCancel, wantSub: "sub_1",
		},
		{
			name: "invoice failure only tells us to go and look",
			file: "invoice_payment_failed.json", wantKind: intentSyncSubscription, wantSub: "sub_1",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			body := fixture(t, tc.file, map[string]string{
				"EVENT_ID": "evt_x", "SUB_ID": "sub_1", "SESSION_ID": "cs_1",
				"CUSTOMER_ID": "cus_1", "ORG_ID": org,
			})
			in, err := VerifyAndParse(body, SignPayload(body, testSecret, time.Now()), []string{testSecret})
			if err != nil {
				t.Fatalf("verify: %v", err)
			}
			if in.Kind != tc.wantKind {
				t.Fatalf("kind = %d, want %d", in.Kind, tc.wantKind)
			}
			if in.SubscriptionID != tc.wantSub {
				t.Errorf("subscription id = %q, want %q", in.SubscriptionID, tc.wantSub)
			}
			if in.CustomerID != "cus_1" {
				t.Errorf("customer id = %q", in.CustomerID)
			}
			if in.Digest == "" || len(in.Digest) != 64 {
				t.Errorf("digest = %q, want 64 hex chars", in.Digest)
			}
			if tc.check != nil {
				tc.check(t, in)
			}
		})
	}
}

// A checkout session that is not a SETTLED subscription purchase must never
// touch plan state.
func TestUnsettledCheckoutIsIgnored(t *testing.T) {
	for _, replace := range []struct{ from, to string }{
		{`"payment_status": "paid"`, `"payment_status": "unpaid"`},
		{`"mode": "subscription"`, `"mode": "payment"`},
	} {
		body := fixture(t, "checkout_completed.json", map[string]string{
			"EVENT_ID": "evt_x", "SUB_ID": "sub_1", "SESSION_ID": "cs_1",
			"CUSTOMER_ID": "cus_1", "ORG_ID": "22222222-2222-2222-2222-222222222222",
		})
		body = []byte(strings.Replace(string(body), replace.from, replace.to, 1))
		in, err := VerifyAndParse(body, SignPayload(body, testSecret, time.Now()), []string{testSecret})
		if err != nil {
			t.Fatalf("verify: %v", err)
		}
		if in.Kind != intentIgnore {
			t.Fatalf("%s should be ignored, got kind %d", replace.to, in.Kind)
		}
	}
}

func TestUnhandledEventTypeIsIgnored(t *testing.T) {
	body := []byte(`{"id":"evt_z","object":"event","api_version":"2025-08-27.basil",` +
		`"created":1767225600,"type":"customer.created","data":{"object":{"id":"cus_1"}}}`)
	in, err := VerifyAndParse(body, SignPayload(body, testSecret, time.Now()), []string{testSecret})
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	if in.Kind != intentIgnore {
		t.Fatalf("kind = %d, want ignore", in.Kind)
	}
}

func TestIDOfHandlesBothBareAndExpandedReferences(t *testing.T) {
	if got := idOf([]byte(`"sub_123"`)); got != "sub_123" {
		t.Errorf("bare id = %q", got)
	}
	if got := idOf([]byte(`{"id":"sub_123","object":"subscription"}`)); got != "sub_123" {
		t.Errorf("expanded id = %q", got)
	}
	if got := idOf(nil); got != "" {
		t.Errorf("nil = %q", got)
	}
	if got := idOf([]byte(`null`)); got != "" {
		t.Errorf("null = %q", got)
	}
}
