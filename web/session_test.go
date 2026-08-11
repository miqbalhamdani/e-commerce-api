package web

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func newTestCodec(t *testing.T) *TokenCodec {
	t.Helper()
	codec, err := NewTokenCodec([]byte("0123456789abcdef0123456789abcdef"), "test")
	if err != nil {
		t.Fatalf("NewTokenCodec: %v", err)
	}
	return codec
}

func TestNewTokenCodecRejectsShortSecret(t *testing.T) {
	if _, err := NewTokenCodec([]byte("too-short"), "v1"); err == nil {
		t.Error("want error for a secret under 32 bytes")
	}
}

func TestAccessTokenRoundTrip(t *testing.T) {
	codec := newTestCodec(t)
	userID, orgID, sid := uuid.New(), uuid.New(), uuid.New()

	raw, err := codec.SignAccess(userID, orgID, sid, 7, "jane@acme.test", "csrf-token")
	if err != nil {
		t.Fatalf("SignAccess: %v", err)
	}

	claims, err := codec.ParseAccess(raw)
	if err != nil {
		t.Fatalf("ParseAccess: %v", err)
	}

	tests := []struct{ name, got, want string }{
		{"subject", claims.Subject, userID.String()},
		{"org", claims.OrgID, orgID.String()},
		{"sid", claims.SID, sid.String()},
		{"email", claims.Email, "jane@acme.test"},
		{"csrf is hashed", claims.CSRF, HashCSRF("csrf-token")},
	}
	for _, tt := range tests {
		if tt.got != tt.want {
			t.Errorf("%s = %q, want %q", tt.name, tt.got, tt.want)
		}
	}
	if claims.Epoch != 7 {
		t.Errorf("epoch = %d, want 7", claims.Epoch)
	}
	// D1: role must never appear in the token.
	if strings.Contains(raw, "role") {
		t.Error("access token must not carry a role claim")
	}
}

func TestParseAccessRejectsTampering(t *testing.T) {
	codec := newTestCodec(t)
	other, _ := NewTokenCodec([]byte("ffffffffffffffffffffffffffffffff"), "other")

	raw, err := codec.SignAccess(uuid.New(), uuid.New(), uuid.New(), 0, "a@b.test", "c")
	if err != nil {
		t.Fatalf("SignAccess: %v", err)
	}

	tests := []struct {
		name  string
		token string
		codec *TokenCodec
	}{
		{"wrong secret", raw, other},
		{"garbage", "not.a.token", codec},
		{"empty", "", codec},
		{"truncated", raw[:len(raw)-5], codec},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := tt.codec.ParseAccess(tt.token); err == nil {
				t.Error("want a verification error")
			}
		})
	}
}

func TestCookieAttributes(t *testing.T) {
	w := httptest.NewRecorder()
	CookieWriter{}.SetSession(w, "a", "r", "c")

	byName := map[string]*http.Cookie{}
	for _, c := range w.Result().Cookies() {
		byName[c.Name] = c
	}

	tests := []struct {
		name         string
		wantHTTPOnly bool
	}{
		{CookieAccess, true},
		{CookieRefresh, true},
		{CookieCSRF, false}, // the client must be able to read it for double-submit
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, ok := byName[tt.name]
			if !ok {
				t.Fatalf("cookie %s not set", tt.name)
			}
			if c.HttpOnly != tt.wantHTTPOnly {
				t.Errorf("HttpOnly = %v, want %v", c.HttpOnly, tt.wantHTTPOnly)
			}
			// __Host- prefix requirements.
			if !c.Secure {
				t.Error("Secure must be set for a __Host- cookie")
			}
			if c.Path != "/" {
				t.Errorf("Path = %q, want /", c.Path)
			}
			if c.Domain != "" {
				t.Errorf("Domain = %q, must be empty for a __Host- cookie", c.Domain)
			}
			if c.SameSite != http.SameSiteLaxMode {
				t.Errorf("SameSite = %v, want Lax", c.SameSite)
			}
		})
	}
}

func TestSetSessionInsecureDropsHostPrefix(t *testing.T) {
	w := httptest.NewRecorder()
	CookieWriter{Insecure: true}.SetSession(w, "a", "r", "c")

	got := map[string]*http.Cookie{}
	for _, c := range w.Result().Cookies() {
		got[c.Name] = c
	}
	for _, name := range []string{"at", "rt", "csrf"} {
		c, ok := got[name]
		if !ok {
			t.Fatalf("cookie %q not set; got %v", name, got)
		}
		// A __Host- cookie without Secure is rejected by the browser outright,
		// which is why insecure mode must use the bare name.
		if c.Secure {
			t.Errorf("%s: Secure set in insecure mode", name)
		}
	}
	for _, name := range []string{CookieAccess, CookieRefresh, CookieCSRF} {
		if _, ok := got[name]; ok {
			t.Errorf("insecure mode must not set %q", name)
		}
	}
}

func TestCookieValueFallsBackToBareName(t *testing.T) {
	r := httptest.NewRequest(http.MethodPost, "/", nil)
	r.AddCookie(&http.Cookie{Name: "csrf", Value: "tok"})
	if got := CookieValue(r, CookieCSRF); got != "tok" {
		t.Errorf("CookieValue = %q, want %q", got, "tok")
	}

	r2 := httptest.NewRequest(http.MethodPost, "/", nil)
	r2.AddCookie(&http.Cookie{Name: CookieCSRF, Value: "host"})
	r2.AddCookie(&http.Cookie{Name: "csrf", Value: "bare"})
	if got := CookieValue(r2, CookieCSRF); got != "host" {
		t.Errorf("CookieValue = %q, want the __Host- value to win", got)
	}

	if got := CookieValue(httptest.NewRequest(http.MethodGet, "/", nil), CookieCSRF); got != "" {
		t.Errorf("CookieValue = %q, want empty", got)
	}
}

func TestClearSessionExpiresAll(t *testing.T) {
	w := httptest.NewRecorder()
	CookieWriter{}.ClearSession(w)

	// Both the __Host- and the bare name are expired, so a jar written before a
	// Secure/insecure flip is emptied too.
	cookies := w.Result().Cookies()
	if len(cookies) != 6 {
		t.Fatalf("got %d cookies, want 6", len(cookies))
	}
	want := map[string]bool{
		CookieAccess: false, CookieRefresh: false, CookieCSRF: false,
		"at": false, "rt": false, "csrf": false,
	}
	for _, c := range cookies {
		if _, ok := want[c.Name]; !ok {
			t.Errorf("unexpected cleared cookie %q", c.Name)
		}
		want[c.Name] = true
	}
	for name, seen := range want {
		if !seen {
			t.Errorf("cookie %q not cleared", name)
		}
	}
	for _, c := range cookies {
		if c.MaxAge >= 0 {
			t.Errorf("%s MaxAge = %d, want negative", c.Name, c.MaxAge)
		}
		if c.Value != "" {
			t.Errorf("%s Value = %q, want empty", c.Name, c.Value)
		}
	}
}

func TestOpaqueTokensAreDistinctAndHashStable(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 100; i++ {
		tok, err := NewOpaqueToken()
		if err != nil {
			t.Fatalf("NewOpaqueToken: %v", err)
		}
		if seen[tok] {
			t.Fatal("duplicate opaque token")
		}
		seen[tok] = true
		if len(tok) < 40 {
			t.Fatalf("token too short: %d chars", len(tok))
		}
		if HashToken(tok) != HashToken(tok) {
			t.Fatal("HashToken is not stable")
		}
		if HashToken(tok) == tok {
			t.Fatal("HashToken returned the plaintext")
		}
	}
}
