package httpapi_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"reallive/media-worker/internal/config"
	"reallive/media-worker/internal/contract"
	"reallive/media-worker/internal/httpapi"
	"reallive/media-worker/internal/jobs"
	"reallive/media-worker/internal/queue"
)

const (
	testMediamtxBaseURL = "http://media-server:8888"
	testBatchPath       = "/internal/api/thumbnail-jobs/batch"
	fixturesRelDir      = "../../../docs/contracts/thumbnail/fixtures"
)

type stubUnavailableQueue struct {
	stopping bool
}

func (q *stubUnavailableQueue) Start() error { return nil }
func (q *stubUnavailableQueue) IsReady(context.Context) bool {
	return false
}
func (q *stubUnavailableQueue) IsStopping() bool {
	return q.stopping
}
func (q *stubUnavailableQueue) EnqueueBatch(
	context.Context,
	[]contract.ThumbnailJobInput,
) (contract.ThumbnailBatchAcceptedResponse, error) {
	return contract.ThumbnailBatchAcceptedResponse{}, queue.ErrQueueUnavailable
}
func (q *stubUnavailableQueue) Shutdown(context.Context) error { return nil }

type stubReadyQueue struct {
	enqueueFn func(ctx context.Context, items []contract.ThumbnailJobInput) (contract.ThumbnailBatchAcceptedResponse, error)
}

func (q *stubReadyQueue) Start() error                 { return nil }
func (q *stubReadyQueue) IsReady(context.Context) bool { return true }
func (q *stubReadyQueue) IsStopping() bool             { return false }
func (q *stubReadyQueue) EnqueueBatch(
	ctx context.Context,
	items []contract.ThumbnailJobInput,
) (contract.ThumbnailBatchAcceptedResponse, error) {
	if q.enqueueFn != nil {
		return q.enqueueFn(ctx, items)
	}
	resp := contract.NewThumbnailBatchAcceptedResponse()
	for _, item := range items {
		resp.AcceptedJobIDs = append(resp.AcceptedJobIDs, item.JobID)
	}
	return resp, nil
}
func (q *stubReadyQueue) Shutdown(context.Context) error { return nil }

func loadFixtureBytes(t *testing.T, name string) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(fixturesRelDir, name))
	require.NoError(t, err, "read fixture %s", name)
	return raw
}

func loadBatchFixtureMap(t *testing.T, name string) map[string]any {
	t.Helper()
	var parsed map[string]any
	err := json.Unmarshal(loadFixtureBytes(t, name), &parsed)
	require.NoError(t, err, "unmarshal fixture %s", name)
	return parsed
}

func cloneBatchFixture(t *testing.T, src map[string]any) map[string]any {
	t.Helper()
	raw, err := json.Marshal(src)
	require.NoError(t, err)
	var cloned map[string]any
	require.NoError(t, json.Unmarshal(raw, &cloned))
	return cloned
}

func newTestConfig(t *testing.T, overrides map[string]string) config.WorkerConfig {
	t.Helper()
	env := map[string]string{
		"NODE_ENV":                       "test",
		"MEDIA_WORKER_MEDIAMTX_BASE_URL": testMediamtxBaseURL,
		"MEDIA_WORKER_MAX_BATCH_SIZE":    "2",
		"MEDIA_WORKER_MAX_BODY_BYTES":    "8192",
	}
	for k, v := range overrides {
		env[k] = v
	}
	cfg, err := config.LoadWorkerConfig(env)
	require.NoError(t, err)
	return cfg
}

func newTestServer(t *testing.T, overrides map[string]string, q queue.ThumbnailQueue) *httptest.Server {
	t.Helper()
	cfg := newTestConfig(t, overrides)
	svc := jobs.NewService(cfg, q)
	handler := httpapi.NewHandler(cfg, svc, q, time.Now().Add(-5*time.Second))
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return srv
}

func postBatchRaw(t *testing.T, serverURL string, body []byte, headers map[string]string) (*http.Response, []byte) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, serverURL+testBatchPath, bytes.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp, raw
}

