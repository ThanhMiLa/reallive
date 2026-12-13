package chat

import (
	"context"
	"time"

	"github.com/google/uuid"

	"reallive/chat-service/internal/access"
	"reallive/chat-service/internal/apperror"
	"reallive/chat-service/internal/auth"
	"reallive/chat-service/internal/clients"
	"reallive/chat-service/internal/cursor"
	"reallive/chat-service/internal/repo"
	"reallive/chat-service/internal/roomqueue"
)

// Authenticator validates cookies and access tokens.
type Authenticator interface {
	Authenticate(ctx context.Context, cookieHeader string) (auth.Principal, error)
	Verify(ctx context.Context, token string) (auth.Principal, error)
}

// AccessChecker validates session lifecycle and channel chat permissions.
type AccessChecker interface {
	Require(ctx context.Context, sessionID, userID string, send bool) (access.Grant, error)
}

// ProfileProvider fetches user display snapshots.
type ProfileProvider interface {
	Profile(ctx context.Context, userID string) (clients.Snapshot, error)
}

// Repository defines the persistence operations required by Service.
type Repository interface {
	HistoryRepository
	WithTransaction(ctx context.Context, fn func(ctx context.Context) error) error
	FindByClientMessageID(ctx context.Context, streamID, userID, clientMessageID string) (*repo.StoredMessage, error)
	IncrementCounter(ctx context.Context, streamID string) (*repo.Counter, error)
	InsertMessage(ctx context.Context, doc repo.StoredMessage) error
}

// Service coordinates authorization, idempotency, transactional persistence, and history reads.
type Service struct {
	auth     Authenticator
	access   AccessChecker
	profiles ProfileProvider
	repo     Repository
	queue    *roomqueue.Queue
	history  *HistoryService
	now      func() time.Time
	newID    func() string
}

// NewService constructs a chat domain Service.
func NewService(
	authenticator Authenticator,
	accessChecker AccessChecker,
	profiles ProfileProvider,
	repository Repository,
	queue *roomqueue.Queue,
) *Service {
	return &Service{
		auth:     authenticator,
		access:   accessChecker,
		profiles: profiles,
		repo:     repository,
		queue:    queue,
		history:  NewHistoryService(repository),
		now:      time.Now,
		newID:    uuid.NewString,
	}
}

// History authenticates, authorizes, loads a page of messages, and re-verifies access before returning.
func (s *Service) History(ctx context.Context, cookieHeader, rawSessionID string, query HistoryQuery) (HistoryPage, error) {
	sessionID, err := apperror.ParseUUID(rawSessionID)
	if err != nil {
		return HistoryPage{}, err
	}

	principal, err := s.auth.Authenticate(ctx, cookieHeader)
	if err != nil {
		return HistoryPage{}, err
	}
	if _, err := s.access.Require(ctx, sessionID, principal.UserID, false); err != nil {
		return HistoryPage{}, err
	}

	page, err := s.history.History(ctx, sessionID, query)
	if err != nil {
		return HistoryPage{}, err
	}

	if _, err := s.auth.Verify(ctx, principal.Token); err != nil {
		return HistoryPage{}, err
	}
	if _, err := s.access.Require(ctx, sessionID, principal.UserID, false); err != nil {
		return HistoryPage{}, err
	}
	return page, nil
}

// Watermark returns the current committed sequence number for sessionID (or 0 if none).
func (s *Service) Watermark(ctx context.Context, sessionID string) (int64, error) {
	counter, err := s.repo.FindCounterBySessionID(ctx, sessionID)
	if err != nil {
		return 0, err
	}
	if counter == nil {
		return 0, nil
	}
	return counter.Value, nil
}

// Send validates, authorizes, persists transactionally inside the per-room queue,
// and invokes deliver only after commit when a new message is created.
func (s *Service) Send(
	ctx context.Context,
	token string,
	input SendInput,
	deliver func(Message),
) (Message, error) {
	sessionID, err := apperror.ParseUUID(input.SessionID)
	if err != nil {
		return Message{}, err
	}
	clientMessageID, err := apperror.ParseUUID(input.ClientMessageID)
	if err != nil {
		return Message{}, err
	}
	content, err := apperror.ValidateContent(input.Content)
	if err != nil {
		return Message{}, err
	}

	return roomqueue.Do(s.queue, sessionID, func() (Message, error) {
		principal, err := s.auth.Verify(ctx, token)
		if err != nil {
			return Message{}, err
		}
		if _, err := s.access.Require(ctx, sessionID, principal.UserID, true); err != nil {
			return Message{}, err
		}

		snapshot, err := s.profiles.Profile(ctx, principal.UserID)
		if err != nil {
			return Message{}, err
		}

		if _, err := s.auth.Verify(ctx, token); err != nil {
			return Message{}, err
		}
		grant, err := s.access.Require(ctx, sessionID, principal.UserID, true)
		if err != nil {
			return Message{}, err
		}

		msg, created, err := s.persist(ctx, CreateMessageInput{
			SessionID:       sessionID,
			ChannelID:       grant.Context.ChannelID,
			UserID:          principal.UserID,
			ClientMessageID: clientMessageID,
			Content:         content,
			Snapshot:        snapshot,
		})
		if err != nil {
			return Message{}, err
		}

		if created && deliver != nil {
			deliver(msg)
		}
		return msg, nil
	})
}

func (s *Service) persist(ctx context.Context, input CreateMessageInput) (Message, bool, error) {
	// Allocate ID and timestamp outside the transaction so driver retries stay deterministic.
	id := s.newID()
	createdAt := s.now().UTC()

	var (
		stored  repo.StoredMessage
		created bool
	)
	err := s.repo.WithTransaction(ctx, func(txCtx context.Context) error {
		existing, err := s.repo.FindByClientMessageID(txCtx, input.SessionID, input.UserID, input.ClientMessageID)
		if err != nil {
			return err
		}
		if existing != nil {
			if existing.Content != input.Content {
				return apperror.New(
					apperror.CodeMessageConflict,
					409,
					"Message identifier was already used for different content",
					false,
				)
			}
			stored = *existing
			created = false
			return nil
		}

		counter, err := s.repo.IncrementCounter(txCtx, input.SessionID)
		if err != nil {
			return err
		}
		if counter == nil || counter.Value < 1 || counter.Value > cursor.MaxSafeInteger {
			return apperror.Unavailable()
		}

		doc := ToDocument(input, id, counter.Value, createdAt)
		if err := s.repo.InsertMessage(txCtx, doc); err != nil {
			return err
		}
		stored = doc
		created = true
		return nil
	})
	if err != nil {
		return Message{}, false, err
	}
	return ToMessage(stored), created, nil
}
