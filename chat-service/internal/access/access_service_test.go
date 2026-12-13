package access

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"reallive/chat-service/internal/apperror"
	"reallive/chat-service/internal/clients"
)

type stubProvider struct {
	sessionFn    func(ctx context.Context, sessionID string) (clients.SessionContext, error)
	permissionFn func(ctx context.Context, channelID, userID string) (clients.Permission, error)
	sessionCalls int
	permCalls    int
}

func (p *stubProvider) Session(ctx context.Context, sessionID string) (clients.SessionContext, error) {
	p.sessionCalls++
	return p.sessionFn(ctx, sessionID)
}

func (p *stubProvider) Permission(ctx context.Context, channelID, userID string) (clients.Permission, error) {
	p.permCalls++
	return p.permissionFn(ctx, channelID, userID)
}

func TestAccessCacheTTLAndPermissions(t *testing.T) {
	sessionID := uuid.NewString()
	channelID := uuid.NewString()
	userID := uuid.NewString()

	current := time.Unix(1_700_000_000, 0).UTC()
	provider := &stubProvider{
		sessionFn: func(_ context.Context, _ string) (clients.SessionContext, error) {
			return clients.SessionContext{
				SessionID:  sessionID,
				ChannelID:  channelID,
				Visibility: "PUBLIC",
				Status:     "LIVE",
			}, nil
		},
		permissionFn: func(_ context.Context, _, _ string) (clients.Permission, error) {
			return clients.Permission{
				UserID:  userID,
				CanView: true,
				CanRead: true,
				CanSend: false,
			}, nil
		},
	}

	svc := NewService(provider)
	svc.now = func() time.Time { return current }

	grant, err := svc.Require(context.Background(), sessionID, userID, false)
	require.NoError(t, err)
	assert.True(t, grant.Permission.CanRead)
	assert.Equal(t, 1, provider.sessionCalls)

	// Cached hit before 1750ms
	current = current.Add(1749 * time.Millisecond)
	_, err = svc.Require(context.Background(), sessionID, userID, false)
	require.NoError(t, err)
	assert.Equal(t, 1, provider.sessionCalls)

	// Send rejected with CHAT_BANNED
	_, err = svc.Require(context.Background(), sessionID, userID, true)
	require.Error(t, err)
	assert.Equal(t, apperror.CodeBanned, apperror.ToProblem(err).Code)
	assert.Equal(t, 403, apperror.ToProblem(err).Status)

	// Expired at 1750ms -> refreshes
	current = current.Add(1 * time.Millisecond)
	_, err = svc.Require(context.Background(), sessionID, userID, false)
	require.NoError(t, err)
	assert.Equal(t, 2, provider.sessionCalls)
}

func TestAccessRejectsNonPublicClosedAndSlowRefresh(t *testing.T) {
	sessionID := uuid.NewString()
	channelID := uuid.NewString()
	userID := uuid.NewString()

	t.Run("non-public returns 403 CHAT_FORBIDDEN", func(t *testing.T) {
		svc := NewService(&stubProvider{
			sessionFn: func(_ context.Context, _ string) (clients.SessionContext, error) {
				return clients.SessionContext{SessionID: sessionID, ChannelID: channelID, Visibility: "PRIVATE", Status: "LIVE"}, nil
			},
		})
		_, err := svc.Require(context.Background(), sessionID, userID, false)
		require.Error(t, err)
		assert.Equal(t, apperror.CodeForbidden, apperror.ToProblem(err).Code)
		assert.Equal(t, 403, apperror.ToProblem(err).Status)
	})

	t.Run("ended stream returns 409 CHAT_CLOSED", func(t *testing.T) {
		svc := NewService(&stubProvider{
			sessionFn: func(_ context.Context, _ string) (clients.SessionContext, error) {
				return clients.SessionContext{SessionID: sessionID, ChannelID: channelID, Visibility: "PUBLIC", Status: "ENDED"}, nil
			},
		})
		_, err := svc.Require(context.Background(), sessionID, userID, false)
		require.Error(t, err)
		assert.Equal(t, apperror.CodeClosed, apperror.ToProblem(err).Code)
		assert.Equal(t, 409, apperror.ToProblem(err).Status)
	})

	t.Run("refresh exceeding 1750ms fails closed with 503", func(t *testing.T) {
		current := time.Unix(1_700_000_000, 0).UTC()
		svc := NewService(&stubProvider{
			sessionFn: func(_ context.Context, _ string) (clients.SessionContext, error) {
				return clients.SessionContext{SessionID: sessionID, ChannelID: channelID, Visibility: "PUBLIC", Status: "LIVE"}, nil
			},
			permissionFn: func(_ context.Context, _, _ string) (clients.Permission, error) {
				current = current.Add(1750 * time.Millisecond)
				return clients.Permission{UserID: userID, CanView: true, CanRead: true, CanSend: true}, nil
			},
		})
		svc.now = func() time.Time { return current }

		_, err := svc.Require(context.Background(), sessionID, userID, false)
		require.Error(t, err)
		assert.Equal(t, 503, apperror.ToProblem(err).Status)
		_, ok := svc.Peek(sessionID, userID)
		assert.False(t, ok)
	})
}
