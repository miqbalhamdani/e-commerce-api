package web

import (
	"log/slog"
	"net/http"
	"net/url"
	"sort"

	"github.com/escape/e-commerce-api/feature"
)

// featureDisabledMessage is a single fixed string for every key and every role.
// It does not vary by key, by role, or by whether an explicit row exists, and it
// never says "off", "disabled by your administrator", or anything else that
// hints at provisioning.
const featureDisabledMessage = "This module is not enabled for your organization."

// FeatureDisabled builds a 403 with code FEATURE_DISABLED and details
// {"feature": "<key>"} — nothing else, ever (FEAT-T13). Never a 404 and never a
// 402: module existence is public, and a disabled module is not a plan limit.
func FeatureDisabled(k feature.Key) *APIError {
	return &APIError{
		Status:  http.StatusForbidden,
		Code:    CodeFeatureDisabled,
		Message: featureDisabledMessage,
		Details: map[string]string{"feature": string(k)},
	}
}

// FeatureDisabledField is the same 403 for a write field or query param that
// names a disabled module: details {"feature": "<key>", "field": "<name>"}.
// Both values are ones the caller already sent, so neither discloses anything.
func FeatureDisabledField(k feature.Key, field string) *APIError {
	return &APIError{
		Status:  http.StatusForbidden,
		Code:    CodeFeatureDisabled,
		Message: featureDisabledMessage,
		Details: map[string]string{"feature": string(k), "field": field},
	}
}

// RequireFeature rejects the request when the organization has the module off.
// Mirrors RequireRole: one gate, one code, greppable per route.
//
//	r.Route("/brands", func(r chi.Router) {
//	    r.Use(web.RequireFeature(feature.Brands))              // 403 FEATURE_DISABLED
//	    r.Use(web.RequireRole(web.RoleAdmin, web.RoleManager)) // 403 FORBIDDEN
//	    ...
//	})
//
// Order is fixed and documented: FEATURE GATE FIRST, ROLE GATE SECOND
// (RBAC-T10). Every role then gets the same answer for a disabled module, so the
// role gate cannot be used as a discriminating oracle and the client can branch
// on a stable code. ReadOnlyGuard stays before both: a past-due organization is
// refused on writes regardless of module state.
//
// Panics at wire time on an unknown key — a typo must not become a permanently
// open route. Mount AFTER Tenant; Identity.Features is only populated there.
func RequireFeature(k feature.Key) func(http.Handler) http.Handler {
	if !k.Valid() {
		panic("web: RequireFeature with unknown feature key " + string(k))
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ident, ok := Ident(r.Context())
			if !ok {
				ErrorFrom(w, r, Unauthenticated("Authentication required."))
				return
			}
			// Fails closed: a nil Set (no Tenant middleware, or a worker context)
			// reports every module off rather than every module on.
			if !ident.Features.Enabled(k) {
				slog.WarnContext(r.Context(), "feature_denied",
					"request_id", RequestIDOf(r.Context()),
					"user_id", ident.UserID, "org_id", ident.OrgID,
					"feature", string(k), "path", r.URL.Path)
				ErrorFrom(w, r, FeatureDisabled(k))
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// RejectDisabledFields returns a 403 when the decoded body named any field
// belonging to a module the caller has off, and nil when nothing is gated.
//
// present is the set of field names ACTUALLY PRESENT in the request body. Use a
// pointer/optional field in the DTO so "absent" and "null" are distinguishable:
// a body that omits brand_id is fine, a body that sends "brand_id": null is a
// write to that field and is rejected.
//
// Rejected, not ignored (FEAT-T09 / bypass B2): silently dropping the field
// would let a caller believe a write landed.
//
// The gated map is owned by the CALLING feature, declared next to its DTO:
//
//	var gatedProductFields = map[string]feature.Key{
//	    "brand_id":          feature.Brands,
//	    "variants":          feature.Variants,
//	    "marketplace_links": feature.MarketplaceLinks,
//	}
//
// The FIRST gated name in sorted order is reported, so the response is
// deterministic and a client fixing one field at a time terminates.
func RejectDisabledFields(ident Identity, present []string, gated map[string]feature.Key) *APIError {
	return firstDisabled(ident, present, gated)
}

// RejectDisabledQuery is the same check over r.URL.Query(). A gated param that
// is PRESENT WITH ANY VALUE — including empty — is rejected (FEAT-T09).
func RejectDisabledQuery(ident Identity, q url.Values, gated map[string]feature.Key) *APIError {
	names := make([]string, 0, len(q))
	for name := range q {
		names = append(names, name)
	}
	return firstDisabled(ident, names, gated)
}

func firstDisabled(ident Identity, present []string, gated map[string]feature.Key) *APIError {
	if len(present) == 0 || len(gated) == 0 {
		return nil
	}
	names := append([]string(nil), present...)
	sort.Strings(names)
	for _, name := range names {
		k, ok := gated[name]
		if !ok {
			continue
		}
		if !ident.Features.Enabled(k) {
			return FeatureDisabledField(k, name)
		}
	}
	return nil
}
