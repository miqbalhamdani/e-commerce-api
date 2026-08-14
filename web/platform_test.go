package web

import (
	"net/http"
	"testing"

	"github.com/google/uuid"
)

// The audience claim IS the boundary between the two surfaces, not the path
// prefix. A codec must neither mint nor accept a token belonging to the other
// one, and that holds even when both codecs share a secret (they must not, but
// the audience check must not depend on them differing).
func TestTokenCodecAudienceIsTheBoundary(t *testing.T) {
	secret := []byte("0123456789abcdef0123456789abcdef")
	tenant, err := NewTokenCodec(secret, "v1")
	if err != nil {
		t.Fatalf("tenant codec: %v", err)
	}
	platform, err := NewTokenCodecFor(secret, "v1", AudPlatform)
	if err != nil {
		t.Fatalf("platform codec: %v", err)
	}
	if tenant.Audience() != AudBackOffice || platform.Audience() != AudPlatform {
		t.Fatalf("audiences = %q / %q", tenant.Audience(), platform.Audience())
	}

	userID, orgID, sid := uuid.New(), uuid.New(), uuid.New()
	tenantToken, err := tenant.SignAccess(userID, orgID, sid, 0, "u@example.test", "csrf")
	if err != nil {
		t.Fatalf("sign tenant: %v", err)
	}
	platformToken, err := platform.SignPlatform(userID, sid, "owner", "ops@ours.example", "csrf", AccessTTL)
	if err != nil {
		t.Fatalf("sign platform: %v", err)
	}

	if _, err := platform.ParseAccess(tenantToken); err == nil {
		t.Error("the platform codec accepted a tenant token")
	}
	if _, err := tenant.ParseAccess(platformToken); err == nil {
		t.Error("the tenant codec accepted a platform token")
	}

	claims, err := platform.ParseAccess(platformToken)
	if err != nil {
		t.Fatalf("parse platform: %v", err)
	}
	if !claims.HasAudience(AudPlatform) || claims.HasAudience(AudBackOffice) {
		t.Fatalf("audience = %v", claims.Audience)
	}
	// The platform token carries the role; the tenant token deliberately does not.
	if claims.Role != "owner" {
		t.Errorf("Role = %q, want owner", claims.Role)
	}
	tenantClaims, err := tenant.ParseAccess(tenantToken)
	if err != nil {
		t.Fatalf("parse tenant: %v", err)
	}
	if tenantClaims.Role != "" {
		t.Errorf("the tenant token carries a role claim %q; roles are resolved per request", tenantClaims.Role)
	}
}

// The impersonation governance deny-list matches SEGMENT-WISE on the cleaned
// path, so `//`, `.`, `..` and a nested path cannot walk round it. A string
// prefix check would let several of these through.
func TestImpersonationDenyList(t *testing.T) {
	id := uuid.New().String()
	for _, tt := range []struct {
		method, path string
		want         bool
	}{
		// The list itself.
		{http.MethodPatch, "/v1/organization", true},
		{http.MethodPatch, "/v1/members/" + id, true},
		{http.MethodDelete, "/v1/members/" + id, true},
		{http.MethodPost, "/v1/invitations", true},
		{http.MethodDelete, "/v1/invitations/" + id, true},
		{http.MethodPost, "/v1/invitations/" + id + "/resend", true},
		{http.MethodGet, "/v1/billing", true},
		{http.MethodPost, "/v1/billing/checkout", true},
		{http.MethodPost, "/v1/billing/portal", true},
		{http.MethodPost, "/v1/auth/logout", true},

		// Normalisation. A string prefix check on "/v1/members" misses these.
		{http.MethodDelete, "/v1//members/" + id, true},
		{http.MethodDelete, "/v1/./members/" + id, true},
		{http.MethodDelete, "/v1/foo/../members/" + id, true},
		{http.MethodDelete, "//v1/members/" + id, true},

		// Reads of governance data stay allowed: support must be able to SEE the
		// team list to answer a question about it.
		{http.MethodGet, "/v1/members", false},
		{http.MethodGet, "/v1/invitations", false},
		{http.MethodGet, "/v1/organization", false},

		// The catalogue, which is what support is actually for.
		{http.MethodPost, "/v1/products", false},
		{http.MethodPatch, "/v1/products/" + id, false},
		{http.MethodDelete, "/v1/categories/" + id, false},
		{http.MethodPost, "/v1/imports", false},

		// A path that merely CONTAINS a denied word is not denied.
		{http.MethodPost, "/v1/products/members", false},
		{http.MethodPost, "/v1/memberships", false},
		{http.MethodPost, "/v1/billings", false},
	} {
		if got := impersonationDenied(tt.method, tt.path); got != tt.want {
			t.Errorf("impersonationDenied(%s %s) = %v, want %v", tt.method, tt.path, got, tt.want)
		}
	}
}

// The platform cookies are a separate SET, not a renamed one, and insecure mode
// drops the __Host- prefix exactly as it does for the tenant cookies.
func TestPlatformCookieNames(t *testing.T) {
	if CookiePlatformAccess == CookieAccess || CookiePlatformCSRF == CookieCSRF {
		t.Fatal("the platform cookies share a name with the tenant cookies")
	}
	secure := CookieWriter{}
	insecure := CookieWriter{Insecure: true}
	if secure.name(CookiePlatformAccess) != "__Host-pat" {
		t.Errorf("secure name = %q", secure.name(CookiePlatformAccess))
	}
	if insecure.name(CookiePlatformAccess) != "pat" {
		t.Errorf("insecure name = %q", insecure.name(CookiePlatformAccess))
	}
	if insecure.name(CookiePlatformCSRF) != "pcsrf" {
		t.Errorf("insecure csrf name = %q", insecure.name(CookiePlatformCSRF))
	}
}
