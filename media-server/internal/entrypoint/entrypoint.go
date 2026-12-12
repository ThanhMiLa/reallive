package entrypoint

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"reallive/media-server/internal/config"
)

const (
	DefaultReadyFile      = "/tmp/media-startup-ready"
	DefaultRequestTimeout = 5 * time.Second
	DefaultRetryDelay     = 2 * time.Second
	maxResponseBytes      = 1 << 20
)

var DefaultChildCommand = []string{"/mediamtx", "/mediamtx.yml"}

// Options configures the MediaMTX process supervisor and startup recovery loop.
type Options struct {
	ReadyFile      string
	RequestTimeout time.Duration
	RetryDelay     time.Duration
	ChildCommand   []string
	LookupEnv      func(string) (string, bool)
	Stdin          io.Reader
	Stdout         io.Writer
	Stderr         io.Writer
	HTTPClient     *http.Client
}

type httpStatusError struct {
	Status int
}

func (e *httpStatusError) Error() string {
	return fmt.Sprintf("http status %d", e.Status)
}

type controlInfoResponse struct {
	Started string `json:"started"`
}

type restoreCallbackResponse struct {
	Code   json.Number `json:"code"`
	Result *struct {
		RestoredChannels any `json:"restoredChannels"`
	} `json:"result"`
}

// NewHTTPClient creates an HTTP client with redirects and proxy usage disabled.
func NewHTTPClient(timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			Proxy: nil,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

// Run starts MediaMTX, executes 2-phase startup ingest recovery in the background,
// forwards container shutdown signals as SIGINT, and cleans up the readiness file.
func Run(opts Options) int {
	readyFile := opts.ReadyFile
	if readyFile == "" {
		readyFile = DefaultReadyFile
	}
	requestTimeout := opts.RequestTimeout
	if requestTimeout <= 0 {
		requestTimeout = DefaultRequestTimeout
	}
	retryDelay := opts.RetryDelay
	if retryDelay <= 0 {
		retryDelay = DefaultRetryDelay
	}
	childCmd := opts.ChildCommand
	if len(childCmd) == 0 {
		childCmd = DefaultChildCommand
	}
	lookupEnv := opts.LookupEnv
	if lookupEnv == nil {
		lookupEnv = os.LookupEnv
	}
	stdout := opts.Stdout
	if stdout == nil {
		stdout = os.Stdout
	}
	stderr := opts.Stderr
	if stderr == nil {
		stderr = os.Stderr
	}
	client := opts.HTTPClient
	if client == nil {
		client = NewHTTPClient(requestTimeout)
	}

	_ = os.Remove(readyFile)
	defer func() {
		_ = os.Remove(readyFile)
	}()

	cmd := exec.Command(childCmd[0], childCmd[1:]...)
	cmd.Stdin = opts.Stdin
	cmd.Stdout = stdout
	cmd.Stderr = stderr

	if err := cmd.Start(); err != nil {
		fmt.Fprintln(stderr, "Media startup failed; reason=child-start-error")
		return 1
	}

	recoveryCtx, cancelRecovery := context.WithCancel(context.Background())
	defer cancelRecovery()

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT)
	defer signal.Stop(sigCh)

	childDone := make(chan struct{})
	go func() {
		for {
			select {
			case <-childDone:
				return
			case <-sigCh:
				cancelRecovery()
				if cmd.Process != nil {
					_ = cmd.Process.Signal(syscall.SIGINT)
				}
			}
		}
	}()

	recoveryDone := make(chan struct{})
	go func() {
		defer close(recoveryDone)
		RestoreIngestPaths(recoveryCtx, lookupEnv, readyFile, client, requestTimeout, retryDelay, stdout, stderr)
	}()

	waitErr := cmd.Wait()
	close(childDone)
	cancelRecovery()

	select {
	case <-recoveryDone:
	case <-time.After(requestTimeout + time.Second):
	}

	return exitCodeFromWait(waitErr)
}

