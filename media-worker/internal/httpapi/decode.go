package httpapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"reallive/media-worker/internal/contract"
)

const (
	maxPlaybackURLLength = 2_048
	maxReadTokenLength   = 8_192
)

var (
	rfcUUIDPattern = regexp.MustCompile(
		`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[1-8][0-9a-fA-F]{3}-[89abAB][0-9a-fA-F]{3}-[0-9a-fA-F]{12}$`,
	)
	rfc3339TimestampPattern = regexp.MustCompile(
		`^\d{4}-\d{2}-\d{2}T(?:[01]\d|2[0-3]):[0-5]\d:[0-5]\d(?:\.\d+)?(?:Z|[+-](?:[01]\d|2[0-3]):[0-5]\d)$`,
	)
	allowedJobFields = map[string]struct{}{
		"jobId":         {},
		"sessionId":     {},
		"playbackUrl":   {},
		"readToken":     {},
		"readExpiresAt": {},
		"jobDeadlineAt": {},
	}
)

func decodeThumbnailJobsBatch(
	w http.ResponseWriter,
	r *http.Request,
	maxBodyBytes int64,
) ([]contract.ThumbnailJobInput, error) {
	if r.Body == nil {
		return nil, newAPIError(http.StatusBadRequest, "INVALID_JSON", "Request body is not valid JSON", nil)
	}

	limited := http.MaxBytesReader(w, r.Body, maxBodyBytes)
	rawBody, err := io.ReadAll(limited)
	if err != nil {
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			return nil, newAPIError(
				http.StatusRequestEntityTooLarge,
				"REQUEST_BODY_TOO_LARGE",
				"Request body is too large",
				nil,
			)
		}
		return nil, newAPIError(http.StatusBadRequest, "INVALID_JSON", "Request body is not valid JSON", nil)
	}

	if !isAllowedJSONContentType(r.Header.Get("Content-Type")) {
		return nil, newAPIError(
			http.StatusUnsupportedMediaType,
			"UNSUPPORTED_MEDIA_TYPE",
			"Request failed",
			nil,
		)
	}

	dec := json.NewDecoder(bytes.NewReader(rawBody))
	dec.UseNumber()

	var root any
	if err := dec.Decode(&root); err != nil {
		return nil, newAPIError(http.StatusBadRequest, "INVALID_JSON", "Request body is not valid JSON", nil)
	}

	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return nil, newAPIError(http.StatusBadRequest, "INVALID_JSON", "Request body is not valid JSON", nil)
	}

	rootObj, ok := root.(map[string]any)
	if !ok || rootObj == nil {
		return nil, newAPIError(
			http.StatusBadRequest,
			"VALIDATION_FAILED",
			"Request validation failed",
			[]string{"body: request body must be a JSON object"},
		)
	}

	details := make([]string, 0)

	unknownRootKeys := make([]string, 0)
	for key := range rootObj {
		if key != "jobs" {
			unknownRootKeys = append(unknownRootKeys, key)
		}
	}
	sort.Strings(unknownRootKeys)
	for _, key := range unknownRootKeys {
		details = append(details, fmt.Sprintf("%s: property %s should not exist", key, key))
	}

	rawJobsVal, hasJobs := rootObj["jobs"]
	rawJobs, isArray := rawJobsVal.([]any)
	var parsedJobs []contract.ThumbnailJobInput

	switch {
	case !hasJobs || !isArray:
		details = append(details, "jobs: jobs must be an array")
	case len(rawJobs) == 0:
		details = append(details, "jobs: jobs should not be empty")
	default:
		parsedJobs = make([]contract.ThumbnailJobInput, 0, len(rawJobs))
		for index, rawItem := range rawJobs {
			itemObj, isObj := rawItem.(map[string]any)
			if !isObj || itemObj == nil {
				details = append(details, fmt.Sprintf("jobs.%d: must be an object", index))
				continue
			}

			unknownJobKeys := make([]string, 0)
			for key := range itemObj {
				if _, allowed := allowedJobFields[key]; !allowed {
					unknownJobKeys = append(unknownJobKeys, key)
				}
			}
			sort.Strings(unknownJobKeys)
			for _, key := range unknownJobKeys {
				details = append(details, fmt.Sprintf("jobs.%d.%s: property %s should not exist", index, key, key))
			}

			job := contract.ThumbnailJobInput{
				JobID:         validateUUIDField(itemObj, index, "jobId", &details),
				SessionID:     validateUUIDField(itemObj, index, "sessionId", &details),
				PlaybackURL:   validateBoundedStringField(itemObj, index, "playbackUrl", maxPlaybackURLLength, &details),
				ReadToken:     validateBoundedStringField(itemObj, index, "readToken", maxReadTokenLength, &details),
				ReadExpiresAt: validateTimestampField(itemObj, index, "readExpiresAt", &details),
				JobDeadlineAt: validateTimestampField(itemObj, index, "jobDeadlineAt", &details),
			}
			parsedJobs = append(parsedJobs, job)
		}
	}

	if len(details) > 0 {
		return nil, newAPIError(
			http.StatusBadRequest,
			"VALIDATION_FAILED",
			"Request validation failed",
			details,
		)
	}

	return parsedJobs, nil
}

func validateUUIDField(obj map[string]any, index int, field string, details *[]string) string {
	val, ok := obj[field].(string)
	if !ok || !rfcUUIDPattern.MatchString(val) {
		*details = append(*details, fmt.Sprintf("jobs.%d.%s: %s must be a UUID", index, field, field))
		return ""
	}
	return val
}

func validateBoundedStringField(obj map[string]any, index int, field string, maxLength int, details *[]string) string {
	val, ok := obj[field].(string)
	if !ok {
		*details = append(*details, fmt.Sprintf("jobs.%d.%s: %s must be a string", index, field, field))
		return ""
	}
	if val == "" {
		*details = append(*details, fmt.Sprintf("jobs.%d.%s: %s should not be empty", index, field, field))
		return ""
	}
	if len(val) > maxLength || utf8.RuneCountInString(val) > maxLength {
		*details = append(
			*details,
			fmt.Sprintf("jobs.%d.%s: %s must be shorter than or equal to %d characters", index, field, field, maxLength),
		)
		return ""
	}
	return val
}

func validateTimestampField(obj map[string]any, index int, field string, details *[]string) string {
	val, ok := obj[field].(string)
	if !ok || !isValidRFC3339Timestamp(val) {
		*details = append(
			*details,
			fmt.Sprintf("jobs.%d.%s: %s must be a full timestamp with Z or a timezone offset", index, field, field),
		)
		return ""
	}
	return val
}

func isValidRFC3339Timestamp(value string) bool {
	if !rfc3339TimestampPattern.MatchString(value) {
		return false
	}
	_, err := time.Parse(time.RFC3339Nano, value)
	return err == nil
}

func isAllowedJSONContentType(header string) bool {
	if strings.TrimSpace(header) == "" {
		return false
	}
	mediaType, _, err := mime.ParseMediaType(header)
	if err != nil {
		return false
	}
	mediaType = strings.ToLower(mediaType)
	if mediaType == "application/json" {
		return true
	}
	return strings.HasPrefix(mediaType, "application/") && strings.HasSuffix(mediaType, "+json")
}
