package config

import (
	"errors"
	"slices"
	"strings"
	"testing"
)

func baseEnv() map[string]string {
	return map[string]string{
		"NODE_ENV":                       "test",
		"MEDIA_WORKER_HLS_EDGE_BASE_URL": "http://media-edge:8888",
	}
}

func withOverrides(overrides map[string]string) map[string]string {
	m := baseEnv()
	for k, v := range overrides {
		m[k] = v
	}
	return m
}

func issuesFrom(t *testing.T, env map[string]string) []string {
	t.Helper()
	_, err := LoadWorkerConfig(env)
	if err == nil {
		return nil
	}
	var cfgErr *ConfigurationError
	if !errors.As(err, &cfgErr) {
		t.Fatalf("expected *ConfigurationError, got %T: %v", err, err)
	}
	return cfgErr.Issues
}

func TestLoadWorkerConfigDefaults(t *testing.T) {
	cfg, err := LoadWorkerConfig(baseEnv())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.Environment != "test" {
		t.Fatalf("expected environment 'test', got %q", cfg.Environment)
	}
	if cfg.HTTP.Port != 8090 || cfg.HTTP.HLSEdgeBaseURL != "http://media-edge:8888" || cfg.HTTP.MaxBatchSize != 50 || cfg.HTTP.MaxBodyBytes != 262_144 {
		t.Fatalf("unexpected HTTP config: %+v", cfg.HTTP)
	}
	if cfg.Job.DeadlineMs != 240_000 || cfg.Job.ReadTokenTTLMs != 300_000 || cfg.Job.Width != 640 || cfg.Job.Height != 360 || cfg.Job.TempDir != "/tmp/media-worker" || cfg.Job.FFmpegPath != "ffmpeg" || cfg.Job.FFprobePath != "ffprobe" {
		t.Fatalf("unexpected Job config: %+v", cfg.Job)
	}
	if cfg.Timeouts.FFmpegMs != 20_000 || cfg.Timeouts.UploadMs != 10_000 || cfg.Timeouts.CallbackMs != 5_000 {
		t.Fatalf("unexpected Timeouts config: %+v", cfg.Timeouts)
	}
	if cfg.Queue.Concurrency != 2 || cfg.Queue.ProcessorEnabled || cfg.Queue.ConnectTimeoutMs != 1_000 || cfg.Queue.CommandTimeoutMs != 1_000 || cfg.Queue.BatchTimeoutMs != 3_000 || cfg.Queue.ShutdownTimeoutMs != 45_000 || cfg.Queue.MaxPendingJobs != 1_000 || cfg.Queue.RetentionMs != 86_400_000 || cfg.Queue.Prefix != "media-worker:thumbnail" || cfg.Queue.Redis.Host != "localhost" || cfg.Queue.Redis.Port != 6379 || cfg.Queue.Redis.DB != 0 {
		t.Fatalf("unexpected Queue config: %+v", cfg.Queue)
	}
	if cfg.Cleanup.IntervalMs != 3_600_000 || cfg.Cleanup.MinAgeMs != 86_400_000 {
		t.Fatalf("unexpected Cleanup config: %+v", cfg.Cleanup)
	}
	if cfg.Storage.Region != "auto" || cfg.Storage.IsConfigured() {
		t.Fatalf("unexpected Storage config: %+v", cfg.Storage)
	}
	if cfg.Callback.BaseURL != "http://stream-service:8082" {
		t.Fatalf("unexpected Callback config: %+v", cfg.Callback)
	}
}

