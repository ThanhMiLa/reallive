package auth

import (
	"context"
	"errors"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"reallive/chat-service/internal/apperror"
	"reallive/chat-service/internal/config"
)

type fakeStore struct {
	data    map[string]any
	mgetErr error
	pingErr error
}

func (f *fakeStore) MGet(_ context.Context, keys ...string) ([]any, error) {
	if f.mgetErr != nil {
		return nil, f.mgetErr
	}
	out := make([]any, len(keys))
	for i, k := range keys {
		out[i] = f.data[k]
	}
	return out, nil
}

func (f *fakeStore) Ping(_ context.Context) error {
	return f.pingErr
}

func (f *fakeStore) Close() error {
	return nil
}

func testConfig() config.Config {
	return config.Config{
		SignerKey:  strings.Repeat("auth-test-key-", 6),
		Issuer:     "reallive.com",
		CookieName: "access_token",
	}
}

func signToken(t *testing.T, method jwt.SigningMethod, key string, claims jwt.MapClaims) string {
	t.Helper()
	tok := jwt.NewWithClaims(method, claims)
	signed, err := tok.SignedString([]byte(key))
	require.NoError(t, err)
	return signed
}

func TestExtractToken(t *testing.T) {
	svc := NewServiceWithStore(testConfig(), &fakeStore{})

	tok, err := svc.ExtractToken("other=1; access_token=a+b%2Fc%3D ; foo=bar")
	require.NoError(t, err)
	// '+' must NOT become space (matches JS decodeURIComponent).
	assert.Equal(t, "a+b/c=", tok)

	_, err = svc.ExtractToken("")
	require.Error(t, err)
	assert.Equal(t, 401, apperror.ToProblem(err).Status)

	_, err = svc.ExtractToken("access_token=one; access_token=two")
	require.Error(t, err)
	assert.Equal(t, 401, apperror.ToProblem(err).Status)

	_, err = svc.ExtractToken("access_token=%ZZ")
	require.Error(t, err)
	assert.Equal(t, 401, apperror.ToProblem(err).Status)

	_, err = svc.ExtractToken("access_token=%C0%AF")
	require.Error(t, err)
	assert.Equal(t, 401, apperror.ToProblem(err).Status)
}

