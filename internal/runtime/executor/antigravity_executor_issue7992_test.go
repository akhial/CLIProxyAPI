package executor

import (
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func issue7992CountTokensRequest(format sdktranslator.Format) cliproxyexecutor.Request {
	switch format {
	case sdktranslator.FormatClaude:
		return cliproxyexecutor.Request{
			Model:   "claude-sonnet-4-6",
			Payload: []byte(`{"model":"claude-sonnet-4-6","messages":[{"role":"user","content":"hello"}]}`),
		}
	case sdktranslator.FormatAntigravity:
		return cliproxyexecutor.Request{
			Model:   "gemini-3-flash",
			Payload: []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"hello"}]}]}}`),
		}
	default:
		return cliproxyexecutor.Request{
			Model:   "gemini-3-flash",
			Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"hello"}]}]}`),
		}
	}
}
