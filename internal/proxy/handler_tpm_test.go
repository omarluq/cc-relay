package proxy_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/omarluq/cc-relay/internal/keypool"
	"github.com/omarluq/cc-relay/internal/providers"
	"github.com/omarluq/cc-relay/internal/proxy"
)

const tpmTestSSE = "event: message_start\n" +
	`data: {"type":"message_start","message":{"usage":{"input_tokens":400,"output_tokens":1}}}` + "\n\n" +
	"event: message_delta\n" +
	`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":600}}` + "\n\n" +
	"event: message_stop\n" +
	`data: {"type":"message_stop"}` + "\n\n"

func newUsageBackend(t *testing.T, contentType, body string) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set("Content-Type", contentType)
		if _, err := writer.Write([]byte(body)); err != nil {
			return
		}
	}))
	t.Cleanup(server.Close)
	return server
}

// TestHandlerEnforcesTPMLimit verifies that the tokens reported in responses
// count against the key's TPM limit.
func TestHandlerEnforcesTPMLimit(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		contentType string
		body        string
	}{
		{
			name:        "json response",
			contentType: proxy.JSONContentType,
			body:        `{"id":"msg_1","type":"message","usage":{"input_tokens":400,"output_tokens":600}}`,
		},
		{
			name:        "sse stream",
			contentType: providers.ContentTypeSSE,
			body:        tpmTestSSE,
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()
			backend := newUsageBackend(t, testCase.contentType, testCase.body)

			// 60 TPM (one token per second); every response uses 1000 tokens,
			// so the key stays blocked for minutes after the first response.
			pool := newKeyPool(t, []keypool.KeyConfig{
				{APIKey: poolKey1, RPMLimit: 1000, ITPMLimit: 30, OTPMLimit: 30, Priority: 0, Weight: 0},
			})
			handler := newHandlerWithPool(t, proxy.NewTestProvider(backend.URL), pool)

			first := serveJSONMessages(t, handler)
			require.Equal(t, http.StatusOK, first.Code)
			assert.Equal(t, testCase.body, first.Body.String())

			second := serveJSONMessages(t, handler)
			assert.Equal(t, http.StatusTooManyRequests, second.Code,
				"second request should be rejected after the TPM limit was used")
		})
	}
}

// TestHandlerDropsAcceptEncodingForPooledKey verifies the transport decodes
// responses for pooled keys so their usage can be read.
func TestHandlerDropsAcceptEncodingForPooledKey(t *testing.T) {
	t.Parallel()

	var gotEncoding string
	backend := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, req *http.Request) {
		gotEncoding = req.Header.Get("Accept-Encoding")
		writer.Header().Set("Content-Type", proxy.JSONContentType)
		writer.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(backend.Close)

	pool := newKeyPool(t, []keypool.KeyConfig{
		{APIKey: poolKey1, RPMLimit: 50, ITPMLimit: 10000, OTPMLimit: 5000, Priority: 0, Weight: 0},
	})
	handler := newHandlerWithPool(t, proxy.NewTestProvider(backend.URL), pool)

	req := proxy.NewMessagesRequestWithHeaders("{}",
		proxy.HeaderPair{Key: "Accept-Encoding", Value: "br"},
	)
	resp := proxy.ServeRequest(t, handler, req)

	require.Equal(t, http.StatusOK, resp.Code)
	assert.Equal(t, "gzip", gotEncoding, "client Accept-Encoding should be replaced by the transport's gzip")
}
