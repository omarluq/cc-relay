package proxy

import (
	"bytes"
	"errors"
	"io"
	"sync"

	"github.com/tidwall/gjson"
)

// maxUsageJSONBodySize caps how much of a non-streaming response is buffered
// to read its usage block. Larger responses are passed through unrecorded.
const maxUsageJSONBodySize = 8 << 20

// messageUsage holds the token counts reported in a Messages API usage block.
type messageUsage struct {
	input         int64
	cacheCreation int64
	output        int64
}

// apply copies the fields present in usage. Streaming responses report
// cumulative counts, so later values replace earlier ones.
func (u *messageUsage) apply(usage *gjson.Result) {
	if !usage.IsObject() {
		return
	}
	if v := usage.Get("input_tokens"); v.Exists() {
		u.input = v.Int()
	}
	if v := usage.Get("cache_creation_input_tokens"); v.Exists() {
		u.cacheCreation = v.Int()
	}
	if v := usage.Get("output_tokens"); v.Exists() {
		u.output = v.Int()
	}
}

// total returns the tokens that count against the key's TPM limit.
// Cache reads are left out: the upstream input limit does not count them.
func (u *messageUsage) total() int {
	return int(u.input + u.cacheCreation + u.output)
}

// usageRecordingBody passes a response body through unchanged and reports the
// token usage it contains once the body has been read to the end or closed.
// It understands JSON message responses and SSE message streams
// (message_start and message_delta events).
type usageRecordingBody struct {
	io.ReadCloser
	record   func(tokens int)
	buf      []byte // whole JSON body, or the unfinished SSE line
	usage    messageUsage
	once     sync.Once
	stream   bool
	overflow bool
}

func newUsageRecordingBody(body io.ReadCloser, stream bool, record func(tokens int)) *usageRecordingBody {
	return &usageRecordingBody{
		ReadCloser: body,
		record:     record,
		buf:        nil,
		usage:      messageUsage{input: 0, cacheCreation: 0, output: 0},
		once:       sync.Once{},
		stream:     stream,
		overflow:   false,
	}
}

// Read implements io.Reader.
func (b *usageRecordingBody) Read(p []byte) (int, error) {
	read, err := b.ReadCloser.Read(p)
	if read > 0 {
		b.observe(p[:read])
	}
	if errors.Is(err, io.EOF) {
		b.finish()
	}
	return read, err
}

// Close implements io.Closer. Usage seen so far is recorded even when the
// client went away before the end of the body.
func (b *usageRecordingBody) Close() error {
	b.finish()
	return b.ReadCloser.Close()
}

func (b *usageRecordingBody) observe(chunk []byte) {
	if b.overflow {
		return
	}
	if len(b.buf)+len(chunk) > maxUsageJSONBodySize {
		// Not expected for SSE, where buf only holds one line.
		b.overflow = true
		b.buf = nil
		return
	}
	b.buf = append(b.buf, chunk...)
	if !b.stream {
		return
	}

	start := 0
	for {
		idx := bytes.IndexByte(b.buf[start:], '\n')
		if idx < 0 {
			break
		}
		b.observeSSELine(b.buf[start : start+idx])
		start += idx + 1
	}
	b.buf = append(b.buf[:0], b.buf[start:]...)
}

func (b *usageRecordingBody) observeSSELine(line []byte) {
	data, ok := bytes.CutPrefix(line, []byte("data:"))
	if !ok || !bytes.Contains(data, []byte(`"usage"`)) {
		return
	}
	var usage gjson.Result
	switch gjson.GetBytes(data, "type").String() {
	case "message_start":
		usage = gjson.GetBytes(data, "message.usage")
	case "message_delta":
		usage = gjson.GetBytes(data, "usage")
	default:
		return
	}
	b.usage.apply(&usage)
}

func (b *usageRecordingBody) finish() {
	b.once.Do(func() {
		if !b.stream && !b.overflow {
			usage := gjson.GetBytes(b.buf, "usage")
			b.usage.apply(&usage)
		}
		b.buf = nil
		if tokens := b.usage.total(); tokens > 0 {
			b.record(tokens)
		}
	})
}
