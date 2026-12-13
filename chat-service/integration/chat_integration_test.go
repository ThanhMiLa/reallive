//go:build integration

package integration_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"

	"reallive/chat-service/internal/app"
	"reallive/chat-service/internal/apperror"
	"reallive/chat-service/internal/chat"
	"reallive/chat-service/internal/clients"
	"reallive/chat-service/internal/config"
	"reallive/chat-service/internal/cursor"
	"reallive/chat-service/internal/repo"
	"reallive/chat-service/internal/ws"
)

var (
	testSignerKey   = strings.Repeat("chat-e2e-signing-key-", 5)
	testDBNameRegex = regexp.MustCompile(`^chat_it_[a-f0-9]{32}$`)
)

type ackResponse struct {
	ID    string            `json:"id"`
	Ack   bool              `json:"ack"`
	OK    bool              `json:"ok"`
	Data  json.RawMessage   `json:"data"`
	Error *apperror.Problem `json:"error"`
}

type wsTestClient struct {
	conn   *websocket.Conn
	ctx    context.Context
	cancel context.CancelFunc

	writeMu sync.Mutex
	mu      sync.Mutex
	pending map[string]chan ackResponse
	events  chan ws.EventFrame
	closed  chan struct{}
	seq     atomic.Int64
}

func dialTestClient(t *testing.T, wsURL, accessToken, allowedOrigin string) (*wsTestClient, *http.Response, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	conn, resp, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{
			"Cookie": []string{"access_token=" + accessToken},
			"Origin": []string{allowedOrigin},
		},
	})
	if err != nil {
		return nil, resp, err
	}

	clientCtx, clientCancel := context.WithCancel(context.Background())
	c := &wsTestClient{
		conn:    conn,
		ctx:     clientCtx,
		cancel:  clientCancel,
		pending: make(map[string]chan ackResponse),
		events:  make(chan ws.EventFrame, 256),
		closed:  make(chan struct{}),
	}
	go c.readLoop()
	return c, resp, nil
}

func (c *wsTestClient) readLoop() {
	defer close(c.closed)
	for {
		_, payload, err := c.conn.Read(c.ctx)
		if err != nil {
			c.mu.Lock()
			for id, ch := range c.pending {
				close(ch)
				delete(c.pending, id)
			}
			c.mu.Unlock()
			return
		}

		var probe struct {
			Ack bool `json:"ack"`
		}
		if err := json.Unmarshal(payload, &probe); err != nil {
			continue
		}
		if probe.Ack {
			var ack ackResponse
			if err := json.Unmarshal(payload, &ack); err != nil {
				continue
			}
			c.mu.Lock()
			ch, ok := c.pending[ack.ID]
			if ok {
				delete(c.pending, ack.ID)
			}
			c.mu.Unlock()
			if ok {
				ch <- ack
				close(ch)
			}
		} else {
			var evt struct {
				Event string          `json:"event"`
				Data  json.RawMessage `json:"data"`
			}
			if err := json.Unmarshal(payload, &evt); err != nil {
				continue
			}
			select {
			case c.events <- ws.EventFrame{Event: evt.Event, Data: evt.Data}:
			default:
			}
		}
	}
}

func (c *wsTestClient) ack(t *testing.T, event string, data any) ackResponse {
	t.Helper()
	ch := c.sendAsync(t, event, data)
	select {
	case resp, ok := <-ch:
		require.True(t, ok, "websocket closed before receiving ACK for %s", event)
		return resp
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for ACK for %s", event)
		return ackResponse{}
	}
}

func (c *wsTestClient) sendAsync(t *testing.T, event string, data any) <-chan ackResponse {
	t.Helper()
	id := fmt.Sprintf("req-%d", c.seq.Add(1))
	ch := make(chan ackResponse, 1)

	c.mu.Lock()
	c.pending[id] = ch
	c.mu.Unlock()

	payload, err := json.Marshal(map[string]any{
		"id":    id,
		"event": event,
		"data":  data,
	})
	require.NoError(t, err)

	c.writeMu.Lock()
	writeCtx, cancel := context.WithTimeout(c.ctx, 5*time.Second)
	err = c.conn.Write(writeCtx, websocket.MessageText, payload)
	cancel()
	c.writeMu.Unlock()
	require.NoError(t, err)
	return ch
}

func (c *wsTestClient) close() {
	c.cancel()
	_ = c.conn.Close(websocket.StatusNormalClosure, "")
	<-c.closed
}

type mockPermissionOverride struct {
	CanView *bool
	CanRead *bool
	CanSend *bool
}

type integrationHarness struct {
	t           *testing.T
	dbName      string
	cfg         config.Config
	application *app.App
	fixtureSrv  *httptest.Server

	mu               sync.Mutex
	sessions         map[string]*clients.SessionContext
	permissions      map[string]mockPermissionOverride
	sessionRequests  []string
	accessRequests   []string
	snapshotName     string
	failDependencies bool

	sessionID string
	userID    string
	token     string
	jti       string

	socketsMu sync.Mutex
	sockets   []*wsTestClient
}

