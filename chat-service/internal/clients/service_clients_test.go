package clients

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"reallive/chat-service/internal/apperror"
	"reallive/chat-service/internal/config"
)

func TestClientSessionPermissionProfile(t *testing.T) {
	sessionID := uuid.NewString()
	channelID := uuid.NewString()
	userID := uuid.NewString()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Empty(t, r.Header.Get("x-internal-token"))
		assert.Equal(t, "application/json", r.Header.Get("Content-Type"))

		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/stream/internal/api/streams/" + sessionID + "/chat-context":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": 200,
				"code":   1000,
				"result": map[string]any{
					"sessionId":  sessionID,
					"channelId":  channelID,
					"visibility": "PUBLIC",
					"status":     "LIVE",
				},
			})
		case "/channel/internal/api/channels/" + channelID + "/chat-access":
			var body map[string]any
			require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			assert.Equal(t, map[string]any{"userId": userID}, body)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": 200,
				"code":   1000,
				"result": map[string]any{
					"channelId": channelID,
					"userId":    userID,
					"canView":   true,
					"canRead":   true,
					"canSend":   false,
				},
			})
		case "/user/internal/api/users/" + userID + "/chat-profile":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": 200,
				"code":   1000,
				"result": map[string]any{
					"userId":      userID,
					"displayName": "Viewer",
					"avatarUrl":   nil,
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c := NewClient(config.Config{
		StreamURL:  srv.URL + "/stream/",
		ChannelURL: srv.URL + "/channel",
		UserURL:    srv.URL + "/user",
	})

	sess, err := c.Session(context.Background(), sessionID)
	require.NoError(t, err)
	assert.Equal(t, channelID, sess.ChannelID)
	assert.Equal(t, "LIVE", sess.Status)

	perm, err := c.Permission(context.Background(), channelID, userID)
	require.NoError(t, err)
	assert.True(t, perm.CanRead)
	assert.False(t, perm.CanSend)

	prof, err := c.Profile(context.Background(), userID)
	require.NoError(t, err)
	assert.Equal(t, "Viewer", prof.DisplayName)
	assert.Nil(t, prof.AvatarURL)

	_, err = c.Session(context.Background(), uuid.NewString())
	require.Error(t, err)
	assert.Equal(t, 404, apperror.ToProblem(err).Status)
	assert.Equal(t, apperror.CodeNotFound, apperror.ToProblem(err).Code)
}

func TestClientRejectsRedirectsAndInvalidPayloads(t *testing.T) {
	sessionID := uuid.NewString()
	channelID := uuid.NewString()
	userID := uuid.NewString()

	var handler http.HandlerFunc
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handler(w, r)
	}))
	defer srv.Close()

	c := NewClient(config.Config{
		StreamURL:  srv.URL,
		ChannelURL: srv.URL,
		UserURL:    srv.URL,
	})

	t.Run("rejects redirects", func(t *testing.T) {
		handler = func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "/elsewhere", http.StatusFound)
		}
		_, err := c.Session(context.Background(), sessionID)
		require.Error(t, err)
		assert.Equal(t, 503, apperror.ToProblem(err).Status)
	})

	t.Run("rejects inconsistent permission booleans", func(t *testing.T) {
		handler = func(w http.ResponseWriter, _ *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": 200,
				"code":   1000,
				"result": map[string]any{
					"channelId": channelID,
					"userId":    userID,
					"canView":   false,
					"canRead":   true,
					"canSend":   true,
				},
			})
		}
		_, err := c.Permission(context.Background(), channelID, userID)
		require.Error(t, err)
		assert.Equal(t, 503, apperror.ToProblem(err).Status)
	})

	t.Run("rejects missing boolean in permission", func(t *testing.T) {
		handler = func(w http.ResponseWriter, _ *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": 200,
				"code":   1000,
				"result": map[string]any{
					"channelId": channelID,
					"userId":    userID,
					"canView":   true,
					"canRead":   true,
				},
			})
		}
		_, err := c.Permission(context.Background(), channelID, userID)
		require.Error(t, err)
		assert.Equal(t, 503, apperror.ToProblem(err).Status)
	})

	t.Run("rejects blank displayName or missing avatarUrl", func(t *testing.T) {
		handler = func(w http.ResponseWriter, _ *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": 200,
				"code":   1000,
				"result": map[string]any{
					"userId":      userID,
					"displayName": "   ",
					"avatarUrl":   nil,
				},
			})
		}
		_, err := c.Profile(context.Background(), userID)
		require.Error(t, err)
		assert.Equal(t, 503, apperror.ToProblem(err).Status)
	})
}
