package executor

import (
	"context"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

type antigravityUsageCapture struct {
	authID  string
	records chan usage.Record
}

func (c *antigravityUsageCapture) HandleUsage(_ context.Context, record usage.Record) {
	if c == nil || record.Provider != antigravityAuthType || record.AuthID != c.authID {
		return
	}
	select {
	case c.records <- record:
	default:
	}
}

type antigravityUsageNoop struct{}

func (antigravityUsageNoop) HandleUsage(context.Context, usage.Record) {}

// antigravitySplitTerminalSSE reproduces the only upstream shape that makes
// FilterSSEUsageMetadata forward real usageMetadata on a chunk without
// finishReason: a chunk carrying finishReason but no usage, whose traceId is
// then matched by a usage-only tail chunk. The tail chunk is terminal, so the
// stream must end with exactly one finish_reason that carries the usage.
const antigravitySplitTerminalSSE = `data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"first"}]},"finishReason":"STOP"}],"modelVersion":"gemini-3.7-flash","responseId":"resp-split"},"traceId":"trace-split"}

data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":""}]}}],"usageMetadata":{"promptTokenCount":11,"candidatesTokenCount":22,"totalTokenCount":33},"modelVersion":"gemini-3.7-flash","responseId":"resp-split"},"traceId":"trace-split"}

`
