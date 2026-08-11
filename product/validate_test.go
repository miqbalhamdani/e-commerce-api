package product

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/escape/e-commerce-api/web"
)

// issuesOf collects every {field, issue} out of a VALIDATION_ERROR so a table
// test can assert on the whole set — the normalizers deliberately report every
// bad field in one round trip.
func issuesOf(t *testing.T, err error) map[string]string {
	t.Helper()
	e := apiErr(t, err)
	if e.Status != 400 || e.Code != web.CodeValidation {
		t.Fatalf("status/code = %d/%s, want 400/VALIDATION_ERROR", e.Status, e.Code)
	}
	issues, ok := e.Details.([]web.FieldIssue)
	if !ok {
		t.Fatalf("details %#v is not an array", e.Details)
	}
	out := map[string]string{}
	for _, i := range issues {
		out[i.Field] = i.Issue
	}
	return out
}

func ptr[T any](v T) *T { return &v }

// ---------------------------------------------------------------------------
// PRD-T02 — create validation
// ---------------------------------------------------------------------------

func TestNormalizeCreate(t *testing.T) {
	valid := func() CreateInput {
		return CreateInput{Name: "Blue Tee", SKU: "TSHIRT-BLU-M", Price: "19.99"}
	}

	tests := []struct {
		name  string
		in    CreateInput
		want  map[string]string // field -> issue; nil means "must succeed"
		after func(*testing.T, CreateInput)
	}{
		{
			name: "minimal valid input defaults status to draft and price to a canonical string",
			in:   CreateInput{Name: "  Blue Tee  ", SKU: "  TSHIRT-BLU-M  "},
			after: func(t *testing.T, in CreateInput) {
				if in.Name != "Blue Tee" || in.SKU != "TSHIRT-BLU-M" {
					t.Errorf("name/sku not trimmed: %q / %q", in.Name, in.SKU)
				}
				if in.Status != StatusDraft {
					t.Errorf("status = %q, want draft", in.Status)
				}
				if in.Price != "0" {
					t.Errorf("price = %q, want %q", in.Price, "0")
				}
				if in.Tags == nil {
					t.Error("tags is nil; it must normalize to an empty slice")
				}
			},
		},
		{name: "name is required", in: CreateInput{SKU: "A", Price: "1"}, want: map[string]string{"name": "required"}},
		{name: "name of only whitespace is required", in: CreateInput{Name: "   ", SKU: "A", Price: "1"}, want: map[string]string{"name": "required"}},
		{
			name: "name too long",
			in:   CreateInput{Name: strings.Repeat("n", MaxNameChars+1), SKU: "A", Price: "1"},
			want: map[string]string{"name": "too_long"},
		},
		{name: "sku is required", in: CreateInput{Name: "X", Price: "1"}, want: map[string]string{"sku": "required"}},
		{
			name: "sku too long",
			in:   CreateInput{Name: "X", SKU: strings.Repeat("s", MaxSKUChars+1), Price: "1"},
			want: map[string]string{"sku": "too_long"},
		},
		{name: "sku with a space", in: CreateInput{Name: "X", SKU: "A B", Price: "1"}, want: map[string]string{"sku": "unsupported_value"}},
		{name: "sku with a slash", in: CreateInput{Name: "X", SKU: "A/B", Price: "1"}, want: map[string]string{"sku": "unsupported_value"}},
		{name: "sku with a quote", in: CreateInput{Name: "X", SKU: "A'B", Price: "1"}, want: map[string]string{"sku": "unsupported_value"}},
		{name: "negative price", in: CreateInput{Name: "X", SKU: "A", Price: "-1"}, want: map[string]string{"price": "unsupported_value"}},
		{name: "negative zero price", in: CreateInput{Name: "X", SKU: "A", Price: "-0.01"}, want: map[string]string{"price": "unsupported_value"}},
		{name: "three decimals", in: CreateInput{Name: "X", SKU: "A", Price: "1.234"}, want: map[string]string{"price": "unsupported_value"}},
		{name: "price with currency symbol", in: CreateInput{Name: "X", SKU: "A", Price: "$1.00"}, want: map[string]string{"price": "unsupported_value"}},
		{
			name: "negative compare_at_price",
			in:   CreateInput{Name: "X", SKU: "A", Price: "1", CompareAtPrice: ptr("-5.00")},
			want: map[string]string{"compare_at_price": "unsupported_value"},
		},
		{
			name: "negative cost",
			in:   CreateInput{Name: "X", SKU: "A", Price: "1", Cost: ptr("-0.50")},
			want: map[string]string{"cost": "unsupported_value"},
		},
		{
			name: "unknown status",
			in:   CreateInput{Name: "X", SKU: "A", Price: "1", Status: Status("deleted")},
			want: map[string]string{"status": "unsupported_value"},
		},
		{
			name: "too many tags",
			in: func() CreateInput {
				in := valid()
				for i := 0; i <= MaxTags; i++ {
					in.Tags = append(in.Tags, string(rune('a'+i))+"-tag")
				}
				return in
			}(),
			want: map[string]string{"tags": "too_long"},
		},
		{
			name: "tag too long",
			in:   CreateInput{Name: "X", SKU: "A", Price: "1", Tags: []string{strings.Repeat("t", MaxTagChars+1)}},
			want: map[string]string{"tags": "too_long"},
		},
		{
			name: "too many category ids",
			in: func() CreateInput {
				in := valid()
				for i := 0; i <= MaxCategoryID; i++ {
					in.CategoryIDs = append(in.CategoryIDs, uuid.New())
				}
				return in
			}(),
			want: map[string]string{"category_ids": "too_long"},
		},
		{
			name: "too many image ids",
			in: func() CreateInput {
				in := valid()
				for i := 0; i <= MaxImageIDs; i++ {
					in.ImageIDs = append(in.ImageIDs, uuid.New())
				}
				return in
			}(),
			want: map[string]string{"image_ids": "too_long"},
		},
		{
			name: "description over the pre-sanitisation cap",
			in:   CreateInput{Name: "X", SKU: "A", Price: "1", Description: ptr(strings.Repeat("x", MaxDescriptionBytes+1))},
			want: map[string]string{"description": "too_large"},
		},
		{
			name: "every bad field is reported in one round trip",
			in:   CreateInput{Name: "", SKU: "bad sku", Price: "-1", Status: Status("nope")},
			want: map[string]string{
				"name": "required", "sku": "unsupported_value",
				"price": "unsupported_value", "status": "unsupported_value",
			},
		},
		{
			name: "tags are trimmed and de-duplicated, not rejected",
			in:   CreateInput{Name: "X", SKU: "A", Price: "1", Tags: []string{" summer ", "summer", "", "cotton"}},
			after: func(t *testing.T, in CreateInput) {
				if len(in.Tags) != 2 || in.Tags[0] != "summer" || in.Tags[1] != "cotton" {
					t.Errorf("tags = %v, want [summer cotton]", in.Tags)
				}
			},
		},
		{
			name: "duplicate category ids collapse to one",
			in: func() CreateInput {
				id := uuid.New()
				in := valid()
				in.CategoryIDs = []uuid.UUID{id, id, id}
				return in
			}(),
			after: func(t *testing.T, in CreateInput) {
				if len(in.CategoryIDs) != 1 {
					t.Errorf("category_ids = %v, want 1 entry", in.CategoryIDs)
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			in := tt.in
			err := normalizeCreate(&in)
			if tt.want == nil {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if tt.after != nil {
					tt.after(t, in)
				}
				return
			}
			got := issuesOf(t, err)
			for field, issue := range tt.want {
				if got[field] != issue {
					t.Errorf("issue for %q = %q, want %q (all: %v)", field, got[field], issue, got)
				}
			}
		})
	}
}

// ---------------------------------------------------------------------------
// PATCH semantics: omitted must never be confused with null.
// ---------------------------------------------------------------------------

func TestOptionalDistinguishesOmittedFromNull(t *testing.T) {
	tests := []struct {
		name     string
		body     string
		wantSet  bool
		wantNil  bool
		wantNote string
	}{
		{name: "omitted leaves the field alone", body: `{}`, wantSet: false},
		{name: "explicit null clears the field", body: `{"compare_at_price":null}`, wantSet: true, wantNil: true},
		{name: "a value sets the field", body: `{"compare_at_price":"24.99"}`, wantSet: true, wantNil: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var in UpdateInput
			if err := json.Unmarshal([]byte(tt.body), &in); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			if in.CompareAtPrice.Set != tt.wantSet {
				t.Fatalf("Set = %v, want %v", in.CompareAtPrice.Set, tt.wantSet)
			}
			if tt.wantSet && (in.CompareAtPrice.Value == nil) != tt.wantNil {
				t.Fatalf("Value nil = %v, want %v", in.CompareAtPrice.Value == nil, tt.wantNil)
			}
		})
	}
}

