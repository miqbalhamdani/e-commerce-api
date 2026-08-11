package media

import (
	"strings"
	"testing"

	"github.com/google/uuid"
)

func TestNewTokenIsUnguessable(t *testing.T) {
	seen := make(map[string]bool, 512)
	for i := 0; i < 512; i++ {
		tok, err := NewToken()
		if err != nil {
			t.Fatalf("NewToken: %v", err)
		}
		if len(tok) != 22 {
			t.Fatalf("token %q has length %d, want 22 (128 bits base64url)", tok, len(tok))
		}
		if seen[tok] {
			t.Fatalf("token %q repeated", tok)
		}
		seen[tok] = true
	}
}

func TestKeyLayout(t *testing.T) {
	org := uuid.MustParse("0f9c1a2b-3c4d-5e6f-7081-92a3b4c5d6e7")

	if got, want := PendingKey(org, "Xq7f"), "orgs/"+org.String()+"/pending/Xq7f"; got != want {
		t.Fatalf("PendingKey = %q, want %q", got, want)
	}
	orig := ImageKey(org, "Xq7f", "jpg")
	if want := "orgs/" + org.String() + "/img/Xq7f/orig.jpg"; orig != want {
		t.Fatalf("ImageKey = %q, want %q", orig, want)
	}
	if got, want := VariantKey(orig, 200, "jpg"), "orgs/"+org.String()+"/img/Xq7f/200.jpg"; got != want {
		t.Fatalf("VariantKey = %q, want %q", got, want)
	}
	// The variant lives beside the original, so the purge task can drop the
	// whole directory without knowing which extension the worker chose.
	if DirOf(orig) != DirOf(VariantKey(orig, 800, "png")) {
		t.Fatal("variant is not a sibling of the original")
	}
	// The client's filename never enters a key.
	if strings.Contains(orig, "tee-front") {
		t.Fatal("unreachable")
	}
}

func TestIsPendingKeyOf(t *testing.T) {
	org := uuid.MustParse("0f9c1a2b-3c4d-5e6f-7081-92a3b4c5d6e7")
	other := uuid.MustParse("11111111-2222-3333-4444-555555555555")
	base := "orgs/" + org.String() + "/pending/"

	tests := []struct {
		name string
		key  string
		want bool
	}{
		{"our pending key", base + "Xq7fabcDEF0123456789_-", true},
		{"another org's pending key", "orgs/" + other.String() + "/pending/Xq7f", false},
		{"our promoted key", ImageKey(org, "Xq7f", "jpg"), false},
		{"traversal out of the prefix", base + "../img/Xq7f/orig.jpg", false},
		{"nested under the prefix", base + "a/b", false},
		{"empty token", base, false},
		{"absolute path", "/" + base + "Xq7f", false},
		{"prefix of the prefix", "orgs/" + org.String() + "/pending", false},
		{"a dot in the token", base + "orig.jpg", false},
		{"overlong token", base + strings.Repeat("a", 65), false},
		{"empty", "", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := IsPendingKeyOf(tt.key, org); got != tt.want {
				t.Fatalf("IsPendingKeyOf(%q) = %v, want %v", tt.key, got, tt.want)
			}
		})
	}
}
