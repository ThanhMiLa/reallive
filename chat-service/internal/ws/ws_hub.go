package ws

import (
	"context"
	"encoding/json"
	"log/slog"
	"sync"
	"time"

	"github.com/coder/websocket"

	"reallive/chat-service/internal/access"
	"reallive/chat-service/internal/apperror"
	"reallive/chat-service/internal/auth"
	"reallive/chat-service/internal/chat"
	"reallive/chat-service/internal/cursor"
	"reallive/chat-service/internal/roomqueue"
)

// Authenticator defines the auth methods required by Hub and Handler.
type Authenticator interface {
	Authenticate(ctx context.Context, cookieHeader string) (auth.Principal, error)
	Verify(ctx context.Context, token string) (auth.Principal, error)
}

// AccessManager defines the access check and cache invalidation methods required by Hub.
type AccessManager interface {
	Require(ctx context.Context, sessionID, userID string, send bool) (access.Grant, error)
	Forget(sessionID, userID string)
}

// ChatService defines the chat domain operations required by Hub.
type ChatService interface {
	Watermark(ctx context.Context, sessionID string) (int64, error)
	Send(ctx context.Context, token string, input chat.SendInput, deliver func(chat.Message)) (chat.Message, error)
}

type member struct {
	client    *Client
	principal auth.Principal
	sessionID string
}

// Hub tracks active WebSocket connections and stream room memberships.
type Hub struct {
	auth         Authenticator
	access       AccessManager
	chat         ChatService
	queue        *roomqueue.Queue
	now          func() time.Time
	pingInterval time.Duration
	writeTimeout time.Duration

	mu      sync.RWMutex
	closed  bool
	clients map[string]*Client
	members map[string]*member
	rooms   map[string]map[string]*member

	wg sync.WaitGroup
}

// NewHub constructs a Hub wired with auth, access, chat service, and room queue.
func NewHub(
	authenticator Authenticator,
	accessManager AccessManager,
	chatService ChatService,
	queue *roomqueue.Queue,
) *Hub {
	return &Hub{
		auth:         authenticator,
		access:       accessManager,
		chat:         chatService,
		queue:        queue,
		now:          time.Now,
		pingInterval: defaultPingInterval,
		writeTimeout: defaultWriteTimeout,
		clients:      make(map[string]*Client),
		members:      make(map[string]*member),
		rooms:        make(map[string]map[string]*member),
	}
}

// IsClosed reports whether Hub shutdown has begun.
func (h *Hub) IsClosed() bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.closed
}

// ServeClient registers conn, runs its read/process/write loops until disconnect,
// and cleans up room membership and access cache entries on exit.
func (h *Hub) ServeClient(conn *websocket.Conn, principal auth.Principal) {
	client := newClient(conn, principal, h.pingInterval, h.writeTimeout)

	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		client.Close(websocket.StatusGoingAway, "server shutting down")
		return
	}
	h.clients[client.ID()] = client
	h.wg.Add(1)
	h.mu.Unlock()

	defer func() {
		h.Leave(client)
		h.mu.Lock()
		delete(h.clients, client.ID())
		h.mu.Unlock()
		client.Close(websocket.StatusNormalClosure, "")
		h.wg.Done()
	}()

	var loops sync.WaitGroup
	loops.Add(2)
	go func() {
		defer loops.Done()
		client.writeLoop()
	}()
	go func() {
		defer loops.Done()
		client.processLoop(h.handleFrame)
	}()

	client.readLoop()
	loops.Wait()
}

// Close disconnects all active clients and waits for their goroutines to terminate
// or until ctx expires.
func (h *Hub) Close(ctx context.Context) error {
	h.mu.Lock()
	h.closed = true
	active := make([]*Client, 0, len(h.clients))
	for _, c := range h.clients {
		active = append(active, c)
	}
	h.mu.Unlock()

	var closeWG sync.WaitGroup
	for _, c := range active {
		closeWG.Add(1)
		go func(client *Client) {
			defer closeWG.Done()
			client.Close(websocket.StatusGoingAway, "server shutting down")
		}(c)
	}

	done := make(chan struct{})
	go func() {
		closeWG.Wait()
		h.wg.Wait()
		close(done)
	}()

	select {
	case <-done:
		return nil
	case <-ctx.Done():
		for _, c := range active {
			c.CloseNow()
		}
		return ctx.Err()
	}
}

