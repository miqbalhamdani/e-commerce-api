package brand

import (
	"encoding/json"
	"errors"
	"net/http"
	"sort"
	"strings"
	"testing"

	"github.com/escape/e-commerce-api/web"
)

// unit_test.go holds the pure-unit tier: no container, no SQL. Everything that
// needs a database is in store_test.go, handler_test.go or schema_test.go, which
// is where the real bugs live.

func TestSlugify(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{"lowercases and hyphenates", "Acme Apparel", "acme-apparel"},
		{"folds accents and multigraphs", "Bjørn Weiß & Æon", "bjorn-weiss-aeon"},
		{"collapses runs of punctuation", "  --Nike___Air!!  ", "nike-air"},
		{"folds to empty on pure emoji", "🎧🎧", ""},
		{"truncation never leaves a trailing dash", strings.Repeat("a", 120) + " b", strings.Repeat("a", 120)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := Slugify(tt.in); got != tt.want {
				t.Fatalf("Slugify(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

func TestCreateInputNormalize(t *testing.T) {
	str := func(s string) *string { return &s }

	tests := []struct {
		name      string
		in        CreateInput
		wantIssue *web.FieldIssue
	}{
		{"trims and accepts", CreateInput{Name: "  Acme  ", WebsiteURL: str(" https://acme.test ")}, nil},
		{"blank name is required", CreateInput{Name: "   "}, &web.FieldIssue{Field: "name", Issue: "required"}},
		{"http is not https", CreateInput{Name: "Acme", WebsiteURL: str("http://acme.test")},
			&web.FieldIssue{Field: "website_url", Issue: "invalid_url"}},
		{"javascript scheme is rejected", CreateInput{Name: "Acme", WebsiteURL: str("javascript:alert(1)")},
			&web.FieldIssue{Field: "website_url", Issue: "invalid_url"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			in := tt.in
			err := in.Normalize()
			if tt.wantIssue == nil {
				if err != nil {
					t.Fatalf("Normalize: %v", err)
				}
				if in.Name != strings.TrimSpace(tt.in.Name) {
					t.Fatalf("name not trimmed: %q", in.Name)
				}
				if in.WebsiteURL != nil && *in.WebsiteURL != strings.TrimSpace(*tt.in.WebsiteURL) {
					t.Fatalf("website_url not trimmed: %q", *in.WebsiteURL)
				}
				return
			}
			assertIssue(t, err, *tt.wantIssue)
		})
	}
}

func TestUpdateInputNormalize(t *testing.T) {
	tests := []struct {
		name      string
		body      string
		wantIssue web.FieldIssue
		wantOK    bool
		check     func(*testing.T, UpdateInput)
	}{
		{name: "empty body", body: `{}`, wantIssue: web.FieldIssue{Field: "body", Issue: "required"}},
		{name: "name cannot be cleared", body: `{"name":null}`,
			wantIssue: web.FieldIssue{Field: "name", Issue: "required"}},
		{name: "null description is a clear, not a value", body: `{"description":null}`, wantOK: true,
			check: func(t *testing.T, in UpdateInput) {
				if !in.Description.Set || in.Description.Value != nil {
					t.Fatalf("want Set with a nil Value, got %+v", in.Description)
				}
			}},
		{name: "blank description becomes nil, not the empty string", body: `{"description":"   "}`, wantOK: true,
			check: func(t *testing.T, in UpdateInput) {
				if !in.Description.Set || in.Description.Value != nil {
					t.Fatalf("want Set with a nil Value, got %+v", in.Description)
				}
			}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var in UpdateInput
			if err := json.Unmarshal([]byte(tt.body), &in); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			err := in.Normalize()
			if tt.wantOK {
				if err != nil {
					t.Fatalf("Normalize: %v", err)
				}
				tt.check(t, in)
				return
			}
			assertIssue(t, err, tt.wantIssue)
		})
	}
}

func TestParseSort(t *testing.T) {
	tests := []struct {
		raw      string
		wantKey  string
		wantDesc bool
		wantErr  bool
	}{
		{raw: "", wantKey: "name"},
		{raw: "name", wantKey: "name"},
		{raw: "-product_count", wantKey: "product_count", wantDesc: true},
		{raw: "b.name; drop table brands", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.raw, func(t *testing.T) {
			key, desc, err := parseSort(tt.raw)
			if tt.wantErr {
				// An unknown key must be a 400, never a silent default: a silent
				// default makes an injection attempt look successful.
				assertIssue(t, err, web.FieldIssue{Field: "sort", Issue: "unsupported_value"})
				return
			}
			if err != nil {
				t.Fatalf("parseSort(%q): %v", tt.raw, err)
			}
			if key != tt.wantKey || desc != tt.wantDesc {
				t.Fatalf("parseSort(%q) = (%q, %v), want (%q, %v)", tt.raw, key, desc, tt.wantKey, tt.wantDesc)
			}
		})
	}
}

// TestSortWhitelistIsClosed fails when a sort key is added without updating the
// contract doc and the frontend's BrandSort union.
func TestSortWhitelistIsClosed(t *testing.T) {
	got := SortKeys()
	sort.Strings(got)
	want := []string{"name", "product_count"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("SortKeys() = %v, want %v — update docs/design/brands-contract.md and types/brands.ts", got, want)
	}
}

// TestErrBrandLimitIsNotAPlanLimit pins the one wire detail BRA-T08 turns on: a
// 422 with this feature's own code, never a 402, and details that carry no plan
// fields for a client to route into its upgrade path.
func TestErrBrandLimitIsNotAPlanLimit(t *testing.T) {
	err := ErrBrandLimit(MaxBrandsPerOrg)
	if err.Status != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422", err.Status)
	}
	if err.Code != CodeLimitExceeded || err.Code == web.CodePlanLimit {
		t.Fatalf("code = %q, want LIMIT_EXCEEDED", err.Code)
	}
	body, _ := json.Marshal(err.Details)
	for _, banned := range []string{"plan", "used", "upgrade"} {
		if strings.Contains(string(body), banned) {
			t.Fatalf("details %s must not mention %q", body, banned)
		}
	}
}

func assertIssue(t *testing.T, err error, want web.FieldIssue) {
	t.Helper()
	var apiErr *web.APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("want *web.APIError, got %v", err)
	}
	if apiErr.Status != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", apiErr.Status)
	}
	issues, ok := apiErr.Details.([]web.FieldIssue)
	if !ok {
		t.Fatalf("details = %#v, want []web.FieldIssue", apiErr.Details)
	}
	for _, got := range issues {
		if got == want {
			return
		}
	}
	t.Fatalf("issues %+v do not contain %+v", issues, want)
}
