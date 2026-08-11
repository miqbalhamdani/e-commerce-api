package web

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
)

func okHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
}

// TestRequireRoleMatrix encodes the RBAC matrix as a table: the allowlist is
// explicit per route and there is no hierarchy, so admin is not implicitly
// allowed anywhere it is not named.
func TestRequireRoleMatrix(t *testing.T) {
	type route struct {
		name  string
		roles []Role
	}
	routes := []route{
		{"view catalog", []Role{RoleAdmin, RoleManager, RoleViewer}},
		{"write products", []Role{RoleAdmin, RoleManager}},
		{"bulk actions", []Role{RoleAdmin, RoleManager}},
		{"media write", []Role{RoleAdmin, RoleManager}},
		{"csv import", []Role{RoleAdmin, RoleManager}},
		{"csv export", []Role{RoleAdmin, RoleManager, RoleViewer}},
		{"org profile read", []Role{RoleAdmin, RoleManager, RoleViewer}},
		{"org settings update", []Role{RoleAdmin}},
		{"members and invitations", []Role{RoleAdmin}},
		{"billing", []Role{RoleAdmin}},
		{"session self-service", []Role{RoleAdmin, RoleManager, RoleViewer}},
	}

	for _, rt := range routes {
		for _, caller := range []Role{RoleAdmin, RoleManager, RoleViewer} {
			allowed := false
			for _, r := range rt.roles {
				if r == caller {
					allowed = true
				}
			}
			wantStatus := http.StatusForbidden
			if allowed {
				wantStatus = http.StatusOK
			}

			t.Run(rt.name+"/"+string(caller), func(t *testing.T) {
				h := RequireRole(rt.roles...)(okHandler())
				r := httptest.NewRequest(http.MethodPost, "/v1/x", nil)
				r = r.WithContext(WithIdentity(r.Context(), Identity{
					UserID: uuid.New(), OrgID: uuid.New(), Role: caller,
				}))
				w := httptest.NewRecorder()
				h.ServeHTTP(w, r)

				if w.Code != wantStatus {
					t.Fatalf("%s as %s: status %d, want %d", rt.name, caller, w.Code, wantStatus)
				}
				if wantStatus == http.StatusForbidden {
					var body struct {
						Error struct {
							Code    ErrorCode      `json:"code"`
							Details map[string]any `json:"details"`
						} `json:"error"`
					}
					if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
						t.Fatalf("decode: %v", err)
					}
					if body.Error.Code != CodeForbidden {
						t.Errorf("code = %s, want FORBIDDEN", body.Error.Code)
					}
					if _, ok := body.Error.Details["required_roles"]; !ok {
						t.Error("403 details should carry required_roles")
					}
				}
			})
		}
	}
}

func TestRequireRoleWithoutIdentityIs401(t *testing.T) {
	h := RequireRole(RoleAdmin)(okHandler())
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/v1/x", nil))
	if w.Code != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401", w.Code)
	}
}

func TestCSRF(t *testing.T) {
	origins := []string{"https://example.com"}
	allowed := map[string]struct{}{"https://example.com": {}}
	codec := newTestCodec(t)
	csrfToken := "the-csrf-token"

	build := func(method string, mutate func(*http.Request)) *http.Request {
		r := httptest.NewRequest(method, "/v1/products", nil)
		r.Header.Set("Origin", "https://example.com")
		r.AddCookie(&http.Cookie{Name: CookieCSRF, Value: csrfToken})
		r.Header.Set(HeaderCSRF, csrfToken)
		if mutate != nil {
			mutate(r)
		}
		return r
	}

	tests := []struct {
		name       string
		method     string
		mutate     func(*http.Request)
		wantStatus int
	}{
		{"GET is exempt", http.MethodGet, func(r *http.Request) {
			r.Header.Del(HeaderCSRF)
			r.Header.Del("Origin")
		}, http.StatusOK},
		{"HEAD is exempt", http.MethodHead, func(r *http.Request) {
			r.Header.Del(HeaderCSRF)
		}, http.StatusOK},
		{"valid double submit", http.MethodPost, nil, http.StatusOK},
		{"missing header", http.MethodPost, func(r *http.Request) {
			r.Header.Del(HeaderCSRF)
		}, http.StatusForbidden},
		{"header/cookie mismatch", http.MethodPost, func(r *http.Request) {
			r.Header.Set(HeaderCSRF, "different")
		}, http.StatusForbidden},
		{"missing cookie", http.MethodDelete, func(r *http.Request) {
			r.Header.Del("Cookie")
		}, http.StatusForbidden},
		{"missing origin", http.MethodPost, func(r *http.Request) {
			r.Header.Del("Origin")
		}, http.StatusForbidden},
		{"foreign origin", http.MethodPatch, func(r *http.Request) {
			r.Header.Set("Origin", "https://evil.test")
		}, http.StatusForbidden},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := CSRF(origins)(okHandler())
			w := httptest.NewRecorder()
			h.ServeHTTP(w, build(tt.method, tt.mutate))
			if w.Code != tt.wantStatus {
				t.Errorf("status = %d, want %d", w.Code, tt.wantStatus)
			}
		})
	}

	// Session binding: a cookie/header pair that matches each other but not the
	// access token's csrf claim is still rejected.
	t.Run("not bound to the session", func(t *testing.T) {
		raw, err := codec.SignAccess(uuid.New(), uuid.New(), uuid.New(), 0, "a@b.test", "a-different-csrf")
		if err != nil {
			t.Fatalf("SignAccess: %v", err)
		}
		claims, err := codec.ParseAccess(raw)
		if err != nil {
			t.Fatalf("ParseAccess: %v", err)
		}
		r := build(http.MethodPost, nil)
		r = r.WithContext(context.WithValue(r.Context(), claimsKey{}, claims))

		if err := CheckCSRF(r, allowed); err == nil {
			t.Error("want rejection when the pair is not bound to the session")
		}
	})
}