// Leave removes client from its current room and evicts its access cache entry
// when no other socket for that (sessionID, userID) remains joined.
func (h *Hub) Leave(client *Client) {
	h.mu.Lock()
	m, ok := h.members[client.ID()]
	if !ok {
		h.mu.Unlock()
		return
	}
	delete(h.members, client.ID())

	stillPresent := false
	if room := h.rooms[m.sessionID]; room != nil {
		delete(room, client.ID())
		if len(room) == 0 {
			delete(h.rooms, m.sessionID)
		} else {
			for _, other := range room {
				if other.principal.UserID == m.principal.UserID {
					stillPresent = true
					break
				}
			}
		}
	}
	h.mu.Unlock()

	if !stillPresent {
		h.access.Forget(m.sessionID, m.principal.UserID)
	}
}

// Deliver broadcasts a committed chat message to all non-expired members of msg.StreamID.
func (h *Hub) Deliver(msg chat.Message) {
	payload, err := json.Marshal(EventFrame{
		Event: EventMessage,
		Data:  msg,
	})
	if err != nil {
		return
	}

	now := h.now()
	h.mu.RLock()
	room := h.rooms[msg.StreamID]
	recipients := make([]*Client, 0, len(room))
	for _, m := range room {
		if m.principal.ExpiresAt.After(now) {
			recipients = append(recipients, m.client)
		}
	}
	h.mu.RUnlock()

	for _, recipient := range recipients {
		recipient.Send(payload)
	}
}

func (h *Hub) handleFrame(client *Client, raw []byte) {
	defer func() {
		if recovered := recover(); recovered != nil {
			slog.Error("chat ws frame panic", "event", "chat.ws.failed")
		}
	}()

	var frame InboundFrame
	if err := json.Unmarshal(raw, &frame); err != nil {
		// Try to extract a valid string ID to send an error ACK if present.
		var idProbe struct {
			ID string `json:"id"`
		}
		if json.Unmarshal(raw, &idProbe) == nil && idProbe.ID != "" && len(idProbe.ID) <= MaxAckIDLength {
			h.sendAckError(client, idProbe.ID, apperror.Invalid("Invalid chat frame"))
		}
		return
	}

	if len(frame.ID) > MaxAckIDLength {
		return
	}

	switch frame.Event {
	case EventJoin:
		res, err := h.handleJoin(client, frame.Data)
		if frame.ID != "" {
			if err != nil {
				h.sendAckError(client, frame.ID, err)
			} else {
				h.sendAckSuccess(client, frame.ID, res)
			}
		}

	case EventLeave:
		h.Leave(client)
		if frame.ID != "" {
			h.sendAckSuccess(client, frame.ID, nil)
		}

	case EventSend:
		msg, err := h.handleSend(client, frame.Data)
		if frame.ID != "" {
			if err != nil {
				h.sendAckError(client, frame.ID, err)
			} else {
				h.sendAckSuccess(client, frame.ID, msg)
			}
		}

	default:
		if frame.ID != "" {
			h.sendAckError(client, frame.ID, apperror.Invalid("Unsupported chat event"))
		}
	}
}

