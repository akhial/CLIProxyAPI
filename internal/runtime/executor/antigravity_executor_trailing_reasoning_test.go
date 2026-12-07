package executor

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/MoeForge/moego/ojson"
)

// issue6530EffectiveContents models the assumed upstream view of
// request.contents: the reporter still gets the 400 although an empty user turn
// is appended, so empty-text-only user turns are treated as absent here.
func issue6530EffectiveContents(body []byte) []ojson.Result {
	var effective []ojson.Result
	for _, content := range ojson.GetBytes(body, "request.contents").Array() {
		if content.Get("role").String() == "user" {
			empty := true
			for _, part := range content.Get("parts").Array() {
				if part.Get("text").String() != "" || len(part.Map()) != 1 {
					empty = false
					break
				}
			}
			if empty {
				continue
			}
		}
		effective = append(effective, content)
	}
	return effective
}

// issue6530AcceptedTail reports whether upstream accepts the turn as the final
// one: a user turn, or the model-role function response Antigravity expects.
func issue6530AcceptedTail(content ojson.Result) bool {
	return content.Get("role").String() == "user" || content.Get("parts.0.functionResponse").Exists()
}

func issue6530Server(t *testing.T, captured chan<- []byte, stream bool) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, errRead := io.ReadAll(r.Body)
		if errRead != nil {
			t.Errorf("read request body: %v", errRead)
			return
		}
		captured <- body

		contents := issue6530EffectiveContents(body)
		if len(contents) == 0 || !issue6530AcceptedTail(contents[len(contents)-1]) {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"code":400,"message":"Requests ending with a model turn are not supported.","status":"INVALID_ARGUMENT"}}`))
			return
		}
		if stream {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: {\"response\":{\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"OK\"}]},\"finishReason\":\"STOP\"}]}}\n\n"))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"OK"}]},"finishReason":"STOP"}]}}`))
	}))
}

func issue6530Payload(model string, stream bool, prefix, summary, content string) []byte {
	streamValue := "false"
	if stream {
		streamValue = "true"
	}
	return []byte(`{"model":"` + model + `","stream":` + streamValue + `,` +
		`"reasoning":{"effort":"high","summary":"detailed"},"include":["reasoning.encrypted_content"],"input":[` +
		`{"type":"message","role":"user","content":[{"type":"input_text","text":"Say OK."}]},` + prefix +
		`{"type":"reasoning","id":"rs_repro_0","summary":` + summary + `,"content":` + content + `}` +
		`]}`)
}
