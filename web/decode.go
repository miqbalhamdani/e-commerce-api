package web

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"reflect"
	"strings"

	"github.com/go-playground/validator/v10"
)

// MaxBodyBytes caps every JSON request body at 1 MiB. Bulk data goes to object
// storage, never through the API.
const MaxBodyBytes int64 = 1 << 20

var validate = newValidator()

func newValidator() *validator.Validate {
	v := validator.New(validator.WithRequiredStructEnabled())
	// Use the json tag as the field name in error details.
	v.RegisterTagNameFunc(func(fld reflect.StructField) string {
		name := strings.SplitN(fld.Tag.Get("json"), ",", 2)[0]
		if name == "-" || name == "" {
			return fld.Name
		}
		return name
	})
	return v
}

// Validator exposes the shared validator so features can register custom rules
// at init time.
func Validator() *validator.Validate { return validate }

// Decode reads and validates a JSON request body into dst.
//
// It enforces a 1 MiB cap, rejects unknown fields, rejects trailing content,
// then runs go-playground/validator over the struct tags. Every failure comes
// back as a ready-made 400 *APIError with per-field issues.
func Decode(r *http.Request, dst any) error {
	if r.Body == nil {
		return Validation("A JSON body is required.")
	}
	if ct := r.Header.Get("Content-Type"); ct != "" {
		if mt := strings.TrimSpace(strings.SplitN(ct, ";", 2)[0]); mt != "application/json" {
			return Validation("Content-Type must be application/json.",
				FieldIssue{Field: "Content-Type", Issue: "unsupported_media_type"})
		}
	}

	r.Body = http.MaxBytesReader(nil, r.Body, MaxBodyBytes)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()

	if err := dec.Decode(dst); err != nil {
		return decodeError(err)
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return Validation("Body must contain a single JSON object.")
	}

	return Validate(dst)
}

// Validate runs the shared validator over an already-populated struct.
func Validate(dst any) error {
	if err := validate.Struct(dst); err != nil {
		var invalid *validator.InvalidValidationError
		if errors.As(err, &invalid) {
			return Internal(err)
		}
		var verrs validator.ValidationErrors
		if errors.As(err, &verrs) {
			issues := make([]FieldIssue, 0, len(verrs))
			for _, fe := range verrs {
				issues = append(issues, FieldIssue{Field: fe.Field(), Issue: issueFor(fe)})
			}
			return Validation("The submitted data is invalid.", issues...)
		}
		return Validation("The submitted data is invalid.")
	}
	return nil
}

func issueFor(fe validator.FieldError) string {
	switch fe.Tag() {
	case "required":
		return "required"
	case "email":
		return "invalid_email"
	case "min":
		return "too_short"
	case "max":
		return "too_long"
	case "gte", "gt":
		return "too_small"
	case "lte", "lt":
		return "too_large"
	case "oneof":
		return "unsupported_value"
	case "uuid", "uuid4", "uuid7":
		return "invalid_uuid"
	case "url":
		return "invalid_url"
	default:
		return fe.Tag()
	}
}

func decodeError(err error) error {
	var syntaxErr *json.SyntaxError
	var typeErr *json.UnmarshalTypeError
	var maxErr *http.MaxBytesError

	switch {
	case errors.As(err, &maxErr):
		return Validation("Request body is too large.",
			FieldIssue{Field: "body", Issue: "too_large"})
	case errors.As(err, &syntaxErr):
		return Validation("Request body is not valid JSON.",
			FieldIssue{Field: "body", Issue: "malformed_json"})
	case errors.As(err, &typeErr):
		field := typeErr.Field
		if field == "" {
			field = "body"
		}
		return Validation("Request body has a field of the wrong type.",
			FieldIssue{Field: field, Issue: "invalid_type"})
	case errors.Is(err, io.EOF):
		return Validation("A JSON body is required.",
			FieldIssue{Field: "body", Issue: "required"})
	case strings.HasPrefix(err.Error(), "json: unknown field "):
		name := strings.Trim(strings.TrimPrefix(err.Error(), "json: unknown field "), `"`)
		return Validation("Request body contains an unknown field.",
			FieldIssue{Field: name, Issue: "unknown_field"})
	default:
		return Validation("Request body could not be read.",
			FieldIssue{Field: "body", Issue: "malformed_json"})
	}
}
