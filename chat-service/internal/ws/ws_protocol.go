package ws

import (
	"bytes"
	"encoding/json"

	"reallive/chat-service/internal/apperror"
)

const (
	EventJoin    = "chat:join"
	EventLeave   = "chat:leave"
	EventSend    = "chat:send"
	EventMessage = "chat:message"

	MaxInboundBytes = 16384
	MaxAckIDLength  = 64
)

// InboundFrame is the client-to-server WebSocket JSON envelope.
type InboundFrame struct {
	ID    string          `json:"id"`
	Event string          `json:"event"`
	Data  json.RawMessage `json:"data"`
}

// AckSuccessFrame is the server-to-client ACK envelope for a successful operation.
type AckSuccessFrame struct {
	ID   string `json:"id"`
	Ack  bool   `json:"ack"`
	OK   bool   `json:"ok"`
	Data any    `json:"data"`
}

// AckErrorFrame is the server-to-client ACK envelope for a failed operation.
type AckErrorFrame struct {
	ID    string           `json:"id"`
	Ack   bool             `json:"ack"`
	OK    bool             `json:"ok"`
	Error apperror.Problem `json:"error"`
}

// EventFrame is a server-to-client push event frame.
type EventFrame struct {
	Event string `json:"event"`
	Data  any    `json:"data"`
}

// JoinResult is the ACK payload returned for chat:join.
type JoinResult struct {
	SessionID string `json:"sessionId"`
	CanRead   bool   `json:"canRead"`
	CanSend   bool   `json:"canSend"`
	Watermark string `json:"watermark"`
}

func decodeObject(raw json.RawMessage) (map[string]json.RawMessage, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, false
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &obj); err != nil || obj == nil {
		return nil, false
	}
	return obj, true
}

func decodeStringField(obj map[string]json.RawMessage, key string) (string, bool) {
	raw, ok := obj[key]
	if !ok {
		return "", false
	}
	var val string
	if err := json.Unmarshal(raw, &val); err != nil {
		return "", false
	}
	return val, true
}
