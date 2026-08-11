package web

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestParsePage(t *testing.T) {
	tests := []struct {
		name      string
		query     string
		want      PageParams
		wantErr   bool
		wantField string
		wantIssue string
	}{
		{name: "defaults", query: "", want: PageParams{Page: 1, Limit: 25}},
		{name: "explicit page", query: "?page=3", want: PageParams{Page: 3, Limit: 25}},
		{name: "limit 50", query: "?limit=50", want: PageParams{Page: 1, Limit: 50}},
		{name: "limit 100", query: "?limit=100", want: PageParams{Page: 1, Limit: 100}},
		{name: "both", query: "?page=2&limit=100", want: PageParams{Page: 2, Limit: 100}},

		{name: "limit 10 rejected", query: "?limit=10", wantErr: true, wantField: "limit", wantIssue: "unsupported_value"},
		{name: "limit 0 rejected", query: "?limit=0", wantErr: true, wantField: "limit", wantIssue: "unsupported_value"},
		{name: "limit non-numeric", query: "?limit=abc", wantErr: true, wantField: "limit", wantIssue: "unsupported_value"},
		{name: "page 0 rejected", query: "?page=0", wantErr: true, wantField: "page", wantIssue: "must_be_positive_integer"},
		{name: "page negative", query: "?page=-1", wantErr: true, wantField: "page", wantIssue: "must_be_positive_integer"},
		{name: "page non-numeric", query: "?page=x", wantErr: true, wantField: "page", wantIssue: "must_be_positive_integer"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "/v1/products"+tt.query, nil)
			got, err := ParsePage(r)

			if tt.wantErr {
				var apiErr *APIError
				if !errors.As(err, &apiErr) {
					t.Fatalf("want *APIError, got %v", err)
				}
				if apiErr.Status != http.StatusBadRequest || apiErr.Code != CodeValidation {
					t.Errorf("got %d/%s, want 400/VALIDATION_ERROR", apiErr.Status, apiErr.Code)
				}
				issues, ok := apiErr.Details.([]FieldIssue)
				if !ok || len(issues) != 1 {
					t.Fatalf("want one FieldIssue, got %#v", apiErr.Details)
				}
				if issues[0].Field != tt.wantField || issues[0].Issue != tt.wantIssue {
					t.Errorf("got %+v, want {%s %s}", issues[0], tt.wantField, tt.wantIssue)
				}
				return
			}

			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tt.want {
				t.Errorf("got %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestNewMeta(t *testing.T) {
	tests := []struct {
		name  string
		p     PageParams
		total int
		want  Meta
	}{
		{"exact multiple", PageParams{1, 25}, 50, Meta{1, 25, 50, 2}},
		{"partial page", PageParams{1, 25}, 342, Meta{1, 25, 342, 14}},
		{"empty is one page", PageParams{1, 25}, 0, Meta{1, 25, 0, 1}},
		{"single row", PageParams{1, 25}, 1, Meta{1, 25, 1, 1}},
		{"page past end keeps meta", PageParams{99, 25}, 10, Meta{99, 25, 10, 1}},
		{"limit 100", PageParams{2, 100}, 250, Meta{2, 100, 250, 3}},
		{"negative total clamps", PageParams{1, 25}, -5, Meta{1, 25, 0, 1}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := NewMeta(tt.p, tt.total); got != tt.want {
				t.Errorf("got %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestPageParamsOffset(t *testing.T) {
	tests := []struct {
		p    PageParams
		want int
	}{
		{PageParams{1, 25}, 0},
		{PageParams{2, 25}, 25},
		{PageParams{3, 100}, 200},
	}
	for _, tt := range tests {
		if got := tt.p.Offset(); got != tt.want {
			t.Errorf("PageParams%+v.Offset() = %d, want %d", tt.p, got, tt.want)
		}
	}
}

func TestPageNeverSerialisesNull(t *testing.T) {
	w := httptest.NewRecorder()
	Page[string](w, nil, NewMeta(PageParams{1, 25}, 0))

	var out map[string]json.RawMessage
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if string(out["data"]) != "[]" {
		t.Errorf("data = %s, want []", out["data"])
	}
}

func TestCollectionNeverSerialisesNull(t *testing.T) {
	w := httptest.NewRecorder()
	Collection[int](w, nil)
	if got := w.Body.String(); got != "{\"data\":[]}\n" {
		t.Errorf("got %q, want {\"data\":[]}", got)
	}
}
