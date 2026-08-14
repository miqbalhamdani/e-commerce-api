// Package web holds everything HTTP: the error envelope, decoding, responses,
// identity, middleware and rate limiting. It imports db, never the reverse.
package web

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"github.com/escape/e-commerce-api/db"
)

// ErrorCode is the machine-readable code in the error envelope.
type ErrorCode string

const (
	CodeValidation      ErrorCode = "VALIDATION_ERROR"
	CodeUnauthenticated ErrorCode = "UNAUTHENTICATED"
	CodePlanLimit       ErrorCode = "PLAN_LIMIT_REACHED"
	CodeForbidden       ErrorCode = "FORBIDDEN"
	// CodeFeatureDisabled is a 403 with details {feature} or {feature, field}.
	// It is NOT a 404 (masking would hide misconfiguration during support work,
	// and module existence is public) and NOT a 402 (it must never reach the
	// client's plan-limit/upgrade path — FEAT-T12). See web/feature.go.
	CodeFeatureDisabled ErrorCode = "FEATURE_DISABLED"
	// The three 403s the platform layer adds. All three are FORBIDDEN-class but
	// carry their own code so a client can branch without parsing a message.
	//
	// ORG_SUSPENDED and IMPERSONATION_READ_ONLY are raised by db at the
	// TRANSACTION level (SET TRANSACTION READ ONLY -> SQLSTATE 25006), and by
	// web.Tenant up front for non-safe methods so the common case gets a clean
	// early 403. The database guard is the thing that catches the case nobody
	// thought of.
	CodeOrgSuspended           ErrorCode = "ORG_SUSPENDED"
	CodeImpersonationReadOnly  ErrorCode = "IMPERSONATION_READ_ONLY"
	CodeImpersonationForbidden ErrorCode = "IMPERSONATION_FORBIDDEN"
	CodeFeatureInUse           ErrorCode = "FEATURE_IN_USE"
	CodeNotFound               ErrorCode = "NOT_FOUND"
	CodeConflict               ErrorCode = "CONFLICT"
	CodeRateLimited            ErrorCode = "RATE_LIMITED"
	CodeUnavailable            ErrorCode = "UNAVAILABLE"
	CodeInternal               ErrorCode = "INTERNAL"
)

// FieldIssue is one entry in a VALIDATION_ERROR details array.
type FieldIssue struct {
	Field string `json:"field"`
	Issue string `json:"issue"`
}

// APIError is the only error type handlers render directly.
type APIError struct {
	Status  int       `json:"-"`
	Code    ErrorCode `json:"code"`
	Message string    `json:"message"`
	Details any       `json:"details,omitempty"`

	cause error
}

func (e *APIError) Error() string {
	if e.cause != nil {
		return fmt.Sprintf("%s: %s: %v", e.Code, e.Message, e.cause)
	}
	return fmt.Sprintf("%s: %s", e.Code, e.Message)
}

func (e *APIError) Unwrap() error { return e.cause }

// envelope is the wire shape: {"error": {...}}.
type envelope struct {
	Error *APIError `json:"error"`
}

// ---------------------------------------------------------------------------
// Constructors
// ---------------------------------------------------------------------------

// Validation builds a 400. issues may be empty.
func Validation(msg string, issues ...FieldIssue) *APIError {
	e := &APIError{Status: http.StatusBadRequest, Code: CodeValidation, Message: msg}
	if len(issues) > 0 {
		e.Details = issues
	}
	return e
}

// Unauthenticated builds a 401.
func Unauthenticated(msg string) *APIError {
	if msg == "" {
		msg = "Authentication required."
	}
	return &APIError{Status: http.StatusUnauthorized, Code: CodeUnauthenticated, Message: msg}
}

// PlanLimitDetails is the 402 details object.
type PlanLimitDetails struct {
	Resource string `json:"resource"`
	Used     int    `json:"used"`
	Limit    *int   `json:"limit"`
	Plan     string `json:"plan"`
}

// PlanLimit builds a 402. limit == nil means unlimited (should not trip).
func PlanLimit(resource string, used int, limit *int, planCode string) *APIError {
	return &APIError{
		Status:  http.StatusPaymentRequired,
		Code:    CodePlanLimit,
		Message: "You have reached the limit for your plan.",
		Details: PlanLimitDetails{Resource: resource, Used: used, Limit: limit, Plan: planCode},
	}
}

// Forbidden builds a 403 with no details.
func Forbidden(msg string) *APIError {
	if msg == "" {
		msg = "You don't have permission to do that."
	}
	return &APIError{Status: http.StatusForbidden, Code: CodeForbidden, Message: msg}
}

// ForbiddenWith builds a 403 carrying a details object, e.g.
// {"issue":"csrf_invalid"} or {"required_roles":["admin"]}.
func ForbiddenWith(msg string, details any) *APIError {
	e := Forbidden(msg)
	e.Details = details
	return e
}

// OrgSuspended builds the 403 a suspended organization gets on every mutation.
// Reads keep working: suspension blocks writes, it does not lock a customer out
// of their own data.
func OrgSuspended() *APIError {
	return &APIError{
		Status:  http.StatusForbidden,
		Code:    CodeOrgSuspended,
		Message: "This organization is suspended. Contact support.",
		Details: map[string]any{"issue": "org_suspended"},
	}
}

// ImpersonationReadOnly builds the 403 a write gets inside a support session
// that has not been escalated. Escalation is a separate, Owner-only, separately
// audited act.
func ImpersonationReadOnly(impID string) *APIError {
	details := map[string]any{"issue": "impersonation_read_only"}
	if impID != "" {
		details["impersonation_id"] = impID
	}
	return &APIError{
		Status:  http.StatusForbidden,
		Code:    CodeImpersonationReadOnly,
		Message: "This support session is read-only.",
		Details: details,
	}
}