func TestLoadWorkerConfigExplicitValuesAndR2(t *testing.T) {
	cfg, err := LoadWorkerConfig(withOverrides(map[string]string{
		"PORT":                                  "9000",
		"MEDIA_WORKER_MAX_BATCH_SIZE":           "10",
		"MEDIA_WORKER_MAX_BODY_BYTES":           "4096",
		"MEDIA_WORKER_JOB_DEADLINE_SECONDS":     "120",
		"MEDIA_WORKER_READ_TOKEN_TTL_SECONDS":   "120",
		"MEDIA_WORKER_FFMPEG_TIMEOUT_MS":        "15000",
		"MEDIA_WORKER_UPLOAD_TIMEOUT_MS":        "5000",
		"MEDIA_WORKER_CALLBACK_TIMEOUT_MS":      "1000",
		"MEDIA_WORKER_PROCESSOR_ENABLED":        "true",
		"MEDIA_WORKER_QUEUE_CONCURRENCY":        "4",
		"MEDIA_WORKER_REDIS_CONNECT_TIMEOUT_MS": "2500",
		"MEDIA_WORKER_REDIS_COMMAND_TIMEOUT_MS": "3500",
		"MEDIA_WORKER_BATCH_TIMEOUT_MS":         "4500",
		"MEDIA_WORKER_SHUTDOWN_TIMEOUT_MS":      "60000",
		"MEDIA_WORKER_MAX_PENDING_JOBS":         "200",
		"MEDIA_WORKER_JOB_RETENTION_SECONDS":    "172800",
		"MEDIA_WORKER_THUMBNAIL_WIDTH":          "1280",
		"MEDIA_WORKER_THUMBNAIL_HEIGHT":         "720",
		"MEDIA_WORKER_R2_ENDPOINT":              "https://account.r2.cloudflarestorage.com",
		"MEDIA_WORKER_R2_BUCKET":                "thumbnails",
		"MEDIA_WORKER_R2_ACCESS_KEY_ID":         "fixture-access-key",
		"MEDIA_WORKER_R2_SECRET_ACCESS_KEY":     "fixture-secret-key",
		"REDIS_PASSWORD":                        "fixture-redis-password",
	}))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.HTTP.Port != 9000 || cfg.HTTP.MaxBatchSize != 10 || cfg.Job.DeadlineMs != 120_000 || cfg.Job.Width != 1280 {
		t.Fatalf("unexpected parsed values: %+v", cfg)
	}
	if !cfg.Queue.ProcessorEnabled || cfg.Queue.Concurrency != 4 || cfg.Queue.Redis.Password != "fixture-redis-password" {
		t.Fatalf("unexpected queue values: %+v", cfg.Queue)
	}
	if !cfg.Storage.IsConfigured() || cfg.Storage.Bucket != "thumbnails" {
		t.Fatalf("unexpected storage values: %+v", cfg.Storage)
	}
}

