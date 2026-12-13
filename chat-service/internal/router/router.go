package router

import (
	"log/slog"
	"net/http"
	"reflect"

	"reallive/chat-service/internal/apperror"
	"reallive/chat-service/internal/httpapi"
)

// Deps groups the handlers and checks required to construct the HTTP router.
type Deps struct {
	AllowedOrigins []string
	History        httpapi.HistoryProvider
	Database       httpapi.DatabaseChecker
	Redis          httpapi.RedisPinger
	WSHandler      http.Handler
}

// New builds the chat-service HTTP ServeMux wrapped with CORS and panic recovery.
func New(deps Deps) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /chat/api/streams/{sessionId}/messages", httpapi.NewHistoryHandler(deps.History))
	mux.HandleFunc("GET /internal/health/live", httpapi.NewLiveHandler())
	mux.HandleFunc("GET /internal/health/ready", httpapi.NewReadyHandler(deps.Database, deps.Redis))
	if deps.WSHandler != nil {
		mux.Handle("GET /chat/ws", deps.WSHandler)
	}

	return recoverMiddleware(httpapi.CORSMiddleware(deps.AllowedOrigins, mux))
}

// recoverMiddleware catches panics without logging request headers, cookies, JWTs, or bodies.
// It passes ResponseWriter through unmodified so WebSocket hijacking continues to work.
func recoverMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if rec := recover(); rec != nil {
				errorType := "unknown"
				if t := reflect.TypeOf(rec); t != nil {
					errorType = t.String()
				}
				slog.Error("chat request failed", "event", "chat.request.failed", "errorType", errorType)
				httpapi.WriteProblem(w, apperror.Unavailable())
			}
		}()
		next.ServeHTTP(w, r)
	})
}