func (h *Hub) handleJoin(client *Client, rawData json.RawMessage) (JoinResult, error) {
	obj, ok := decodeObject(rawData)
	if !ok {
		h.Leave(client)
		return JoinResult{}, apperror.Invalid("Invalid identifier")
	}
	rawSessionID, ok := decodeStringField(obj, "sessionId")
	if !ok {
		h.Leave(client)
		return JoinResult{}, apperror.Invalid("Invalid identifier")
	}
	sessionID, err := apperror.ParseUUID(rawSessionID)
	if err != nil {
		h.Leave(client)
		return JoinResult{}, err
	}

	result, err := roomqueue.Do(h.queue, sessionID, func() (JoinResult, error) {
		ctx := client.Context()
		if !client.IsConnected() {
			return JoinResult{}, apperror.New(apperror.CodeUnauthenticated, 401, "Chat is disconnected", false)
		}
		principal, err := h.auth.Verify(ctx, client.Principal().Token)
		if err != nil {
			return JoinResult{}, err
		}
		client.setPrincipal(principal)

		h.Leave(client)

		grant, err := h.access.Require(ctx, sessionID, principal.UserID, false)
		if err != nil {
			return JoinResult{}, err
		}

		// Register member before reading watermark to close the bootstrap/live-event gap.
		if !h.registerMember(client, principal, sessionID) {
			return JoinResult{}, apperror.New(apperror.CodeUnauthenticated, 401, "Chat is disconnected", false)
		}

		seq, err := h.chat.Watermark(ctx, sessionID)
		if err != nil {
			return JoinResult{}, err
		}
		if !client.IsConnected() {
			return JoinResult{}, apperror.New(apperror.CodeUnauthenticated, 401, "Chat is disconnected", false)
		}

		return JoinResult{
			SessionID: sessionID,
			CanRead:   grant.Permission.CanRead,
			CanSend:   grant.Permission.CanSend,
			Watermark: cursor.Encode(sessionID, seq),
		}, nil
	})
	if err != nil {
		h.Leave(client)
		return JoinResult{}, err
	}
	return result, nil
}

func (h *Hub) registerMember(client *Client, principal auth.Principal, sessionID string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed || !client.IsConnected() {
		return false
	}
	m := &member{
		client:    client,
		principal: principal,
		sessionID: sessionID,
	}
	h.members[client.ID()] = m
	room := h.rooms[sessionID]
	if room == nil {
		room = make(map[string]*member)
		h.rooms[sessionID] = room
	}
	room[client.ID()] = m
	return true
}

func (h *Hub) handleSend(client *Client, rawData json.RawMessage) (chat.Message, error) {
	h.mu.RLock()
	m := h.members[client.ID()]
	h.mu.RUnlock()

	obj, hasObj := decodeObject(rawData)
	if !client.IsConnected() || !hasObj || m == nil {
		return chat.Message{}, apperror.New(apperror.CodeForbidden, 403, "Join the stream chat first", false)
	}

	rawSessionID, ok := decodeStringField(obj, "sessionId")
	if !ok {
		return chat.Message{}, apperror.Invalid("Invalid identifier")
	}
	sessionID, err := apperror.ParseUUID(rawSessionID)
	if err != nil {
		return chat.Message{}, err
	}
	if m.sessionID != sessionID {
		return chat.Message{}, apperror.New(apperror.CodeForbidden, 403, "Join the stream chat first", false)
	}

	rawClientMessageID, ok := decodeStringField(obj, "clientMessageId")
	if !ok {
		return chat.Message{}, apperror.Invalid("Invalid identifier")
	}
	rawContent, ok := decodeStringField(obj, "content")
	if !ok {
		return chat.Message{}, apperror.Invalid("Message must be text")
	}

	return h.chat.Send(
		client.Context(),
		client.Principal().Token,
		chat.SendInput{
			SessionID:       sessionID,
			ClientMessageID: rawClientMessageID,
			Content:         rawContent,
		},
		h.Deliver,
	)
}

func (h *Hub) sendAckSuccess(client *Client, id string, data any) {
	payload, err := json.Marshal(AckSuccessFrame{
		ID:   id,
		Ack:  true,
		OK:   true,
		Data: data,
	})
	if err != nil {
		return
	}
	client.Send(payload)
}

func (h *Hub) sendAckError(client *Client, id string, err error) {
	if !apperror.IsChatError(err) {
		slog.Error("chat ws operation failed", "event", "chat.ws.failed")
	}
	payload, marshalErr := json.Marshal(AckErrorFrame{
		ID:    id,
		Ack:   true,
		OK:    false,
		Error: apperror.ToProblem(err),
	})
	if marshalErr != nil {
		return
	}
	client.Send(payload)
}
