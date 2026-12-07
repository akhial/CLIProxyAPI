package executor

import (
	"slices"
	"testing"

	"github.com/MoeForge/moego/ojson"
)

func assertAntigravityOrderedAgentBody(t *testing.T, body ojson.Result, expectsToolConfig bool) {
	t.Helper()
	assertAntigravityKeyOrder(t, body, "", "project", "requestId", "request", "model", "userAgent", "requestType", "enabledCreditTypes", "x-root-z", "x-root-a")
	requestKeys := []string{"contents", "systemInstruction", "tools", "labels", "generationConfig", "sessionId"}
	if expectsToolConfig {
		requestKeys = append(requestKeys, "toolConfig")
	}
	requestKeys = append(requestKeys, "x-request-z", "x-request-a")
	assertAntigravityKeyOrder(t, body, "request", requestKeys...)
	assertAntigravityKeyOrder(t, body, "request.labels", "cascade_id", "last_step_index", "model_enum", "request_id", "root_cascade_id", "trajectory_id", "used_claude", "used_claude_conservative", "used_non_gemini_model", "x-label-z", "x-label-a")
	assertAntigravityKeyOrder(t, body, "request.systemInstruction", "role", "parts")
	assertAntigravityKeyOrder(t, body, "request.contents.1", "role", "parts")
	assertAntigravityKeyOrder(t, body, "request.contents.1.parts.0", "functionCall", "thoughtSignature", "x-part-z", "x-part-a")
	assertAntigravityKeyOrder(t, body, "request.contents.1.parts.0.functionCall", "id", "name", "args")
	assertAntigravityKeyOrder(t, body, "request.contents.2.parts.0.functionResponse", "id", "name", "response")
	assertAntigravityKeyOrder(t, body, "request.tools.0.functionDeclarations.0", "name", "description", "parameters")
	const schema = "request.tools.0.functionDeclarations.0.parameters"
	assertAntigravityKeyOrder(t, body, schema, "type", "properties", "required", "x-schema-z", "x-schema-a")
	assertAntigravityKeyOrder(t, body, schema+".properties", "a", "z")
	assertAntigravityKeyOrder(t, body, schema+".properties.a", "type", "description", "minLength")
	assertAntigravityKeyOrder(t, body, schema+".properties.z", "type", "items", "minItems")
	assertAntigravityKeyOrder(t, body, schema+".properties.z.items", "type", "properties", "required")
	assertAntigravityKeyOrder(t, body, schema+".properties.z.items.properties.b", "type", "description")
	assertAntigravityKeyOrder(t, body, "request.generationConfig", "maxOutputTokens", "thinkingConfig", "x-a", "topP", "temperature")
	assertAntigravityKeyOrder(t, body, "request.generationConfig.thinkingConfig", "includeThoughts", "thinkingLevel")

	for path, want := range map[string]string{
		"x-root-z":                                              `{"z":1,"a":2}`,
		"request.labels.used_claude":                            `"configured"`,
		"request.contents.0.parts":                              `[{"text":"first  line\nsecond\tline"},{"text":"second"}]`,
		"request.contents.1.parts.0.functionCall.args":          `{"a":[{"x":"\u003c\/\\\"","y":-0},1.200e+03],"z":900719925474099312345}`,
		"request.contents.2.parts.0.functionResponse.response":  `{"a":{"a":1,"z":2},"z":0}`,
		schema + ".required":                                    `["z","a"]`,
		schema + ".x-schema-z":                                  `{"z":0,"a":1}`,
		"request.generationConfig.maxOutputTokens":              `2500`,
		"request.generationConfig.thinkingConfig.thinkingLevel": `"configured"`,
	} {
		if got := body.Get(path).Raw; got != want {
			t.Errorf("%s = %s, want %s", path, got, want)
		}
	}
}

func assertAntigravityKeyOrder(t *testing.T, body ojson.Result, path string, want ...string) {
	t.Helper()
	if path != "" {
		body = body.Get(path)
	}
	var got []string
	body.ForEach(func(key, _ ojson.Result) bool {
		got = append(got, key.Str)
		return true
	})
	if !slices.Equal(got, want) {
		t.Errorf("keys at %q = %v, want %v", path, got, want)
	}
}
