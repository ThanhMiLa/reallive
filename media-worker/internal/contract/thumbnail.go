package contract

const (
	RejectionReasonQueueFull = "QUEUE_FULL"
	ContentTypeJPEG          = "image/jpeg"
	ServiceName              = "media-worker"
)

type ThumbnailJobInput struct {
	JobID         string `json:"jobId"`
	SessionID     string `json:"sessionId"`
	PlaybackURL   string `json:"playbackUrl"`
	ReadToken     string `json:"readToken"`
	ReadExpiresAt string `json:"readExpiresAt"`
	JobDeadlineAt string `json:"jobDeadlineAt"`
}

type ThumbnailJobsBatchRequest struct {
	Jobs []ThumbnailJobInput `json:"jobs"`
}

type RejectedThumbnailJob struct {
	JobID  string `json:"jobId"`
	Reason string `json:"reason"`
}

type ThumbnailBatchAcceptedResponse struct {
	AcceptedJobIDs []string               `json:"acceptedJobIds"`
	RejectedJobs   []RejectedThumbnailJob `json:"rejectedJobs"`
}

func NewThumbnailBatchAcceptedResponse() ThumbnailBatchAcceptedResponse {
	return ThumbnailBatchAcceptedResponse{
		AcceptedJobIDs: make([]string, 0),
		RejectedJobs:   make([]RejectedThumbnailJob, 0),
	}
}

type ThumbnailResult struct {
	JobID       string `json:"jobId"`
	SessionID   string `json:"sessionId"`
	ObjectKey   string `json:"objectKey"`
	ContentType string `json:"contentType"`
	SizeBytes   int64  `json:"sizeBytes"`
	Width       int    `json:"width"`
	Height      int    `json:"height"`
}

type ThumbnailCallbackOutcome string

const (
	OutcomeApplied ThumbnailCallbackOutcome = "APPLIED"
	OutcomeIgnored ThumbnailCallbackOutcome = "IGNORED"
)

type ThumbnailCallbackResponse struct {
	Outcome ThumbnailCallbackOutcome `json:"outcome"`
}

type ErrorBody struct {
	StatusCode int      `json:"statusCode"`
	Code       string   `json:"code"`
	Message    string   `json:"message"`
	Details    []string `json:"details,omitempty"`
}

type LivenessResponse struct {
	Status        string `json:"status"`
	Service       string `json:"service"`
	UptimeSeconds int64  `json:"uptimeSeconds"`
}

type QueueHealthCheck struct {
	Status string `json:"status"`
	Reason string `json:"reason,omitempty"`
}

type ReadinessChecks struct {
	Configuration string           `json:"configuration"`
	Queue         QueueHealthCheck `json:"queue"`
}

type ReadinessResponse struct {
	Status string          `json:"status"`
	Checks ReadinessChecks `json:"checks"`
}
