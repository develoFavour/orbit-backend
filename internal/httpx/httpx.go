// Package httpx holds the HTTP conventions shared by every ORBIT handler:
// the JSON envelope, the error shape and strict request decoding.
package httpx

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/develoFavour/orbit-backend/internal/reqctx"
)

// Error is an API error with a stable machine code (design §8.5).
type Error struct {
	Status  int
	Code    string
	Message string
}

func (e *Error) Error() string { return e.Code + ": " + e.Message }

// E builds an API error.
func E(status int, code, message string) *Error {
	return &Error{Status: status, Code: code, Message: message}
}

type errorResponse struct {
	Error errorBody `json:"error"`
}

type errorBody struct {
	Code      string `json:"code"`
	Message   string `json:"message"`
	RequestID string `json:"request_id,omitempty"`
}

// WriteError writes the JSON error envelope (design §8.5). The request id is
// attached so the client can quote it when reporting a problem.
func WriteError(w http.ResponseWriter, r *http.Request, status int, code, message string) {
	Write(w, status, errorResponse{Error: errorBody{
		Code:      code,
		Message:   message,
		RequestID: reqctx.RequestID(r.Context()),
	}})
}

// WriteErr maps an error to its response: a *Error keeps its status and code,
// anything else becomes a generic 500 so internal details never leak.
func WriteErr(w http.ResponseWriter, r *http.Request, err error) {
	var apiErr *Error
	if errors.As(err, &apiErr) {
		WriteError(w, r, apiErr.Status, apiErr.Code, apiErr.Message)
		return
	}
	WriteError(w, r, http.StatusInternalServerError, "INTERNAL", "internal server error")
}

// Write marshals first so a marshalling failure can still become a clean 500
// instead of a truncated 200.
func Write(w http.ResponseWriter, status int, body any) {
	payload, err := json.Marshal(body)
	if err != nil {
		http.Error(w, `{"error":{"code":"INTERNAL","message":"failed to encode response"}}`, http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(payload)
}

const maxBodyBytes = 1 << 20 // 1 MiB

// DecodeJSON reads exactly one JSON value from the request body into dst.
// Unknown fields are rejected, so a typo in a field name cannot be silently
// ignored. An empty body is an error: every mutating endpoint expects JSON.
func DecodeJSON(r *http.Request, dst any) error {
	body := http.MaxBytesReader(nil, r.Body, maxBodyBytes)
	dec := json.NewDecoder(body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		if errors.Is(err, io.EOF) {
			return E(http.StatusBadRequest, "INVALID_JSON", "request body must be a JSON object")
		}
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			return E(http.StatusRequestEntityTooLarge, "BODY_TOO_LARGE", "request body exceeds 1 MiB")
		}
		return E(http.StatusBadRequest, "INVALID_JSON", cleanJSONError(err))
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return E(http.StatusBadRequest, "INVALID_JSON", "request body must contain a single JSON object")
	}
	return nil
}

func cleanJSONError(err error) string {
	msg := err.Error()
	// json decoder errors start with "json: ..."; keep them readable but short.
	if strings.HasPrefix(msg, "json: unknown field ") {
		return "unknown field " + strings.TrimPrefix(msg, "json: unknown field ")
	}
	return fmt.Sprintf("malformed JSON: %s", msg)
}
