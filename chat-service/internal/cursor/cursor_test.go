package cursor

import (
	"encoding/base64"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"reallive/chat-service/internal/apperror"
)

func TestEncodeAndDecodeCursor(t *testing.T) {
	streamID := "462c912c-ee66-4477-9852-bed13d377297"

	encoded := Encode(streamID, 51)
	seq, err := Decode(encoded, streamID)
	require.NoError(t, err)
	assert.Equal(t, int64(51), seq)

	zero := Encode(streamID, 0)
	seq, err = Decode(zero, streamID)
	require.NoError(t, err)
	assert.Equal(t, int64(0), seq)

	maxSafe := Encode(streamID, MaxSafeInteger)
	seq, err = Decode(maxSafe, streamID)
	require.NoError(t, err)
	assert.Equal(t, MaxSafeInteger, seq)
}

func TestDecodeCursorRejectsInvalidInputs(t *testing.T) {
	streamID := "462c912c-ee66-4477-9852-bed13d377297"
	raw := func(s string) string {
		return base64.RawURLEncoding.EncodeToString([]byte(s))
	}

	cases := []struct {
		name   string
		cursor string
	}{
		{"empty", ""},
		{"invalid chars", "!"},
		{"cross room", Encode("another-room", 51)},
		{"negative sequence", Encode(streamID, -1)},
		{"above max safe int", Encode(streamID, MaxSafeInteger+1)},
		{"float sequence", raw(`[1,"` + streamID + `",1.5]`)},
		{"wrong version", raw(`[2,"` + streamID + `",1]`)},
		{"extra element", raw(`[1,"` + streamID + `",1,2]`)},
		{"non-array json", raw(`{"v":1}`)},
		{"too long", strings.Repeat("a", 257)},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Decode(tc.cursor, streamID)
			require.Error(t, err)
			assert.Equal(t, 400, apperror.ToProblem(err).Status)
			assert.Equal(t, apperror.CodeRequestInvalid, apperror.ToProblem(err).Code)
		})
	}
}
