package ws

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"reallive/chat-service/internal/access"
	"reallive/chat-service/internal/apperror"
	"reallive/chat-service/internal/auth"
	"reallive/chat-service/internal/chat"
	"reallive/chat-service/internal/clients"
	"reallive/chat-service/internal/cursor"
	"reallive/chat-service/internal/roomqueue"
)

type stubAuth struct {
	mu         sync.Mutex
	principal  auth.Principal
	authErr    error
	verifyErr  error
	lastCookie string
}

func (a *stubAuth) Authenticate(_ context.Context, cookieHeader string) (auth.Principal, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.lastCookie = cookieHeader
	if a.authErr != nil {
		return auth.Principal{}, a.authErr
	}
	return a.principal, nil
}

func (a *stubAuth) Verify(_ context.Context, _ string) (auth.Principal, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.verifyErr != nil {
		return auth.Principal{}, a.verifyErr
	}
	return a.principal, nil
}

type stubAccess struct {
	mu        sync.Mutex
	grant     access.Grant
	err       error
	forgotten []string
}

func (a *stubAccess) Require(_ context.Context, _, _ string, _ bool) (access.Grant, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.err != nil {
		return access.Grant{}, a.err
	}
	return a.grant, nil
}

func (a *stubAccess) Forget(sessionID, userID string) {
	a.mu.Lock()
	a.forgotten = append(a.forgotten, sessionID+":"+userID)
	a.mu.Unlock()
}

type stubChat struct {
	watermark int64
	sendFn    func(ctx context.Context, token string, input chat.SendInput, deliver func(chat.Message)) (chat.Message, error)
}

func (c *stubChat) Watermark(_ context.Context, _ string) (int64, error) {
	return c.watermark, nil
}

func (c *stubChat) Send(ctx context.Context, token string, input chat.SendInput, deliver func(chat.Message)) (chat.Message, error) {
	return c.sendFn(ctx, token, input, deliver)
}

func TestHandlerOriginAndAuthHandshake(t *testing.T) {
	userID := uuid.NewString()
	authStub := &stubAuth{principal: auth.Principal{UserID: userID, Token: "tok", ExpiresAt: time.Now().Add(time.Minute)}}
	hub := NewHub(authStub, &stubAccess{}, &stubChat{}, roomqueue.New())
	handler := NewHandler([]string{"http://localhost:5173"}, authStub, hub)

	srv := httptest.NewServer(handler)
	defer srv.Close()
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")

	// Disallowed origin returns HTTP 403
	_, resp, err := websocket.Dial(context.Background(), wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{"Origin": []string{"https://evil.example"}},
	})
	require.Error(t, err)
	require.NotNil(t, resp)
	assert.Equal(t, http.StatusForbidden, resp.StatusCode)

	// Unauthenticated returns HTTP 401 with Cache-Control: no-store
	authStub.authErr = apperror.New(apperror.CodeUnauthenticated, 401, "Sign in to use chat", false)
	_, resp, err = websocket.Dial(context.Background(), wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{
			"Origin": []string{"http://localhost:5173"},
			"Cookie": []string{"theme=dark", "access_token=from-second-header"},
		},
	})
	require.Error(t, err)
	require.NotNil(t, resp)
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
	assert.Equal(t, "no-store", resp.Header.Get("Cache-Control"))
	authStub.mu.Lock()
	assert.Equal(t, "theme=dark; access_token=from-second-header", authStub.lastCookie)
	authStub.mu.Unlock()
}

