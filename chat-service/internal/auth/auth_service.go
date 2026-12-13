package auth

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/golang-jwt/jwt/v5"
	"github.com/redis/go-redis/v9"

	"reallive/chat-service/internal/apperror"
	"reallive/chat-service/internal/config"
)

const redisTimeout = time.Second

// Principal represents an authenticated user and their validated access token.
type Principal struct {
	UserID    string
	Token     string
	ExpiresAt time.Time
}

// Store abstracts the Redis auth-state operations needed by Service.
type Store interface {
	MGet(ctx context.Context, keys ...string) ([]any, error)
	Ping(ctx context.Context) error
	Close() error
}

type redisStore struct {
	client *redis.Client
}

func (r *redisStore) MGet(ctx context.Context, keys ...string) ([]any, error) {
	return r.client.MGet(ctx, keys...).Result()
}

func (r *redisStore) Ping(ctx context.Context) error {
	return r.client.Ping(ctx).Err()
}

func (r *redisStore) Close() error {
	return r.client.Close()
}

// Service validates cookies, HS512 access JWTs, and Redis account/revocation state.
type Service struct {
	cfg         config.Config
	store       Store
	redisClient *redis.Client
	now         func() time.Time
}

// NewService constructs a Service connected to the configured Redis instance.
func NewService(cfg config.Config) *Service {
	client := redis.NewClient(&redis.Options{
		Addr:         fmt.Sprintf("%s:%d", cfg.Redis.Host, cfg.Redis.Port),
		Username:     cfg.Redis.Username,
		Password:     cfg.Redis.Password,
		DB:           cfg.Redis.DB,
		DialTimeout:  redisTimeout,
		ReadTimeout:  redisTimeout,
		WriteTimeout: redisTimeout,
		MaxRetries:   1,
	})
	return &Service{
		cfg:         cfg,
		store:       &redisStore{client: client},
		redisClient: client,
		now:         time.Now,
	}
}

// NewServiceWithStore constructs a Service backed by a custom Store (for unit tests).
func NewServiceWithStore(cfg config.Config, store Store) *Service {
	return &Service{
		cfg:   cfg,
		store: store,
		now:   time.Now,
	}
}

// Redis exposes the underlying *redis.Client for integration tests.
func (s *Service) Redis() *redis.Client {
	return s.redisClient
}

// Ping verifies Redis connectivity within the configured timeout.
func (s *Service) Ping(ctx context.Context) error {
	pingCtx, cancel := context.WithTimeout(ctx, redisTimeout)
	defer cancel()
	return s.store.Ping(pingCtx)
}

// Close closes the underlying Redis client.
func (s *Service) Close() error {
	if s.store == nil {
		return nil
	}
	return s.store.Close()
}

// ExtractToken extracts and URL-decodes the single access-token cookie from a Cookie header.
func (s *Service) ExtractToken(cookieHeader string) (string, error) {
	prefix := s.cfg.CookieName + "="
	var matches []string
	for _, part := range strings.Split(cookieHeader, ";") {
		trimmed := strings.TrimSpace(part)
		if strings.HasPrefix(trimmed, prefix) {
			matches = append(matches, trimmed[len(prefix):])
		}
	}
	if len(matches) != 1 {
		return "", apperror.New(apperror.CodeUnauthenticated, 401, "Sign in to use chat", false)
	}
	decoded, err := url.PathUnescape(matches[0])
	if err != nil || !utf8.ValidString(decoded) {
		return "", apperror.New(apperror.CodeUnauthenticated, 401, "Invalid access token", false)
	}
	return decoded, nil
}

// Authenticate extracts the access-token cookie and validates both JWT and Redis auth state.
func (s *Service) Authenticate(ctx context.Context, cookieHeader string) (Principal, error) {
	token, err := s.ExtractToken(cookieHeader)
	if err != nil {
		return Principal{}, err
	}
	return s.Verify(ctx, token)
}

