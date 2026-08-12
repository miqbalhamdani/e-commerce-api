package importer

import (
	"errors"
	"strings"
	"testing"

	"github.com/escape/e-commerce-api/web"
)

func mapping(pairs ...string) ColumnMapping {
	m := ColumnMapping{}
	for i := 0; i+1 < len(pairs); i += 2 {
		if pairs[i+1] == "" {
			m[pairs[i]] = nil
			continue
		}
		v := pairs[i+1]
		m[pairs[i]] = &v
	}
	return m
}

func TestSuggestMappingMatchesCommonHeaders(t *testing.T) {
	headers := []string{"Product Name", "SKU", "Price", "Category", "Tags", "Status", "Notes"}
	got := SuggestMapping(headers)

	want := map[string]string{
		"Product Name": FieldName,
		"SKU":          FieldSKU,
		"Price":        FieldPrice,
		"Category":     FieldCategoryPath,
		"Tags":         FieldTags,
		"Status":       FieldStatus,
	}
	for header, field := range want {
		if got[header] == nil || *got[header] != field {
			t.Fatalf("header %q mapped to %v, want %q", header, got[header], field)
		}
	}
	// An unknown header is present with a null target so the wizard can render
	// one row per column without reconciling two lists.
	v, present := got["Notes"]
	if !present || v != nil {
		t.Fatalf("Notes = %v, want present and nil", v)
	}
}

// A target already claimed by an earlier column is not offered twice, because
// two columns on one target is a 422 and suggesting it would guarantee one.
func TestSuggestMappingNeverProposesADuplicateTarget(t *testing.T) {
	got := SuggestMapping([]string{"SKU", "Product Code", "Item Code"})
	claimed := 0
	for _, v := range got {
		if v != nil && *v == FieldSKU {
			claimed++
		}
	}
	if claimed != 1 {
		t.Fatalf("sku claimed %d times, want 1", claimed)
	}
}

func TestBuildIndexRejections(t *testing.T) {
	headers := []string{"Name", "SKU", "Price"}

	tests := []struct {
		name    string
		mapping ColumnMapping
		check   func(t *testing.T, p MappingProblem)
	}{
		{
			name:    "name unmapped",
			mapping: mapping("SKU", FieldSKU),
			check: func(t *testing.T, p MappingProblem) {
				if len(p.Missing) != 1 || p.Missing[0] != FieldName {
					t.Fatalf("missing = %v", p.Missing)
				}
			},
		},
		{
			name:    "sku unmapped",
			mapping: mapping("Name", FieldName),
			check: func(t *testing.T, p MappingProblem) {
				if len(p.Missing) != 1 || p.Missing[0] != FieldSKU {
					t.Fatalf("missing = %v", p.Missing)
				}
			},
		},
		{
			name:    "header not in the file",
			mapping: mapping("Name", FieldName, "SKU", FieldSKU, "Ghost", FieldPrice),
			check: func(t *testing.T, p MappingProblem) {
				if len(p.UnknownHeaders) != 1 || p.UnknownHeaders[0] != "Ghost" {
					t.Fatalf("unknown_headers = %v", p.UnknownHeaders)
				}
			},
		},
		{
			name:    "two headers on one target",
			mapping: mapping("Name", FieldName, "SKU", FieldSKU, "Price", FieldSKU),
			check: func(t *testing.T, p MappingProblem) {
				if len(p.DuplicateTargets) != 1 || p.DuplicateTargets[0] != FieldSKU {
					t.Fatalf("duplicate_targets = %v", p.DuplicateTargets)
				}
			},
		},
		{
			name:    "target outside the closed set",
			mapping: mapping("Name", FieldName, "SKU", FieldSKU, "Price", "organization_id"),
			check: func(t *testing.T, p MappingProblem) {
				if len(p.UnknownTargets) != 1 || p.UnknownTargets[0] != "organization_id" {
					t.Fatalf("unknown_targets = %v", p.UnknownTargets)
				}
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := BuildIndex(headers, tc.mapping)
			var apiErr *web.APIError
			if !errors.As(err, &apiErr) {
				t.Fatalf("err = %v, want *web.APIError", err)
			}
			// INVALID_MAPPING is a semantic rejection of a well-formed request,
			// so 422 — and its details is an OBJECT, not the VALIDATION_ERROR
			// array.
			if apiErr.Status != 422 || apiErr.Code != CodeInvalidMapping {
				t.Fatalf("status %d code %s, want 422 INVALID_MAPPING", apiErr.Status, apiErr.Code)
			}
			p, ok := apiErr.Details.(MappingProblem)
			if !ok {
				t.Fatalf("details type = %T", apiErr.Details)
			}
			tc.check(t, p)
		})
	}
}

func TestBuildIndexIgnoresNullTargets(t *testing.T) {
	ix, err := BuildIndex([]string{"Name", "SKU", "Internal Ref"},
		mapping("Name", FieldName, "SKU", FieldSKU, "Internal Ref", ""))
	if err != nil {
		t.Fatalf("BuildIndex: %v", err)
	}
	if ix.Has(FieldPrice) {
		t.Fatal("price should be unmapped")
	}
	if ix.Pos[FieldName] != 0 || ix.Pos[FieldSKU] != 1 {
		t.Fatalf("positions = %v", ix.Pos)
	}
	if got := ix.ColumnOf(FieldSKU); got == nil || *got != "SKU" {
		t.Fatalf("ColumnOf(sku) = %v", got)
	}
}

// The 422 body must be stable across requests: Go map iteration is randomised,
// and an error payload that reshuffles on every retry is untestable.
func TestBuildIndexProblemOrderIsDeterministic(t *testing.T) {
	m := mapping("Name", FieldName, "SKU", FieldSKU,
		"Zeta", FieldPrice, "Alpha", FieldCost, "Mid", FieldTags)
	var first string
	for i := 0; i < 20; i++ {
		_, err := BuildIndex([]string{"Name", "SKU"}, m)
		var apiErr *web.APIError
		if !errors.As(err, &apiErr) {
			t.Fatalf("err = %v", err)
		}
		p := apiErr.Details.(MappingProblem)
		got := strings.Join(p.UnknownHeaders, ",")
		if i == 0 {
			first = got
			continue
		}
		if got != first {
			t.Fatalf("unknown_headers order changed: %q vs %q", got, first)
		}
	}
	if first != "Alpha,Mid,Zeta" {
		t.Fatalf("unknown_headers = %q, want sorted", first)
	}
}

func TestIndexAtStripsTheFormulaGuard(t *testing.T) {
	ix, err := BuildIndex([]string{"Name", "SKU"}, mapping("Name", FieldName, "SKU", FieldSKU))
	if err != nil {
		t.Fatalf("BuildIndex: %v", err)
	}
	if got := ix.At([]string{"'-Sale item", "A-1"}, FieldName); got != "-Sale item" {
		t.Fatalf("At(name) = %q, want the guard stripped", got)
	}
}
