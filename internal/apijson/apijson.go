// Package apijson writes JSON answers and the Java service's error body. It
// imports nothing of the service, so the route packages of qits-3347 can use
// it while internal/app holds them.
package apijson

import (
	"encoding/json"
	"net/http"
)

// Problem is the error body, the Java service's ApiError: a message, and a
// code where the refusal has a name. It has app.Problem's shape.
type Problem struct {
	Message string `json:"message"`
	Code    string `json:"code,omitempty"`
}

// Write writes v as a JSON answer with status.
func Write(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
