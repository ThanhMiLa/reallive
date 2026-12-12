package httpapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"

	"reallive/media-worker/internal/contract"
)

type errorBodyProvider interface {
	ErrorBody() contract.ErrorBody
}

type apiError struct {
	statusCode int
	code       string
	message    string
	details    []string
}

func (e *apiError) Error() string {
	return fmt.Sprintf("%d %s: %s", e.statusCode, e.code, e.message)
}

func (e *apiError) ErrorBody() contract.ErrorBody {
	return contract.ErrorBody{
		StatusCode: e.statusCode,
		Code:       e.code,
		Message:    e.message,
		Details:    e.details,
	}
}

func newAPIError(statusCode int, code, message string, details []string) *apiError {
	return &apiError{
		statusCode: statusCode,
		code:       code,
		message:    message,
		details:    details,
	}
}

func writeJSON(w http.ResponseWriter, statusCode int, body any) {
	payload, err := json.Marshal(body)
	if err != nil {
		slog.Error("failed to marshal JSON response")
		fallback := contract.ErrorBody{
			StatusCode: http.StatusInternalServerError,
			Code:       "INTERNAL_ERROR",
			Message:    "Internal server error",
		}
		payload, _ = json.Marshal(fallback)
		statusCode = http.StatusInternalServerError
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(statusCode)
	_, _ = w.Write(payload)
}

func writeError(w http.ResponseWriter, err error) {
	var provider errorBodyProvider
	if errors.As(err, &provider) {
		body := provider.ErrorBody()
		writeJSON(w, body.StatusCode, body)
		return
	}

	slog.Error("unhandled HTTP error", "errorType", fmt.Sprintf("%T", err))
	writeJSON(w, http.StatusInternalServerError, contract.ErrorBody{
		StatusCode: http.StatusInternalServerError,
		Code:       "INTERNAL_ERROR",
		Message:    "Internal server error",
	})
}