// ImpersonationForbidden builds the 403 for the governance deny-list: the levers
// by which a support session could lock the real owner out of their own account.
// It applies to EVERY impersonated session regardless of role or writability.
func ImpersonationForbidden() *APIError {
	return &APIError{
		Status:  http.StatusForbidden,
		Code:    CodeImpersonationForbidden,
		Message: "This action is not available during a support session.",
		Details: map[string]any{"issue": "impersonation_forbidden"},
	}
}

// FeatureInUse builds the 409 the platform console renders when disabling a
// module that is still in use. There is no force flag anywhere.
func FeatureInUse(msg, key string, count int) *APIError {
	return &APIError{
		Status:  http.StatusConflict,
		Code:    CodeFeatureInUse,
		Message: msg,
		Details: map[string]any{"feature": key, "product_count": count},
	}
}

// NotFound builds a 404. resource is used only to shape the message.
func NotFound(resource string) *APIError {
	if resource == "" {
		resource = "Resource"
	}
	return &APIError{
		Status:  http.StatusNotFound,
		Code:    CodeNotFound,
		Message: resource + " not found.",
	}
}

// Conflict builds a 409.
func Conflict(msg string, details any) *APIError {
	return &APIError{Status: http.StatusConflict, Code: CodeConflict, Message: msg, Details: details}
}

// RateLimited builds a 429.
func RateLimited(retryAfter int) *APIError {
	return &APIError{
		Status:  http.StatusTooManyRequests,
		Code:    CodeRateLimited,
		Message: "Too many requests. Please try again shortly.",
		Details: map[string]int{"retry_after": retryAfter},
	}
}

// Unavailable builds a 503.
func Unavailable() *APIError {
	return &APIError{
		Status:  http.StatusServiceUnavailable,
		Code:    CodeUnavailable,
		Message: "Service temporarily unavailable.",
	}
}

// Internal builds a 500 that hides the cause from the client. The cause is
// logged with the request id by Error/ErrorFrom.
func Internal(err error) *APIError {
	return &APIError{
		Status:  http.StatusInternalServerError,
		Code:    CodeInternal,
		Message: "Something went wrong.",
		cause:   err,
	}
}

// ---------------------------------------------------------------------------
// Rendering
// ---------------------------------------------------------------------------

// ErrorFrom maps any error to the canonical envelope, in this order:
//
//	*APIError                -> as-is
//	db.ErrNoTenant           -> 401
//	pgx.ErrNoRows            -> 404
//	23505 unique violation   -> 409 {field, issue:"already_exists"}
//	23503 fk violation       -> 409
//	context.DeadlineExceeded -> 503
//	anything else            -> 500 INTERNAL, cause logged only
func ErrorFrom(w http.ResponseWriter, r *http.Request, err error) {
	writeAPIError(w, r, toAPIError(err))
}

// Error renders err with an explicit status. Use when the status is known and
// the error is not already an *APIError.
func Error(w http.ResponseWriter, r *http.Request, status int, err error) {
	apiErr := toAPIError(err)
	apiErr.Status = status
	writeAPIError(w, r, apiErr)
}

func toAPIError(err error) *APIError {
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return apiErr
	}
	switch {
	case errors.Is(err, db.ErrNoTenant):
		return Unauthenticated("No organization context.")
	case errors.Is(err, db.ErrOrgSuspended):
		return OrgSuspended()
	case errors.Is(err, db.ErrImpersonationReadOnly):
		return ImpersonationReadOnly("")
	case db.IsNoRows(err):
		return NotFound("Resource")
	case db.IsUniqueViolation(err, ""):
		return Conflict("That value is already in use.",
			[]FieldIssue{{Field: constraintField(db.ConstraintName(err)), Issue: "already_exists"}})
	case db.IsForeignKeyViolation(err):
		return Conflict("Referenced record does not exist.",
			[]FieldIssue{{Field: constraintField(db.ConstraintName(err)), Issue: "invalid_reference"}})
	case errors.Is(err, context.DeadlineExceeded):
		return Unavailable()
	default:
		return Internal(err)
	}
}

// constraintField turns "users_email_key" into "email" on a best-effort basis.
func constraintField(name string) string {
	if name == "" {
		return ""
	}
	trimmed := name
	for _, suffix := range []string{"_key", "_idx", "_unique", "_fkey"} {
		if strings.HasSuffix(trimmed, suffix) {
			trimmed = strings.TrimSuffix(trimmed, suffix)
			break
		}
	}
	if i := strings.IndexByte(trimmed, '_'); i >= 0 && i+1 < len(trimmed) {
		return trimmed[i+1:]
	}
	return trimmed
}

func writeAPIError(w http.ResponseWriter, r *http.Request, e *APIError) {
	reqID := RequestIDOf(r.Context())

	if e.Status >= 500 {
		slog.ErrorContext(r.Context(), "request failed",
			"request_id", reqID, "method", r.Method, "path", r.URL.Path,
			"status", e.Status, "error", e.Error())
		if e.Details == nil && reqID != "" {
			e.Details = map[string]string{"request_id": reqID}
		}
	}

	if e.Status == http.StatusTooManyRequests {
		if d, ok := e.Details.(map[string]int); ok {
			w.Header().Set("Retry-After", strconv.Itoa(d["retry_after"]))
		}
	}

	// Never leak the cause.
	out := &APIError{Code: e.Code, Message: e.Message, Details: e.Details}
	JSON(w, e.Status, envelope{Error: out})
}
