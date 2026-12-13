package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func validSignerKey() string {
	return strings.Repeat("k", 64)
}

func mapLookup(values map[string]string) LookupFunc {
	return func(key string) (string, bool) {
		v, ok := values[key]
		return v, ok
	}
}

func TestLoadDefaults(t *testing.T) {
	cfg, err := Load(mapLookup(map[string]string{
		"JWT_SIGNER_KEY": validSignerKey(),
	}))
	require.NoError(t, err)

	assert.Equal(t, 3001, cfg.Port)
	assert.Equal(t, "127.0.0.1", cfg.Host)
	assert.Equal(t, DefaultMongoURI, cfg.MongoURI)
	assert.Equal(t, "reallive_chat", cfg.MongoDatabase)
	assert.Equal(t, validSignerKey(), cfg.SignerKey)
	assert.Equal(t, "reallive.com", cfg.Issuer)
	assert.Equal(t, "access_token", cfg.CookieName)
	assert.Equal(t, []string{"http://localhost:5173"}, cfg.AllowedOrigins)
	assert.Equal(t, "http://127.0.0.1:8082/stream", cfg.StreamURL)
	assert.Equal(t, "http://127.0.0.1:8081/channel", cfg.ChannelURL)
	assert.Equal(t, "http://127.0.0.1:8080/user", cfg.UserURL)
	assert.Equal(t, RedisConfig{
		Host:     "127.0.0.1",
		Port:     6379,
		Username: "",
		Password: "",
		DB:       0,
	}, cfg.Redis)
}

func TestLoadValidationErrors(t *testing.T) {
	tests := []struct {
		name    string
		env     map[string]string
		wantErr string
	}{
		{
			name:    "missing signer key",
			env:     map[string]string{},
			wantErr: "JWT_SIGNER_KEY must contain at least 64 UTF-8 bytes",
		},
		{
			name: "short signer key",
			env: map[string]string{
				"JWT_SIGNER_KEY": strings.Repeat("a", 63),
			},
			wantErr: "JWT_SIGNER_KEY must contain at least 64 UTF-8 bytes",
		},
		{
			name: "empty PORT",
			env: map[string]string{
				"JWT_SIGNER_KEY": validSignerKey(),
				"PORT":           "",
			},
			wantErr: "Invalid PORT",
		},
		{
			name: "non-numeric PORT",
			env: map[string]string{
				"JWT_SIGNER_KEY": validSignerKey(),
				"PORT":           "abc",
			},
			wantErr: "Invalid PORT",
		},
		{
			name: "out-of-range PORT zero",
			env: map[string]string{
				"JWT_SIGNER_KEY": validSignerKey(),
				"PORT":           "0",
			},
			wantErr: "Invalid PORT",
		},
		{
			name: "out-of-range PORT too high",
			env: map[string]string{
				"JWT_SIGNER_KEY": validSignerKey(),
				"PORT":           "65536",
			},
			wantErr: "Invalid PORT",
		},
		{
			name: "wildcard origin",
			env: map[string]string{
				"JWT_SIGNER_KEY":       validSignerKey(),
				"AUTH_ALLOWED_ORIGINS": "http://localhost:5173, * ",
			},
			wantErr: "Explicit allowed origins are required",
		},
		{
			name: "empty origins",
			env: map[string]string{
				"JWT_SIGNER_KEY":       validSignerKey(),
				"AUTH_ALLOWED_ORIGINS": " , , ",
			},
			wantErr: "Explicit allowed origins are required",
		},
		{
			name: "invalid mongo uri",
			env: map[string]string{
				"JWT_SIGNER_KEY": validSignerKey(),
				"MONGODB_URI":    "not-a-mongo-uri",
			},
			wantErr: "invalid MONGODB_URI",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Load(mapLookup(tc.env))
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantErr)
		})
	}
}

func TestLoadCustomValuesAndDatabaseExtraction(t *testing.T) {
	cfg, err := Load(mapLookup(map[string]string{
		"PORT":                     "4000",
		"BACKEND_BIND_ADDRESS":     "0.0.0.0",
		"MONGODB_URI":              "mongodb://127.0.0.1:27017/?replicaSet=rs0",
		"JWT_SIGNER_KEY":           strings.Repeat("😀", 16), // 16 * 4 = 64 UTF-8 bytes
		"JWT_ISSUER":               "custom.issuer",
		"ACCESS_TOKEN_COOKIE_NAME": "custom_cookie",
		"AUTH_ALLOWED_ORIGINS":     " https://a.example , https://b.example ",
		"STREAM_SERVICE_URL":       "http://stream:8082/stream",
		"CHANNEL_SERVICE_URL":      "http://channel:8081/channel",
		"USER_SERVICE_URL":         "http://user:8080/user",
		"REDIS_HOST":               "redis.internal",
		"REDIS_PORT":               "6380",
		"REDIS_USERNAME":           "chat",
		"REDIS_PASSWORD":           "secret",
		"REDIS_DATABASE":           "2",
	}))
	require.NoError(t, err)

	assert.Equal(t, 4000, cfg.Port)
	assert.Equal(t, "0.0.0.0", cfg.Host)
	assert.Equal(t, "reallive_chat", cfg.MongoDatabase)
	assert.Equal(t, []string{"https://a.example", "https://b.example"}, cfg.AllowedOrigins)
	assert.Equal(t, RedisConfig{
		Host:     "redis.internal",
		Port:     6380,
		Username: "chat",
		Password: "secret",
		DB:       2,
	}, cfg.Redis)
}

func TestLoadFromEnvRespectsDotEnvAndDoesNotOverrideOSEnv(t *testing.T) {
	dir := t.TempDir()
	dotenvContent := strings.Join([]string{
		"# comment",
		"PORT=3999",
		"JWT_SIGNER_KEY=" + validSignerKey(),
		"MONGODB_URI=mongodb://127.0.0.1:27017/custom_chat?replicaSet=rs0",
	}, "\n")
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".env"), []byte(dotenvContent), 0o600))

	origWD, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, os.Chdir(dir))
	t.Cleanup(func() { _ = os.Chdir(origWD) })

	t.Setenv("NODE_ENV", "")
	t.Setenv("APP_ENV", "")
	t.Setenv("PORT", "4123")

	cfg, err := LoadFromEnv()
	require.NoError(t, err)
	assert.Equal(t, 4123, cfg.Port)
	assert.Equal(t, "custom_chat", cfg.MongoDatabase)
}

func TestLoadFromEnvSkipsDotEnvInTestMode(t *testing.T) {
	dir := t.TempDir()
	dotenvContent := "JWT_SIGNER_KEY=" + validSignerKey() + "\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".env"), []byte(dotenvContent), 0o600))

	origWD, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, os.Chdir(dir))
	t.Cleanup(func() { _ = os.Chdir(origWD) })

	t.Setenv("APP_ENV", "test")
	t.Setenv("JWT_SIGNER_KEY", "")

	_, err = LoadFromEnv()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "JWT_SIGNER_KEY")
}