func TestHubJoinSendBroadcastLeaveAndExpiryFilter(t *testing.T) {
	sessionID := uuid.NewString()
	channelID := uuid.NewString()
	userID := uuid.NewString()
	now := time.Now().UTC()

	authStub := &stubAuth{principal: auth.Principal{UserID: userID, Token: "tok", ExpiresAt: now.Add(time.Minute)}}
	accStub := &stubAccess{grant: access.Grant{
		Context:    clients.SessionContext{SessionID: sessionID, ChannelID: channelID, Visibility: "PUBLIC", Status: "LIVE"},
		Permission: clients.Permission{UserID: userID, CanView: true, CanRead: true, CanSend: true},
	}}
	chatStub := &stubChat{
		watermark: 3,
		sendFn: func(_ context.Context, _ string, input chat.SendInput, deliver func(chat.Message)) (chat.Message, error) {
			msg := chat.Message{
				ID:              uuid.NewString(),
				Cursor:          cursor.Encode(input.SessionID, 4),
				StreamID:        input.SessionID,
				ChannelID:       channelID,
				UserID:          userID,
				ClientMessageID: input.ClientMessageID,
				Sequence:        4,
				Content:         input.Content,
				Sender:          chat.Sender{DisplayName: "Viewer"},
				CreatedAt:       chat.FormatTimestamp(now),
			}
			deliver(msg)
			return msg, nil
		},
	}

	hub := NewHub(authStub, accStub, chatStub, roomqueue.New())
	hub.now = func() time.Time { return now }
	handler := NewHandler([]string{"http://localhost:5173"}, authStub, hub)
	srv := httptest.NewServer(handler)
	defer srv.Close()
	defer func() { _ = hub.Close(context.Background()) }()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	dial := func() *websocket.Conn {
		c, _, err := websocket.Dial(context.Background(), wsURL, &websocket.DialOptions{
			HTTPHeader: http.Header{
				"Origin": []string{"http://localhost:5173"},
				"Cookie": []string{"access_token=tok"},
			},
		})
		require.NoError(t, err)
		return c
	}

	c1 := dial()
	defer c1.CloseNow()
	c2 := dial()
	defer c2.CloseNow()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Send before join -> 403
	sendBeforeJoin, _ := json.Marshal(map[string]any{
		"id":    "s0",
		"event": EventSend,
		"data":  map[string]any{"sessionId": sessionID, "clientMessageId": uuid.NewString(), "content": "hi"},
	})
	require.NoError(t, c1.Write(ctx, websocket.MessageText, sendBeforeJoin))
	_, raw, err := c1.Read(ctx)
	require.NoError(t, err)
	var errAck AckErrorFrame
	require.NoError(t, json.Unmarshal(raw, &errAck))
	assert.True(t, errAck.Ack)
	assert.False(t, errAck.OK)
	assert.Equal(t, 403, errAck.Error.Status)

	// Join both clients
	joinFrame, _ := json.Marshal(map[string]any{"id": "j1", "event": EventJoin, "data": map[string]any{"sessionId": sessionID}})
	require.NoError(t, c1.Write(ctx, websocket.MessageText, joinFrame))
	_, raw, err = c1.Read(ctx)
	require.NoError(t, err)
	var joinAck struct {
		ID   string     `json:"id"`
		Ack  bool       `json:"ack"`
		OK   bool       `json:"ok"`
		Data JoinResult `json:"data"`
	}
	require.NoError(t, json.Unmarshal(raw, &joinAck))
	assert.True(t, joinAck.OK)
	assert.Equal(t, cursor.Encode(sessionID, 3), joinAck.Data.Watermark)

	require.NoError(t, c2.Write(ctx, websocket.MessageText, joinFrame))
	_, _, err = c2.Read(ctx)
	require.NoError(t, err)

	// Send from c1 -> both c1 and c2 receive chat:message, c1 receives ACK
	sendFrame, _ := json.Marshal(map[string]any{
		"id":    "s1",
		"event": EventSend,
		"data":  map[string]any{"sessionId": sessionID, "clientMessageId": uuid.NewString(), "content": "Hello"},
	})
	require.NoError(t, c1.Write(ctx, websocket.MessageText, sendFrame))

	_, rawPush1, err := c1.Read(ctx)
	require.NoError(t, err)
	var push1 EventFrame
	require.NoError(t, json.Unmarshal(rawPush1, &push1))
	assert.Equal(t, EventMessage, push1.Event)

	_, rawAck1, err := c1.Read(ctx)
	require.NoError(t, err)
	var ack1 AckSuccessFrame
	require.NoError(t, json.Unmarshal(rawAck1, &ack1))
	assert.Equal(t, "s1", ack1.ID)
	assert.True(t, ack1.OK)

	_, rawPush2, err := c2.Read(ctx)
	require.NoError(t, err)
	var push2 EventFrame
	require.NoError(t, json.Unmarshal(rawPush2, &push2))
	assert.Equal(t, EventMessage, push2.Event)

	// Unknown event returns 400 ACK
	unknownFrame, _ := json.Marshal(map[string]any{"id": "u1", "event": "chat:unknown", "data": map[string]any{}})
	require.NoError(t, c1.Write(ctx, websocket.MessageText, unknownFrame))
	_, rawUnknown, err := c1.Read(ctx)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(rawUnknown, &errAck))
	assert.Equal(t, 400, errAck.Error.Status)
	assert.Equal(t, apperror.CodeRequestInvalid, errAck.Error.Code)

	// Leave c1: c2 is still in room with same userId so Forget must NOT be called yet
	leaveFrame, _ := json.Marshal(map[string]any{"id": "l1", "event": EventLeave, "data": nil})
	require.NoError(t, c1.Write(ctx, websocket.MessageText, leaveFrame))
	_, rawLeave, err := c1.Read(ctx)
	require.NoError(t, err)
	assert.Contains(t, string(rawLeave), `"data":null`)
	accStub.mu.Lock()
	assert.Empty(t, accStub.forgotten)
	accStub.mu.Unlock()

	// Leave c2: now Forget MUST be called
	require.NoError(t, c2.Write(ctx, websocket.MessageText, leaveFrame))
	_, _, err = c2.Read(ctx)
	require.NoError(t, err)
	accStub.mu.Lock()
	assert.Equal(t, []string{sessionID + ":" + userID}, accStub.forgotten)
	accStub.mu.Unlock()
}

