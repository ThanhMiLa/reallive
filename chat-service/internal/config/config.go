package config

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"

	"go.mongodb.org/mongo-driver/v2/x/mongo/driver/connstring"
)

const (
	DefaultPort            = 3001
	DefaultBindAddress     = "127.0.0.1"
	DefaultMongoURI        = "mongodb://127.0.0.1:27018/reallive_chat?replicaSet=rs0"
	DefaultMongoDatabase   = "reallive_chat"
	DefaultJWTIssuer       = "reallive.com"
	DefaultCookieName      = "access_token"
	DefaultAllowedOrigins  = "http://localhost:5173"
	DefaultStreamURL       = "http://127.0.0.1:8082/stream"
	DefaultChannelURL      = "http://127.0.0.1:8081/channel"
	DefaultUserURL         = "http://127.0.0.1:8080/user"
	DefaultRedisHost       = "127.0.0.1"
	DefaultRedisPort       = 6379
	DefaultRedisDatabase   = 0
	MinSignerKeyUTF8Length = 64
)

// RedisConfig holds Redis connection parameters for auth-state verification.
type RedisConfig struct {
	Host     string
	Port     int
	Username string
	Password string
	DB       int
}

// Config holds all validated runtime configuration for chat-service.
type Config struct {
	Port           int
	Host           string
	MongoURI       string
	MongoDatabase  string
	SignerKey      string
	Issuer         string
	CookieName     string
	AllowedOrigins []string
	StreamURL      string
	ChannelURL     string
	UserURL        string
	Redis          RedisConfig
}

// LookupFunc resolves environment variable values by key.
type LookupFunc func(key string) (string, bool)

// LoadFromEnv loads configuration from process environment variables, falling back to
// a local .env file in the current working directory unless NODE_ENV or APP_ENV is "test".
func LoadFromEnv() (Config, error) {
	return Load(buildEnvLookup(".env"))
}

// LoadMongoURIForIndexes resolves and validates MONGODB_URI (loading .env when appropriate)
// without requiring JWT or downstream service settings.
func LoadMongoURIForIndexes() (string, string, error) {
	lookup := buildEnvLookup(".env")
	uri, ok := lookup("MONGODB_URI")
	if !ok || strings.TrimSpace(uri) == "" {
		return "", "", errors.New("MONGODB_URI is required")
	}
	dbName, err := ExtractDatabaseName(uri)
	if err != nil {
		return "", "", err
	}
	return uri, dbName, nil
}

// ExtractDatabaseName parses a MongoDB connection URI and returns its database name,
// defaulting to reallive_chat when none is specified in the URI.
func ExtractDatabaseName(uri string) (string, error) {
	cs, err := connstring.ParseAndValidate(uri)
	if err != nil {
		return "", fmt.Errorf("invalid MONGODB_URI: %w", err)
	}
	if strings.TrimSpace(cs.Database) == "" {
		return DefaultMongoDatabase, nil
	}
	return cs.Database, nil
}

