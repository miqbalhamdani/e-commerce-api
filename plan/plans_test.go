package plan

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestPlansJSONContract(t *testing.T) {
	tests := []struct {
		code          Code
		label         string
		priceCents    int
		maxProducts   *int
		maxCategories *int
		maxUsers      *int
	}{
		{CodeFree, "Free", 0, ptr(50), ptr(10), ptr(1)},
		{CodeStarter, "Starter", 1900, ptr(1000), nil, ptr(3)},
		{CodePro, "Pro", 4900, ptr(10000), nil, ptr(10)},
	}

	for _, tt := range tests {
		t.Run(string(tt.code), func(t *testing.T) {
			p := For(string(tt.code))
			if p.ID != tt.code {
				t.Fatalf("id = %q, want %q", p.ID, tt.code)
			}
			if p.Label != tt.label {
				t.Errorf("label = %q, want %q", p.Label, tt.label)
			}
			if p.PriceMonthlyCents != tt.priceCents {
				t.Errorf("priceMonthlyCents = %d, want %d", p.PriceMonthlyCents, tt.priceCents)
			}
			assertLimit(t, "products", p.Limit(ResourceProducts), tt.maxProducts)
			assertLimit(t, "categories", p.Limit(ResourceCategories), tt.maxCategories)
			assertLimit(t, "users", p.Limit(ResourceUsers), tt.maxUsers)
		})
	}
}

func assertLimit(t *testing.T, name string, got, want *int) {
	t.Helper()
	switch {
	case got == nil && want == nil:
	case got == nil || want == nil:
		t.Errorf("%s limit = %v, want %v", name, fmtPtr(got), fmtPtr(want))
	case *got != *want:
		t.Errorf("%s limit = %d, want %d", name, *got, *want)
	}
}

func TestForUnknownCodeFallsBackToFree(t *testing.T) {
	tests := []string{"", "enterprise", "FREE", "canceled"}
	for _, code := range tests {
		if got := For(code); got.ID != CodeFree {
			t.Errorf("For(%q) = %q, want free", code, got.ID)
		}
	}
}

func TestAllIsOrderedCheapestFirst(t *testing.T) {
	all := All()
	if len(all) != 3 {
		t.Fatalf("got %d plans, want 3", len(all))
	}
	for i := 1; i < len(all); i++ {
		if all[i].PriceMonthlyCents < all[i-1].PriceMonthlyCents {
			t.Errorf("plans are not cheapest-first: %s before %s", all[i-1].ID, all[i].ID)
		}
	}
}

// TestWebMirrorIsIdentical is the CI drift gate: plans.json is the single
// source of truth and e-commerce-web/lib/plans.json must be byte-identical.
func TestWebMirrorIsIdentical(t *testing.T) {
	_, thisFile, _, _ := runtime.Caller(0)
	apiRoot := filepath.Dir(filepath.Dir(thisFile))
	mirror := filepath.Join(filepath.Dir(apiRoot), "e-commerce-web", "lib", "plans.json")

	want, err := os.ReadFile(filepath.Join(apiRoot, "plan", "plans.json"))
	if err != nil {
		t.Fatalf("read source: %v", err)
	}
	got, err := os.ReadFile(mirror)
	if err != nil {
		t.Fatalf("read mirror %s: %v", mirror, err)
	}
	if string(got) != string(want) {
		t.Errorf("e-commerce-web/lib/plans.json has drifted from plan/plans.json")
	}
}

func TestRawIsValidJSON(t *testing.T) {
	var out map[string]any
	if err := json.Unmarshal(Raw(), &out); err != nil {
		t.Fatalf("Raw() is not valid JSON: %v", err)
	}
	if _, ok := out["plans"]; !ok {
		t.Error(`Raw() has no "plans" key`)
	}
}

func ptr(n int) *int { return &n }

func fmtPtr(p *int) any {
	if p == nil {
		return "unlimited"
	}
	return *p
}