func TestNormalizeUpdate(t *testing.T) {
	set := func(v string) Optional[string] { return Optional[string]{Set: true, Value: v} }

	tests := []struct {
		name string
		in   UpdateInput
		want map[string]string
	}{
		{
			name: "an entirely empty body is rejected",
			in:   UpdateInput{},
			want: map[string]string{"body": "required"},
		},
		{
			name: "only the present fields are validated",
			in:   UpdateInput{Name: set("New name")},
		},
		{
			name: "a present but invalid sku is rejected",
			in:   UpdateInput{SKU: set("has space")},
			want: map[string]string{"sku": "unsupported_value"},
		},
		{
			name: "a present empty name is rejected",
			in:   UpdateInput{Name: set("  ")},
			want: map[string]string{"name": "required"},
		},
		{
			name: "a present negative price is rejected",
			in:   UpdateInput{Price: set("-3")},
			want: map[string]string{"price": "unsupported_value"},
		},
		{
			name: "clearing compare_at_price with null is valid",
			in:   UpdateInput{CompareAtPrice: Optional[*string]{Set: true, Value: nil}},
		},
		{
			name: "an invalid present status is rejected",
			in:   UpdateInput{Status: Optional[Status]{Set: true, Value: Status("gone")}},
			want: map[string]string{"status": "unsupported_value"},
		},
		{
			name: "an empty category_ids array is a valid instruction to unlink everything",
			in:   UpdateInput{CategoryIDs: Optional[[]uuid.UUID]{Set: true, Value: []uuid.UUID{}}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			in := tt.in
			err := normalizeUpdate(&in)
			if tt.want == nil {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			got := issuesOf(t, err)
			for field, issue := range tt.want {
				if got[field] != issue {
					t.Errorf("issue for %q = %q, want %q (all: %v)", field, got[field], issue, got)
				}
			}
		})
	}
}

// ---------------------------------------------------------------------------
// PRD-T09 — the bulk envelope
// ---------------------------------------------------------------------------

func TestNormalizeBulk(t *testing.T) {
	ids := func(n int) []uuid.UUID {
		out := make([]uuid.UUID, n)
		for i := range out {
			out[i] = uuid.New()
		}
		return out
	}
	status := StatusArchived
	catID := uuid.New()

	tests := []struct {
		name  string
		in    BulkInput
		want  map[string]string
		after func(*testing.T, BulkInput)
	}{
		{
			name: "exactly 500 ids is accepted",
			in:   BulkInput{IDs: ids(MaxBulkIDs), Action: BulkDelete},
			after: func(t *testing.T, in BulkInput) {
				if len(in.IDs) != MaxBulkIDs {
					t.Errorf("ids = %d, want %d", len(in.IDs), MaxBulkIDs)
				}
			},
		},
		{
			name: "501 ids rejects the whole request",
			in:   BulkInput{IDs: ids(MaxBulkIDs + 1), Action: BulkDelete},
			want: map[string]string{"ids": "too_long"},
		},
		{
			name: "an empty id list is rejected",
			in:   BulkInput{IDs: nil, Action: BulkDelete},
			want: map[string]string{"ids": "required"},
		},
		{
			name: "set_status requires a status",
			in:   BulkInput{IDs: ids(1), Action: BulkSetStatus},
			want: map[string]string{"params.status": "required"},
		},
		{
			name: "set_status rejects an unknown status",
			in:   BulkInput{IDs: ids(1), Action: BulkSetStatus, Params: BulkParams{Status: ptr(Status("nope"))}},
			want: map[string]string{"params.status": "unsupported_value"},
		},
		{
			name: "set_status with a valid status passes",
			in:   BulkInput{IDs: ids(1), Action: BulkSetStatus, Params: BulkParams{Status: &status}},
		},
		{
			name: "assign_category requires a category_id",
			in:   BulkInput{IDs: ids(1), Action: BulkAssignCategory},
			want: map[string]string{"params.category_id": "required"},
		},
		{
			name: "remove_category requires a category_id",
			in:   BulkInput{IDs: ids(1), Action: BulkRemoveCategory},
			want: map[string]string{"params.category_id": "required"},
		},
		{
			name: "assign_category with a category_id passes",
			in:   BulkInput{IDs: ids(1), Action: BulkAssignCategory, Params: BulkParams{CategoryID: &catID}},
		},
		{
			name: "an unknown action is rejected",
			in:   BulkInput{IDs: ids(1), Action: BulkAction("nuke")},
			want: map[string]string{"action": "unsupported_value"},
		},
		{
			name: "a missing action is rejected",
			in:   BulkInput{IDs: ids(1)},
			want: map[string]string{"action": "unsupported_value"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			in := tt.in
			err := normalizeBulk(&in)
			if tt.want == nil {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if tt.after != nil {
					tt.after(t, in)
				}
				return
			}
			got := issuesOf(t, err)
			for field, issue := range tt.want {
				if got[field] != issue {
					t.Errorf("issue for %q = %q, want %q (all: %v)", field, got[field], issue, got)
				}
			}
		})
	}
}

// The 500 ceiling is checked on the RAW list, before de-duplication. 501 ids of
// which 500 are distinct must still be rejected: the cost of the request is set
// by what the client sent, not by what survives de-duplication.
func TestBulkCeilingIsCheckedBeforeDeduplication(t *testing.T) {
	one := uuid.New()
	list := make([]uuid.UUID, 0, MaxBulkIDs+1)
	for i := 0; i < MaxBulkIDs; i++ {
		list = append(list, uuid.New())
	}
	list = append(list, one, one) // 502 raw, 501 distinct
	list = list[:MaxBulkIDs+1]

	in := BulkInput{IDs: list, Action: BulkDelete}
	err := normalizeBulk(&in)
	got := issuesOf(t, err)
	if got["ids"] != "too_long" {
		t.Fatalf("issues = %v, want ids:too_long", got)
	}
}

func TestStatusValid(t *testing.T) {
	for _, s := range []Status{StatusDraft, StatusActive, StatusArchived} {
		if !s.Valid() {
			t.Errorf("%q reported invalid", s)
		}
	}
	for _, s := range []Status{"", "Draft", "ACTIVE", "deleted", "draft "} {
		if Status(s).Valid() {
			t.Errorf("%q reported valid", s)
		}
	}
}
