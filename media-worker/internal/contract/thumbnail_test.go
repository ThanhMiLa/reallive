package contract

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestThumbnailContractsAgainstSharedFixtures(t *testing.T) {
	fixturesDir := filepath.Join("..", "..", "..", "docs", "contracts", "thumbnail", "fixtures")

	t.Run("unmarshals valid batch fixture", func(t *testing.T) {
		raw, err := os.ReadFile(filepath.Join(fixturesDir, "thumbnail-jobs-batch.valid.json"))
		if err != nil {
			t.Fatalf("read fixture: %v", err)
		}
		var batch ThumbnailJobsBatchRequest
		if err := json.Unmarshal(raw, &batch); err != nil {
			t.Fatalf("unmarshal batch: %v", err)
		}
		if len(batch.Jobs) != 2 {
			t.Fatalf("expected 2 jobs, got %d", len(batch.Jobs))
		}
		if batch.Jobs[0].JobID != "11111111-1111-4111-8111-111111111111" {
			t.Fatalf("unexpected jobId: %s", batch.Jobs[0].JobID)
		}
	})

	t.Run("unmarshals valid result fixture", func(t *testing.T) {
		raw, err := os.ReadFile(filepath.Join(fixturesDir, "thumbnail-result.valid.json"))
		if err != nil {
			t.Fatalf("read fixture: %v", err)
		}
		var res ThumbnailResult
		if err := json.Unmarshal(raw, &res); err != nil {
			t.Fatalf("unmarshal result: %v", err)
		}
		if res.ContentType != ContentTypeJPEG || res.Width != 640 || res.Height != 360 {
			t.Fatalf("unexpected result metadata: %+v", res)
		}
	})

	t.Run("unmarshals error envelope fixture", func(t *testing.T) {
		raw, err := os.ReadFile(filepath.Join(fixturesDir, "error-queue-unavailable.json"))
		if err != nil {
			t.Fatalf("read fixture: %v", err)
		}
		var errBody ErrorBody
		if err := json.Unmarshal(raw, &errBody); err != nil {
			t.Fatalf("unmarshal error body: %v", err)
		}
		if errBody.StatusCode != 503 || errBody.Code != "QUEUE_UNAVAILABLE" {
			t.Fatalf("unexpected error body: %+v", errBody)
		}
	})

	t.Run("marshals empty accepted response slices as JSON arrays instead of null", func(t *testing.T) {
		resp := NewThumbnailBatchAcceptedResponse()
		encoded, err := json.Marshal(resp)
		if err != nil {
			t.Fatalf("marshal response: %v", err)
		}
		got := string(encoded)
		if !strings.Contains(got, `"acceptedJobIds":[]`) || !strings.Contains(got, `"rejectedJobs":[]`) {
			t.Fatalf("expected non-null empty arrays, got %s", got)
		}
	})
}
