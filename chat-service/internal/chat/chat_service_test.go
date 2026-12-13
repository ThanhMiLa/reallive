package chat

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"reallive/chat-service/internal/access"
	"reallive/chat-service/internal/apperror"
	"reallive/chat-service/internal/auth"
	"reallive/chat-service/internal/clients"
	"reallive/chat-service/internal/cursor"
	"reallive/chat-service/internal/repo"
	"reallive/chat-service/internal/roomqueue"
)

type memRepo struct {
	counters  map[string]int64
	messages  []repo.StoredMessage
	insertErr error
	txnCalls  int
}

func newMemRepo() *memRepo {
	return &memRepo{
		counters: make(map[string]int64),
	}
}

func (m *memRepo) WithTransaction(ctx context.Context, fn func(ctx context.Context) error) error {
	m.txnCalls++
	countersCopy := make(map[string]int64, len(m.counters))
	for k, v := range m.counters {
		countersCopy[k] = v
	}
	msgsCopy := slices.Clone(m.messages)
	if err := fn(ctx); err != nil {
		m.counters = countersCopy
		m.messages = msgsCopy
		return err
	}
	return nil
}

func (m *memRepo) FindCounterBySessionID(_ context.Context, streamID string) (*repo.Counter, error) {
	v, ok := m.counters[streamID]
	if !ok {
		return nil, nil
	}
	return &repo.Counter{ID: streamID, Value: v}, nil
}

func (m *memRepo) FindByClientMessageID(_ context.Context, streamID, userID, clientMessageID string) (*repo.StoredMessage, error) {
	for i := range m.messages {
		msg := m.messages[i]
		if msg.StreamID == streamID && msg.UserID == userID && msg.ClientMessageID == clientMessageID {
			copyMsg := msg
			return &copyMsg, nil
		}
	}
	return nil, nil
}

func (m *memRepo) IncrementCounter(_ context.Context, streamID string) (*repo.Counter, error) {
	m.counters[streamID]++
	return &repo.Counter{ID: streamID, Value: m.counters[streamID]}, nil
}

func (m *memRepo) InsertMessage(_ context.Context, doc repo.StoredMessage) error {
	if m.insertErr != nil {
		return m.insertErr
	}
	m.messages = append(m.messages, doc)
	return nil
}

func (m *memRepo) FindMessages(_ context.Context, streamID string, rng repo.HistoryRange, direction int, limit int64) ([]repo.StoredMessage, error) {
	var filtered []repo.StoredMessage
	for _, msg := range m.messages {
		if msg.StreamID != streamID || msg.Sequence > rng.Through {
			continue
		}
		if rng.Before != nil && msg.Sequence >= *rng.Before {
			continue
		}
		if rng.After != nil && msg.Sequence <= *rng.After {
			continue
		}
		filtered = append(filtered, msg)
	}
	slices.SortFunc(filtered, func(a, b repo.StoredMessage) int {
		if direction == -1 {
			return int(b.Sequence - a.Sequence)
		}
		return int(a.Sequence - b.Sequence)
	})
	if int64(len(filtered)) > limit {
		filtered = filtered[:limit]
	}
	return filtered, nil
}

func (m *memRepo) ExistsBefore(_ context.Context, streamID string, sequence, through int64) (bool, error) {
	for _, msg := range m.messages {
		if msg.StreamID == streamID && msg.Sequence < sequence && msg.Sequence <= through {
			return true, nil
		}
	}
	return false, nil
}

func (m *memRepo) ExistsAfter(_ context.Context, streamID string, sequence, through int64) (bool, error) {
	for _, msg := range m.messages {
		if msg.StreamID == streamID && msg.Sequence > sequence && msg.Sequence <= through {
			return true, nil
		}
	}
	return false, nil
}

type stubAuth struct {
	principal   auth.Principal
	verifyCalls int
	failAfter   int
}

func (a *stubAuth) Authenticate(_ context.Context, _ string) (auth.Principal, error) {
	return a.principal, nil
}

func (a *stubAuth) Verify(_ context.Context, _ string) (auth.Principal, error) {
	a.verifyCalls++
	if a.failAfter > 0 && a.verifyCalls >= a.failAfter {
		return auth.Principal{}, apperror.New(apperror.CodeUnauthenticated, 401, "revoked", false)
	}
	return a.principal, nil
}

type stubAccess struct {
	grant        access.Grant
	requireCalls int
}

func (a *stubAccess) Require(_ context.Context, _, _ string, send bool) (access.Grant, error) {
	a.requireCalls++
	if send && !a.grant.Permission.CanSend {
		return access.Grant{}, apperror.New(apperror.CodeBanned, 403, "banned", false)
	}
	return a.grant, nil
}

type stubProfile struct {
	snapshot clients.Snapshot
}

func (p *stubProfile) Profile(_ context.Context, _ string) (clients.Snapshot, error) {
	return p.snapshot, nil
}