func TestSecureHeaders(t *testing.T) {
	h := SecureHeaders(okHandler())
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/v1/x", nil))

	want := map[string]string{
		"X-Content-Type-Options": "nosniff",
		"X-Frame-Options":        "DENY",
		"Referrer-Policy":        "strict-origin-when-cross-origin",
	}
	for k, v := range want {
		if got := w.Header().Get(k); got != v {
			t.Errorf("%s = %q, want %q", k, got, v)
		}
	}
	if w.Header().Get("Strict-Transport-Security") == "" {
		t.Error("HSTS header missing")
	}
}

func TestCORSNeverWildcards(t *testing.T) {
	h := CORS([]string{"https://example.com"})(okHandler())

	tests := []struct {
		name       string
		origin     string
		wantOrigin string
	}{
		{"allowed origin echoed", "https://example.com", "https://example.com"},
		{"foreign origin dropped", "https://evil.test", ""},
		{"no origin", "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "/v1/x", nil)
			if tt.origin != "" {
				r.Header.Set("Origin", tt.origin)
			}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)

			got := w.Header().Get("Access-Control-Allow-Origin")
			if got != tt.wantOrigin {
				t.Errorf("Allow-Origin = %q, want %q", got, tt.wantOrigin)
			}
			if got == "*" {
				t.Error("wildcard origin is never allowed with credentials")
			}
		})
	}
}

func TestAuthenticateRejectsMissingOrBadCookie(t *testing.T) {
	codec := newTestCodec(t)
	h := Authenticate(codec, nil)(okHandler())

	tests := []struct {
		name  string
		value string
	}{
		{"no cookie", ""},
		{"garbage cookie", "not-a-jwt"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "/v1/auth/me", nil)
			if tt.value != "" {
				r.AddCookie(&http.Cookie{Name: CookieAccess, Value: tt.value})
			}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != http.StatusUnauthorized {
				t.Errorf("status = %d, want 401", w.Code)
			}
		})
	}
}

func TestAuthenticateEpochMismatchIs401(t *testing.T) {
	codec := newTestCodec(t)
	userID, orgID := uuid.New(), uuid.New()
	raw, err := codec.SignAccess(userID, orgID, uuid.New(), 3, "a@b.test", "csrf")
	if err != nil {
		t.Fatalf("SignAccess: %v", err)
	}

	tests := []struct {
		name       string
		current    int
		wantStatus int
	}{
		{"matching epoch passes", 3, http.StatusOK},
		{"bumped epoch rejected", 4, http.StatusUnauthorized},
		{"stale epoch rejected", 2, http.StatusUnauthorized},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := Authenticate(codec, func(_ context.Context, _ uuid.UUID) (int, error) {
				return tt.current, nil
			})(okHandler())
			r := httptest.NewRequest(http.MethodGet, "/v1/auth/me", nil)
			r.AddCookie(&http.Cookie{Name: CookieAccess, Value: raw})
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != tt.wantStatus {
				t.Errorf("status = %d, want %d", w.Code, tt.wantStatus)
			}
		})
	}
}

func TestReadOnlyGuard(t *testing.T) {
	tests := []struct {
		name       string
		method     string
		readOnly   bool
		wantStatus int
	}{
		{"read allowed while read-only", http.MethodGet, true, http.StatusOK},
		{"write blocked while read-only", http.MethodPost, true, http.StatusForbidden},
		{"delete blocked while read-only", http.MethodDelete, true, http.StatusForbidden},
		{"write allowed normally", http.MethodPost, false, http.StatusOK},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := httptest.NewRequest(tt.method, "/v1/products", nil)
			r = r.WithContext(WithIdentity(r.Context(), Identity{
				UserID: uuid.New(), OrgID: uuid.New(), Role: RoleAdmin, ReadOnly: tt.readOnly,
			}))
			w := httptest.NewRecorder()
			ReadOnlyGuard(okHandler()).ServeHTTP(w, r)
			if w.Code != tt.wantStatus {
				t.Errorf("status = %d, want %d", w.Code, tt.wantStatus)
			}
		})
	}
}
