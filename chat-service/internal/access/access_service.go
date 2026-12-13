package access

import (
	"context"
	"sync"
	"time"

	"reallive/chat-service/internal/apperror"
	"reallive/chat-service/internal/clients"
)

const cacheTTL = 1750 * time.Millisecond

// Provider fetches stream session context and channel permissions.
type Provider interface {
	Session(ctx context.Context, sessionID string) (clients.SessionContext, error)
	Permission(ctx context.Context, channelID, userID string) (clients.Permission, error)
}

// Grant stores cached session context and user permissions until ExpiresAt.
type Grant struct {
	Context    clients.SessionContext
	Permission clients.Permission
	ExpiresAt  time.Time
}

// Service caches per-(session, user) access grants for at most 1,750 ms.
type Service struct {
	provider Provider
	now      func() time.Time

	mu     sync.RWMutex
	grants map[string]Grant
}

// NewService creates an access Service backed by the provided Provider.
func NewService(provider Provider) *Service {
	return &Service{
		provider: provider,
		now:      time.Now,
		grants:   make(map[string]Grant),
	}
}

func grantKey(sessionID, userID string) string {
	return sessionID + ":" + userID
}

// Peek returns a non-expired cached grant if present.
func (s *Service) Peek(sessionID, userID string) (Grant, bool) {
	now := s.now()
	s.mu.RLock()
	grant, ok := s.grants[grantKey(sessionID, userID)]
	s.mu.RUnlock()
	if !ok || !grant.ExpiresAt.After(now) {
		return Grant{}, false
	}
	return grant, true
}

// Forget evicts a single (sessionID, userID) cache entry.
func (s *Service) Forget(sessionID, userID string) {
	s.mu.Lock()
	delete(s.grants, grantKey(sessionID, userID))
	s.mu.Unlock()
}

// Refresh reloads session context and channel permissions and updates the cache.
func (s *Service) Refresh(ctx context.Context, sessionID, userID string) error {
	started := s.now()

	s.mu.Lock()
	for k, grant := range s.grants {
		if !grant.ExpiresAt.After(started) {
			delete(s.grants, k)
		}
	}
	s.mu.Unlock()

	sessionCtx, err := s.provider.Session(ctx, sessionID)
	if err != nil {
		s.Forget(sessionID, userID)
		return err
	}
	if sessionCtx.Visibility != "PUBLIC" {
		s.Forget(sessionID, userID)
		return apperror.New(apperror.CodeForbidden, 403, "Stream is not accessible", false)
	}
	if sessionCtx.Status != "LIVE" && sessionCtx.Status != "RECONNECTING" {
		s.Forget(sessionID, userID)
		return apperror.New(apperror.CodeClosed, 409, "Chat is not open", false)
	}

	perm, err := s.provider.Permission(ctx, sessionCtx.ChannelID, userID)
	if err != nil {
		s.Forget(sessionID, userID)
		return err
	}

	expiresAt := started.Add(cacheTTL)
	if !s.now().Before(expiresAt) {
		s.Forget(sessionID, userID)
		return apperror.Unavailable()
	}

	s.mu.Lock()
	s.grants[grantKey(sessionID, userID)] = Grant{
		Context:    sessionCtx,
		Permission: perm,
		ExpiresAt:  expiresAt,
	}
	s.mu.Unlock()
	return nil
}

// Require returns a valid grant verifying read permission and optionally send permission.
func (s *Service) Require(ctx context.Context, sessionID, userID string, send bool) (Grant, error) {
	grant, ok := s.Peek(sessionID, userID)
	if !ok {
		if err := s.Refresh(ctx, sessionID, userID); err != nil {
			return Grant{}, err
		}
		grant, ok = s.Peek(sessionID, userID)
	}
	if !ok {
		return Grant{}, apperror.Unavailable()
	}
	if !grant.Permission.CanRead {
		return Grant{}, apperror.New(apperror.CodeForbidden, 403, "You cannot access this chat", false)
	}
	if send && !grant.Permission.CanSend {
		return Grant{}, apperror.New(apperror.CodeBanned, 403, "You cannot send messages in this channel", false)
	}
	return grant, nil
}
