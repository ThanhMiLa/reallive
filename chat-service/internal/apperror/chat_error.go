package apperror

import (
	"errors"
	"regexp"
	"strings"
	"unicode/utf8"
)

const (
	CodeRequestInvalid  = "CHAT_REQUEST_INVALID"
	CodeUnavailable     = "CHAT_UNAVAILABLE"
	CodeUnauthenticated = "UNAUTHENTICATED"
	CodeAccountBanned   = "ACCOUNT_BANNED"
	CodeForbidden       = "CHAT_FORBIDDEN"
	CodeBanned          = "CHAT_BANNED"
	CodeNotFound        = "CHAT_NOT_FOUND"
	CodeClosed          = "CHAT_CLOSED"
	CodeMessageConflict = "CHAT_MESSAGE_CONFLICT"
)

var uuidPattern = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// ChatError represents a structured domain or protocol error returned to HTTP and WS clients.
type ChatError struct {
	Code      string
	Status    int
	Message   string
	Retryable bool
}

// Problem is the wire representation of an error inside WebSocket ACKs and HTTP responses.
type Problem struct {
	Code      string `json:"code"`
	Status    int    `json:"status"`
	Message   string `json:"message"`
	Retryable bool   `json:"retryable"`
}

// HTTPProblem is the JSON envelope returned by HTTP error responses.
type HTTPProblem struct {
	Code      string `json:"code"`
	Status    int    `json:"status"`
	Message   string `json:"message"`
	Retryable bool   `json:"retryable"`
	Result    any    `json:"result"`
	Timestamp string `json:"timestamp"`
}

// New constructs a new ChatError.
func New(code string, status int, message string, retryable bool) *ChatError {
	return &ChatError{
		Code:      code,
		Status:    status,
		Message:   message,
		Retryable: retryable,
	}
}

func (e *ChatError) Error() string {
	return e.Message
}

// Invalid returns a 400 CHAT_REQUEST_INVALID error with an optional custom message.
func Invalid(message ...string) *ChatError {
	msg := "Invalid chat request"
	if len(message) > 0 && message[0] != "" {
		msg = message[0]
	}
	return New(CodeRequestInvalid, 400, msg, false)
}

// Unavailable returns a retryable 503 CHAT_UNAVAILABLE error.
func Unavailable() *ChatError {
	return New(CodeUnavailable, 503, "Chat is temporarily unavailable", true)
}

// ToProblem converts any error into a public Problem, mapping unexpected errors to 503 CHAT_UNAVAILABLE.
func ToProblem(err error) Problem {
	var ce *ChatError
	if errors.As(err, &ce) {
		return Problem{
			Code:      ce.Code,
			Status:    ce.Status,
			Message:   ce.Message,
			Retryable: ce.Retryable,
		}
	}
	u := Unavailable()
	return Problem{
		Code:      u.Code,
		Status:    u.Status,
		Message:   u.Message,
		Retryable: u.Retryable,
	}
}

// IsChatError reports whether err unwraps to a *ChatError.
func IsChatError(err error) bool {
	var ce *ChatError
	return errors.As(err, &ce)
}

// IsValidUUID reports whether value matches the canonical UUID pattern.
func IsValidUUID(value string) bool {
	return uuidPattern.MatchString(value)
}

// ParseUUID validates value as a UUID and returns its lowercase representation.
func ParseUUID(value string) (string, error) {
	if !uuidPattern.MatchString(value) {
		return "", Invalid("Invalid identifier")
	}
	return strings.ToLower(value), nil
}

// ValidateContent trims surrounding whitespace, requires 1..500 Unicode code points,
// and preserves literal HTML untouched.
func ValidateContent(value string) (string, error) {
	trimmed := strings.TrimSpace(value)
	count := utf8.RuneCountInString(trimmed)
	if count == 0 || count > 500 {
		return "", Invalid("Message must contain 1 to 500 characters")
	}
	return trimmed, nil
}