func TestLoadWorkerConfigValidationRules(t *testing.T) {
	t.Run("requires processor flag true or false", func(t *testing.T) {
		issues := issuesFrom(t, withOverrides(map[string]string{
			"MEDIA_WORKER_PROCESSOR_ENABLED": "yes",
		}))
		if !slices.Contains(issues, "MEDIA_WORKER_PROCESSOR_ENABLED must be true or false") {
			t.Fatalf("unexpected issues: %v", issues)
		}
	})

	t.Run("rejects retention below 24h", func(t *testing.T) {
		for _, val := range []string{"240", "3600", "86399"} {
			issues := issuesFrom(t, withOverrides(map[string]string{
				"MEDIA_WORKER_JOB_RETENTION_SECONDS": val,
			}))
			if !slices.Contains(issues, "MEDIA_WORKER_JOB_RETENTION_SECONDS must be at least 86400") {
				t.Fatalf("expected retention min error for %s, got %v", val, issues)
			}
		}
	})

	t.Run("rejects invalid HLS edge base URL", func(t *testing.T) {
		issues := issuesFrom(t, withOverrides(map[string]string{
			"MEDIA_WORKER_HLS_EDGE_BASE_URL": "http://media-edge:8888/live",
		}))
		if !slices.Contains(issues, "MEDIA_WORKER_HLS_EDGE_BASE_URL must be an origin without a path") {
			t.Fatalf("unexpected issues: %v", issues)
		}

		issuesCreds := issuesFrom(t, withOverrides(map[string]string{
			"MEDIA_WORKER_HLS_EDGE_BASE_URL": "http://user:password@media-edge:8888",
		}))
		if !slices.Contains(issuesCreds, "MEDIA_WORKER_HLS_EDGE_BASE_URL must not contain credentials") {
			t.Fatalf("unexpected issues: %v", issuesCreds)
		}
	})

	t.Run("prefers HLS edge base URL over legacy MediaMTX URL and supports fallback", func(t *testing.T) {
		preferred, err := LoadWorkerConfig(map[string]string{
			"NODE_ENV":                       "test",
			"MEDIA_WORKER_HLS_EDGE_BASE_URL": "http://media-edge:8888",
			"MEDIA_WORKER_MEDIAMTX_BASE_URL": "http://media-server:8888",
		})
		if err != nil || preferred.HTTP.HLSEdgeBaseURL != "http://media-edge:8888" {
			t.Fatalf("unexpected preferred result: %+v, err=%v", preferred.HTTP, err)
		}

		fallback, err := LoadWorkerConfig(map[string]string{
			"NODE_ENV":                       "test",
			"MEDIA_WORKER_MEDIAMTX_BASE_URL": "http://media-server:8888",
		})
		if err != nil || fallback.HTTP.HLSEdgeBaseURL != "http://media-server:8888" {
			t.Fatalf("unexpected fallback result: %+v, err=%v", fallback.HTTP, err)
		}

		def, err := LoadWorkerConfig(map[string]string{"NODE_ENV": "test"})
		if err != nil || def.HTTP.HLSEdgeBaseURL != "http://media-edge:8888" {
			t.Fatalf("unexpected default result: %+v, err=%v", def.HTTP, err)
		}
	})

	t.Run("rejects invalid numbers and unsafe timeout relationships", func(t *testing.T) {
		issues := issuesFrom(t, withOverrides(map[string]string{
			"PORT":                                "not-a-port",
			"MEDIA_WORKER_MAX_BATCH_SIZE":         "0",
			"MEDIA_WORKER_JOB_DEADLINE_SECONDS":   "30",
			"MEDIA_WORKER_FFMPEG_TIMEOUT_MS":      "20000",
			"MEDIA_WORKER_UPLOAD_TIMEOUT_MS":      "10000",
			"MEDIA_WORKER_CALLBACK_TIMEOUT_MS":    "5000",
			"MEDIA_WORKER_JOB_RETENTION_SECONDS":  "20",
			"MEDIA_WORKER_READ_TOKEN_TTL_SECONDS": "20",
			"MEDIA_WORKER_TEMP_DIR":               "relative/tmp",
		}))
		expected := []string{
			"PORT must be a non-negative integer",
			"MEDIA_WORKER_MAX_BATCH_SIZE must be at least 1",
			"MEDIA_WORKER_JOB_DEADLINE_SECONDS must exceed the sum of MEDIA_WORKER_FFMPEG_TIMEOUT_MS, MEDIA_WORKER_UPLOAD_TIMEOUT_MS and MEDIA_WORKER_CALLBACK_TIMEOUT_MS",
			"MEDIA_WORKER_JOB_RETENTION_SECONDS must be greater than or equal to MEDIA_WORKER_JOB_DEADLINE_SECONDS",
			"MEDIA_WORKER_READ_TOKEN_TTL_SECONDS must be greater than or equal to MEDIA_WORKER_JOB_DEADLINE_SECONDS",
			"MEDIA_WORKER_TEMP_DIR must be an absolute path",
		}
		for _, exp := range expected {
			if !slices.Contains(issues, exp) {
				t.Fatalf("missing expected issue %q in %v", exp, issues)
			}
		}
	})

	t.Run("requires all R2 settings together and when consumer enabled", func(t *testing.T) {
		partial := issuesFrom(t, withOverrides(map[string]string{
			"MEDIA_WORKER_R2_BUCKET": "thumbnails",
		}))
		if !slices.Contains(partial, "MEDIA_WORKER_R2_ENDPOINT, MEDIA_WORKER_R2_BUCKET, MEDIA_WORKER_R2_ACCESS_KEY_ID and MEDIA_WORKER_R2_SECRET_ACCESS_KEY must be configured together") {
			t.Fatalf("unexpected issues: %v", partial)
		}

		enabledMissing := issuesFrom(t, withOverrides(map[string]string{
			"MEDIA_WORKER_PROCESSOR_ENABLED": "true",
		}))
		if !slices.Contains(enabledMissing, "MEDIA_WORKER_R2_ENDPOINT, MEDIA_WORKER_R2_BUCKET, MEDIA_WORKER_R2_ACCESS_KEY_ID and MEDIA_WORKER_R2_SECRET_ACCESS_KEY are required when MEDIA_WORKER_PROCESSOR_ENABLED=true") {
			t.Fatalf("unexpected issues: %v", enabledMissing)
		}
	})

	t.Run("does not leak secret values in configuration error message", func(t *testing.T) {
		secret := "super-secret-r2-access-key-0123456789"
		_, err := LoadWorkerConfig(withOverrides(map[string]string{
			"MEDIA_WORKER_R2_SECRET_ACCESS_KEY": secret,
			"MEDIA_WORKER_MAX_BATCH_SIZE":       "0",
		}))
		if err == nil {
			t.Fatal("expected error")
		}
		if strings.Contains(err.Error(), secret) {
			t.Fatalf("secret leaked in error message: %s", err.Error())
		}
	})

	t.Run("validates capture resource limits", func(t *testing.T) {
		cases := []struct {
			key     string
			invalid string
			valid   string
		}{
			{"MEDIA_WORKER_FFMPEG_THREADS", "0", "2"},
			{"MEDIA_WORKER_MAX_JPEG_BYTES", "1023", "1048576"},
			{"MEDIA_WORKER_PROCESS_OUTPUT_BYTES", "1023", "4096"},
			{"MEDIA_WORKER_TERMINATION_GRACE_MS", "0", "200"},
		}
		for _, tc := range cases {
			issues := issuesFrom(t, withOverrides(map[string]string{tc.key: tc.invalid}))
			found := false
			for _, iss := range issues {
				if strings.Contains(iss, tc.key) {
					found = true
					break
				}
			}
			if !found {
				t.Fatalf("expected issue for %s=%s, got %v", tc.key, tc.invalid, issues)
			}
			if _, err := LoadWorkerConfig(withOverrides(map[string]string{tc.key: tc.valid})); err != nil {
				t.Fatalf("expected valid config for %s=%s, got %v", tc.key, tc.valid, err)
			}
		}
	})
}
