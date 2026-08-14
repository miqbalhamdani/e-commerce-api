package web

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/google/uuid"

	"github.com/escape/e-commerce-api/feature"
)

func identWith(role Role, s feature.Set) Identity {
	return Identity{UserID: uuid.New(), OrgID: uuid.New(), Role: role, Features: s}
}

// RBAC-T10 — gate precedence. RequireFeature runs BEFORE RequireRole, so every
// role gets the SAME answer for a disabled module and the role gate cannot be
// used as a discriminating oracle.
func TestRequireFeatureThenRequireRole(t *testing.T) {
	on := feature.Overlay(map[string]bool{"variants": true})
	off := feature.Defaults() // variants ships off

	cases := []struct {
		name     string
		role     Role
		features feature.Set
		want     int
		wantCode ErrorCode
	}{
		{"viewer, module off", RoleViewer, off, http.StatusForbidden, CodeFeatureDisabled},
		{"admin, module off", RoleAdmin, off, http.StatusForbidden, CodeFeatureDisabled},
		{"viewer, module on", RoleViewer, on, http.StatusForbidden, CodeForbidden},
		{"admin, module on", RoleAdmin, on, http.StatusOK, ""},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var handler http.Handler = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusOK)
			})
			handler = RequireRole(RoleAdmin, RoleManager)(handler)
			handler = RequireFeature(feature.Variants)(handler)

			req := httptest.NewRequest(http.MethodGet, "/variants", nil)
			req = req.WithContext(WithIdentity(req.Context(), identWith(tc.role, tc.features)))
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)

			if rec.Code != tc.want {
				t.Fatalf("status %d, want %d (body %s)", rec.Code, tc.want, rec.Body)
			}
			if tc.wantCode == "" {
				return
			}
			var env struct {
				Error struct {
					Code    ErrorCode      `json:"code"`
					Message string         `json:"message"`
					Details map[string]any `json:"details"`
				} `json:"error"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
				t.Fatal(err)
			}
			if env.Error.Code != tc.wantCode {
				t.Fatalf("code %q, want %q", env.Error.Code, tc.wantCode)
			}
		})
	}
}

// FEAT-T13 / information disclosure — details carries {feature} and nothing
// else, and the message is one fixed string for every key and every role.
func TestFeatureDisabledEnvelopeCarriesOnlyTheKey(t *testing.T) {
	e := FeatureDisabled(feature.Brands)
	if e.Status != http.StatusForbidden || e.Code != CodeFeatureDisabled {
		t.Fatalf("got %d %s, want 403 FEATURE_DISABLED", e.Status, e.Code)
	}
	if e.Message != FeatureDisabled(feature.Variants).Message {
		t.Error("the message must not vary by key")
	}
	details, ok := e.Details.(map[string]string)
	if !ok || len(details) != 1 || details["feature"] != "brands" {
		t.Fatalf("details = %#v, want exactly {feature: brands}", e.Details)
	}

	f := FeatureDisabledField(feature.Variants, "has_variants")
	fd, ok := f.Details.(map[string]string)
	if !ok || len(fd) != 2 || fd["feature"] != "variants" || fd["field"] != "has_variants" {
		t.Fatalf("details = %#v, want exactly {feature, field}", f.Details)
	}
	if f.Code != CodeFeatureDisabled || f.Status != http.StatusForbidden {
		t.Fatalf("got %d %s, want 403 FEATURE_DISABLED", f.Status, f.Code)
	}
	// FEAT-T12: never a 402, so it can never reach the client's upgrade path.
	if e.Code == CodePlanLimit || e.Status == http.StatusPaymentRequired {
		t.Fatal("FEATURE_DISABLED must never be a plan-limit response")
	}
}

// A typo in a route's gate must not become a permanently open route.
func TestRequireFeaturePanicsOnUnknownKey(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("want a wire-time panic for an unknown feature key")
		}
	}()
	RequireFeature(feature.Key("brandz"))
}

// B2 — a disabled module's fields inside a SHARED payload are rejected, not
// ignored. The first gated name in sorted order is reported, so a client fixing
// one field at a time terminates.
func TestRejectDisabledFields(t *testing.T) {
	gated := map[string]feature.Key{
		"brand_id":          feature.Brands,
		"variants":          feature.Variants,
		"marketplace_links": feature.MarketplaceLinks,
	}
	ident := identWith(RoleAdmin, feature.Defaults()) // variants off, rest on

	if err := RejectDisabledFields(ident, []string{"name", "sku", "brand_id"}, gated); err != nil {
		t.Fatalf("an ENABLED module's field must pass: %v", err)
	}
	if err := RejectDisabledFields(ident, nil, gated); err != nil {
		t.Fatalf("an absent field must pass: %v", err)
	}
	// "variants" is present with an explicit null — a write to that field.
	err := RejectDisabledFields(ident, []string{"sku", "variants", "brand_id"}, gated)
	if err == nil {
		t.Fatal("a disabled module's field must be rejected, not ignored")
	}
	if d := err.Details.(map[string]string); d["field"] != "variants" || d["feature"] != "variants" {
		t.Fatalf("details = %#v", d)
	}

	// Deterministic ordering when two gated fields are both off.
	allOff := identWith(RoleAdmin, feature.Overlay(map[string]bool{"brands": false, "variants": false}))
	err = RejectDisabledFields(allOff, []string{"variants", "brand_id"}, gated)
	if d := err.Details.(map[string]string); d["field"] != "brand_id" {
		t.Fatalf("want the first gated field in sorted order, got %#v", d)
	}
}

// B3 / FEAT-T09 — a gated param PRESENT WITH ANY VALUE, including empty, is
// rejected.
func TestRejectDisabledQuery(t *testing.T) {
	gated := map[string]feature.Key{
		"brand_id":     feature.Brands,
		"has_variants": feature.Variants,
		"featured":     feature.Featured,
	}
	ident := identWith(RoleViewer, feature.Defaults()) // variants off

	if err := RejectDisabledQuery(ident, url.Values{"status": {"active"}, "featured": {"true"}}, gated); err != nil {
		t.Fatalf("ungated and enabled params must pass: %v", err)
	}
	for _, q := range []url.Values{
		{"has_variants": {"true"}},
		{"has_variants": {""}},
		{"has_variants": {"false"}},
		{"has_variants": nil},
	} {
		err := RejectDisabledQuery(ident, q, gated)
		if err == nil {
			t.Fatalf("%v must be rejected: presence is what counts, not the value", q)
		}
		if d := err.Details.(map[string]string); d["field"] != "has_variants" {
			t.Fatalf("details = %#v", d)
		}
	}
}