func TestSendIdempotencyConflictAndDelivery(t *testing.T) {
	sessionID := uuid.NewString()
	channelID := uuid.NewString()
	userID := uuid.NewString()
	clientMsgID := uuid.NewString()
	avatar := "https://example.test/a.png"

	r := newMemRepo()
	authStub := &stubAuth{principal: auth.Principal{UserID: userID, Token: "tok", ExpiresAt: time.Now().Add(time.Minute)}}
	accStub := &stubAccess{grant: access.Grant{
		Context:    clients.SessionContext{SessionID: sessionID, ChannelID: channelID, Visibility: "PUBLIC", Status: "LIVE"},
		Permission: clients.Permission{UserID: userID, CanView: true, CanRead: true, CanSend: true},
	}}
	profStub := &stubProfile{snapshot: clients.Snapshot{UserID: userID, DisplayName: "Viewer", AvatarURL: &avatar}}

	svc := NewService(authStub, accStub, profStub, r, roomqueue.New())

	var delivered []Message
	msg1, err := svc.Send(context.Background(), "tok", SendInput{
		SessionID:       sessionID,
		ClientMessageID: clientMsgID,
		Content:         "  <b>Hello</b>  ",
	}, func(m Message) { delivered = append(delivered, m) })
	require.NoError(t, err)
	assert.Equal(t, int64(1), msg1.Sequence)
	assert.Equal(t, "<b>Hello</b>", msg1.Content)
	assert.Equal(t, "Viewer", msg1.Sender.DisplayName)
	assert.Len(t, delivered, 1)

	// Duplicate with same content returns original and does NOT re-deliver
	profStub.snapshot.DisplayName = "Renamed"
	msg2, err := svc.Send(context.Background(), "tok", SendInput{
		SessionID:       sessionID,
		ClientMessageID: clientMsgID,
		Content:         "<b>Hello</b>",
	}, func(m Message) { delivered = append(delivered, m) })
	require.NoError(t, err)
	assert.Equal(t, msg1.ID, msg2.ID)
	assert.Equal(t, "Viewer", msg2.Sender.DisplayName)
	assert.Len(t, delivered, 1)

	// Duplicate with different content returns 409 CHAT_MESSAGE_CONFLICT
	_, err = svc.Send(context.Background(), "tok", SendInput{
		SessionID:       sessionID,
		ClientMessageID: clientMsgID,
		Content:         "Different",
	}, func(m Message) { delivered = append(delivered, m) })
	require.Error(t, err)
	assert.Equal(t, 409, apperror.ToProblem(err).Status)
	assert.Equal(t, apperror.CodeMessageConflict, apperror.ToProblem(err).Code)

	// Storage failure rolls back counter and does not deliver
	r.insertErr = errors.New("disk full")
	_, err = svc.Send(context.Background(), "tok", SendInput{
		SessionID:       sessionID,
		ClientMessageID: uuid.NewString(),
		Content:         "Will fail",
	}, func(m Message) { delivered = append(delivered, m) })
	require.Error(t, err)
	assert.Equal(t, int64(1), r.counters[sessionID])
	assert.Len(t, delivered, 1)
}

func TestHistoryEmptyBoundaryAndDoubleCheckAuth(t *testing.T) {
	sessionID := uuid.NewString()
	channelID := uuid.NewString()
	userID := uuid.NewString()

	r := newMemRepo()
	for i := int64(1); i <= 5; i++ {
		r.messages = append(r.messages, repo.StoredMessage{
			ID:              uuid.NewString(),
			StreamID:        sessionID,
			ChannelID:       channelID,
			UserID:          userID,
			ClientMessageID: uuid.NewString(),
			Sequence:        i,
			Content:         "msg",
			SenderSnapshot:  repo.SenderSnapshot{DisplayName: "Viewer"},
			CreatedAt:       time.Date(2026, 11, 11, 0, 0, 0, 0, time.UTC),
		})
	}
	r.counters[sessionID] = 5

	authStub := &stubAuth{principal: auth.Principal{UserID: userID, Token: "tok"}}
	accStub := &stubAccess{grant: access.Grant{
		Context:    clients.SessionContext{SessionID: sessionID, ChannelID: channelID, Visibility: "PUBLIC", Status: "LIVE"},
		Permission: clients.Permission{UserID: userID, CanView: true, CanRead: true, CanSend: true},
	}}
	svc := NewService(authStub, accStub, &stubProfile{}, r, roomqueue.New())

	page, err := svc.History(context.Background(), "access_token=tok", sessionID, HistoryQuery{})
	require.NoError(t, err)
	assert.Len(t, page.Items, 5)
	assert.Equal(t, int64(1), page.Items[0].Sequence)
	assert.Equal(t, int64(5), page.Items[4].Sequence)
	assert.Equal(t, 1, authStub.verifyCalls)
	assert.Equal(t, 2, accStub.requireCalls)

	// Empty tail page after sequence 5 must still expose olderCursor pointing at 6 so ?before=... recovers seq 5
	afterCur := cursor.Encode(sessionID, 5)
	emptyTail, err := svc.History(context.Background(), "access_token=tok", sessionID, HistoryQuery{After: &afterCur})
	require.NoError(t, err)
	assert.Empty(t, emptyTail.Items)
	assert.NotNil(t, emptyTail.Items)
	assert.True(t, emptyTail.HasOlder)
	require.NotNil(t, emptyTail.OlderCursor)

	recovered, err := svc.History(context.Background(), "access_token=tok", sessionID, HistoryQuery{Before: emptyTail.OlderCursor})
	require.NoError(t, err)
	require.Len(t, recovered.Items, 5)
	assert.Equal(t, int64(5), recovered.Items[4].Sequence)

	// Rejects both before and after
	beforeCur := cursor.Encode(sessionID, 3)
	_, err = svc.History(context.Background(), "access_token=tok", sessionID, HistoryQuery{Before: &beforeCur, After: &afterCur})
	require.Error(t, err)
	assert.Equal(t, 400, apperror.ToProblem(err).Status)

	// Rejects through ahead of head
	ahead := cursor.Encode(sessionID, 99)
	_, err = svc.History(context.Background(), "access_token=tok", sessionID, HistoryQuery{Through: &ahead})
	require.Error(t, err)
	assert.Equal(t, 400, apperror.ToProblem(err).Status)
}