// Verify validates an HS512 ACCESS JWT and checks Redis status, revocation, and authorities.
func (s *Service) Verify(ctx context.Context, token string) (Principal, error) {
	principal, jti, err := s.verifyJWT(token)
	if err != nil {
		return Principal{}, apperror.New(apperror.CodeUnauthenticated, 401, "Invalid or expired access token", false)
	}

	redisCtx, cancel := context.WithTimeout(ctx, redisTimeout)
	defer cancel()

	values, err := s.store.MGet(
		redisCtx,
		"auth:status:"+principal.UserID,
		"auth:revoked:access:"+jti,
		"auth:authorities:"+principal.UserID,
	)
	if err != nil || len(values) != 3 {
		return Principal{}, apperror.Unavailable()
	}

	if values[1] != nil {
		return Principal{}, apperror.New(apperror.CodeUnauthenticated, 401, "Access token has been revoked", false)
	}

	status, _ := values[0].(string)
	if status == "BANNED" {
		return Principal{}, apperror.New(apperror.CodeAccountBanned, 403, "Account is banned", false)
	}

	authoritiesRaw, ok := values[2].(string)
	if status != "ACTIVE" || !ok {
		return Principal{}, apperror.Unavailable()
	}
	if !isValidAuthoritiesJSON(authoritiesRaw) {
		return Principal{}, apperror.Unavailable()
	}

	return principal, nil
}

func (s *Service) verifyJWT(rawToken string) (Principal, string, error) {
	parser := jwt.NewParser(
		jwt.WithValidMethods([]string{jwt.SigningMethodHS512.Alg()}),
		jwt.WithJSONNumber(),
		jwt.WithoutClaimsValidation(),
	)

	claims := jwt.MapClaims{}
	parsed, err := parser.ParseWithClaims(rawToken, claims, func(token *jwt.Token) (any, error) {
		if token.Method != jwt.SigningMethodHS512 {
			return nil, fmt.Errorf("unexpected signing method: %v", token.Header["alg"])
		}
		return []byte(s.cfg.SignerKey), nil
	})
	if err != nil || parsed == nil || !parsed.Valid {
		return Principal{}, "", fmt.Errorf("invalid jwt")
	}

	iss, ok := claims["iss"].(string)
	if !ok || iss != s.cfg.Issuer {
		return Principal{}, "", fmt.Errorf("invalid issuer")
	}

	tokenType, ok := claims["type"].(string)
	if !ok || tokenType != "ACCESS" {
		return Principal{}, "", fmt.Errorf("invalid token type")
	}

	jti, ok := claims["jti"].(string)
	if !ok || strings.TrimSpace(jti) == "" {
		return Principal{}, "", fmt.Errorf("invalid jti")
	}

	sub, ok := claims["sub"].(string)
	if !ok {
		return Principal{}, "", fmt.Errorf("missing sub")
	}
	userID, err := apperror.ParseUUID(sub)
	if err != nil {
		return Principal{}, "", err
	}

	iat, ok := claimInt64(claims["iat"])
	if !ok {
		return Principal{}, "", fmt.Errorf("invalid iat")
	}
	exp, ok := claimInt64(claims["exp"])
	if !ok {
		return Principal{}, "", fmt.Errorf("invalid exp")
	}

	nowSec := s.now().Unix()
	if iat > nowSec || exp <= iat || exp <= nowSec {
		return Principal{}, "", fmt.Errorf("expired or invalid token timestamps")
	}
	if rawNbf, hasNbf := claims["nbf"]; hasNbf {
		nbf, ok := claimInt64(rawNbf)
		if !ok || nbf > nowSec {
			return Principal{}, "", fmt.Errorf("token not yet valid")
		}
	}

	return Principal{
		UserID:    userID,
		Token:     rawToken,
		ExpiresAt: time.Unix(exp, 0).UTC(),
	}, jti, nil
}

func claimInt64(value any) (int64, bool) {
	num, ok := value.(json.Number)
	if !ok {
		return 0, false
	}
	parsed, err := strconv.ParseInt(num.String(), 10, 64)
	if err != nil {
		return 0, false
	}
	return parsed, true
}

func isValidAuthoritiesJSON(raw string) bool {
	dec := json.NewDecoder(bytes.NewReader([]byte(raw)))
	var roles []any
	if err := dec.Decode(&roles); err != nil {
		return false
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return false
	}
	if roles == nil {
		return false
	}
	for _, role := range roles {
		str, ok := role.(string)
		if !ok || strings.TrimSpace(str) == "" {
			return false
		}
	}
	return true
}
