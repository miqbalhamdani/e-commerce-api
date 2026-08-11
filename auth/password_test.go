package auth

import (
	"strings"
	"testing"

	"github.com/escape/e-commerce-api/web"
)

func TestHashAndVerifyPassword(t *testing.T) {
	const password = "a-long-enough-passphrase"

	hash, err := HashPassword(password)
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	if !strings.HasPrefix(hash, "$argon2id$") {
		t.Errorf("hash is not a PHC argon2id string: %s", hash)
	}
	if strings.Contains(hash, password) {
		t.Fatal("hash contains the plaintext")
	}

	// Salting: the same password must never produce the same hash.
	other, err := HashPassword(password)
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	if other == hash {
		t.Error("two hashes of the same password are identical — salt is not random")
	}

	tests := []struct {
		name      string
		candidate string
		want      bool
	}{
		{"correct password", password, true},
		{"wrong password", "a-long-enough-passphrasE", false},
		{"empty", "", false},
		{"prefix", "a-long-enough-passphras", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ok, _, err := VerifyPassword(tt.candidate, hash)
			if err != nil {
				t.Fatalf("VerifyPassword: %v", err)
			}
			if ok != tt.want {
				t.Errorf("got %v, want %v", ok, tt.want)
			}
		})
	}
}

func TestVerifyPasswordRejectsMalformedHash(t *testing.T) {
	tests := []string{
		"",
		"not-a-hash",
		"$argon2id$v=19$m=65536$onlyfourparts",
		"$bcrypt$v=19$m=65536,t=3,p=2$c2FsdA$aGFzaA",
	}
	for _, h := range tests {
		if _, _, err := VerifyPassword("whatever", h); err == nil {
			t.Errorf("VerifyPassword(%q) should have errored", h)
		}
	}
}

func TestVerifyPasswordSignalsRehash(t *testing.T) {
	strong, err := HashPassword("a-long-enough-passphrase")
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	ok, needsRehash, err := VerifyPassword("a-long-enough-passphrase", strong)
	if err != nil || !ok {
		t.Fatalf("VerifyPassword: ok=%v err=%v", ok, err)
	}
	if needsRehash {
		t.Error("a freshly minted hash must not need a rehash")
	}
}

func TestValidatePassword(t *testing.T) {
	tests := []struct {
		name      string
		password  string
		wantIssue string // "" means accepted
	}{
		{"exactly 12 chars", "abcdefghijkl", ""},
		{"long passphrase", "a-long-enough-passphrase-here", ""},
		{"11 chars too short", "abcdefghijk", "too_short"},
		{"empty", "", "too_short"},
		{"129 chars too long", strings.Repeat("x", 129), "too_long"},
		{"128 chars accepted", strings.Repeat("xy", 64), ""},
		{"common password", "administrator", "too_common"},
		{"common with spaces", "correct horse battery staple", "too_common"},
		{"common uppercase", "ADMINISTRATOR", "too_common"},
		{"no composition rules", "aaaaaaaaaaaaaaa", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidatePassword("password", tt.password)
			if tt.wantIssue == "" {
				if err != nil {
					t.Fatalf("want accepted, got %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("want issue %q, got nil", tt.wantIssue)
			}
			issues, ok := err.Details.([]web.FieldIssue)
			if !ok || len(issues) != 1 {
				t.Fatalf("want one FieldIssue, got %#v", err.Details)
			}
			if issues[0].Issue != tt.wantIssue {
				t.Errorf("issue = %q, want %q", issues[0].Issue, tt.wantIssue)
			}
			if err.Status != 400 {
				t.Errorf("status = %d, want 400", err.Status)
			}
		})
	}
}

func TestNormalizeEmail(t *testing.T) {
	tests := []struct{ name, in, want string }{
		{"lowercases", "Jane@Acme.COM", "jane@acme.com"},
		{"trims", "  jane@acme.com  ", "jane@acme.com"},
		{"already normal", "jane@acme.com", "jane@acme.com"},
		{"plus addressing kept", "jane+tag@acme.com", "jane+tag@acme.com"},
		{"no at sign", "janeacme.com", ""},
		{"empty", "", ""},
		{"only whitespace", "   ", ""},
		{"display name rejected", "Jane <jane@acme.com>", ""},
		{"two at signs", "a@b@c.com", ""},
		{"over 254 chars", strings.Repeat("a", 250) + "@b.com", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := NormalizeEmail(tt.in); got != tt.want {
				t.Errorf("NormalizeEmail(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

func TestSlugify(t *testing.T) {
	tests := []struct{ name, in, want string }{
		{"simple", "Acme Inc", "acme-inc"},
		{"punctuation", "Acme, Inc.", "acme-inc"},
		{"already slug", "acme-inc", "acme-inc"},
		{"leading/trailing junk", "  --Acme--  ", "acme"},
		{"digits kept", "Acme 2024", "acme-2024"},
		{"empty falls back", "", "org"},
		{"symbols only falls back", "!!!", "org"},
		{"collapses runs", "Acme     Inc", "acme-inc"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := Slugify(tt.in); got != tt.want {
				t.Errorf("Slugify(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

func TestSlugCandidate(t *testing.T) {
	tests := []struct {
		n    int
		want string
	}{{1, "acme"}, {2, "acme-2"}, {3, "acme-3"}, {0, "acme"}}
	for _, tt := range tests {
		if got := SlugCandidate("acme", tt.n); got != tt.want {
			t.Errorf("SlugCandidate(acme, %d) = %q, want %q", tt.n, got, tt.want)
		}
	}
}

func TestSafeReturnTo(t *testing.T) {
	tests := []struct{ name, in, want string }{
		{"relative path", "/products", "/products"},
		{"with query", "/products?page=2", "/products?page=2"},
		{"empty falls back", "", "/dashboard"},
		{"protocol-relative blocked", "//evil.test/phish", "/dashboard"},
		{"backslash blocked", "/\\evil.test", "/dashboard"},
		{"absolute url blocked", "https://evil.test", "/dashboard"},
		{"no leading slash blocked", "products", "/dashboard"},
		{"crlf injection blocked", "/a\r\nSet-Cookie: x=1", "/dashboard"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := SafeReturnTo(tt.in); got != tt.want {
				t.Errorf("SafeReturnTo(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

func BenchmarkHashPassword(b *testing.B) {
	for i := 0; i < b.N; i++ {
		if _, err := HashPassword("a-long-enough-passphrase"); err != nil {
			b.Fatal(err)
		}
	}
}
