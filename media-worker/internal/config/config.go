package config

import (
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

var WorkerEnvKeys = []string{
	"NODE_ENV",
	"PORT",
	"MEDIA_WORKER_HLS_EDGE_BASE_URL",
	"MEDIA_WORKER_MEDIAMTX_BASE_URL",
	"MEDIA_WORKER_MAX_BATCH_SIZE",
	"MEDIA_WORKER_MAX_BODY_BYTES",
	"MEDIA_WORKER_JOB_DEADLINE_SECONDS",
	"MEDIA_WORKER_READ_TOKEN_TTL_SECONDS",
	"MEDIA_WORKER_FFMPEG_TIMEOUT_MS",
	"MEDIA_WORKER_UPLOAD_TIMEOUT_MS",
	"MEDIA_WORKER_CALLBACK_TIMEOUT_MS",
	"MEDIA_WORKER_QUEUE_CONCURRENCY",
	"MEDIA_WORKER_PROCESSOR_ENABLED",
	"MEDIA_WORKER_REDIS_CONNECT_TIMEOUT_MS",
	"MEDIA_WORKER_REDIS_COMMAND_TIMEOUT_MS",
	"MEDIA_WORKER_BATCH_TIMEOUT_MS",
	"MEDIA_WORKER_SHUTDOWN_TIMEOUT_MS",
	"MEDIA_WORKER_MAX_PENDING_JOBS",
	"MEDIA_WORKER_JOB_RETENTION_SECONDS",
	"MEDIA_WORKER_QUEUE_PREFIX",
	"REDIS_HOST",
	"REDIS_PORT",
	"REDIS_PASSWORD",
	"REDIS_DB",
	"MEDIA_WORKER_TEMP_DIR",
	"MEDIA_WORKER_FFMPEG_PATH",
	"MEDIA_WORKER_FFPROBE_PATH",
	"MEDIA_WORKER_FFMPEG_THREADS",
	"MEDIA_WORKER_MAX_JPEG_BYTES",
	"MEDIA_WORKER_PROCESS_OUTPUT_BYTES",
	"MEDIA_WORKER_TERMINATION_GRACE_MS",
	"MEDIA_WORKER_THUMBNAIL_WIDTH",
	"MEDIA_WORKER_THUMBNAIL_HEIGHT",
	"MEDIA_WORKER_CLEANUP_INTERVAL_SECONDS",
	"MEDIA_WORKER_CLEANUP_MIN_AGE_SECONDS",
	"MEDIA_WORKER_R2_ENDPOINT",
	"MEDIA_WORKER_R2_REGION",
	"MEDIA_WORKER_R2_BUCKET",
	"MEDIA_WORKER_R2_ACCESS_KEY_ID",
	"MEDIA_WORKER_R2_SECRET_ACCESS_KEY",
	"STREAM_SERVICE_BASE_URL",
}

const (
	defaultPort                   = 8090
	defaultHLSEdgeBaseURL         = "http://media-edge:8888"
	defaultMaxBatchSize           = 50
	defaultMaxBodyBytes           = 262_144
	maxAllowedBodyBytes           = 10 * 1024 * 1024
	defaultJobDeadlineSeconds     = 240
	defaultReadTokenTTLSeconds    = 300
	defaultFFmpegTimeoutMs        = 20_000
	defaultUploadTimeoutMs        = 10_000
	defaultCallbackTimeoutMs      = 5_000
	defaultQueueConcurrency       = 2
	defaultMaxPendingJobs         = 1_000
	defaultJobRetentionSeconds    = 86_400
	defaultQueuePrefix            = "media-worker:thumbnail"
	defaultRedisHost              = "localhost"
	defaultRedisPort              = 6_379
	defaultRedisDB                = 0
	defaultTempDir                = "/tmp/media-worker"
	defaultFFmpegPath             = "ffmpeg"
	defaultFFprobePath            = "ffprobe"
	defaultFFmpegThreads          = 1
	defaultMaxJPEGBytes           = 5_242_880
	defaultProcessOutputBytes     = 65_536
	defaultTerminationGraceMs     = 1_000
	defaultThumbnailWidth         = 640
	defaultThumbnailHeight        = 360
	defaultCleanupIntervalSeconds = 3_600
	defaultCleanupMinAgeSeconds   = 86_400
	defaultR2Region               = "auto"
	defaultStreamServiceBaseURL   = "http://stream-service:8082"
	maxSafeInteger                = 9_007_199_254_740_991
)

type RedisConfig struct {
	Host     string
	Port     int
	Password string
	DB       int
}

type HTTPConfig struct {
	Port           int
	HLSEdgeBaseURL string
	MaxBatchSize   int
	MaxBodyBytes   int64
}

type JobConfig struct {
	DeadlineMs         int64
	ReadTokenTTLMs     int64
	Width              int
	Height             int
	TempDir            string
	FFmpegPath         string
	FFprobePath        string
	FFmpegThreads      int
	MaxJPEGBytes       int64
	ProcessOutputBytes int64
	TerminationGraceMs int64
}

type TimeoutsConfig struct {
	FFmpegMs   int64
	UploadMs   int64
	CallbackMs int64
}

type QueueConfig struct {
	Concurrency       int
	ProcessorEnabled  bool
	ConnectTimeoutMs  int64
	CommandTimeoutMs  int64
	BatchTimeoutMs    int64
	ShutdownTimeoutMs int64
	MaxPendingJobs    int
	RetentionMs       int64
	Prefix            string
	Redis             RedisConfig
}

type CleanupConfig struct {
	IntervalMs int64
	MinAgeMs   int64
}

type StorageConfig struct {
	Endpoint        string
	Region          string
	Bucket          string
	AccessKeyID     string
	SecretAccessKey string
}

func (s StorageConfig) IsConfigured() bool {
	return s.Endpoint != "" && s.Bucket != "" && s.AccessKeyID != "" && s.SecretAccessKey != ""
}

type CallbackConfig struct {
	BaseURL string
}

type WorkerConfig struct {
	Environment string
	HTTP        HTTPConfig
	Job         JobConfig
	Timeouts    TimeoutsConfig
	Queue       QueueConfig
	Cleanup     CleanupConfig
	Storage     StorageConfig
	Callback    CallbackConfig
}

type ConfigurationError struct {
	Issues []string
}

func (e *ConfigurationError) Error() string {
	return "Invalid media-worker configuration:\n- " + strings.Join(e.Issues, "\n- ")
}

type stringOpts struct {
	defaultValue string
	hasDefault   bool
	required     bool
	minLength    int
	noTrim       bool
}

type intOpts struct {
	defaultValue int64
	hasDefault   bool
	min          *int64
	max          *int64
}

func int64Ptr(v int64) *int64 { return &v }

type envReader struct {
	env    map[string]string
	issues []string
}

func (r *envReader) readString(name string, opts stringOpts) (string, bool) {
	raw, exists := r.env[name]
	if !exists || strings.TrimSpace(raw) == "" {
		if opts.required {
			r.issues = append(r.issues, fmt.Sprintf("%s is required", name))
			return "", false
		}
		if opts.hasDefault {
			return opts.defaultValue, true
		}
		return "", false
	}
	val := raw
	if !opts.noTrim {
		val = strings.TrimSpace(raw)
	}
	if opts.minLength > 0 && len(val) < opts.minLength {
		r.issues = append(r.issues, fmt.Sprintf("%s must be at least %d characters", name, opts.minLength))
	}
	return val, true
}

func (r *envReader) readInt64(name string, opts intOpts) int64 {
	raw, exists := r.env[name]
	if !exists || strings.TrimSpace(raw) == "" {
		return opts.defaultValue
	}
	trimmed := strings.TrimSpace(raw)
	for i := 0; i < len(trimmed); i++ {
		if trimmed[i] < '0' || trimmed[i] > '9' {
			r.issues = append(r.issues, fmt.Sprintf("%s must be a non-negative integer", name))
			return opts.defaultValue
		}
	}
	val, err := strconv.ParseInt(trimmed, 10, 64)
	if err != nil || val > maxSafeInteger {
		r.issues = append(r.issues, fmt.Sprintf("%s must be a safe integer", name))
		return opts.defaultValue
	}
	if opts.min != nil && val < *opts.min {
		r.issues = append(r.issues, fmt.Sprintf("%s must be at least %d", name, *opts.min))
	}
	if opts.max != nil && val > *opts.max {
		r.issues = append(r.issues, fmt.Sprintf("%s must be at most %d", name, *opts.max))
	}
	return val
}

func (r *envReader) validateURL(name string, value string, hasValue bool, allowPath bool) (string, bool) {
	if !hasValue {
		return "", false
	}
	parsed, err := url.Parse(value)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		r.issues = append(r.issues, fmt.Sprintf("%s must be an absolute URL", name))
		return "", false
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "http" && scheme != "https" {
		r.issues = append(r.issues, fmt.Sprintf("%s must use http or https", name))
	}
	if parsed.User != nil {
		r.issues = append(r.issues, fmt.Sprintf("%s must not contain credentials", name))
	}
	if parsed.RawQuery != "" || parsed.ForceQuery || parsed.Fragment != "" {
		r.issues = append(r.issues, fmt.Sprintf("%s must not contain query or fragment", name))
	}
	if !allowPath && parsed.Path != "" && parsed.Path != "/" {
		r.issues = append(r.issues, fmt.Sprintf("%s must be an origin without a path", name))
	}
	return value, true
}

func LoadFromOSEnv() (WorkerConfig, error) {
	envMap := make(map[string]string)
	for _, entry := range os.Environ() {
		if idx := strings.IndexByte(entry, '='); idx >= 0 {
			envMap[entry[:idx]] = entry[idx+1:]
		}
	}
	return LoadWorkerConfig(envMap)
}

func LoadWorkerConfig(env map[string]string) (WorkerConfig, error) {
	if env == nil {
		env = map[string]string{}
	}
	r := &envReader{env: env}

	environment, _ := r.readString("NODE_ENV", stringOpts{defaultValue: "development", hasDefault: true})
	port := int(r.readInt64("PORT", intOpts{defaultValue: defaultPort, hasDefault: true, min: int64Ptr(1), max: int64Ptr(65_535)}))

	rawEdgeURL, hasEdgeURL := r.readString("MEDIA_WORKER_HLS_EDGE_BASE_URL", stringOpts{})
	var rawLegacyURL string
	var hasLegacyURL bool
	if !hasEdgeURL {
		rawLegacyURL, hasLegacyURL = r.readString("MEDIA_WORKER_MEDIAMTX_BASE_URL", stringOpts{})
	}
	edgeURLKey := "MEDIA_WORKER_HLS_EDGE_BASE_URL"
	edgeCandidate := defaultHLSEdgeBaseURL
	if hasEdgeURL {
		edgeCandidate = rawEdgeURL
	} else if hasLegacyURL {
		edgeURLKey = "MEDIA_WORKER_MEDIAMTX_BASE_URL"
		edgeCandidate = rawLegacyURL
	}
	hlsEdgeBaseURL, _ := r.validateURL(edgeURLKey, edgeCandidate, true, false)

	maxBatchSize := int(r.readInt64("MEDIA_WORKER_MAX_BATCH_SIZE", intOpts{defaultValue: defaultMaxBatchSize, hasDefault: true, min: int64Ptr(1), max: int64Ptr(500)}))
	maxBodyBytes := r.readInt64("MEDIA_WORKER_MAX_BODY_BYTES", intOpts{defaultValue: defaultMaxBodyBytes, hasDefault: true, min: int64Ptr(1_024), max: int64Ptr(maxAllowedBodyBytes)})

	jobDeadlineSeconds := r.readInt64("MEDIA_WORKER_JOB_DEADLINE_SECONDS", intOpts{defaultValue: defaultJobDeadlineSeconds, hasDefault: true, min: int64Ptr(1)})
	readTokenTTLSeconds := r.readInt64("MEDIA_WORKER_READ_TOKEN_TTL_SECONDS", intOpts{defaultValue: defaultReadTokenTTLSeconds, hasDefault: true, min: int64Ptr(1)})
	ffmpegTimeoutMs := r.readInt64("MEDIA_WORKER_FFMPEG_TIMEOUT_MS", intOpts{defaultValue: defaultFFmpegTimeoutMs, hasDefault: true, min: int64Ptr(1)})
	uploadTimeoutMs := r.readInt64("MEDIA_WORKER_UPLOAD_TIMEOUT_MS", intOpts{defaultValue: defaultUploadTimeoutMs, hasDefault: true, min: int64Ptr(1)})
	callbackTimeoutMs := r.readInt64("MEDIA_WORKER_CALLBACK_TIMEOUT_MS", intOpts{defaultValue: defaultCallbackTimeoutMs, hasDefault: true, min: int64Ptr(1)})

	thumbnailWidth := int(r.readInt64("MEDIA_WORKER_THUMBNAIL_WIDTH", intOpts{defaultValue: defaultThumbnailWidth, hasDefault: true, min: int64Ptr(16), max: int64Ptr(8_192)}))
	thumbnailHeight := int(r.readInt64("MEDIA_WORKER_THUMBNAIL_HEIGHT", intOpts{defaultValue: defaultThumbnailHeight, hasDefault: true, min: int64Ptr(16), max: int64Ptr(8_192)}))

	tempDir, _ := r.readString("MEDIA_WORKER_TEMP_DIR", stringOpts{defaultValue: defaultTempDir, hasDefault: true})
	ffmpegPath, _ := r.readString("MEDIA_WORKER_FFMPEG_PATH", stringOpts{defaultValue: defaultFFmpegPath, hasDefault: true})
	ffprobePath, _ := r.readString("MEDIA_WORKER_FFPROBE_PATH", stringOpts{defaultValue: defaultFFprobePath, hasDefault: true})

	ffmpegThreads := int(r.readInt64("MEDIA_WORKER_FFMPEG_THREADS", intOpts{defaultValue: defaultFFmpegThreads, hasDefault: true, min: int64Ptr(1), max: int64Ptr(64)}))
	maxJPEGBytes := r.readInt64("MEDIA_WORKER_MAX_JPEG_BYTES", intOpts{defaultValue: defaultMaxJPEGBytes, hasDefault: true, min: int64Ptr(1_024)})
	processOutputBytes := r.readInt64("MEDIA_WORKER_PROCESS_OUTPUT_BYTES", intOpts{defaultValue: defaultProcessOutputBytes, hasDefault: true, min: int64Ptr(1_024)})
	terminationGraceMs := r.readInt64("MEDIA_WORKER_TERMINATION_GRACE_MS", intOpts{defaultValue: defaultTerminationGraceMs, hasDefault: true, min: int64Ptr(1)})

	queueConcurrency := int(r.readInt64("MEDIA_WORKER_QUEUE_CONCURRENCY", intOpts{defaultValue: defaultQueueConcurrency, hasDefault: true, min: int64Ptr(1), max: int64Ptr(64)}))
	enabledValue, _ := r.readString("MEDIA_WORKER_PROCESSOR_ENABLED", stringOpts{defaultValue: "false", hasDefault: true})
	if enabledValue != "true" && enabledValue != "false" {
		r.issues = append(r.issues, "MEDIA_WORKER_PROCESSOR_ENABLED must be true or false")
	}
	connectTimeoutMs := r.readInt64("MEDIA_WORKER_REDIS_CONNECT_TIMEOUT_MS", intOpts{defaultValue: 1_000, hasDefault: true, min: int64Ptr(1)})
	commandTimeoutMs := r.readInt64("MEDIA_WORKER_REDIS_COMMAND_TIMEOUT_MS", intOpts{defaultValue: 1_000, hasDefault: true, min: int64Ptr(1)})
	batchTimeoutMs := r.readInt64("MEDIA_WORKER_BATCH_TIMEOUT_MS", intOpts{defaultValue: 3_000, hasDefault: true, min: int64Ptr(1)})
	shutdownTimeoutMs := r.readInt64("MEDIA_WORKER_SHUTDOWN_TIMEOUT_MS", intOpts{defaultValue: 45_000, hasDefault: true, min: int64Ptr(1)})
	maxPendingJobs := int(r.readInt64("MEDIA_WORKER_MAX_PENDING_JOBS", intOpts{defaultValue: defaultMaxPendingJobs, hasDefault: true, min: int64Ptr(1), max: int64Ptr(1_000_000)}))
	jobRetentionSeconds := r.readInt64("MEDIA_WORKER_JOB_RETENTION_SECONDS", intOpts{defaultValue: defaultJobRetentionSeconds, hasDefault: true, min: int64Ptr(86_400)})
	queuePrefix, _ := r.readString("MEDIA_WORKER_QUEUE_PREFIX", stringOpts{defaultValue: defaultQueuePrefix, hasDefault: true})
	if strings.ContainsAny(queuePrefix, "/{} \t\r\n") {
		r.issues = append(r.issues, "MEDIA_WORKER_QUEUE_PREFIX must not contain '/', '{', '}' or whitespace")
	}

	redisHost, _ := r.readString("REDIS_HOST", stringOpts{defaultValue: defaultRedisHost, hasDefault: true})
	redisPort := int(r.readInt64("REDIS_PORT", intOpts{defaultValue: defaultRedisPort, hasDefault: true, min: int64Ptr(1), max: int64Ptr(65_535)}))
	redisPassword, _ := r.readString("REDIS_PASSWORD", stringOpts{})
	redisDB := int(r.readInt64("REDIS_DB", intOpts{defaultValue: defaultRedisDB, hasDefault: true, min: int64Ptr(0), max: int64Ptr(15)}))

	cleanupIntervalSeconds := r.readInt64("MEDIA_WORKER_CLEANUP_INTERVAL_SECONDS", intOpts{defaultValue: defaultCleanupIntervalSeconds, hasDefault: true, min: int64Ptr(1)})
	cleanupMinAgeSeconds := r.readInt64("MEDIA_WORKER_CLEANUP_MIN_AGE_SECONDS", intOpts{defaultValue: defaultCleanupMinAgeSeconds, hasDefault: true, min: int64Ptr(1)})

	rawR2Endpoint, hasR2Endpoint := r.readString("MEDIA_WORKER_R2_ENDPOINT", stringOpts{})
	r2Endpoint, hasValidR2Endpoint := r.validateURL("MEDIA_WORKER_R2_ENDPOINT", rawR2Endpoint, hasR2Endpoint, true)
	r2Region, _ := r.readString("MEDIA_WORKER_R2_REGION", stringOpts{defaultValue: defaultR2Region, hasDefault: true})
	r2Bucket, hasR2Bucket := r.readString("MEDIA_WORKER_R2_BUCKET", stringOpts{})
	r2AccessKeyID, hasR2AccessKey := r.readString("MEDIA_WORKER_R2_ACCESS_KEY_ID", stringOpts{})
	r2SecretAccessKey, hasR2SecretKey := r.readString("MEDIA_WORKER_R2_SECRET_ACCESS_KEY", stringOpts{})

	rawStreamBaseURL, _ := r.readString("STREAM_SERVICE_BASE_URL", stringOpts{defaultValue: defaultStreamServiceBaseURL, hasDefault: true})
	streamServiceBaseURL, _ := r.validateURL("STREAM_SERVICE_BASE_URL", rawStreamBaseURL, true, false)

	if !filepath.IsAbs(tempDir) {
		r.issues = append(r.issues, "MEDIA_WORKER_TEMP_DIR must be an absolute path")
	}

	configuredR2Count := 0
	for _, ok := range []bool{hasValidR2Endpoint, hasR2Bucket, hasR2AccessKey, hasR2SecretKey} {
		if ok {
			configuredR2Count++
		}
	}
	if configuredR2Count > 0 && configuredR2Count < 4 {
		r.issues = append(r.issues, "MEDIA_WORKER_R2_ENDPOINT, MEDIA_WORKER_R2_BUCKET, MEDIA_WORKER_R2_ACCESS_KEY_ID and MEDIA_WORKER_R2_SECRET_ACCESS_KEY must be configured together")
	}
	if enabledValue == "true" && configuredR2Count < 4 {
		r.issues = append(r.issues, "MEDIA_WORKER_R2_ENDPOINT, MEDIA_WORKER_R2_BUCKET, MEDIA_WORKER_R2_ACCESS_KEY_ID and MEDIA_WORKER_R2_SECRET_ACCESS_KEY are required when MEDIA_WORKER_PROCESSOR_ENABLED=true")
	}

	jobDeadlineMs := jobDeadlineSeconds * 1_000
	retentionMs := jobRetentionSeconds * 1_000
	readTokenTTLMs := readTokenTTLSeconds * 1_000
	if jobDeadlineMs <= ffmpegTimeoutMs+uploadTimeoutMs+callbackTimeoutMs {
		r.issues = append(r.issues, "MEDIA_WORKER_JOB_DEADLINE_SECONDS must exceed the sum of MEDIA_WORKER_FFMPEG_TIMEOUT_MS, MEDIA_WORKER_UPLOAD_TIMEOUT_MS and MEDIA_WORKER_CALLBACK_TIMEOUT_MS")
	}
	if retentionMs < jobDeadlineMs {
		r.issues = append(r.issues, "MEDIA_WORKER_JOB_RETENTION_SECONDS must be greater than or equal to MEDIA_WORKER_JOB_DEADLINE_SECONDS")
	}
	if readTokenTTLMs < jobDeadlineMs {
		r.issues = append(r.issues, "MEDIA_WORKER_READ_TOKEN_TTL_SECONDS must be greater than or equal to MEDIA_WORKER_JOB_DEADLINE_SECONDS")
	}

	if len(r.issues) > 0 {
		return WorkerConfig{}, &ConfigurationError{Issues: append([]string(nil), r.issues...)}
	}

	return WorkerConfig{
		Environment: environment,
		HTTP: HTTPConfig{
			Port:           port,
			HLSEdgeBaseURL: hlsEdgeBaseURL,
			MaxBatchSize:   maxBatchSize,
			MaxBodyBytes:   maxBodyBytes,
		},
		Job: JobConfig{
			DeadlineMs:         jobDeadlineMs,
			ReadTokenTTLMs:     readTokenTTLMs,
			Width:              thumbnailWidth,
			Height:             thumbnailHeight,
			TempDir:            tempDir,
			FFmpegPath:         ffmpegPath,
			FFprobePath:        ffprobePath,
			FFmpegThreads:      ffmpegThreads,
			MaxJPEGBytes:       maxJPEGBytes,
			ProcessOutputBytes: processOutputBytes,
			TerminationGraceMs: terminationGraceMs,
		},
		Timeouts: TimeoutsConfig{
			FFmpegMs:   ffmpegTimeoutMs,
			UploadMs:   uploadTimeoutMs,
			CallbackMs: callbackTimeoutMs,
		},
		Queue: QueueConfig{
			Concurrency:       queueConcurrency,
			ProcessorEnabled:  enabledValue == "true",
			ConnectTimeoutMs:  connectTimeoutMs,
			CommandTimeoutMs:  commandTimeoutMs,
			BatchTimeoutMs:    batchTimeoutMs,
			ShutdownTimeoutMs: shutdownTimeoutMs,
			MaxPendingJobs:    maxPendingJobs,
			RetentionMs:       retentionMs,
			Prefix:            queuePrefix,
			Redis: RedisConfig{
				Host:     redisHost,
				Port:     redisPort,
				Password: redisPassword,
				DB:       redisDB,
			},
		},
		Cleanup: CleanupConfig{
			IntervalMs: cleanupIntervalSeconds * 1_000,
			MinAgeMs:   cleanupMinAgeSeconds * 1_000,
		},
		Storage: StorageConfig{
			Endpoint:        r2Endpoint,
			Region:          r2Region,
			Bucket:          r2Bucket,
			AccessKeyID:     r2AccessKeyID,
			SecretAccessKey: r2SecretAccessKey,
		},
		Callback: CallbackConfig{
			BaseURL: streamServiceBaseURL,
		},
	}, nil
}
