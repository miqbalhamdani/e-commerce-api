package web

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/escape/e-commerce-api/db"
)

func TestErrorFromMapping(t *testing.T) {
	limit := 50
	tests := []struct {
		name       string
		err        error
		wantStatus int
		wantCode   ErrorCode
	}{
		{"api error passes through", Validation("bad"), 400, CodeValidation},
		{"unauthenticated", Unauthenticated(""), 401, CodeUnauthenticated},
		{"plan limit", PlanLimit("products", 50, &limit, "free"), 402, CodePlanLimit},
		{"forbidden", Forbidden(""), 403, CodeForbidden},
		{"not found", NotFound("Product"), 404, CodeNotFound},
		{"conflict", Conflict("dupe", nil), 409, CodeConflict},
		{"rate limited", RateLimited(30), 429, CodeRateLimited},

		{"no tenant becomes 401", db.ErrNoTenant, 401, CodeUnauthenticated},
		{"no rows becomes 404", pgx.ErrNoRows, 404, CodeNotFound},
		{"unique violation becomes 409",
			&pgconn.PgError{Code: "23505", ConstraintName: "products_sku_key"}, 409, CodeConflict},
		{"fk violation becomes 409",
			&pgconn.PgError{Code: "23503", ConstraintName: "products_category_id_fkey"}, 409, CodeConflict},
		{"deadline becomes 503", context.DeadlineExceeded, 503, CodeUnavailable},
		{"unknown becomes 500", errors.New("boom"), 500, CodeInternal},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			r := httptest.NewRequest(http.MethodGet, "/v1/x", nil)
			ErrorFrom(w, r, tt.err)

			if w.Code != tt.wantStatus {
				t.Errorf("status = %d, want %d", w.Code, tt.wantStatus)
			}
			var body struct {
				Error struct {
					Code    ErrorCode `json:"code"`
					Message string    `json:"message"`
					Details any       `json:"details"`
				} `json:"error"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
				t.Fatalf("decode: %v (%s)", err, w.Body.String())
			}
			if body.Error.Code != tt.wantCode {
				t.Errorf("code = %s, want %s", body.Error.Code, tt.wantCode)
			}
			if body.Error.Message == "" {
				t.Error("message must never be empty")
			}
		})
	}
}

func TestInternalNeverLeaksCause(t *testing.T) {
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "/v1/x", nil)
	ErrorFrom(w, r, errors.New("connection to 10.0.0.5:5432 refused, password=hunter2"))

	body := w.Body.String()
	if got := w.Code; got != 500 {
		t.Fatalf("status = %d, want 500", got)
	}
	for _, secret := range []string{"hunter2", "10.0.0.5", "refused"} {
		if contains(body, secret) {
			t.Errorf("500 body leaked %q: %s", secret, body)
		}
	}
	if !contains(body, "Something went wrong.") {
		t.Errorf("want the fixed 500 message, got %s", body)
	}
}

func TestRateLimitedSetsRetryAfter(t *testing.T) {
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "/v1/x", nil)
	ErrorFrom(w, r, RateLimited(42))

	if got := w.Header().Get("Retry-After"); got != "42" {
		t.Errorf("Retry-After = %q, want 42", got)
	}
}

func TestConstraintField(t *testing.T) {
	tests := []struct{ in, want string }{
		{"users_email_key", "email"},
		{"products_sku_key", "sku"},
		{"products_category_id_fkey", "category_id"},
		{"", ""},
	}
	for _, tt := range tests {
		if got := constraintField(tt.in); got != tt.want {
			t.Errorf("constraintField(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func contains(haystack, needle string) bool {
	return len(needle) > 0 && len(haystack) >= len(needle) &&
		(func() bool {
			for i := 0; i+len(needle) <= len(haystack); i++ {
				if haystack[i:i+len(needle)] == needle {
					return true
				}
			}
			return false
		})()
}