func postBatchJSON(t *testing.T, serverURL string, payload any, headers map[string]string) (*http.Response, []byte) {
	t.Helper()
	raw, err := json.Marshal(payload)
	require.NoError(t, err)
	return postBatchRaw(t, serverURL, raw, headers)
}

func decodeErrorBody(t *testing.T, raw []byte) contract.ErrorBody {
	t.Helper()
	var body contract.ErrorBody
	require.NoError(t, json.Unmarshal(raw, &body))
	return body
}

func TestThumbnailWorkerHTTPContract(t *testing.T) {
	srv := newTestServer(t, nil, &stubUnavailableQueue{})
	validBatch := loadBatchFixtureMap(t, "thumbnail-jobs-batch.valid.json")

	t.Run("accepts the request without an internal token and reaches the queue", func(t *testing.T) {
		resp, raw := postBatchJSON(t, srv.URL, validBatch, nil)
		assert.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
		body := decodeErrorBody(t, raw)
		assert.Equal(t, "QUEUE_UNAVAILABLE", body.Code)
	})

	t.Run("ignores legacy credentials and still validates the batch", func(t *testing.T) {
		resp, raw := postBatchRaw(
			t,
			srv.URL,
			loadFixtureBytes(t, "thumbnail-jobs-batch.invalid-job-id.json"),
			map[string]string{
				"X-Internal-Token": "ignored",
				"Authorization":    "Bearer malformed",
			},
		)
		assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
		body := decodeErrorBody(t, raw)
		assert.Equal(t, "VALIDATION_FAILED", body.Code)
		assert.NotContains(t, string(raw), "Bearer malformed")
	})

	t.Run("returns 400 for an invalid job UUID", func(t *testing.T) {
		resp, raw := postBatchRaw(t, srv.URL, loadFixtureBytes(t, "thumbnail-jobs-batch.invalid-job-id.json"), nil)
		assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
		body := decodeErrorBody(t, raw)
		assert.Equal(t, http.StatusBadRequest, body.StatusCode)
		assert.Equal(t, "VALIDATION_FAILED", body.Code)
		assert.Equal(t, "Request validation failed", body.Message)
	})

	t.Run("returns 400 for invalid timestamps", func(t *testing.T) {
		resp, raw := postBatchRaw(t, srv.URL, loadFixtureBytes(t, "thumbnail-jobs-batch.invalid-timestamp.json"), nil)
		assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
		body := decodeErrorBody(t, raw)
		assert.Equal(t, http.StatusBadRequest, body.StatusCode)
		assert.Equal(t, "VALIDATION_FAILED", body.Code)
	})

	invalidTimestamps := []string{
		"2030-01-15",
		"2030-01-15T10:05:00",
		"2030-01-15T10:05:00+0700",
		"2030-01-15T24:00:00Z",
		"2030-02-30T10:05:00Z",
		"2030-01-15T10:05:00+25:00",
	}
	for _, field := range []string{"readExpiresAt", "jobDeadlineAt"} {
		t.Run(field+" timestamp validation", func(t *testing.T) {
			for _, ts := range invalidTimestamps {
				t.Run("returns 400 for "+ts, func(t *testing.T) {
					batch := cloneBatchFixture(t, validBatch)
					jobsSlice := batch["jobs"].([]any)
					jobsSlice[0].(map[string]any)[field] = ts

					resp, raw := postBatchJSON(t, srv.URL, batch, nil)
					assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
					body := decodeErrorBody(t, raw)
					assert.Equal(t, http.StatusBadRequest, body.StatusCode)
					assert.Equal(t, "VALIDATION_FAILED", body.Code)

					expectedPrefix := "jobs.0." + field + ":"
					found := false
					for _, detail := range body.Details {
						if strings.Contains(detail, expectedPrefix) {
							found = true
							break
						}
					}
					assert.True(t, found, "expected details %v to contain %q", body.Details, expectedPrefix)
				})
			}
		})
	}

	for _, ts := range []string{"2030-01-15T10:05:00Z", "2030-01-15T17:05:00.125+07:00"} {
		t.Run("accepts full timestamps with a timezone: "+ts, func(t *testing.T) {
			batch := cloneBatchFixture(t, validBatch)
			jobsSlice := batch["jobs"].([]any)
			first := jobsSlice[0].(map[string]any)
			first["readExpiresAt"] = ts
			first["jobDeadlineAt"] = ts

			resp, raw := postBatchJSON(t, srv.URL, batch, nil)
			assert.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
			body := decodeErrorBody(t, raw)
			assert.Equal(t, "QUEUE_UNAVAILABLE", body.Code)
		})
	}

	t.Run("accepts the shared fixture adapted to the local HLS edge base URL", func(t *testing.T) {
		const localBaseURL = "http://localhost:8898"
		localSrv := newTestServer(t, map[string]string{
			"MEDIA_WORKER_HLS_EDGE_BASE_URL": localBaseURL,
		}, &stubUnavailableQueue{})

		batch := cloneBatchFixture(t, validBatch)
		for _, item := range batch["jobs"].([]any) {
			m := item.(map[string]any)
			m["playbackUrl"] = localBaseURL + "/live/" + m["sessionId"].(string) + "/index.m3u8"
		}

		resp, raw := postBatchJSON(t, localSrv.URL, batch, nil)
		assert.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
		body := decodeErrorBody(t, raw)
		assert.Equal(t, "QUEUE_UNAVAILABLE", body.Code)
	})

	t.Run("returns 400 for missing fields and wrong types", func(t *testing.T) {
		resp, raw := postBatchRaw(t, srv.URL, loadFixtureBytes(t, "thumbnail-jobs-batch.invalid-schema.json"), nil)
		assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
		body := decodeErrorBody(t, raw)
		assert.Equal(t, http.StatusBadRequest, body.StatusCode)
		assert.Equal(t, "VALIDATION_FAILED", body.Code)
	})

	t.Run("returns 400 for unknown fields", func(t *testing.T) {
		batch := cloneBatchFixture(t, validBatch)
		batch["unexpected"] = true

		resp, raw := postBatchJSON(t, srv.URL, batch, nil)
		assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
		body := decodeErrorBody(t, raw)
		assert.Equal(t, http.StatusBadRequest, body.StatusCode)
		assert.Equal(t, "VALIDATION_FAILED", body.Code)
		assert.Contains(t, strings.Join(body.Details, "\n"), "unexpected:")
	})

	t.Run("returns 400 for a playback URL outside the configured MediaMTX origin", func(t *testing.T) {
		resp, raw := postBatchRaw(t, srv.URL, loadFixtureBytes(t, "thumbnail-jobs-batch.invalid-playback-url.json"), nil)
		assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
		body := decodeErrorBody(t, raw)
		assert.Equal(t, http.StatusBadRequest, body.StatusCode)
		assert.Equal(t, "INVALID_PLAYBACK_URL", body.Code)
		assert.Equal(t, "playbackUrl is not allowed", body.Message)
		assert.Equal(
			t,
			[]string{"jobs.0.playbackUrl: must match the configured HLS edge base URL and /live/{sessionId}/index.m3u8"},
			body.Details,
		)
	})

	t.Run("returns 400 when the batch exceeds the configured limit", func(t *testing.T) {
		batch := cloneBatchFixture(t, validBatch)
		jobsSlice := batch["jobs"].([]any)
		thirdRaw, err := json.Marshal(jobsSlice[0])
		require.NoError(t, err)
		var third map[string]any
		require.NoError(t, json.Unmarshal(thirdRaw, &third))
		third["jobId"] = "55555555-5555-4555-8555-555555555555"
		batch["jobs"] = append(jobsSlice, third)

		resp, raw := postBatchJSON(t, srv.URL, batch, nil)
		assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
		body := decodeErrorBody(t, raw)
		assert.Equal(t, http.StatusBadRequest, body.StatusCode)
		assert.Equal(t, "BATCH_TOO_LARGE", body.Code)
		assert.Equal(t, "Batch exceeds the maximum of 2 jobs", body.Message)
	})

	t.Run("returns 413 before validation when the body is too large", func(t *testing.T) {
		batch := cloneBatchFixture(t, validBatch)
		batch["padding"] = strings.Repeat("x", 9000)

		resp, raw := postBatchJSON(t, srv.URL, batch, nil)
		assert.Equal(t, http.StatusRequestEntityTooLarge, resp.StatusCode)
		body := decodeErrorBody(t, raw)
		assert.Equal(t, http.StatusRequestEntityTooLarge, body.StatusCode)
		assert.Equal(t, "REQUEST_BODY_TOO_LARGE", body.Code)
		assert.Equal(t, "Request body is too large", body.Message)
	})

	t.Run("returns 400 for malformed JSON", func(t *testing.T) {
		resp, raw := postBatchRaw(t, srv.URL, []byte(`{"jobs": [`), nil)
		assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
		body := decodeErrorBody(t, raw)
		assert.Equal(t, http.StatusBadRequest, body.StatusCode)
		assert.Equal(t, "INVALID_JSON", body.Code)
		assert.Equal(t, "Request body is not valid JSON", body.Message)
	})

	t.Run("validates a valid batch but does not fake queue acceptance", func(t *testing.T) {
		resp, raw := postBatchJSON(t, srv.URL, validBatch, nil)
		assert.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)

		var expected map[string]any
		require.NoError(t, json.Unmarshal(loadFixtureBytes(t, "error-queue-unavailable.json"), &expected))
		var actual map[string]any
		require.NoError(t, json.Unmarshal(raw, &actual))

		assert.Equal(t, expected, actual)
		assert.NotContains(t, actual, "acceptedJobIds")
		assert.NotContains(t, actual, "rejectedJobs")
		assert.NotContains(t, string(raw), "fixture-read-token-not-a-jwt")
	})

	t.Run("reports liveness without dependencies", func(t *testing.T) {
		resp, err := http.Get(srv.URL + "/health/live")
		require.NoError(t, err)
		defer resp.Body.Close()
		assert.Equal(t, http.StatusOK, resp.StatusCode)

		var body contract.LivenessResponse
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&body))
		assert.Equal(t, "ok", body.Status)
		assert.Equal(t, "media-worker", body.Service)
		assert.GreaterOrEqual(t, body.UptimeSeconds, int64(0))
	})

	t.Run("reports readiness as unavailable when the queue is unavailable", func(t *testing.T) {
		resp, err := http.Get(srv.URL + "/health/ready")
		require.NoError(t, err)
		defer resp.Body.Close()
		assert.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)

		var body contract.ReadinessResponse
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&body))
		assert.Equal(t, contract.ReadinessResponse{
			Status: "not_ready",
			Checks: contract.ReadinessChecks{
				Configuration: "ok",
				Queue: contract.QueueHealthCheck{
					Status: "down",
					Reason: "redis_unavailable",
				},
			},
		}, body)
	})
}