func newIntegrationHarness(t *testing.T) *integrationHarness {
	t.Helper()
	ctx := context.Background()

	// 1. Start MongoDB 8.0.38 replica set container
	mongoContainer, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image:        "mongo:8.0.38",
			ExposedPorts: []string{"27017/tcp"},
			Cmd:          []string{"--replSet", "rs0", "--bind_ip_all"},
			WaitingFor:   wait.ForListeningPort("27017/tcp").WithStartupTimeout(90 * time.Second),
		},
		Started: true,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = mongoContainer.Terminate(context.Background()) })

	// Initialize single-node replica set and wait for writable primary
	initCtx, cancelInit := context.WithTimeout(ctx, 60*time.Second)
	defer cancelInit()

	code, reader, err := mongoContainer.Exec(initCtx, []string{
		"mongosh", "--quiet", "--eval",
		"rs.initiate({_id:'rs0',members:[{_id:0,host:'127.0.0.1:27017'}]})",
	})
	require.NoError(t, err)
	if code != 0 {
		out, _ := io.ReadAll(reader)
		t.Fatalf("rs.initiate failed with exit %d: %s", code, string(out))
	}

	var primaryReady bool
	for range 100 {
		exitCode, _, execErr := mongoContainer.Exec(initCtx, []string{
			"mongosh", "--quiet", "--eval",
			"quit(db.hello().isWritablePrimary ? 0 : 1)",
		})
		if execErr == nil && exitCode == 0 {
			primaryReady = true
			break
		}
		time.Sleep(250 * time.Millisecond)
	}
	require.True(t, primaryReady, "MongoDB replica set did not elect a writable primary")

	mongoEndpoint, err := mongoContainer.PortEndpoint(ctx, "27017/tcp", "")
	require.NoError(t, err)

	// 2. Start Redis 7 container
	redisContainer, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image:        "redis:7-alpine",
			ExposedPorts: []string{"6379/tcp"},
			WaitingFor:   wait.ForListeningPort("6379/tcp").WithStartupTimeout(60 * time.Second),
		},
		Started: true,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = redisContainer.Terminate(context.Background()) })

	redisEndpoint, err := redisContainer.PortEndpoint(ctx, "6379/tcp", "")
	require.NoError(t, err)
	redisHost, redisPortStr, err := net.SplitHostPort(redisEndpoint)
	require.NoError(t, err)
	redisPort, err := strconv.Atoi(redisPortStr)
	require.NoError(t, err)

	dbName := "chat_it_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	require.True(t, testDBNameRegex.MatchString(dbName))

	h := &integrationHarness{
		t:            t,
		dbName:       dbName,
		sessions:     make(map[string]*clients.SessionContext),
		permissions:  make(map[string]mockPermissionOverride),
		snapshotName: "Viewer",
	}

	// 3. Mock Stream, Channel, and User Java private integration endpoints
	h.fixtureSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-internal-token") != "" || len(r.Header.Values("x-internal-token")) > 0 {
			w.WriteHeader(http.StatusBadRequest)
			return
		}

		h.mu.Lock()
		fail := h.failDependencies
		h.mu.Unlock()
		if fail {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}

		path := r.URL.Path
		parts := strings.Split(path, "/")
		var value any

		switch {
		case strings.HasSuffix(path, "/chat-context") && len(parts) >= 2:
			id := parts[len(parts)-2]
			h.mu.Lock()
			h.sessionRequests = append(h.sessionRequests, id)
			if sess, ok := h.sessions[id]; ok {
				copySess := *sess
				value = copySess
			}
			h.mu.Unlock()

		case strings.HasSuffix(path, "/chat-profile") && len(parts) >= 2:
			uid := parts[len(parts)-2]
			h.mu.Lock()
			name := h.snapshotName
			h.mu.Unlock()
			avatar := "https://example.test/avatar.png"
			value = map[string]any{
				"userId":      uid,
				"displayName": name,
				"avatarUrl":   avatar,
			}

		case strings.HasSuffix(path, "/chat-access") && len(parts) >= 2:
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte("{}"))
				return
			}
			uid, ok := body["userId"].(string)
			if !ok || len(body) != 1 {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte("{}"))
				return
			}
			channelID := parts[len(parts)-2]
			canView, canRead, canSend := true, true, true
			h.mu.Lock()
			h.accessRequests = append(h.accessRequests, uid)
			if ov, exists := h.permissions[uid]; exists {
				if ov.CanView != nil {
					canView = *ov.CanView
				}
				if ov.CanRead != nil {
					canRead = *ov.CanRead
				}
				if ov.CanSend != nil {
					canSend = *ov.CanSend
				}
			}
			h.mu.Unlock()
			value = map[string]any{
				"channelId": channelID,
				"userId":    uid,
				"canView":   canView,
				"canRead":   canRead,
				"canSend":   canSend,
			}
		}

		w.Header().Set("Content-Type", "application/json")
		if value == nil {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte("{}"))
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": 200,
			"code":   1000,
			"result": value,
		})
	}))
	t.Cleanup(h.fixtureSrv.Close)

	h.cfg = config.Config{
		Port:           0,
		Host:           "127.0.0.1",
		MongoURI:       fmt.Sprintf("mongodb://%s/%s?directConnection=true", mongoEndpoint, dbName),
		MongoDatabase:  dbName,
		SignerKey:      testSignerKey,
		Issuer:         "reallive.com",
		CookieName:     "access_token",
		AllowedOrigins: []string{"http://localhost:5173"},
		StreamURL:      h.fixtureSrv.URL,
		ChannelURL:     h.fixtureSrv.URL,
		UserURL:        h.fixtureSrv.URL,
		Redis: config.RedisConfig{
			Host: redisHost,
			Port: redisPort,
			DB:   0,
		},
	}

	h.startApplication(true)

	t.Cleanup(func() {
		h.closeSockets()
		if h.application != nil {
			if testDBNameRegex.MatchString(h.dbName) {
				_ = h.application.Repo().Database().Drop(context.Background())
			}
			_ = h.application.Shutdown(context.Background())
		}
	})

	return h
}

func (h *integrationHarness) startApplication(ensureIndexes bool) {
	h.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	application, err := app.New(ctx, h.cfg)
	require.NoError(h.t, err)
	if ensureIndexes {
		require.NoError(h.t, application.Repo().EnsureIndexes(ctx))
	}
	require.NoError(h.t, application.Ready(ctx))
	require.NoError(h.t, application.Start("127.0.0.1:0"))
	h.application = application
}

