package httpapi

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"reallive/chat-service/internal/apperror"
	"reallive/chat-service/internal/chat"
)

// HistoryProvider retrieves authenticated, authorized chat history pages.
type HistoryProvider interface {
	History(ctx context.Context, cookieHeader, rawSessionID string, query chat.HistoryQuery) (chat.HistoryPage, error)
}

type historyEnvelope struct {
	Status    int              `json:"status"`
	Code      int              `json:"code"`
	Message   string           `json:"message"`
	Result    chat.HistoryPage `json:"result"`
	Timestamp string           `json:"timestamp"`
}

// NewHistoryHandler constructs the HTTP handler for GET /chat/api/streams/{sessionId}/messages.
func NewHistoryHandler(svc HistoryProvider) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")

		query, err := parseHistoryQuery(r.URL.Query())
		if err != nil {
			WriteProblem(w, err)
			return
		}

		sessionID := r.PathValue("sessionId")
		cookieHeader := strings.Join(r.Header.Values("Cookie"), "; ")
		page, err := svc.History(r.Context(), cookieHeader, sessionID, query)
		if err != nil {
			WriteProblem(w, err)
			return
		}

		writeJSON(w, http.StatusOK, historyEnvelope{
			Status:    200,
			Code:      1000,
			Message:   "Chat history retrieved",
			Result:    page,
			Timestamp: chat.FormatTimestamp(time.Now()),
		})
	}
}

func parseHistoryQuery(values url.Values) (chat.HistoryQuery, error) {
	before, err := optionalSingleParam(values, "before")
	if err != nil {
		return chat.HistoryQuery{}, err
	}
	after, err := optionalSingleParam(values, "after")
	if err != nil {
		return chat.HistoryQuery{}, err
	}
	through, err := optionalSingleParam(values, "through")
	if err != nil {
		return chat.HistoryQuery{}, err
	}
	return chat.HistoryQuery{
		Before:  before,
		After:   after,
		Through: through,
	}, nil
}

func optionalSingleParam(values url.Values, key string) (*string, error) {
	if !values.Has(key) {
		return nil, nil
	}
	entries := values[key]
	if len(entries) != 1 {
		return nil, apperror.Invalid("Invalid cursor")
	}
	val := entries[0]
	return &val, nil
}

// WriteProblem encodes err into the standard HTTP problem envelope without leaking internals.
func WriteProblem(w http.ResponseWriter, err error) {
	if !apperror.IsChatError(err) {
		slog.Error("chat request failed", "event", "chat.request.failed")
	}
	problem := apperror.ToProblem(err)
	writeJSON(w, problem.Status, apperror.HTTPProblem{
		Code:      problem.Code,
		Status:    problem.Status,
		Message:   problem.Message,
		Retryable: problem.Retryable,
		Result:    nil,
		Timestamp: chat.FormatTimestamp(time.Now()),
	})
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}
