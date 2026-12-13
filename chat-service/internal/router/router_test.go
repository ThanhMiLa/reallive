package router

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

func TestRouterRoutesCORSAndWebSocketMount(t *testing.T) {
	sessionID := uuid.NewString()
	newer := cursor.Encode(sessionID, 0)

	var gotCookie string
	var gotQuery chat.HistoryQuery
	wsHit := false

	h := New(Deps{
		AllowedOrigins: []string{"http://localhost:5173"},
		History: &stubHistory{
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
		},
		Database: &stubDB{},
		Redis:    &stubRedis{},
		WSHandler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			wsHit = true
			w.WriteHeader(http.StatusOK)
		}),
	})

	req := httptest.NewRequest(http.MethodGet, "/chat/api/streams/"+sessionID+"/messages?through="+newer, nil)
	req.Header.Set("Origin", "http://localhost:5173")
	req.Header.Set("Cookie", "access_token=abc")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
	assert.Equal(t, "http://localhost:5173", rec.Header().Get("Access-Control-Allow-Origin"))
	assert.Equal(t, "true", rec.Header().Get("Access-Control-Allow-Credentials"))
	assert.Contains(t, rec.Header().Get("Vary"), "Origin")
	assert.Equal(t, "access_token=abc", gotCookie)
	require.NotNil(t, gotQuery.Through)
	assert.Equal(t, newer, *gotQuery.Through)

	// OPTIONS preflight
	optReq := httptest.NewRequest(http.MethodOptions, "/chat/api/streams/"+sessionID+"/messages", nil)
	optReq.Header.Set("Origin", "http://localhost:5173")
	optRec := httptest.NewRecorder()
	h.ServeHTTP(optRec, optReq)
	assert.Equal(t, http.StatusNoContent, optRec.Code)
	assert.Equal(t, "http://localhost:5173", optRec.Header().Get("Access-Control-Allow-Origin"))

	// WebSocket route mount
	wsReq := httptest.NewRequest(http.MethodGet, "/chat/ws", nil)
	wsRec := httptest.NewRecorder()
	h.ServeHTTP(wsRec, wsReq)
	assert.True(t, wsHit)
	assert.Equal(t, http.StatusOK, wsRec.Code)
}

func TestRouterHealthAndPanicRecovery(t *testing.T) {
	db := &stubDB{}
	redis := &stubRedis{}

	h := New(Deps{
		AllowedOrigins: []string{"http://localhost:5173"},
		History: &stubHistory{
			fn: func(_ context.Context, _, _ string, _ chat.HistoryQuery) (chat.HistoryPage, error) {
				panic("unexpected panic")
			},
		},
		Database: db,
		Redis:    redis,
	})

	// Live
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/internal/health/live", nil))
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.JSONEq(t, `{"status":"up"}`, rec.Body.String())

	// Ready up
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/internal/health/ready", nil))
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.JSONEq(t, `{"status":"up"}`, rec.Body.String())

	// Ready down when DB fails
	db.err = errors.New("missing index")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/internal/health/ready", nil))
	assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
	var problem apperror.HTTPProblem
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &problem))
	assert.Equal(t, apperror.CodeUnavailable, problem.Code)
	assert.True(t, problem.Retryable)

	// Panic recovery returns 503 problem envelope
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/chat/api/streams/"+uuid.NewString()+"/messages", nil))
	assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &problem))
	assert.Equal(t, apperror.CodeUnavailable, problem.Code)
}
