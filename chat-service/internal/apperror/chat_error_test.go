package apperror

import (
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestValidateContentUnicodeAndLiteralHTML(t *testing.T) {
	maxEmoji := strings.Repeat("😀", 500)
	got, err := ValidateContent(maxEmoji)
	require.NoError(t, err)
	assert.Equal(t, maxEmoji, got)

	_, err = ValidateContent(strings.Repeat("😀", 501))
	require.Error(t, err)
	assert.Equal(t, 400, ToProblem(err).Status)
	assert.Equal(t, CodeRequestInvalid, ToProblem(err).Code)

	_, err = ValidateContent("   \t\n  ")
	require.Error(t, err)
	assert.Equal(t, 400, ToProblem(err).Status)

	got, err = ValidateContent("  <script>alert(1)</script>  ")
	require.NoError(t, err)
	assert.Equal(t, "<script>alert(1)</script>", got)
}

func TestParseUUID(t *testing.T) {
	id := "462c912c-ee66-4477-9852-bed13d377297"
	got, err := ParseUUID(strings.ToUpper(id))
	require.NoError(t, err)
	assert.Equal(t, id, got)

	for _, bad := range []string{"", "room", id + "0", "462c912c-ee66-4477-9852-bed13d37729g"} {
		_, err := ParseUUID(bad)
		require.Error(t, err)
		assert.Equal(t, 400, ToProblem(err).Status)
	}
}

func TestToProblem(t *testing.T) {
	p := ToProblem(errors.New("sensitive internal db details"))
	assert.Equal(t, Problem{
		Code:      CodeUnavailable,
		Status:    503,
		Message:   "Chat is temporarily unavailable",
		Retryable: true,
	}, p)

	ce := Invalid("Custom reason")
	assert.Equal(t, Problem{
		Code:      CodeRequestInvalid,
		Status:    400,
		Message:   "Custom reason",
		Retryable: false,
	}, ToProblem(ce))
}