func TestVerifyAndAuthenticate(t *testing.T) {
	cfg := testConfig()
	now := time.Unix(1_700_000_000, 0).UTC()
	userID := uuid.NewString()
	jti := uuid.NewString()

	makeStore := func() *fakeStore {
		return &fakeStore{
			data: map[string]any{
				"auth:status:" + userID:      "ACTIVE",
				"auth:authorities:" + userID: `["ROLE_USER"]`,
			},
		}
	}

	makeClaims := func() jwt.MapClaims {
		return jwt.MapClaims{
			"sub":  strings.ToUpper(userID),
			"iss":  cfg.Issuer,
			"iat":  now.Unix(),
			"exp":  now.Unix() + 300,
			"jti":  jti,
			"type": "ACCESS",
		}
	}

	t.Run("valid cookie and active redis state", func(t *testing.T) {
		svc := NewServiceWithStore(cfg, makeStore())
		svc.now = func() time.Time { return now }

		tok := signToken(t, jwt.SigningMethodHS512, cfg.SignerKey, makeClaims())
		principal, err := svc.Authenticate(context.Background(), "access_token="+url.PathEscape(tok))
		require.NoError(t, err)
		assert.Equal(t, userID, principal.UserID)
		assert.Equal(t, tok, principal.Token)
		assert.Equal(t, now.Add(300*time.Second), principal.ExpiresAt)
	})

	t.Run("rejects wrong signing algorithm HS256", func(t *testing.T) {
		svc := NewServiceWithStore(cfg, makeStore())
		svc.now = func() time.Time { return now }

		tok := signToken(t, jwt.SigningMethodHS256, cfg.SignerKey, makeClaims())
		_, err := svc.Verify(context.Background(), tok)
		require.Error(t, err)
		assert.Equal(t, 401, apperror.ToProblem(err).Status)
	})

	t.Run("rejects invalid claims", func(t *testing.T) {
		svc := NewServiceWithStore(cfg, makeStore())
		svc.now = func() time.Time { return now }

		mutations := []struct {
			name   string
			mutate func(jwt.MapClaims)
		}{
			{"wrong issuer", func(c jwt.MapClaims) { c["iss"] = "other.com" }},
			{"refresh type", func(c jwt.MapClaims) { c["type"] = "REFRESH" }},
			{"blank jti", func(c jwt.MapClaims) { c["jti"] = "   " }},
			{"invalid sub", func(c jwt.MapClaims) { c["sub"] = "not-a-uuid" }},
			{"future iat", func(c jwt.MapClaims) { c["iat"] = now.Unix() + 1 }},
			{"future nbf", func(c jwt.MapClaims) { c["nbf"] = now.Unix() + 1 }},
			{"float nbf", func(c jwt.MapClaims) { c["nbf"] = float64(now.Unix()) - 0.5 }},
			{"expired exp", func(c jwt.MapClaims) { c["exp"] = now.Unix() }},
			{"exp <= iat", func(c jwt.MapClaims) { c["exp"] = now.Unix() - 1 }},
			{"float exp", func(c jwt.MapClaims) { c["exp"] = float64(now.Unix()) + 10.5 }},
		}

		for _, tc := range mutations {
			t.Run(tc.name, func(t *testing.T) {
				claims := makeClaims()
				tc.mutate(claims)
				tok := signToken(t, jwt.SigningMethodHS512, cfg.SignerKey, claims)
				_, err := svc.Verify(context.Background(), tok)
				require.Error(t, err)
				assert.Equal(t, 401, apperror.ToProblem(err).Status)
				assert.Equal(t, apperror.CodeUnauthenticated, apperror.ToProblem(err).Code)
			})
		}
	})

	t.Run("revoked token returns 401", func(t *testing.T) {
		store := makeStore()
		store.data["auth:revoked:access:"+jti] = "1"
		svc := NewServiceWithStore(cfg, store)
		svc.now = func() time.Time { return now }

		tok := signToken(t, jwt.SigningMethodHS512, cfg.SignerKey, makeClaims())
		_, err := svc.Verify(context.Background(), tok)
		require.Error(t, err)
		p := apperror.ToProblem(err)
		assert.Equal(t, 401, p.Status)
		assert.Equal(t, apperror.CodeUnauthenticated, p.Code)
		assert.Equal(t, "Access token has been revoked", p.Message)
	})

	t.Run("banned status returns 403 ACCOUNT_BANNED", func(t *testing.T) {
		store := makeStore()
		store.data["auth:status:"+userID] = "BANNED"
		svc := NewServiceWithStore(cfg, store)
		svc.now = func() time.Time { return now }

		tok := signToken(t, jwt.SigningMethodHS512, cfg.SignerKey, makeClaims())
		_, err := svc.Verify(context.Background(), tok)
		require.Error(t, err)
		p := apperror.ToProblem(err)
		assert.Equal(t, 403, p.Status)
		assert.Equal(t, apperror.CodeAccountBanned, p.Code)
	})

	t.Run("past nbf claim is valid", func(t *testing.T) {
		svc := NewServiceWithStore(cfg, makeStore())
		svc.now = func() time.Time { return now }
		claims := makeClaims()
		claims["nbf"] = now.Unix() - 5
		tok := signToken(t, jwt.SigningMethodHS512, cfg.SignerKey, claims)
		_, err := svc.Verify(context.Background(), tok)
		require.NoError(t, err)
	})

	t.Run("empty authorities array is valid", func(t *testing.T) {
		store := makeStore()
		store.data["auth:authorities:"+userID] = `[]`
		svc := NewServiceWithStore(cfg, store)
		svc.now = func() time.Time { return now }

		tok := signToken(t, jwt.SigningMethodHS512, cfg.SignerKey, makeClaims())
		_, err := svc.Verify(context.Background(), tok)
		require.NoError(t, err)
	})

	t.Run("missing or corrupt redis state fails closed with 503", func(t *testing.T) {
		tok := signToken(t, jwt.SigningMethodHS512, cfg.SignerKey, makeClaims())

		cases := []struct {
			name  string
			store *fakeStore
		}{
			{"redis error", &fakeStore{mgetErr: errors.New("connection refused")}},
			{"missing status", &fakeStore{data: map[string]any{"auth:authorities:" + userID: `["ROLE_USER"]`}}},
			{"unknown status", &fakeStore{data: map[string]any{"auth:status:" + userID: "PENDING", "auth:authorities:" + userID: `["ROLE_USER"]`}}},
			{"missing authorities", &fakeStore{data: map[string]any{"auth:status:" + userID: "ACTIVE"}}},
			{"null authorities", &fakeStore{data: map[string]any{"auth:status:" + userID: "ACTIVE", "auth:authorities:" + userID: "null"}}},
			{"blank authority", &fakeStore{data: map[string]any{"auth:status:" + userID: "ACTIVE", "auth:authorities:" + userID: `["  "]`}}},
			{"non-string authority", &fakeStore{data: map[string]any{"auth:status:" + userID: "ACTIVE", "auth:authorities:" + userID: `[123]`}}},
			{"invalid json", &fakeStore{data: map[string]any{"auth:status:" + userID: "ACTIVE", "auth:authorities:" + userID: "not-json"}}},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				svc := NewServiceWithStore(cfg, tc.store)
				svc.now = func() time.Time { return now }
				_, err := svc.Verify(context.Background(), tok)
				require.Error(t, err)
				p := apperror.ToProblem(err)
				assert.Equal(t, 503, p.Status)
				assert.Equal(t, apperror.CodeUnavailable, p.Code)
				assert.True(t, p.Retryable)
			})
		}
	})
}
