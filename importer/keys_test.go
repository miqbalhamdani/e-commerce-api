package importer

import (
	"strings"
	"testing"

	"github.com/google/uuid"
)

func TestNewTokenIsUnguessableAndFlat(t *testing.T) {
	seen := map[string]struct{}{}
	for i := 0; i < 500; i++ {
		tok, err := NewToken()
		if err != nil {
			t.Fatalf("NewToken: %v", err)
		}
		if len(tok) != 22 {
			t.Fatalf("token %q has length %d, want 22 (128 bits of base64url)", tok, len(tok))
		}
		if strings.ContainsAny(tok, "/+=.") {
			t.Fatalf("token %q is not base64url", tok)
		}
		if _, dup := seen[tok]; dup {
			t.Fatalf("token collision at iteration %d", i)
		}
		seen[tok] = struct{}{}
	}
}

// The key check is an ALLOWLIST, which is what makes every encoding trick
// irrelevant at once rather than requiring a blacklist of traversal sequences.
func TestIsUploadKeyOfRejectsEverythingButTheExactShape(t *testing.T) {
	org := uuid.MustParse("0f9c1c2e-1111-4222-8333-444455556666")
	other := uuid.MustParse("11111111-2222-4333-8444-555566667777")
	good := UploadKey(org, "Xq7fAbCdEfGhIjKlMnOpQr")

	if !IsUploadKeyOf(good, org) {
		t.Fatalf("well-formed key %q rejected", good)
	}

	bad := []struct {
		name string
		key  string
	}{
		{"another org's key", UploadKey(other, "Xq7fAbCdEfGhIjKlMnOpQr")},
		{"traversal", "orgs/" + org.String() + "/imports/../../etc/passwd.csv"},
		{"percent-encoded traversal", "orgs/" + org.String() + "/imports/%2e%2e%2fx.csv"},
		{"backslash", "orgs/" + org.String() + "/imports/..\\x.csv"},
		{"double slash", "orgs/" + org.String() + "//imports/Xq7fAbCdEfGhIjKlMnOpQr.csv"},
		{"nested path", "orgs/" + org.String() + "/imports/a/b.csv"},
		{"wrong prefix", "orgs/" + org.String() + "/pending/Xq7fAbCdEfGhIjKlMnOpQr.csv"},
		{"wrong extension", "orgs/" + org.String() + "/imports/Xq7fAbCdEfGhIjKlMnOpQr.txt"},
		{"short token", "orgs/" + org.String() + "/imports/short.csv"},
		{"long token", "orgs/" + org.String() + "/imports/Xq7fAbCdEfGhIjKlMnOpQrSt.csv"},
		{"token with dot", "orgs/" + org.String() + "/imports/Xq7f.bCdEfGhIjKlMnOpQ.csv"},
		{"newline injection", "orgs/" + org.String() + "/imports/Xq7fAbCdEfGhIjKlMnOpQ\n.csv"},
		{"unicode look-alike", "orgs/" + org.String() + "/imports/Xq7fAbCdEfGhIjKlMnOpQ⁄.csv"},
		{"empty", ""},
		{"not a key at all", "https://evil.example/x.csv"},
	}
	for _, tc := range bad {
		t.Run(tc.name, func(t *testing.T) {
			if IsUploadKeyOf(tc.key, org) {
				t.Fatalf("accepted %q", tc.key)
			}
		})
	}
}

func TestTokenOfRoundTrips(t *testing.T) {
	org := uuid.New()
	tok, err := NewToken()
	if err != nil {
		t.Fatalf("NewToken: %v", err)
	}
	key := UploadKey(org, tok)
	if !IsUploadKeyOf(key, org) {
		t.Fatalf("generated key %q failed its own check", key)
	}
	if got := TokenOf(key); got != tok {
		t.Fatalf("TokenOf = %q, want %q", got, tok)
	}
}

func TestErrorReportKeyIsUnderTheOrgPrefix(t *testing.T) {
	org, job := uuid.New(), uuid.New()
	key := ErrorReportKey(org, job)
	if !strings.HasPrefix(key, UploadPrefix(org)) {
		t.Fatalf("report key %q escapes the org prefix", key)
	}
	if !strings.HasSuffix(key, "/errors.csv") {
		t.Fatalf("report key %q", key)
	}
}

// SafeFilename is what stands between a user-supplied filename and a quoted
// Content-Disposition header.
func TestSafeFilename(t *testing.T) {
	tests := []struct {
		in, want string
	}{
		{"products-aug.csv", "products-aug.csv"},
		{`bad";x=1`, "bad-x-1"},
		{"../../etc/passwd", "etc-passwd"},
		{"héllo wörld.csv", "h-llo-w-rld.csv"},
		{"", "fallback"},
		{"...", "fallback"},
		{strings.Repeat("a", 200), strings.Repeat("a", 80)},
		{"a\r\nX-Injected: 1", "a-X-Injected-1"},
	}
	for _, tc := range tests {
		if got := SafeFilename(tc.in, "fallback"); got != tc.want {
			t.Fatalf("SafeFilename(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestErrorReportFilename(t *testing.T) {
	name := "products-aug.csv"
	if got := ErrorReportFilename(&name); got != "products-aug-errors.csv" {
		t.Fatalf("got %q", got)
	}
	if got := ErrorReportFilename(nil); got != "import-errors.csv" {
		t.Fatalf("got %q", got)
	}
}
