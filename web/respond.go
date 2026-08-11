package web

import (
	"encoding/json"
	"log/slog"
	"net/http"
)

// JSON writes v as JSON with the given status.
func JSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	if v == nil {
		return
	}
	if err := json.NewEncoder(w).Encode(v); err != nil {
		slog.Error("web: encode response", "error", err)
	}
}

// NoContent writes 204.
func NoContent(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusNoContent)
}

// Data wraps an unpaginated collection: {"data": [...]}.
type Data[T any] struct {
	Data []T `json:"data"`
}

// Collection writes {"data": [...]} with no meta. Use for unpaginated
// collections such as the category tree. Never emits null for data.
func Collection[T any](w http.ResponseWriter, items []T) {
	if items == nil {
		items = []T{}
	}
	JSON(w, http.StatusOK, Data[T]{Data: items})
}
