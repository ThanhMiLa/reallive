package cursor

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"regexp"
	"strconv"

	"reallive/chat-service/internal/apperror"
)

const (
	// MaxSafeInteger matches JavaScript Number.MAX_SAFE_INTEGER (2^53 - 1).
	MaxSafeInteger int64 = 9007199254740991
	maxCursorLen         = 256
)

var cursorPattern = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// Encode serializes a version-1 session-bound sequence cursor as unpadded base64url JSON.
func Encode(streamID string, sequence int64) string {
	payload, _ := json.Marshal([]any{1, streamID, sequence})
	return base64.RawURLEncoding.EncodeToString(payload)
}

// Decode validates and extracts the sequence number from a session-bound cursor.
func Decode(value, streamID string) (int64, error) {
	if len(value) == 0 || len(value) > maxCursorLen || !cursorPattern.MatchString(value) {
		return 0, apperror.Invalid("Invalid cursor")
	}

	raw, err := base64.RawURLEncoding.DecodeString(value)
	if err != nil {
		return 0, apperror.Invalid("Invalid cursor")
	}

	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()

	var arr []any
	if err := dec.Decode(&arr); err != nil {
		return 0, apperror.Invalid("Invalid cursor")
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return 0, apperror.Invalid("Invalid cursor")
	}

	if len(arr) != 3 {
		return 0, apperror.Invalid("Invalid cursor")
	}

	versionNum, ok := arr[0].(json.Number)
	if !ok {
		return 0, apperror.Invalid("Invalid cursor")
	}
	version, err := strconv.ParseInt(versionNum.String(), 10, 64)
	if err != nil || version != 1 {
		return 0, apperror.Invalid("Invalid cursor")
	}

	cursorStreamID, ok := arr[1].(string)
	if !ok || cursorStreamID != streamID {
		return 0, apperror.Invalid("Invalid cursor")
	}

	seqNum, ok := arr[2].(json.Number)
	if !ok {
		return 0, apperror.Invalid("Invalid cursor")
	}
	seq, err := strconv.ParseInt(seqNum.String(), 10, 64)
	if err != nil || seq < 0 || seq > MaxSafeInteger {
		return 0, apperror.Invalid("Invalid cursor")
	}

	return seq, nil
}
