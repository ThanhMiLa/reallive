package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"reallive/chat-service/internal/apperror"
	"reallive/chat-service/internal/chat"
	"reallive/chat-service/internal/cursor"
)

type stubHistory struct {
	fn func(ctx context.Context, cookieHeader, rawSessionID string, query chat.HistoryQuery) (chat.HistoryPage, error)
}

func (s *stubHistory) History(ctx context.Context, cookieHeader, rawSessionID string, query chat.HistoryQuery) (chat.HistoryPage, error) {
	return s.fn(ctx, cookieHeader, rawSessionID, query)
}

type stubDB struct{ err error }

func (s *stubDB) Ready(_ context.Context) error { return s.err }

type stubRedis struct{ err error }

func (s *stubRedis) Ping(_ context.Context) error { return s.err }

func TestHistoryHandlerEnvelopeMultiCookieAndCORS(t *testing.T) {
	sessionID := uuid.NewString()
	newer := cursor.Encode(sessionID, 0)

	var gotCookie string
	var gotQuery chat.HistoryQuery
	mux := http.NewServeMux()
	mux.HandleFunc("GET /chat/api/streams/{sessionId}/messages", NewHistoryHandler(&stubHistory{
		fn: func(_ context.Context, cookie, id string, query chat.HistoryQuery) (chat.HistoryPage, error) {
			gotCookie = cookie
			gotQuery = query
			assert.Equal(t, sessionID, id)
			return chat.HistoryPage{
				Items:       []chat.Message{},
				OlderCursor: nil,
				NewerCursor: &newer,
				HasOlder:    false,
				HasNewer:    false,
				Watermark:   newer,
			}, nil
		},
	}))
	handler := CORSMiddleware([]string{"http://localhost:5173"}, mux)

	req := httptest.NewRequest(http.MethodGet, "/chat/api/streams/"+sessionID+"/messages?through="+newer, nil)
	req.Header.Set("Origin", "http://localhost:5173")
	req.Header.Set("Cookie", "access_token=abc")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
	assert.Equal(t, "http://localhost:5173", rec.Header().Get("Access-Control-Allow-Origin"))
	assert.Equal(t, "true", rec.Header().Get("Access-Control-Allow-Credentials"))
	assert.Contains(t, rec.Header().Get("Vary"), "Origin")
	assert.Equal(t, "access_token=abc", gotCookie)
	require.NotNil(t, gotQuery.Through)
	assert.Equal(t, newer, *gotQuery.Through)

	var body map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	assert.Equal(t, float64(200), body["status"])
	assert.Equal(t, float64(1000), body["code"])
	assert.Equal(t, "Chat history retrieved", body["message"])
	result := body["result"].(map[string]any)
	assert.Equal(t, []any{}, result["items"])

	// Multiple Cookie headers (HTTP/2 style) are joined with "; ".
	multiReq := httptest.NewRequest(http.MethodGet, "/chat/api/streams/"+sessionID+"/messages", nil)
	multiReq.Header.Add("Cookie", "theme=dark")
	multiReq.Header.Add("Cookie", "access_token=second-header")
	multiRec := httptest.NewRecorder()
	handler.ServeHTTP(multiRec, multiReq)
	assert.Equal(t, http.StatusOK, multiRec.Code)
	assert.Equal(t, "theme=dark; access_token=second-header", gotCookie)
}

func TestHealthHandlers(t *testing.T) {
	db := &stubDB{}
	redis := &stubRedis{}

	live := NewLiveHandler()
	ready := NewReadyHandler(db, redis)

	rec := httptest.NewRecorder()
	live.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/internal/health/live", nil))
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.JSONEq(t, `{"status":"up"}`, rec.Body.String())

	rec = httptest.NewRecorder()
	ready.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/internal/health/ready", nil))
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.JSONEq(t, `{"status":"up"}`, rec.Body.String())

	db.err = errors.New("missing index")
	rec = httptest.NewRecorder()
	ready.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/internal/health/ready", nil))
	assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
	var problem apperror.HTTPProblem
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &problem))
	assert.Equal(t, apperror.CodeUnavailable, problem.Code)
	assert.True(t, problem.Retryable)
}
