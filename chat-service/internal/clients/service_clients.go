package clients

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"reallive/chat-service/internal/apperror"
	"reallive/chat-service/internal/config"
)

const requestTimeout = 900 * time.Millisecond

var (
	validVisibilities = []string{"PUBLIC", "PRIVATE", "UNLISTED"}
	validStatuses     = []string{"READY", "LIVE", "RECONNECTING", "ENDED"}
)

// SessionContext describes a stream session returned by Stream Service.
type SessionContext struct {
	SessionID  string `json:"sessionId"`
	ChannelID  string `json:"channelId"`
	Visibility string `json:"visibility"`
	Status     string `json:"status"`
}

// Permission describes a user's channel chat access returned by Channel Service.
type Permission struct {
	UserID  string `json:"userId"`
	CanView bool   `json:"canView"`
	CanRead bool   `json:"canRead"`
	CanSend bool   `json:"canSend"`
}

// Snapshot describes a user's display profile returned by User Service.
type Snapshot struct {
	UserID      string  `json:"userId"`
	DisplayName string  `json:"displayName"`
	AvatarURL   *string `json:"avatarUrl"`
}

// Client calls Stream, Channel, and User private chat integration endpoints.
type Client struct {
	streamURL  string
	channelURL string
	userURL    string
	httpClient *http.Client
}

// NewClient creates a Client configured with strict timeouts and redirect rejection.
func NewClient(cfg config.Config) *Client {
	return &Client{
		streamURL:  strings.TrimRight(cfg.StreamURL, "/"),
		channelURL: strings.TrimRight(cfg.ChannelURL, "/"),
		userURL:    strings.TrimRight(cfg.UserURL, "/"),
		httpClient: &http.Client{
			Timeout: requestTimeout,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return errors.New("redirects are not allowed")
			},
		},
	}
}

type apiEnvelope[T any] struct {
	Status int `json:"status"`
	Code   int `json:"code"`
	Result *T  `json:"result"`
}

func doRequest[T any](ctx context.Context, client *http.Client, baseURL, path string, body any) (T, error) {
	var zero T
	reqCtx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()

	method := http.MethodGet
	var bodyReader io.Reader
	if body != nil {
		method = http.MethodPost
		encoded, err := json.Marshal(body)
		if err != nil {
			return zero, apperror.Unavailable()
		}
		bodyReader = bytes.NewReader(encoded)
	}

	req, err := http.NewRequestWithContext(reqCtx, method, baseURL+path, bodyReader)
	if err != nil {
		return zero, apperror.Unavailable()
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return zero, apperror.Unavailable()
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return zero, apperror.New(apperror.CodeNotFound, 404, "Stream or channel not found", false)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return zero, apperror.Unavailable()
	}

	var envelope apiEnvelope[T]
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&envelope); err != nil {
		return zero, apperror.Unavailable()
	}
	if envelope.Status != 200 || envelope.Code != 1000 || envelope.Result == nil {
		return zero, apperror.Unavailable()
	}

	return *envelope.Result, nil
}

// Session retrieves and validates a stream session's chat context.
func (c *Client) Session(ctx context.Context, sessionID string) (SessionContext, error) {
	value, err := doRequest[SessionContext](
		ctx,
		c.httpClient,
		c.streamURL,
		"/internal/api/streams/"+sessionID+"/chat-context",
		nil,
	)
	if err != nil {
		return SessionContext{}, err
	}
	if value.SessionID != sessionID ||
		!apperror.IsValidUUID(value.ChannelID) ||
		!slices.Contains(validVisibilities, value.Visibility) ||
		!slices.Contains(validStatuses, value.Status) {
		return SessionContext{}, apperror.Unavailable()
	}
	return value, nil
}

type rawPermission struct {
	ChannelID string `json:"channelId"`
	UserID    string `json:"userId"`
	CanView   *bool  `json:"canView"`
	CanRead   *bool  `json:"canRead"`
	CanSend   *bool  `json:"canSend"`
}

// Permission retrieves and validates a user's channel chat permissions.
func (c *Client) Permission(ctx context.Context, channelID, userID string) (Permission, error) {
	raw, err := doRequest[rawPermission](
		ctx,
		c.httpClient,
		c.channelURL,
		"/internal/api/channels/"+channelID+"/chat-access",
		struct {
			UserID string `json:"userId"`
		}{UserID: userID},
	)
	if err != nil {
		return Permission{}, err
	}
	if raw.ChannelID != channelID ||
		raw.UserID != userID ||
		raw.CanView == nil || raw.CanRead == nil || raw.CanSend == nil ||
		(*raw.CanRead && !*raw.CanView) ||
		(*raw.CanSend && !*raw.CanRead) {
		return Permission{}, apperror.Unavailable()
	}
	return Permission{
		UserID:  raw.UserID,
		CanView: *raw.CanView,
		CanRead: *raw.CanRead,
		CanSend: *raw.CanSend,
	}, nil
}

type rawSnapshot struct {
	UserID      string          `json:"userId"`
	DisplayName *string         `json:"displayName"`
	AvatarURL   json.RawMessage `json:"avatarUrl"`
}

// Profile retrieves and validates a user's sender snapshot.
func (c *Client) Profile(ctx context.Context, userID string) (Snapshot, error) {
	raw, err := doRequest[rawSnapshot](
		ctx,
		c.httpClient,
		c.userURL,
		"/internal/api/users/"+userID+"/chat-profile",
		nil,
	)
	if err != nil {
		return Snapshot{}, err
	}
	if raw.UserID != userID || raw.DisplayName == nil || strings.TrimSpace(*raw.DisplayName) == "" {
		return Snapshot{}, apperror.Unavailable()
	}
	if len(raw.AvatarURL) == 0 {
		return Snapshot{}, apperror.Unavailable()
	}
	var avatarURL *string
	if string(bytes.TrimSpace(raw.AvatarURL)) != "null" {
		var str string
		if err := json.Unmarshal(raw.AvatarURL, &str); err != nil {
			return Snapshot{}, apperror.Unavailable()
		}
		avatarURL = &str
	}
	return Snapshot{
		UserID:      raw.UserID,
		DisplayName: *raw.DisplayName,
		AvatarURL:   avatarURL,
	}, nil
}