// Load builds and validates Config using the provided lookup function.
func Load(lookup LookupFunc) (Config, error) {
	port, err := parsePort(lookup, "PORT", DefaultPort, "Invalid PORT")
	if err != nil {
		return Config{}, err
	}

	host := stringOrDefault(lookup, "BACKEND_BIND_ADDRESS", DefaultBindAddress)
	mongoURI := stringOrDefault(lookup, "MONGODB_URI", DefaultMongoURI)
	mongoDatabase, err := ExtractDatabaseName(mongoURI)
	if err != nil {
		return Config{}, err
	}

	signerKey, _ := lookup("JWT_SIGNER_KEY")
	if len([]byte(signerKey)) < MinSignerKeyUTF8Length {
		return Config{}, errors.New("JWT_SIGNER_KEY must contain at least 64 UTF-8 bytes")
	}

	issuer := stringOrDefault(lookup, "JWT_ISSUER", DefaultJWTIssuer)
	cookieName := stringOrDefault(lookup, "ACCESS_TOKEN_COOKIE_NAME", DefaultCookieName)

	rawOrigins := stringOrDefault(lookup, "AUTH_ALLOWED_ORIGINS", DefaultAllowedOrigins)
	origins := parseOrigins(rawOrigins)
	if len(origins) == 0 {
		return Config{}, errors.New("Explicit allowed origins are required")
	}
	for _, origin := range origins {
		if origin == "*" {
			return Config{}, errors.New("Explicit allowed origins are required")
		}
	}

	streamURL := stringOrDefault(lookup, "STREAM_SERVICE_URL", DefaultStreamURL)
	channelURL := stringOrDefault(lookup, "CHANNEL_SERVICE_URL", DefaultChannelURL)
	userURL := stringOrDefault(lookup, "USER_SERVICE_URL", DefaultUserURL)

	redisHost := stringOrDefault(lookup, "REDIS_HOST", DefaultRedisHost)
	redisPort, err := parsePort(lookup, "REDIS_PORT", DefaultRedisPort, "Invalid REDIS_PORT")
	if err != nil {
		return Config{}, err
	}
	redisUsername, _ := lookup("REDIS_USERNAME")
	redisPassword, _ := lookup("REDIS_PASSWORD")
	redisDB, err := parseNonNegativeInt(lookup, "REDIS_DATABASE", DefaultRedisDatabase, "Invalid REDIS_DATABASE")
	if err != nil {
		return Config{}, err
	}

	return Config{
		Port:           port,
		Host:           host,
		MongoURI:       mongoURI,
		MongoDatabase:  mongoDatabase,
		SignerKey:      signerKey,
		Issuer:         issuer,
		CookieName:     cookieName,
		AllowedOrigins: origins,
		StreamURL:      streamURL,
		ChannelURL:     channelURL,
		UserURL:        userURL,
		Redis: RedisConfig{
			Host:     redisHost,
			Port:     redisPort,
			Username: redisUsername,
			Password: redisPassword,
			DB:       redisDB,
		},
	}, nil
}

func buildEnvLookup(dotenvPath string) LookupFunc {
	if os.Getenv("NODE_ENV") == "test" || os.Getenv("APP_ENV") == "test" {
		return os.LookupEnv
	}
	fileValues := parseDotEnvFile(dotenvPath)
	return func(key string) (string, bool) {
		if val, ok := os.LookupEnv(key); ok {
			return val, true
		}
		val, ok := fileValues[key]
		return val, ok
	}
}

func parseDotEnvFile(path string) map[string]string {
	result := make(map[string]string)
	f, err := os.Open(path)
	if err != nil {
		return result
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "export ") {
			line = strings.TrimSpace(strings.TrimPrefix(line, "export "))
		}
		eq := strings.IndexByte(line, '=')
		if eq <= 0 {
			continue
		}
		key := strings.TrimSpace(line[:eq])
		val := strings.TrimSpace(line[eq+1:])
		if len(val) >= 2 && ((val[0] == '"' && val[len(val)-1] == '"') || (val[0] == '\'' && val[len(val)-1] == '\'')) {
			val = val[1 : len(val)-1]
		}
		if key != "" {
			result[key] = val
		}
	}
	return result
}

func stringOrDefault(lookup LookupFunc, key, fallback string) string {
	val, ok := lookup(key)
	if !ok {
		return fallback
	}
	return val
}

func parsePort(lookup LookupFunc, key string, fallback int, errMsg string) (int, error) {
	raw, ok := lookup(key)
	if !ok {
		return fallback, nil
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return 0, errors.New(errMsg)
	}
	val, err := strconv.Atoi(trimmed)
	if err != nil || val < 1 || val > 65535 {
		return 0, errors.New(errMsg)
	}
	return val, nil
}

func parseNonNegativeInt(lookup LookupFunc, key string, fallback int, errMsg string) (int, error) {
	raw, ok := lookup(key)
	if !ok {
		return fallback, nil
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return 0, errors.New(errMsg)
	}
	val, err := strconv.Atoi(trimmed)
	if err != nil || val < 0 {
		return 0, errors.New(errMsg)
	}
	return val, nil
}

func parseOrigins(raw string) []string {
	parts := strings.Split(raw, ",")
	origins := make([]string, 0, len(parts))
	for _, part := range parts {
		trimmed := strings.TrimSpace(part)
		if trimmed != "" {
			origins = append(origins, trimmed)
		}
	}
	return origins
}
