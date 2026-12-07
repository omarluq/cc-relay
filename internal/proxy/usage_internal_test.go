package proxy

import (
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const usageTestSSE = "event: message_start\n" +
	`data: {"type":"message_start","message":{"id":"msg_1","usage":` +
	`{"input_tokens":400,"cache_creation_input_tokens":50,"cache_read_input_tokens":9000,"output_tokens":1}}}` +
	"\r\n\r\n" +
	"event: content_block_delta\n" +
	`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"usage"}}` + "\n\n" +
	"event: message_delta\n" +
	`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":600}}` + "\n\n" +
	"event: message_stop\n" +
	`data: {"type":"message_stop"}` + "\n\n"

// chunkedReader returns at most size bytes per Read so SSE lines are split.
type chunkedReader struct {
	reader io.Reader
	size   int
}

func (c *chunkedReader) Read(p []byte) (int, error) {
	if len(p) > c.size {
		p = p[:c.size]
	}
	return c.reader.Read(p)
}

func readUsage(t *testing.T, body string, stream bool, chunkSize int) (recorded []int, passedThrough string) {
	t.Helper()
	source := io.NopCloser(&chunkedReader{reader: strings.NewReader(body), size: chunkSize})
	wrapped := newUsageRecordingBody(source, stream, func(tokens int) {
		recorded = append(recorded, tokens)
	})

	data, err := io.ReadAll(wrapped)
	require.NoError(t, err)
	require.NoError(t, wrapped.Close())
	return recorded, string(data)
}

func TestUsageRecordingBodyJSON(t *testing.T) {
	t.Parallel()
	body := `{"id":"msg_1","type":"message","content":[{"type":"text","text":"hi"}],` +
		`"usage":{"input_tokens":400,"cache_creation_input_tokens":50,` +
		`"cache_read_input_tokens":9000,"output_tokens":600}}`

	recorded, passedThrough := readUsage(t, body, false, 7)

	assert.Equal(t, body, passedThrough)
	assert.Equal(t, []int{1050}, recorded, "input + cache creation + output, cache reads excluded")
}

func TestUsageRecordingBodySSE(t *testing.T) {
	t.Parallel()
	for _, chunkSize := range []int{1, 13, 4096} {
		recorded, passedThrough := readUsage(t, usageTestSSE, true, chunkSize)

		assert.Equal(t, usageTestSSE, passedThrough)
		assert.Equal(t, []int{1050}, recorded, "chunk size %d", chunkSize)
	}
}

func TestUsageRecordingBodySSECumulativeDelta(t *testing.T) {
	t.Parallel()
	// Newer streams repeat the input counts in message_delta.
	body := `data: {"type":"message_start","message":{"usage":{"input_tokens":10,"output_tokens":1}}}` + "\n\n" +
		`data: {"type":"message_delta","usage":{"input_tokens":30,"output_tokens":5}}` + "\n\n"

	recorded, _ := readUsage(t, body, true, 4096)

	assert.Equal(t, []int{35}, recorded)
}

func TestUsageRecordingBodyCloseBeforeEOF(t *testing.T) {
	t.Parallel()
	var recorded []int
	source := io.NopCloser(strings.NewReader(usageTestSSE))
	wrapped := newUsageRecordingBody(source, true, func(tokens int) {
		recorded = append(recorded, tokens)
	})

	// Client went away after message_start.
	buf := make([]byte, strings.Index(usageTestSSE, "event: content_block_delta"))
	_, err := io.ReadFull(wrapped, buf)
	require.NoError(t, err)
	require.NoError(t, wrapped.Close())
	require.NoError(t, wrapped.Close())

	assert.Equal(t, []int{451}, recorded, "input tokens from message_start are recorded once")
}

func TestUsageRecordingBodyNoUsage(t *testing.T) {
	t.Parallel()
	for _, testCase := range []struct {
		name   string
		body   string
		stream bool
	}{
		{name: "count_tokens response", body: `{"input_tokens":123}`, stream: false},
		{name: "invalid json", body: `not json`, stream: false},
		{name: "stream without usage", body: "data: {\"type\":\"ping\"}\n\n", stream: true},
	} {
		recorded, _ := readUsage(t, testCase.body, testCase.stream, 4096)
		assert.Empty(t, recorded, testCase.name)
	}
}

func TestUsageRecordingBodyOverflow(t *testing.T) {
	t.Parallel()
	body := `{"usage":{"input_tokens":1,"output_tokens":1},"pad":"` +
		strings.Repeat("x", maxUsageJSONBodySize) + `"}`

	recorded, passedThrough := readUsage(t, body, false, 32*1024)

	assert.Len(t, passedThrough, len(body))
	assert.Empty(t, recorded)
}
