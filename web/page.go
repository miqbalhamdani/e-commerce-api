package web

import (
	"net/http"
	"strconv"
)

// AllowedLimits is the closed set of page sizes. Anything else is a 400.
var AllowedLimits = []int{25, 50, 100}

const (
	DefaultPage  = 1
	DefaultLimit = 25
)

// Meta is the pagination block of a paginated response.
type Meta struct {
	Page       int `json:"page"`
	Limit      int `json:"limit"`
	Total      int `json:"total"`
	TotalPages int `json:"total_pages"`
}

// List is the full paginated envelope.
type List[T any] struct {
	Data []T  `json:"data"`
	Meta Meta `json:"meta"`
}

// PageParams are the parsed ?page= and ?limit= values.
type PageParams struct {
	Page  int
	Limit int
}

// Offset is the SQL OFFSET for these params.
func (p PageParams) Offset() int { return (p.Page - 1) * p.Limit }

// ParsePage reads ?page and ?limit. page defaults to 1 and must be >= 1;
// limit defaults to 25 and must be one of AllowedLimits.
func ParsePage(r *http.Request) (PageParams, error) {
	p := PageParams{Page: DefaultPage, Limit: DefaultLimit}
	q := r.URL.Query()

	if raw := q.Get("page"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 {
			return p, Validation("Invalid pagination parameters.",
				FieldIssue{Field: "page", Issue: "must_be_positive_integer"})
		}
		p.Page = n
	}

	if raw := q.Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil {
			return p, Validation("Invalid pagination parameters.",
				FieldIssue{Field: "limit", Issue: "unsupported_value"})
		}
		ok := false
		for _, allowed := range AllowedLimits {
			if n == allowed {
				ok = true
				break
			}
		}
		if !ok {
			return p, Validation("Invalid pagination parameters.",
				FieldIssue{Field: "limit", Issue: "unsupported_value"})
		}
		p.Limit = n
	}

	return p, nil
}

// NewMeta builds the meta block. total_pages is at least 1.
func NewMeta(p PageParams, total int) Meta {
	if total < 0 {
		total = 0
	}
	totalPages := (total + p.Limit - 1) / p.Limit
	if totalPages < 1 {
		totalPages = 1
	}
	return Meta{Page: p.Page, Limit: p.Limit, Total: total, TotalPages: totalPages}
}

// Page writes 200 {"data": [...], "meta": {...}}. data is never null.
func Page[T any](w http.ResponseWriter, data []T, m Meta) {
	if data == nil {
		data = []T{}
	}
	JSON(w, http.StatusOK, List[T]{Data: data, Meta: m})
}