// RestoreIngestPaths performs 2-phase startup recovery (resolving risk MS02):
// Phase 1 probes MediaMTX Control API (/v3/info) until started is non-empty once.
// Phase 2 invokes the Stream Service restore callback until acknowledged, without
// repeating /v3/info probes for the same running MediaMTX process.
func RestoreIngestPaths(
	ctx context.Context,
	lookupEnv func(string) (string, bool),
	readyFile string,
	client *http.Client,
	requestTimeout time.Duration,
	retryDelay time.Duration,
	stdout, stderr io.Writer,
) {
	cfg, err := config.ParseEntrypointConfig(lookupEnv)
	if err != nil {
		fmt.Fprintln(stderr, "Media startup failed; reason=invalid-url")
		return
	}

	if client == nil {
		client = NewHTTPClient(requestTimeout)
	}

	infoURL := strings.TrimRight(cfg.ControlBaseURL, "/") + "/v3/info"

	// Phase 1: Wait once for MediaMTX Control API readiness.
	probeAttempt := 0
	for {
		if ctx.Err() != nil {
			return
		}
		probeAttempt++
		err := probeControlAPI(ctx, client, infoURL, requestTimeout)
		if err == nil {
			break
		}
		if ctx.Err() != nil {
			return
		}
		logStartupWaiting(stderr, probeAttempt, err)
		if !waitRetry(ctx, retryDelay) {
			return
		}
	}

	if ctx.Err() != nil {
		return
	}

	// Phase 2: Restore ingest paths via Stream Service (or skip for fixture mode).
	if cfg.CallbackURL == "" {
		if ctx.Err() != nil {
			return
		}
		if err := markReady(readyFile); err != nil {
			fmt.Fprintln(stderr, "Media startup failed; reason=ready-file-error")
			return
		}
		fmt.Fprintln(stdout, "Media startup complete; ingest recovery disabled for fixture")
		return
	}

	callbackAttempt := 0
	for {
		if ctx.Err() != nil {
			return
		}
		callbackAttempt++
		err := invokeRestoreCallback(ctx, client, cfg.CallbackURL, requestTimeout)
		if err == nil {
			if ctx.Err() != nil {
				return
			}
			if err := markReady(readyFile); err != nil {
				fmt.Fprintln(stderr, "Media startup failed; reason=ready-file-error")
				return
			}
			fmt.Fprintln(stdout, "Media startup complete; ingest recovery acknowledged")
			return
		}
		if ctx.Err() != nil {
			return
		}
		logStartupWaiting(stderr, callbackAttempt, err)
		if !waitRetry(ctx, retryDelay) {
			return
		}
	}
}

func probeControlAPI(ctx context.Context, client *http.Client, infoURL string, timeout time.Duration) error {
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, infoURL, nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return &httpStatusError{Status: resp.StatusCode}
	}

	var info controlInfoResponse
	if err := json.Unmarshal(body, &info); err != nil {
		return err
	}
	if strings.TrimSpace(info.Started) == "" {
		return errors.New("mediamtx not started")
	}
	return nil
}

func invokeRestoreCallback(ctx context.Context, client *http.Client, callbackURL string, timeout time.Duration) error {
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, callbackURL, bytes.NewReader(nil))
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return &httpStatusError{Status: resp.StatusCode}
	}

	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.UseNumber()

	var payload restoreCallbackResponse
	if err := decoder.Decode(&payload); err != nil {
		return err
	}
	code, err := payload.Code.Int64()
	if err != nil || code != 1000 || payload.Result == nil {
		return errors.New("invalid restore response contract")
	}
	if !isStrictJSONInteger(payload.Result.RestoredChannels) {
		return errors.New("restoredChannels must be an integer")
	}
	return nil
}

func isStrictJSONInteger(value any) bool {
	num, ok := value.(json.Number)
	if !ok {
		return false
	}
	raw := num.String()
	if raw == "" || strings.ContainsAny(raw, ".eE") {
		return false
	}
	_, err := num.Int64()
	return err == nil
}

func markReady(path string) error {
	return os.WriteFile(path, []byte{}, 0o644)
}

func logStartupWaiting(stderr io.Writer, attempt int, err error) {
	var statusErr *httpStatusError
	if errors.As(err, &statusErr) {
		fmt.Fprintf(stderr, "Media startup waiting; attempt=%d, status=%d\n", attempt, statusErr.Status)
		return
	}
	fmt.Fprintf(stderr, "Media startup waiting; attempt=%d\n", attempt)
}

func waitRetry(ctx context.Context, delay time.Duration) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func exitCodeFromWait(err error) int {
	if err == nil {
		return 0
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		if status, ok := exitErr.Sys().(syscall.WaitStatus); ok && status.Signaled() {
			return 128 + int(status.Signal())
		}
		if code := exitErr.ExitCode(); code >= 0 {
			return code
		}
	}
	return 1
}