func TestHubDeliverSkipsExpiredJWTMembers(t *testing.T) {
	sessionID := uuid.NewString()
	channelID := uuid.NewString()
	userID := uuid.NewString()
	now := time.Now().UTC()

	authStub := &stubAuth{principal: auth.Principal{UserID: userID, Token: "tok", ExpiresAt: now.Add(time.Second)}}
	accStub := &stubAccess{grant: access.Grant{
		Context:    clients.SessionContext{SessionID: sessionID, ChannelID: channelID, Visibility: "PUBLIC", Status: "LIVE"},
		Permission: clients.Permission{UserID: userID, CanView: true, CanRead: true, CanSend: true},
	}}

	hub := NewHub(authStub, accStub, &stubChat{}, roomqueue.New())
	currentTime := now
	var timeMu sync.Mutex
	hub.now = func() time.Time {
		timeMu.Lock()
		defer timeMu.Unlock()
		return currentTime
	}

	handler := NewHandler([]string{"http://localhost:5173"}, authStub, hub)
	srv := httptest.NewServer(handler)
	defer srv.Close()
	defer func() { _ = hub.Close(context.Background()) }()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	conn, _, err := websocket.Dial(context.Background(), wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{
			"Origin": []string{"http://localhost:5173"},
			"Cookie": []string{"access_token=tok"},
		},
	})
	require.NoError(t, err)
	defer conn.CloseNow()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	joinFrame, _ := json.Marshal(map[string]any{"id": "j1", "event": EventJoin, "data": map[string]any{"sessionId": sessionID}})
	require.NoError(t, conn.Write(ctx, websocket.MessageText, joinFrame))
	_, _, err = conn.Read(ctx)
	require.NoError(t, err)

	// Advance clock past JWT expiry
	timeMu.Lock()
	currentTime = now.Add(2 * time.Second)
	timeMu.Unlock()

	hub.Deliver(chat.Message{
		ID:       uuid.NewString(),
		StreamID: sessionID,
		Content:  "Should not be delivered to expired member",
	})

	readCtx, readCancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer readCancel()
	_, _, err = conn.Read(readCtx)
	assert.ErrorIs(t, err, context.DeadlineExceeded)
}

func TestHubCloseSendsGoingAwayFrame(t *testing.T) {
	userID := uuid.NewString()
	authStub := &stubAuth{principal: auth.Principal{UserID: userID, Token: "tok", ExpiresAt: time.Now().Add(time.Minute)}}
	hub := NewHub(authStub, &stubAccess{}, &stubChat{}, roomqueue.New())
	handler := NewHandler([]string{"http://localhost:5173"}, authStub, hub)

	srv := httptest.NewServer(handler)
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	conn, _, err := websocket.Dial(context.Background(), wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{
			"Origin": []string{"http://localhost:5173"},
			"Cookie": []string{"access_token=tok"},
		},
	})
	require.NoError(t, err)
	defer conn.CloseNow()

	readErrCh := make(chan error, 1)
	go func() {
		readCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_, _, readErr := conn.Read(readCtx)
		readErrCh <- readErr
	}()

	closeCtx, closeCancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer closeCancel()
	require.NoError(t, hub.Close(closeCtx))

	readErr := <-readErrCh
	require.Error(t, readErr)
	assert.Equal(t, websocket.StatusGoingAway, websocket.CloseStatus(readErr))
}