func (h *integrationHarness) resetCase() {
	h.t.Helper()
	h.closeSockets()
	h.application.Repo().SetInsertHook(nil)

	h.mu.Lock()
	h.sessionID = uuid.NewString()
	h.userID = uuid.NewString()
	h.snapshotName = "Viewer"
	h.failDependencies = false
	clear(h.permissions)
	h.sessions[h.sessionID] = &clients.SessionContext{
		SessionID:  h.sessionID,
		ChannelID:  uuid.NewString(),
		Visibility: "PUBLIC",
		Status:     "LIVE",
	}
	h.mu.Unlock()

	h.token, h.jti = h.issueToken(h.userID, 300, "ACCESS")
}

func (h *integrationHarness) closeSockets() {
	h.socketsMu.Lock()
	list := h.sockets
	h.sockets = nil
	h.socketsMu.Unlock()
	for _, s := range list {
		s.close()
	}
}

func (h *integrationHarness) issueToken(userID string, expiresInSec int64, tokenType string) (string, string) {
	h.t.Helper()
	jti := uuid.NewString()
	now := time.Now().Unix()
	tok := jwt.NewWithClaims(jwt.SigningMethodHS512, jwt.MapClaims{
		"type": tokenType,
		"iss":  "reallive.com",
		"sub":  userID,
		"jti":  jti,
		"iat":  now,
		"exp":  now + expiresInSec,
	})
	signed, err := tok.SignedString([]byte(testSignerKey))
	require.NoError(h.t, err)

	err = h.application.Auth().Redis().MSet(
		context.Background(),
		"auth:status:"+userID, "ACTIVE",
		"auth:authorities:"+userID, `["ROLE_USER"]`,
	).Err()
	require.NoError(h.t, err)
	return signed, jti
}

func (h *integrationHarness) connect(accessToken, allowedOrigin string) (*wsTestClient, *http.Response, error) {
	client, resp, err := dialTestClient(h.t, h.application.WSURL(), accessToken, allowedOrigin)
	if err == nil {
		h.socketsMu.Lock()
		h.sockets = append(h.sockets, client)
		h.socketsMu.Unlock()
	}
	return client, resp, err
}

func (h *integrationHarness) mustConnect() *wsTestClient {
	h.t.Helper()
	client, _, err := h.connect(h.token, "http://localhost:5173")
	require.NoError(h.t, err)
	return client
}

func (h *integrationHarness) getHistory(query, accessToken, sessionID string) (*http.Response, []byte) {
	h.t.Helper()
	url := fmt.Sprintf("%s/chat/api/streams/%s/messages%s", h.application.BaseURL(), sessionID, query)
	req, err := http.NewRequest(http.MethodGet, url, nil)
	require.NoError(h.t, err)
	req.Header.Set("Cookie", "access_token="+accessToken)

	resp, err := http.DefaultClient.Do(req)
	require.NoError(h.t, err)
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	require.NoError(h.t, err)
	return resp, body
}

func (h *integrationHarness) decodeHistoryPage(body []byte) chat.HistoryPage {
	h.t.Helper()
	var env struct {
		Status int              `json:"status"`
		Code   int              `json:"code"`
		Result chat.HistoryPage `json:"result"`
	}
	require.NoError(h.t, json.Unmarshal(body, &env))
	return env.Result
}

func (h *integrationHarness) countMessages(sessionID string) int64 {
	h.t.Helper()
	count, err := h.application.Repo().MessagesCollection().CountDocuments(
		context.Background(),
		bson.D{{Key: "stream_id", Value: sessionID}},
	)
	require.NoError(h.t, err)
	return count
}

func (h *integrationHarness) seed(count int, sessionID string) {
	h.t.Helper()
	h.mu.Lock()
	channelID := h.sessions[sessionID].ChannelID
	h.mu.Unlock()

	avatar := "https://example.test/old.png"
	ts := time.Date(2026, 11, 11, 0, 0, 0, 0, time.UTC)

	const batchSize = 5000
	for start := 0; start < count; start += batchSize {
		end := min(start+batchSize, count)
		docs := make([]any, 0, end-start)
		for i := start; i < end; i++ {
			docs = append(docs, repo.StoredMessage{
				ID:              uuid.NewString(),
				StreamID:        sessionID,
				ChannelID:       channelID,
				UserID:          h.userID,
				ClientMessageID: uuid.NewString(),
				Sequence:        int64(i + 1),
				Content:         fmt.Sprintf("Message %d", i+1),
				SenderSnapshot: repo.SenderSnapshot{
					DisplayName: "Original",
					AvatarURL:   &avatar,
				},
				CreatedAt: ts,
			})
		}
		_, err := h.application.Repo().MessagesCollection().InsertMany(context.Background(), docs)
		require.NoError(h.t, err)
	}

	_, err := h.application.Repo().CountersCollection().InsertOne(
		context.Background(),
		repo.Counter{ID: sessionID, Value: int64(count)},
	)
	require.NoError(h.t, err)
}

func (h *integrationHarness) explainDeepPage(sessionID string, ltSequence int64) (nReturned, keysExamined, docsExamined int64) {
	h.t.Helper()
	cmd := bson.D{
		{Key: "explain", Value: bson.D{
			{Key: "find", Value: repo.MessagesCollectionName},
			{Key: "filter", Value: bson.D{
				{Key: "stream_id", Value: sessionID},
				{Key: "sequence", Value: bson.D{{Key: "$lt", Value: ltSequence}}},
			}},
			{Key: "sort", Value: bson.D{{Key: "sequence", Value: -1}}},
			{Key: "limit", Value: int64(50)},
		}},
		{Key: "verbosity", Value: "executionStats"},
	}
	var out struct {
		ExecutionStats struct {
			NReturned         int64 `bson:"nReturned"`
			TotalKeysExamined int64 `bson:"totalKeysExamined"`
			TotalDocsExamined int64 `bson:"totalDocsExamined"`
		} `bson:"executionStats"`
	}
	err := h.application.Repo().Database().RunCommand(context.Background(), cmd).Decode(&out)
	require.NoError(h.t, err)
	return out.ExecutionStats.NReturned, out.ExecutionStats.TotalKeysExamined, out.ExecutionStats.TotalDocsExamined
}

