package callback

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"reallive/media-worker/internal/config"
	"reallive/media-worker/internal/contract"
)

const (
	callbackPath     = "/stream/internal/api/thumbnail-results"
	maxResponseBytes = 16 * 1024
)

var (
	ErrCallbackRejected        = errors.New("CALLBACK_REJECTED")
	ErrCallbackTimeout         = errors.New("CALLBACK_TIMEOUT")
	ErrCallbackAborted         = errors.New("CALLBACK_ABORTED")
	ErrCallbackInvalidResponse = errors.New("CALLBACK_INVALID_RESPONSE")
	ErrCallbackFailed          = errors.New("CALLBACK_FAILED")
	ErrInvalidCallbackResult   = errors.New("INVALID_CALLBACK_RESULT")

	errLocalCallbackTimeout = errors.New("local_callback_timeout")
	errRedirectDisabled     = errors.New("redirect_disabled")
	uuidPattern             = regexp.MustCompile(`(?i)^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
)

var _ ThumbnailCallbackClient = (*Client)(nil)

type activeRequest struct {
	cancel context.CancelFunc
	done   chan struct{}
}

type Client struct {
	cfg        config.WorkerConfig
	transport  *http.Transport
	httpClient *http.Client

	mu       sync.Mutex
	stopping bool
	nextID   uint64
	active   map[uint64]activeRequest
}

func NewClient(cfg config.WorkerConfig) *Client {
	var transport *http.Transport
	if base, ok := http.DefaultTransport.(*http.Transport); ok {
		transport = base.Clone()
	} else {
		transport = &http.Transport{}
	}

	return &Client{
		cfg:       cfg,
		transport: transport,
		httpClient: &http.Client{
			Transport: transport,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return errRedirectDisabled
			},
		},
		active: make(map[uint64]activeRequest),
	}
}

func (c *Client) Send(
	ctx context.Context,
	result contract.ThumbnailResult,
	opts SendOptions,
) (contract.ThumbnailCallbackResponse, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	c.mu.Lock()
	stopping := c.stopping
	c.mu.Unlock()
	if stopping || ctx.Err() != nil {
		return contract.ThumbnailCallbackResponse{}, ErrCallbackAborted
	}

	if err := c.validateResult(result); err != nil {
		return contract.ThumbnailCallbackResponse{}, err
	}

	timeout := time.Duration(c.cfg.Timeouts.CallbackMs) * time.Millisecond
	if opts.Timeout < 0 {
		return contract.ThumbnailCallbackResponse{}, ErrCallbackTimeout
	}
	if opts.Timeout > 0 && opts.Timeout < timeout {
		timeout = opts.Timeout
	}
	if timeout <= 0 {
		return contract.ThumbnailCallbackResponse{}, ErrCallbackTimeout
	}

	endpoint, err := c.resolveEndpoint()
	if err != nil {
		return contract.ThumbnailCallbackResponse{}, ErrCallbackFailed
	}

	payloadBytes, err := json.Marshal(result)
	if err != nil {
		return contract.ThumbnailCallbackResponse{}, ErrInvalidCallbackResult
	}

	abortCtx, abortCancel := context.WithCancel(ctx)
	done := make(chan struct{})

	c.mu.Lock()
	if c.stopping {
		c.mu.Unlock()
		abortCancel()
		return contract.ThumbnailCallbackResponse{}, ErrCallbackAborted
	}
	c.nextID++
	id := c.nextID
	c.active[id] = activeRequest{cancel: abortCancel, done: done}
	c.mu.Unlock()

	defer func() {
		c.mu.Lock()
		delete(c.active, id)
		c.mu.Unlock()
		abortCancel()
		close(done)
	}()

	reqCtx, reqCancel := context.WithTimeoutCause(abortCtx, timeout, errLocalCallbackTimeout)
	var resp *http.Response
	defer func() {
		// Cancel per-request context BEFORE closing resp.Body so unfinished/hanging
		// response bodies tear down the connection immediately without waiting.
		reqCancel()
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
	}()

	checkAbort := func() error {
		if reqCtx.Err() == nil {
			return nil
		}
		if errors.Is(context.Cause(reqCtx), errLocalCallbackTimeout) {
			return ErrCallbackTimeout
		}
		return ErrCallbackAborted
	}

	if err := checkAbort(); err != nil {
		return contract.ThumbnailCallbackResponse{}, err
	}

	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, endpoint, bytes.NewReader(payloadBytes))
	if err != nil {
		return contract.ThumbnailCallbackResponse{}, ErrCallbackFailed
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err = c.httpClient.Do(req)
	if err != nil {
		if abortErr := checkAbort(); abortErr != nil {
			return contract.ThumbnailCallbackResponse{}, abortErr
		}
		return contract.ThumbnailCallbackResponse{}, ErrCallbackFailed
	}
	if err := checkAbort(); err != nil {
		return contract.ThumbnailCallbackResponse{}, err
	}

	if resp.StatusCode != http.StatusOK {
		return contract.ThumbnailCallbackResponse{}, ErrCallbackRejected
	}

	contentType := resp.Header.Get("Content-Type")
	if !strings.HasPrefix(strings.ToLower(contentType), "application/json") {
		return contract.ThumbnailCallbackResponse{}, ErrCallbackInvalidResponse
	}
	if resp.Body == nil {
		return contract.ThumbnailCallbackResponse{}, ErrCallbackInvalidResponse
	}

	bodyBytes, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		if abortErr := checkAbort(); abortErr != nil {
			return contract.ThumbnailCallbackResponse{}, abortErr
		}
		return contract.ThumbnailCallbackResponse{}, ErrCallbackFailed
	}
	if err := checkAbort(); err != nil {
		return contract.ThumbnailCallbackResponse{}, err
	}
	if len(bodyBytes) > maxResponseBytes {
		return contract.ThumbnailCallbackResponse{}, ErrCallbackInvalidResponse
	}

	var decoded struct {
		Outcome *string `json:"outcome"`
	}
	if err := json.Unmarshal(bodyBytes, &decoded); err != nil || decoded.Outcome == nil {
		return contract.ThumbnailCallbackResponse{}, ErrCallbackInvalidResponse
	}

	outcome := contract.ThumbnailCallbackOutcome(*decoded.Outcome)
	if outcome != contract.OutcomeApplied && outcome != contract.OutcomeIgnored {
		return contract.ThumbnailCallbackResponse{}, ErrCallbackInvalidResponse
	}

	if err := checkAbort(); err != nil {
		return contract.ThumbnailCallbackResponse{}, err
	}

	return contract.ThumbnailCallbackResponse{Outcome: outcome}, nil
}

func (c *Client) Shutdown(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}

	c.mu.Lock()
	c.stopping = true
	reqs := make([]activeRequest, 0, len(c.active))
	for _, r := range c.active {
		reqs = append(reqs, r)
	}
	c.mu.Unlock()

	for _, r := range reqs {
		r.cancel()
	}

	for _, r := range reqs {
		select {
		case <-r.done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	if c.transport != nil {
		c.transport.CloseIdleConnections()
	}
	return nil
}

func (c *Client) resolveEndpoint() (string, error) {
	base, err := url.Parse(c.cfg.Callback.BaseURL)
	if err != nil {
		return "", err
	}
	return base.ResolveReference(&url.URL{Path: callbackPath}).String(), nil
}

func (c *Client) validateResult(result contract.ThumbnailResult) error {
	expectedKey := fmt.Sprintf("livestream-thumbnails/%s/%s.jpg", result.SessionID, result.JobID)
	if !uuidPattern.MatchString(result.JobID) ||
		!uuidPattern.MatchString(result.SessionID) ||
		result.ObjectKey != expectedKey ||
		result.ContentType != contract.ContentTypeJPEG ||
		result.SizeBytes < 3 ||
		result.SizeBytes > c.cfg.Job.MaxJPEGBytes ||
		result.Width < 1 ||
		result.Height < 1 {
		return ErrInvalidCallbackResult
	}
	return nil
}