func TestThumbnailWorkerHTTPAdditionalContracts(t *testing.T) {
	validBatch := loadBatchFixtureMap(t, "thumbnail-jobs-batch.valid.json")

	t.Run("returns 202 Accepted when queue accepts and rejects jobs", func(t *testing.T) {
		readySrv := newTestServer(t, nil, &stubReadyQueue{
			enqueueFn: func(_ context.Context, items []contract.ThumbnailJobInput) (contract.ThumbnailBatchAcceptedResponse, error) {
				require.Len(t, items, 2)
				return contract.ThumbnailBatchAcceptedResponse{
					AcceptedJobIDs: []string{items[0].JobID},
					RejectedJobs: []contract.RejectedThumbnailJob{
						{JobID: items[1].JobID, Reason: contract.RejectionReasonQueueFull},
					},
				}, nil
			},
		})

		resp, raw := postBatchJSON(t, readySrv.URL, validBatch, nil)
		assert.Equal(t, http.StatusAccepted, resp.StatusCode)

		var body contract.ThumbnailBatchAcceptedResponse
		require.NoError(t, json.Unmarshal(raw, &body))
		assert.Equal(t, []string{"11111111-1111-4111-8111-111111111111"}, body.AcceptedJobIDs)
		assert.Equal(t, []contract.RejectedThumbnailJob{
			{JobID: "33333333-3333-4333-8333-333333333333", Reason: "QUEUE_FULL"},
		}, body.RejectedJobs)
		assert.NotContains(t, string(raw), "fixture-read-token-not-a-jwt")
	})

	t.Run("reports readiness as ready when queue is ready", func(t *testing.T) {
		readySrv := newTestServer(t, nil, &stubReadyQueue{})
		resp, err := http.Get(readySrv.URL + "/health/ready")
		require.NoError(t, err)
		defer resp.Body.Close()
		assert.Equal(t, http.StatusOK, resp.StatusCode)

		var actual map[string]any
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&actual))
		assert.Equal(t, map[string]any{
			"status": "ready",
			"checks": map[string]any{
				"configuration": "ok",
				"queue": map[string]any{
					"status": "up",
				},
			},
		}, actual)
	})

	t.Run("reports shutting_down readiness reason while stopping", func(t *testing.T) {
		stoppingSrv := newTestServer(t, nil, &stubUnavailableQueue{stopping: true})
		resp, err := http.Get(stoppingSrv.URL + "/health/ready")
		require.NoError(t, err)
		defer resp.Body.Close()
		assert.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)

		var body contract.ReadinessResponse
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&body))
		assert.Equal(t, "not_ready", body.Status)
		assert.Equal(t, "down", body.Checks.Queue.Status)
		assert.Equal(t, "shutting_down", body.Checks.Queue.Reason)
	})

	t.Run("rejects shared over-limit fixture under default batch limit 50", func(t *testing.T) {
		defaultSrv := newTestServer(t, map[string]string{
			"MEDIA_WORKER_MAX_BATCH_SIZE": "50",
			"MEDIA_WORKER_MAX_BODY_BYTES": "262144",
		}, &stubReadyQueue{})

		resp, raw := postBatchRaw(t, defaultSrv.URL, loadFixtureBytes(t, "thumbnail-jobs-batch.over-limit.json"), nil)
		assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
		body := decodeErrorBody(t, raw)
		assert.Equal(t, "BATCH_TOO_LARGE", body.Code)
		assert.Equal(t, "Batch exceeds the maximum of 50 jobs", body.Message)
	})

	t.Run("rejects trailing JSON tokens as INVALID_JSON", func(t *testing.T) {
		srv := newTestServer(t, nil, &stubReadyQueue{})
		resp, raw := postBatchRaw(t, srv.URL, []byte(`{"jobs": []} {"extra": 1}`), nil)
		assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
		assert.Equal(t, "INVALID_JSON", decodeErrorBody(t, raw).Code)
	})

	t.Run("rejects non-object root, empty jobs array, and unknown job fields as VALIDATION_FAILED", func(t *testing.T) {
		srv := newTestServer(t, nil, &stubReadyQueue{})

		for _, payload := range []string{`[]`, `null`, `"string"`, `123`, `{"jobs": []}`} {
			resp, raw := postBatchRaw(t, srv.URL, []byte(payload), nil)
			assert.Equal(t, http.StatusBadRequest, resp.StatusCode, "payload=%s", payload)
			assert.Equal(t, "VALIDATION_FAILED", decodeErrorBody(t, raw).Code, "payload=%s", payload)
		}

		batch := cloneBatchFixture(t, validBatch)
		batch["jobs"].([]any)[0].(map[string]any)["extraField"] = "nope"
		resp, raw := postBatchJSON(t, srv.URL, batch, nil)
		assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
		body := decodeErrorBody(t, raw)
		assert.Equal(t, "VALIDATION_FAILED", body.Code)
		assert.Contains(t, strings.Join(body.Details, "\n"), "jobs.0.extraField:")
	})

	t.Run("accepts valid past RFC3339 timestamps at HTTP layer", func(t *testing.T) {
		srv := newTestServer(t, nil, &stubReadyQueue{})
		batch := cloneBatchFixture(t, validBatch)
		first := batch["jobs"].([]any)[0].(map[string]any)
		first["readExpiresAt"] = "2020-01-15T10:05:00Z"
		first["jobDeadlineAt"] = "2020-01-15T10:04:00Z"

		resp, _ := postBatchJSON(t, srv.URL, batch, nil)
		assert.Equal(t, http.StatusAccepted, resp.StatusCode)
	})

	t.Run("never leaks readToken when readToken exceeds max length", func(t *testing.T) {
		srv := newTestServer(t, map[string]string{
			"MEDIA_WORKER_MAX_BODY_BYTES": "65536",
		}, &stubReadyQueue{})
		secretToken := "super-secret-read-token-" + strings.Repeat("a", 8200)
		batch := cloneBatchFixture(t, validBatch)
		batch["jobs"].([]any)[0].(map[string]any)["readToken"] = secretToken

		resp, raw := postBatchJSON(t, srv.URL, batch, nil)
		assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
		body := decodeErrorBody(t, raw)
		assert.Equal(t, "VALIDATION_FAILED", body.Code)
		assert.NotContains(t, string(raw), "super-secret-read-token")
		assert.Contains(t, strings.Join(body.Details, "\n"), "jobs.0.readToken:")
	})

	t.Run("maps unexpected queue error to 500 INTERNAL_ERROR without leaking details", func(t *testing.T) {
		srv := newTestServer(t, nil, &stubReadyQueue{
			enqueueFn: func(context.Context, []contract.ThumbnailJobInput) (contract.ThumbnailBatchAcceptedResponse, error) {
				return contract.ThumbnailBatchAcceptedResponse{}, errors.New("redis password=secret-value failed")
			},
		})
		resp, raw := postBatchJSON(t, srv.URL, validBatch, nil)
		assert.Equal(t, http.StatusInternalServerError, resp.StatusCode)
		body := decodeErrorBody(t, raw)
		assert.Equal(t, "INTERNAL_ERROR", body.Code)
		assert.Equal(t, "Internal server error", body.Message)
		assert.NotContains(t, string(raw), "secret-value")
	})

	t.Run("returns JSON errors for unknown route and unsupported method", func(t *testing.T) {
		srv := newTestServer(t, nil, &stubReadyQueue{})

		notFoundResp, err := http.Get(srv.URL + "/does-not-exist")
		require.NoError(t, err)
		defer notFoundResp.Body.Close()
		assert.Equal(t, http.StatusNotFound, notFoundResp.StatusCode)
		raw404, err := io.ReadAll(notFoundResp.Body)
		require.NoError(t, err)
		assert.Equal(t, "NOT_FOUND", decodeErrorBody(t, raw404).Code)

		methodResp, err := http.Get(srv.URL + testBatchPath)
		require.NoError(t, err)
		defer methodResp.Body.Close()
		assert.Equal(t, http.StatusMethodNotAllowed, methodResp.StatusCode)
		raw405, err := io.ReadAll(methodResp.Body)
		require.NoError(t, err)
		assert.Equal(t, "METHOD_NOT_ALLOWED", decodeErrorBody(t, raw405).Code)

		badCTResp, raw415 := postBatchJSON(t, srv.URL, validBatch, map[string]string{"Content-Type": "text/plain"})
		assert.Equal(t, http.StatusUnsupportedMediaType, badCTResp.StatusCode)
		assert.Equal(t, "UNSUPPORTED_MEDIA_TYPE", decodeErrorBody(t, raw415).Code)

		vendorCTResp, _ := postBatchJSON(t, srv.URL, validBatch, map[string]string{"Content-Type": "application/vnd.reallive+json; charset=utf-8"})
		assert.Equal(t, http.StatusAccepted, vendorCTResp.StatusCode)
	})
}