func boolPtr(v bool) *bool { return &v }

func TestChatIntegrationSuite(t *testing.T) {
	h := newIntegrationHarness(t)

	t.Run("1. reports database readiness and rejects a missing required index", func(t *testing.T) {
		h.resetCase()

		resp, err := http.Get(h.application.BaseURL() + "/internal/health/ready")
		require.NoError(t, err)
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		assert.Equal(t, http.StatusOK, resp.StatusCode)
		assert.JSONEq(t, `{"status":"up"}`, string(body))

		// Drop required stream_sequence index
		err = h.application.Repo().MessagesCollection().Indexes().DropOne(context.Background(), "stream_sequence")
		require.NoError(t, err)

		defer func() {
			require.NoError(t, h.application.Repo().EnsureIndexes(context.Background()))
		}()

		resp, err = http.Get(h.application.BaseURL() + "/internal/health/ready")
		require.NoError(t, err)
		_ = resp.Body.Close()
		assert.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)

		require.NoError(t, h.application.Repo().EnsureIndexes(context.Background()))

		resp, err = http.Get(h.application.BaseURL() + "/internal/health/ready")
		require.NoError(t, err)
		_ = resp.Body.Close()
		assert.Equal(t, http.StatusOK, resp.StatusCode)
	})

	t.Run("2. requires a valid current account and token for history and handshakes", func(t *testing.T) {
		h.resetCase()

		resp, _ := h.getHistory("", "", h.sessionID)
		assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)

		expired, _ := h.issueToken(h.userID, -1, "ACCESS")
		resp, _ = h.getHistory("", expired, h.sessionID)
		assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)

		refresh, _ := h.issueToken(h.userID, 300, "REFRESH")
		resp, _ = h.getHistory("", refresh, h.sessionID)
		assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)

		require.NoError(t, h.application.Auth().Redis().Set(context.Background(), "auth:status:"+h.userID, "BANNED", 0).Err())
		resp, _ = h.getHistory("", h.token, h.sessionID)
		assert.Equal(t, http.StatusForbidden, resp.StatusCode)

		require.NoError(t, h.application.Auth().Redis().Del(context.Background(), "auth:status:"+h.userID).Err())
		resp, _ = h.getHistory("", h.token, h.sessionID)
		assert.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)

		require.NoError(t, h.application.Auth().Redis().Set(context.Background(), "auth:status:"+h.userID, "ACTIVE", 0).Err())

		_, wsResp, err := h.connect("wrong", "http://localhost:5173")
		require.Error(t, err)
		require.NotNil(t, wsResp)
		assert.Equal(t, http.StatusUnauthorized, wsResp.StatusCode)
	})

	t.Run("3. rejects a WebSocket Origin outside the allowlist", func(t *testing.T) {
		h.resetCase()

		_, wsResp, err := h.connect(h.token, "https://untrusted.example")
		require.Error(t, err)
		require.NotNil(t, wsResp)
		assert.Equal(t, http.StatusForbidden, wsResp.StatusCode)
	})

	t.Run("4. rolls the sequence counter back when message persistence fails", func(t *testing.T) {
		h.resetCase()
		socket := h.mustConnect()
		join := socket.ack(t, ws.EventJoin, map[string]any{"sessionId": h.sessionID})
		require.True(t, join.OK)

		req := map[string]any{
			"sessionId":       h.sessionID,
			"clientMessageId": uuid.NewString(),
			"content":         "Retry after storage failure",
		}

		var failedOnce atomic.Bool
		h.application.Repo().SetInsertHook(func(_ context.Context, _ repo.StoredMessage) error {
			if failedOnce.CompareAndSwap(false, true) {
				return errors.New("Injected storage failure")
			}
			return nil
		})

		rejected := socket.ack(t, ws.EventSend, req)
		assert.False(t, rejected.OK)
		require.NotNil(t, rejected.Error)
		assert.Equal(t, 503, rejected.Error.Status)

		h.application.Repo().SetInsertHook(nil)
		assert.Equal(t, int64(0), h.countMessages(h.sessionID))

		retry := socket.ack(t, ws.EventSend, req)
		require.True(t, retry.OK)
		var msg chat.Message
		require.NoError(t, json.Unmarshal(retry.Data, &msg))
		assert.Equal(t, int64(1), msg.Sequence)
	})

	t.Run("5. retains one message and sequence when MongoDB retries the transaction", func(t *testing.T) {
		h.resetCase()
		socket := h.mustConnect()
		require.True(t, socket.ack(t, ws.EventJoin, map[string]any{"sessionId": h.sessionID}).OK)

		var mu sync.Mutex
		var attemptIDs []string
		h.application.Repo().SetInsertHook(func(_ context.Context, doc repo.StoredMessage) error {
			mu.Lock()
			attemptIDs = append(attemptIDs, doc.ID)
			attempt := len(attemptIDs)
			mu.Unlock()
			if attempt == 1 {
				return mongo.CommandError{
					Code:    112,
					Message: "Injected transaction retry",
					Labels:  []string{"TransientTransactionError"},
				}
			}
			return nil
		})
		defer h.application.Repo().SetInsertHook(nil)

		reply := socket.ack(t, ws.EventSend, map[string]any{
			"sessionId":       h.sessionID,
			"clientMessageId": uuid.NewString(),
			"content":         "Automatic transaction retry",
		})
		require.True(t, reply.OK)

		var msg chat.Message
		require.NoError(t, json.Unmarshal(reply.Data, &msg))
		assert.Equal(t, int64(1), msg.Sequence)

		mu.Lock()
		require.Len(t, attemptIDs, 2)
		assert.Equal(t, attemptIDs[0], msg.ID)
		assert.Equal(t, attemptIDs[0], attemptIDs[1])
		mu.Unlock()

		assert.Equal(t, int64(1), h.countMessages(h.sessionID))

		// Verify exactly one chat:message push arrived
		var receivedIDs []string
	drainLoop:
		for {
			select {
			case evt := <-socket.events:
				if evt.Event == ws.EventMessage {
					var pushed chat.Message
					require.NoError(t, json.Unmarshal(evt.Data.(json.RawMessage), &pushed))
					receivedIDs = append(receivedIDs, pushed.ID)
				}
			default:
				break drainLoop
			}
		}
		assert.Equal(t, []string{msg.ID}, receivedIDs)
	})

	t.Run("6. retains idempotency, snapshots and sequence after an application restart", func(t *testing.T) {
		h.resetCase()
		socket := h.mustConnect()
		require.True(t, socket.ack(t, ws.EventJoin, map[string]any{"sessionId": h.sessionID}).OK)

		req := map[string]any{
			"sessionId":       h.sessionID,
			"clientMessageId": uuid.NewString(),
			"content":         "Survives restart",
		}
		firstAck := socket.ack(t, ws.EventSend, req)
		require.True(t, firstAck.OK)
		var first chat.Message
		require.NoError(t, json.Unmarshal(firstAck.Data, &first))

		h.closeSockets()
		require.NoError(t, h.application.Shutdown(context.Background()))
		h.startApplication(false)

		reconnected := h.mustConnect()
		require.True(t, reconnected.ack(t, ws.EventJoin, map[string]any{"sessionId": h.sessionID}).OK)

		replayAck := reconnected.ack(t, ws.EventSend, req)
		require.True(t, replayAck.OK)
		var replay chat.Message
		require.NoError(t, json.Unmarshal(replayAck.Data, &replay))
		assert.Equal(t, first.ID, replay.ID)
		assert.Equal(t, int64(1), replay.Sequence)

		nextAck := reconnected.ack(t, ws.EventSend, map[string]any{
			"sessionId":       h.sessionID,
			"clientMessageId": uuid.NewString(),
			"content":         "Next after restart",
		})
		require.True(t, nextAck.OK)
		var next chat.Message
		require.NoError(t, json.Unmarshal(nextAck.Data, &next))
		assert.Equal(t, int64(2), next.Sequence)

		resp, body := h.getHistory("", h.token, h.sessionID)
		assert.Equal(t, http.StatusOK, resp.StatusCode)
		page := h.decodeHistoryPage(body)
		assert.Len(t, page.Items, 2)
	})

	t.Run("7. paginates equal timestamps by sequence in both directions and isolates sessions", func(t *testing.T) {
		h.resetCase()
		h.seed(125, h.sessionID)

		resp, body := h.getHistory("", h.token, h.sessionID)
		require.Equal(t, http.StatusOK, resp.StatusCode)
		first := h.decodeHistoryPage(body)
		require.Len(t, first.Items, 50)
		assert.Equal(t, int64(76), first.Items[0].Sequence)
		assert.Equal(t, int64(125), first.Items[49].Sequence)

		resp, body = h.getHistory("?after="+*first.NewerCursor, h.token, h.sessionID)
		require.Equal(t, http.StatusOK, resp.StatusCode)
		emptyTail := h.decodeHistoryPage(body)
		assert.Empty(t, emptyTail.Items)
		assert.True(t, emptyTail.HasOlder)
		require.NotNil(t, emptyTail.OlderCursor)

		resp, body = h.getHistory("?before="+*emptyTail.OlderCursor, h.token, h.sessionID)
		require.Equal(t, http.StatusOK, resp.StatusCode)
		recoveredTail := h.decodeHistoryPage(body)
		require.NotEmpty(t, recoveredTail.Items)
		assert.Equal(t, int64(125), recoveredTail.Items[len(recoveredTail.Items)-1].Sequence)

		resp, body = h.getHistory("?before="+*first.OlderCursor, h.token, h.sessionID)
		require.Equal(t, http.StatusOK, resp.StatusCode)
		older := h.decodeHistoryPage(body)
		require.Len(t, older.Items, 50)
		assert.Equal(t, int64(26), older.Items[0].Sequence)
		assert.Equal(t, int64(75), older.Items[49].Sequence)

		resp, body = h.getHistory("?before="+*older.OlderCursor, h.token, h.sessionID)
		require.Equal(t, http.StatusOK, resp.StatusCode)
		start := h.decodeHistoryPage(body)
		require.Len(t, start.Items, 25)
		assert.False(t, start.HasOlder)

		resp, body = h.getHistory("?after="+*start.NewerCursor, h.token, h.sessionID)
		require.Equal(t, http.StatusOK, resp.StatusCode)
		newer := h.decodeHistoryPage(body)
		require.NotEmpty(t, newer.Items)
		assert.Equal(t, int64(26), newer.Items[0].Sequence)

		resp, _ = h.getHistory("?before="+cursor.Encode(uuid.NewString(), 50), h.token, h.sessionID)
		assert.Equal(t, http.StatusBadRequest, resp.StatusCode)

		resp, _ = h.getHistory("?before="+*first.OlderCursor+"&after="+*first.NewerCursor, h.token, h.sessionID)
		assert.Equal(t, http.StatusBadRequest, resp.StatusCode)

		resp, _ = h.getHistory("?through="+cursor.Encode(h.sessionID, 999), h.token, h.sessionID)
		assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
	})

	t.Run("8. persists before ACK, retries idempotently and retains the original snapshot", func(t *testing.T) {
		h.resetCase()
		socket := h.mustConnect()
		require.True(t, socket.ack(t, ws.EventJoin, map[string]any{"sessionId": h.sessionID}).OK)

		clientMsgID := uuid.NewString()
		input := map[string]any{
			"sessionId":       h.sessionID,
			"clientMessageId": clientMsgID,
			"content":         " <b>Hello 😀</b> ",
		}
		firstAck := socket.ack(t, ws.EventSend, input)
		require.True(t, firstAck.OK)
		var first chat.Message
		require.NoError(t, json.Unmarshal(firstAck.Data, &first))
		assert.Equal(t, "<b>Hello 😀</b>", first.Content)
		assert.Equal(t, int64(1), h.countMessages(h.sessionID))

		h.mu.Lock()
		h.snapshotName = "Renamed"
		h.mu.Unlock()

		retryAck := socket.ack(t, ws.EventSend, input)
		require.True(t, retryAck.OK)
		var retry chat.Message
		require.NoError(t, json.Unmarshal(retryAck.Data, &retry))
		assert.Equal(t, first.ID, retry.ID)
		assert.Equal(t, "Viewer", retry.Sender.DisplayName)

		conflict := socket.ack(t, ws.EventSend, map[string]any{
			"sessionId":       h.sessionID,
			"clientMessageId": clientMsgID,
			"content":         "Different",
		})
		assert.False(t, conflict.OK)
		require.NotNil(t, conflict.Error)
		assert.Equal(t, apperror.CodeMessageConflict, conflict.Error.Code)
		assert.Equal(t, int64(1), h.countMessages(h.sessionID))
	})

	t.Run("9. rejects empty and oversized messages and never trusts supplied sender fields", func(t *testing.T) {
		h.resetCase()
		socket := h.mustConnect()
		require.True(t, socket.ack(t, ws.EventJoin, map[string]any{"sessionId": h.sessionID}).OK)

		for _, content := range []string{" ", strings.Repeat("😀", 501)} {
			reply := socket.ack(t, ws.EventSend, map[string]any{
				"sessionId":       h.sessionID,
				"clientMessageId": uuid.NewString(),
				"content":         content,
			})
			assert.False(t, reply.OK)
			require.NotNil(t, reply.Error)
			assert.Equal(t, 400, reply.Error.Status)
		}

		acceptedAck := socket.ack(t, ws.EventSend, map[string]any{
			"sessionId":       h.sessionID,
			"clientMessageId": uuid.NewString(),
			"content":         strings.Repeat("😀", 500),
			"userId":          uuid.NewString(),
			"sender":          map[string]any{"displayName": "Forged"},
		})
		require.True(t, acceptedAck.OK)
		var accepted chat.Message
		require.NoError(t, json.Unmarshal(acceptedAck.Data, &accepted))
		assert.Equal(t, h.userID, accepted.UserID)
		assert.Equal(t, "Viewer", accepted.Sender.DisplayName)
	})

	t.Run("10. enforces read/send separation and checks changed bans on the next action", func(t *testing.T) {
		h.resetCase()

		h.mu.Lock()
		h.permissions[h.userID] = mockPermissionOverride{CanSend: boolPtr(false)}
		h.mu.Unlock()

		socket := h.mustConnect()
		joinAck := socket.ack(t, ws.EventJoin, map[string]any{"sessionId": h.sessionID})
		require.True(t, joinAck.OK)
		var joinData ws.JoinResult
		require.NoError(t, json.Unmarshal(joinAck.Data, &joinData))
		assert.False(t, joinData.CanSend)

		resp, _ := h.getHistory("", h.token, h.sessionID)
		assert.Equal(t, http.StatusOK, resp.StatusCode)

		blocked := socket.ack(t, ws.EventSend, map[string]any{
			"sessionId":       h.sessionID,
			"clientMessageId": uuid.NewString(),
			"content":         "Blocked",
		})
		assert.False(t, blocked.OK)
		require.NotNil(t, blocked.Error)
		assert.Equal(t, apperror.CodeBanned, blocked.Error.Code)

		h.mu.Lock()
		h.permissions[h.userID] = mockPermissionOverride{CanSend: boolPtr(true)}
		h.mu.Unlock()
		h.application.Access().Forget(h.sessionID, h.userID)

		allowed := socket.ack(t, ws.EventSend, map[string]any{
			"sessionId":       h.sessionID,
			"clientMessageId": uuid.NewString(),
			"content":         "Allowed",
		})
		assert.True(t, allowed.OK)

		h.mu.Lock()
		h.permissions[h.userID] = mockPermissionOverride{
			CanView: boolPtr(false),
			CanRead: boolPtr(false),
			CanSend: boolPtr(false),
		}
		h.mu.Unlock()
		h.application.Access().Forget(h.sessionID, h.userID)

		resp, _ = h.getHistory("", h.token, h.sessionID)
		assert.Equal(t, http.StatusForbidden, resp.StatusCode)
	})

	t.Run("11. keeps the room during reconnecting and closes reads and writes after end", func(t *testing.T) {
		h.resetCase()
		socket := h.mustConnect()
		require.True(t, socket.ack(t, ws.EventJoin, map[string]any{"sessionId": h.sessionID}).OK)

		h.mu.Lock()
		h.sessions[h.sessionID].Status = "RECONNECTING"
		h.mu.Unlock()
		h.application.Access().Forget(h.sessionID, h.userID)

		reply := socket.ack(t, ws.EventSend, map[string]any{
			"sessionId":       h.sessionID,
			"clientMessageId": uuid.NewString(),
			"content":         "Still here",
		})
		assert.True(t, reply.OK)

		h.mu.Lock()
		h.sessions[h.sessionID].Status = "ENDED"
		h.mu.Unlock()
		h.application.Access().Forget(h.sessionID, h.userID)

		resp, _ := h.getHistory("", h.token, h.sessionID)
		assert.Equal(t, http.StatusConflict, resp.StatusCode)

		tooLate := socket.ack(t, ws.EventSend, map[string]any{
			"sessionId":       h.sessionID,
			"clientMessageId": uuid.NewString(),
			"content":         "Too late",
		})
		assert.False(t, tooLate.OK)
		assert.Equal(t, int64(1), h.countMessages(h.sessionID))
	})

	t.Run("12. does not expose a different room and can fill the bootstrap/live gap", func(t *testing.T) {
		h.resetCase()
		socket := h.mustConnect()
		joinedAck := socket.ack(t, ws.EventJoin, map[string]any{"sessionId": h.sessionID})
		require.True(t, joinedAck.OK)
		var joined ws.JoinResult
		require.NoError(t, json.Unmarshal(joinedAck.Data, &joined))

		sentAck := socket.ack(t, ws.EventSend, map[string]any{
			"sessionId":       h.sessionID,
			"clientMessageId": uuid.NewString(),
			"content":         "After join",
		})
		require.True(t, sentAck.OK)
		var sent chat.Message
		require.NoError(t, json.Unmarshal(sentAck.Data, &sent))

		resp, body := h.getHistory("?through="+joined.Watermark, h.token, h.sessionID)
		require.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Empty(t, h.decodeHistoryPage(body).Items)

		resp, body = h.getHistory("?after="+joined.Watermark, h.token, h.sessionID)
		require.Equal(t, http.StatusOK, resp.StatusCode)
		recovered := h.decodeHistoryPage(body)
		require.Len(t, recovered.Items, 1)
		assert.Equal(t, sent.ID, recovered.Items[0].ID)

		otherRoom := socket.ack(t, ws.EventSend, map[string]any{
			"sessionId":       uuid.NewString(),
			"clientMessageId": uuid.NewString(),
			"content":         "Other room",
		})
		assert.False(t, otherRoom.OK)
		require.NotNil(t, otherRoom.Error)
		assert.Equal(t, 403, otherRoom.Error.Status)
	})

	t.Run("13. serializes concurrent sends with unique contiguous sequences", func(t *testing.T) {
		h.resetCase()
		// Exercise real cross-goroutine roomqueue + MongoDB transaction contention
		// across 5 concurrently joined sockets (4 sends each = 20 total).
		conns := make([]*wsTestClient, 5)
		for i := range conns {
			conns[i] = h.mustConnect()
			require.True(t, conns[i].ack(t, ws.EventJoin, map[string]any{"sessionId": h.sessionID}).OK)
		}

		channels := make([]<-chan ackResponse, 20)
		for n := range 20 {
			channels[n] = conns[n%len(conns)].sendAsync(t, ws.EventSend, map[string]any{
				"sessionId":       h.sessionID,
				"clientMessageId": uuid.NewString(),
				"content":         fmt.Sprintf("Concurrent %d", n),
			})
		}

		seen := make(map[int64]bool, 20)
		for i, ch := range channels {
			select {
			case resp := <-ch:
				require.True(t, resp.OK)
				var msg chat.Message
				require.NoError(t, json.Unmarshal(resp.Data, &msg))
				assert.False(t, seen[msg.Sequence], "duplicate sequence %d", msg.Sequence)
				seen[msg.Sequence] = true
			case <-time.After(10 * time.Second):
				t.Fatalf("timed out waiting for concurrent send %d", i)
			}
		}
		require.Len(t, seen, 20)
		for seq := int64(1); seq <= 20; seq++ {
			assert.True(t, seen[seq], "missing contiguous sequence %d", seq)
		}
	})

	t.Run("14. fails closed when dependencies fail, without acknowledging or saving a new message", func(t *testing.T) {
		h.resetCase()
		socket := h.mustConnect()
		require.True(t, socket.ack(t, ws.EventJoin, map[string]any{"sessionId": h.sessionID}).OK)

		h.mu.Lock()
		h.failDependencies = true
		h.mu.Unlock()
		h.application.Access().Forget(h.sessionID, h.userID)

		reply := socket.ack(t, ws.EventSend, map[string]any{
			"sessionId":       h.sessionID,
			"clientMessageId": uuid.NewString(),
			"content":         "Do not save",
		})
		assert.False(t, reply.OK)
		assert.Equal(t, int64(0), h.countMessages(h.sessionID))

		resp, _ := h.getHistory("", h.token, h.sessionID)
		assert.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
	})

	t.Run("15. rejects the next action when the access token is revoked", func(t *testing.T) {
		h.resetCase()
		socket := h.mustConnect()
		require.True(t, socket.ack(t, ws.EventJoin, map[string]any{"sessionId": h.sessionID}).OK)

		require.NoError(t, h.application.Auth().Redis().Set(context.Background(), "auth:revoked:access:"+h.jti, "1", 0).Err())

		reply := socket.ack(t, ws.EventSend, map[string]any{
			"sessionId":       h.sessionID,
			"clientMessageId": uuid.NewString(),
			"content":         "Revoked token",
		})
		assert.False(t, reply.OK)
		require.NotNil(t, reply.Error)
		assert.Equal(t, 401, reply.Error.Status)

		resp, _ := h.getHistory("", h.token, h.sessionID)
		assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
		assert.Equal(t, int64(0), h.countMessages(h.sessionID))
	})

	t.Run("16. does not poll idle members and still delivers after the access cache expires", func(t *testing.T) {
		h.resetCase()
		reader := h.mustConnect()
		writer := h.mustConnect()
		require.True(t, reader.ack(t, ws.EventJoin, map[string]any{"sessionId": h.sessionID}).OK)
		require.True(t, writer.ack(t, ws.EventJoin, map[string]any{"sessionId": h.sessionID}).OK)

		h.mu.Lock()
		sessionCalls := len(h.sessionRequests)
		accessCalls := len(h.accessRequests)
		h.mu.Unlock()

		time.Sleep(2100 * time.Millisecond)

		h.mu.Lock()
		assert.Len(t, h.sessionRequests, sessionCalls)
		assert.Len(t, h.accessRequests, accessCalls)
		h.mu.Unlock()

		select {
		case evt := <-reader.events:
			t.Fatalf("unexpected event during idle period: %v", evt.Event)
		default:
		}

		reply := writer.ack(t, ws.EventSend, map[string]any{
			"sessionId":       h.sessionID,
			"clientMessageId": uuid.NewString(),
			"content":         "Still receiving after idle",
		})
		require.True(t, reply.OK)
		var sent chat.Message
		require.NoError(t, json.Unmarshal(reply.Data, &sent))

		select {
		case evt := <-reader.events:
			assert.Equal(t, ws.EventMessage, evt.Event)
			var received chat.Message
			require.NoError(t, json.Unmarshal(evt.Data.(json.RawMessage), &received))
			assert.Equal(t, sent.ID, received.ID)
		case <-time.After(3 * time.Second):
			t.Fatal("reader did not receive message after idle cache expiration")
		}

		h.mu.Lock()
		assert.Greater(t, len(h.accessRequests), accessCalls)
		assert.Equal(t, h.userID, h.accessRequests[len(h.accessRequests)-1])
		h.sessions[h.sessionID].Status = "ENDED"
		h.mu.Unlock()

		h.application.Access().Forget(h.sessionID, h.userID)
		resp, _ := h.getHistory("", h.token, h.sessionID)
		assert.Equal(t, http.StatusConflict, resp.StatusCode)
	})

	t.Run("17. checks actual history plans use the stream sequence index", func(t *testing.T) {
		h.resetCase()
		h.seed(2000, h.sessionID)

		nReturned, keysExamined, docsExamined := h.explainDeepPage(h.sessionID, 1000)
		assert.Equal(t, int64(50), nReturned)
		assert.LessOrEqual(t, docsExamined, int64(50))
		assert.LessOrEqual(t, keysExamined, int64(51))
	})

	t.Run("baseline. records baseline with persisted history and concurrent socket clients", func(t *testing.T) {
		if os.Getenv("CHAT_BASELINE") != "true" {
			t.Skip("set CHAT_BASELINE=true to run local performance baseline")
		}
		h.resetCase()
		h.seed(100000, h.sessionID)

		clientsList := make([]*wsTestClient, 20)
		for i := range clientsList {
			clientsList[i] = h.mustConnect()
			require.True(t, clientsList[i].ack(t, ws.EventJoin, map[string]any{"sessionId": h.sessionID}).OK)
		}

		var writesMu, readsMu sync.Mutex
		writes := make([]float64, 0, 100)
		reads := make([]float64, 0, 100)
		deepCursor := cursor.Encode(h.sessionID, 50000)

		var maxAlloc atomic.Uint64
		stopMem := make(chan struct{})
		memDone := make(chan struct{})
		go func() {
			defer close(memDone)
			ticker := time.NewTicker(20 * time.Millisecond)
			defer ticker.Stop()
			for {
				select {
				case <-stopMem:
					return
				case <-ticker.C:
					var m runtime.MemStats
					runtime.ReadMemStats(&m)
					for {
						prev := maxAlloc.Load()
						if m.Sys <= prev || maxAlloc.CompareAndSwap(prev, m.Sys) {
							break
						}
					}
				}
			}
		}()

		start := time.Now()
		for range 10 {
			var wg sync.WaitGroup
			for i := range 10 {
				wg.Add(1)
				go func(idx int) {
					defer wg.Done()
					before := time.Now()
					reply := clientsList[idx].ack(t, ws.EventSend, map[string]any{
						"sessionId":       h.sessionID,
						"clientMessageId": uuid.NewString(),
						"content":         "Baseline message",
					})
					elapsedMs := float64(time.Since(before).Microseconds()) / 1000.0
					require.True(t, reply.OK)
					writesMu.Lock()
					writes = append(writes, elapsedMs)
					writesMu.Unlock()
				}(i)
			}
			wg.Wait()

			for range 10 {
				wg.Add(1)
				go func() {
					defer wg.Done()
					before := time.Now()
					resp, _ := h.getHistory("?before="+deepCursor, h.token, h.sessionID)
					elapsedMs := float64(time.Since(before).Microseconds()) / 1000.0
					require.Equal(t, http.StatusOK, resp.StatusCode)
					readsMu.Lock()
					reads = append(reads, elapsedMs)
					readsMu.Unlock()
				}()
			}
			wg.Wait()
		}
		elapsed := time.Since(start)
		close(stopMem)
		<-memDone

		nReturned, keysExamined, docsExamined := h.explainDeepPage(h.sessionID, 50000)
		report := map[string]any{
			"measuredAt":               chat.FormatTimestamp(time.Now()),
			"environment":              "Local Docker MongoDB replica set and Redis; mock Java integrations; Go server and clients share the test process; Gateway excluded",
			"go":                       runtime.Version(),
			"historyRecords":           100000,
			"connections":              len(clientsList),
			"writeRtt":                 percentileStats(writes),
			"historyRtt":               percentileStats(reads),
			"elapsedMs":                round2(float64(elapsed.Microseconds()) / 1000.0),
			"mixedOperationsPerSecond": round2(float64(len(writes)+len(reads)) / elapsed.Seconds()),
			"maxSysMiB":                round2(float64(maxAlloc.Load()) / 1048576.0),
			"deepPage": map[string]any{
				"returned":     nReturned,
				"keysExamined": keysExamined,
				"docsExamined": docsExamined,
			},
		}

		dir := filepath.Join("..", "..", "docs", "testing")
		require.NoError(t, os.MkdirAll(dir, 0o755))
		encoded, err := json.MarshalIndent(report, "", "  ")
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(dir, "Chat Baseline.json"), append(encoded, '\n'), 0o644))
		assert.LessOrEqual(t, docsExamined, int64(50))
	})
}

func percentileStats(samples []float64) map[string]any {
	sorted := slices.Clone(samples)
	slices.Sort(sorted)
	at := func(p float64) float64 {
		idx := int(math.Ceil(float64(len(sorted))*p)) - 1
		if idx < 0 {
			idx = 0
		}
		if idx >= len(sorted) {
			idx = len(sorted) - 1
		}
		return round2(sorted[idx])
	}
	return map[string]any{
		"samples": len(sorted),
		"p50Ms":   at(0.50),
		"p95Ms":   at(0.95),
		"p99Ms":   at(0.99),
	}
}

func round2(v float64) float64 {
	return math.Round(v*100) / 100
}
