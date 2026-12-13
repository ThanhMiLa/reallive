package ws

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/coder/websocket"

	"reallive/chat-service/internal/apperror"
	"reallive/chat-service/internal/chat"
)

// Handler upgrades authenticated, origin-validated HTTP requests on /chat/ws to WebSocket connections.
type Handler struct {
	allowedOrigins []string
	auth           Authenticator
	hub            *Hub
}

// NewHandler creates a WebSocket HTTP upgrade handler.
func NewHandler(allowedOrigins []string, authenticator Authenticator, hub *Hub) *Handler {
	return &Handler{
		allowedOrigins: allowedOrigins,
		auth:           authenticator,
		hub:            hub,
	}
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	origin := r.Header.Get("Origin")
	if origin == "" || !slices.Contains(h.allowedOrigins, origin) {
		writeHTTPProblem(w, apperror.New(apperror.CodeForbidden, 403, "Origin is not allowed", false))
		return
	}

	cookieHeader := strings.Join(r.Header.Values("Cookie"), "; ")
	principal, err := h.auth.Authenticate(r.Context(), cookieHeader)
	if err != nil {
		writeHTTPProblem(w, err)
		return
	}

	if h.hub.IsClosed() {
		writeHTTPProblem(w, apperror.Unavailable())
		return
	}

	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		// Safe because Origin was strictly validated against cfg.AllowedOrigins above.
		InsecureSkipVerify: true,
	})
	if err != nil {
		return
	}
	conn.SetReadLimit(MaxInboundBytes)

	h.hub.ServeClient(conn, principal)
}

func writeHTTPProblem(w http.ResponseWriter, err error) {
	problem := apperror.ToProblem(err)
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(problem.Status)
	_ = json.NewEncoder(w).Encode(apperror.HTTPProblem{
		Code:      problem.Code,
		Status:    problem.Status,
		Message:   problem.Message,
		Retryable: problem.Retryable,
		Result:    nil,
		Timestamp: chat.FormatTimestamp(time.Now()),
	})
}
