package executor

import (
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/kvstore"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

// ACP counterpart of upstream's TestAntigravityBareGeminiFamilyResolutionIssue9082
// (dropped because it sends non-ACP requests): an agy ACP turn for a bare Gemini
// family ID such as gemini-helium resolves to the account's suffixed variant by
// thinkingLevel, and xhigh still goes out as native agy's numeric enum 100.
func TestAntigravityACPBareGeminiFamilyResolves(t *testing.T) {
	client := newFakeAntigravityKVClient()
	useFakeAntigravityKVClient(t, client, true, nil)

	auth := newIssue7865TestAuth("acp-bare-gemini-family")
	scope := strings.Repeat("e", 64)
	auth.Metadata["disable_cooling"] = true
	auth.Attributes = map[string]string{cliproxyauth.AntigravityModelEnumHomeScopeAttribute: scope}
	key := "antigravity:model-enums:v1:" + kvstore.HashKeyPart(auth.ID) + ":" + scope
	client.values[key] = mustAntigravityJSON(t, map[string]any{
		"scope": scope,
		"models": map[string]string{
			"gemini-helium-low":    "MODEL_PLACEHOLDER_M554",
			"gemini-helium-medium": "MODEL_PLACEHOLDER_M555",
			"gemini-helium-high":   "MODEL_PLACEHOLDER_M556",
			"gemini-helium-xhigh":  "MODEL_PLACEHOLDER_M559",
		},
		"thinkingGroups": map[string]map[string]int{
			"gemini-helium": {"low": 65536, "medium": 65536, "high": 65536, "xhigh": 65536},
		},
	})

	const convID = "eeeeeeee-eeee-4eee-8eee-eeeeeeeeeeee"
	body := func(level string) string {
		doc := ojson.NewDoc(sampleACPMainPayload("linux", convID, "Reply with ok."))
		if level == "" {
			_ = doc.Delete("generationConfig.thinkingConfig")
		} else {
			_ = doc.SetRaw("generationConfig.thinkingConfig", `{"includeThoughts":true,"thinkingLevel":"`+level+`"}`)
		}
		return doc.String()
	}

	for _, tc := range []struct {
		name, level, path, modelPath, wantModel string
		wantLevel                               any
	}{
		{"default_without_thinking", "", antigravityStreamPath, "model", "gemini-helium-high", nil},
		{"low", "LOW", antigravityStreamPath, "model", "gemini-helium-low", "LOW"},
		{"high", "HIGH", antigravityGeneratePath, "model", "gemini-helium-high", "HIGH"},
		{"xhigh_numeric", "XHIGH", antigravityStreamPath, "model", "gemini-helium-xhigh", int64(100)},
		{"count_tokens_xhigh", "XHIGH", antigravityCountTokensPath, "request.model", "models/gemini-helium-xhigh", int64(100)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := captureAntigravityThinkingGroupRequest(t, &config.Config{}, auth, "gemini-helium", sdktranslator.FormatGemini, body(tc.level), tc.path)
			if model := got.Get(tc.modelPath).Str; model != tc.wantModel {
				t.Fatalf("%s = %q, want %q", tc.modelPath, model, tc.wantModel)
			}
			level := got.Get("request.generationConfig.thinkingConfig.thinkingLevel")
			switch want := tc.wantLevel.(type) {
			case nil:
				if level.Exists() {
					t.Fatalf("thinkingLevel = %s, want absent", level.Raw)
				}
			case string:
				if level.Type != ojson.String || level.Str != want {
					t.Fatalf("thinkingLevel = %s, want string %q", level.Raw, want)
				}
			case int64:
				if level.Type != ojson.Number || level.Int() != want {
					t.Fatalf("thinkingLevel = %s, want integer %d", level.Raw, want)
				}
			}
		})
	}
}
