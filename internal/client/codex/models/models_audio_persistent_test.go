package models

import (
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
)

// loadTestCodexClientTemplates swaps in a template snapshot for one test.
func loadTestCodexClientTemplates(t *testing.T, snapshot string) {
	t.Helper()
	_, revision := registry.GetCodexClientModelsSnapshot()
	codexClientModelTemplatesMu.Lock()
	previousLoaded := codexClientModelTemplatesLoaded
	previousRevision := codexClientModelTemplatesRevision
	previousTemplates := codexClientModelTemplates
	previousDefault := codexClientDefaultTemplate
	previousErr := codexClientModelTemplatesErr
	codexClientModelTemplatesLoaded = false
	codexClientModelTemplatesMu.Unlock()
	t.Cleanup(func() {
		codexClientModelTemplatesMu.Lock()
		codexClientModelTemplatesLoaded = previousLoaded
		codexClientModelTemplatesRevision = previousRevision
		codexClientModelTemplates = previousTemplates
		codexClientDefaultTemplate = previousDefault
		codexClientModelTemplatesErr = previousErr
		codexClientModelTemplatesMu.Unlock()
	})
	if _, _, errLoad := loadCodexClientModelTemplatesSnapshot([]byte(snapshot), revision); errLoad != nil {
		t.Fatalf("loadCodexClientModelTemplatesSnapshot: %v", errLoad)
	}
}

// Mirrors OpenAI's live gpt-6.3-astra entry: audio input and the persistent effort.
const audioPersistentTemplates = `{"models":[{
	"slug":"gpt-5.5",
	"display_name":"GPT-5.5",
	"description":"Default template.",
	"minimal_client_version":"0.124.0",
	"visibility":"list",
	"context_window":272000,
	"priority":1,
	"default_reasoning_level":"low",
	"supported_reasoning_levels":[{"effort":"low","description":"Fast"}],
	"input_modalities":["text","image","audio"],
	"supports_image_detail_original":true
},{
	"slug":"gpt-6.3-astra",
	"display_name":"GPT-6.3-Astra",
	"description":"Audio and persistent template.",
	"minimal_client_version":"0.166.0",
	"visibility":"list",
	"context_window":272000,
	"priority":2,
	"default_reasoning_level":"medium",
	"supported_reasoning_levels":[
		{"effort":"low","description":"Fast"},
		{"effort":"medium","description":"Balanced"},
		{"effort":"max","description":"Maximum"},
		{"effort":"ultra","description":"Delegation"},
		{"effort":"persistent","description":"Keep working on long-running tasks"}
	],
	"model_messages":{
		"persistent_instructions":"You are now in persistent mode.",
		"persistent_turn_budget":{"instructions":"Be extremely persistent.","deadline_template":"The task deadline is {{ deadline }}.","budget_seconds":86400,"refresh_interval_seconds":43200}
	},
	"input_modalities":["text","image","audio"],
	"supports_image_detail_original":true
}]}`

// registerCodexRoute registers gpt-6.3-astra on the Codex provider with the given
// routing-catalog input modalities.
func registerCodexRoute(t *testing.T, modalities []string) {
	t.Helper()
	modelRegistry := registry.GetGlobalRegistry()
	clientID := "codex-audio-persistent-test"
	modelRegistry.RegisterClient(clientID, "codex", []*registry.ModelInfo{{
		ID:                       "gpt-6.3-astra",
		Object:                   "model",
		OwnedBy:                  "openai",
		Type:                     "openai",
		SupportedInputModalities: modalities,
	}})
	t.Cleanup(func() { modelRegistry.UnregisterClient(clientID) })
}

func buildAudioPersistentEntry(t *testing.T, providers []string, clientVersion string) map[string]any {
	t.Helper()
	return buildAudioPersistentEntryWithRoute(t, providers, clientVersion, []string{"text", "image", "audio"})
}

func buildAudioPersistentEntryWithRoute(t *testing.T, providers []string, clientVersion string, routeModalities []string) map[string]any {
	t.Helper()
	loadTestCodexClientTemplates(t, audioPersistentTemplates)
	registerCodexRoute(t, routeModalities)
	resp := BuildResponseForClient([]map[string]any{{"id": "gpt-6.3-astra"}, {"id": "claude-on-default-template"}},
		func(id string) []string {
			if id == "gpt-6.3-astra" {
				return providers
			}
			return []string{"claude"}
		}, false, clientVersion)
	models, ok := resp["models"].([]map[string]any)
	if !ok || len(models) != 2 {
		t.Fatalf("models = %#v, want 2 entries", resp["models"])
	}
	for _, entry := range models {
		if stringModelValue(entry, "slug") == "claude-on-default-template" {
			if hasAudioModality(entry) {
				t.Fatalf("non-Codex model input_modalities = %#v, want no audio", entry["input_modalities"])
			}
		}
	}
	for _, entry := range models {
		if stringModelValue(entry, "slug") == "gpt-6.3-astra" {
			return entry
		}
	}
	t.Fatal("expected gpt-6.3-astra entry")
	return nil
}

func hasAudioModality(entry map[string]any) bool {
	mods, _ := entry["input_modalities"].([]any)
	for _, m := range mods {
		if m == "audio" {
			return true
		}
	}
	return false
}

func reasoningEfforts(entry map[string]any) []string {
	levels, _ := entry["supported_reasoning_levels"].([]any)
	efforts := make([]string, 0, len(levels))
	for _, raw := range levels {
		if level, ok := raw.(map[string]any); ok {
			efforts = append(efforts, stringModelValue(level, "effort"))
		}
	}
	return efforts
}

func TestCodexClientModelsResponse_CodexRouteMatchesRawCatalogAudioAndPersistent(t *testing.T) {
	entry := buildAudioPersistentEntry(t, []string{"codex"}, "0.177.1")
	mods, _ := entry["input_modalities"].([]any)
	if len(mods) != 3 || mods[0] != "text" || mods[1] != "image" || mods[2] != "audio" {
		t.Fatalf("input_modalities = %#v, want [text image audio]", entry["input_modalities"])
	}
	efforts := reasoningEfforts(entry)
	want := []string{"low", "medium", "max", "ultra", "persistent"}
	if len(efforts) != len(want) {
		t.Fatalf("efforts = %v, want %v", efforts, want)
	}
	for i := range want {
		if efforts[i] != want[i] {
			t.Fatalf("efforts = %v, want %v", efforts, want)
		}
	}
	if got := stringModelValue(entry, "default_reasoning_level"); got != "medium" {
		t.Fatalf("default_reasoning_level = %q, want medium", got)
	}
}

func TestCodexClientModelsResponse_AudioNeedsCodexOnlyRoute(t *testing.T) {
	for _, providers := range [][]string{{"codex", "copilot"}, {"claude"}, nil} {
		if entry := buildAudioPersistentEntry(t, providers, "0.177.1"); hasAudioModality(entry) {
			t.Fatalf("providers %v: input_modalities = %#v, want no audio", providers, entry["input_modalities"])
		}
	}
}

// The Codex template for gpt-6.2-sol lists audio while OpenAI's live entry and the
// routing catalog do not: the routing catalog wins.
func TestCodexClientModelsResponse_AudioNeedsRoutingCatalog(t *testing.T) {
	if entry := buildAudioPersistentEntryWithRoute(t, []string{"codex"}, "0.177.1", []string{"text", "image"}); hasAudioModality(entry) {
		t.Fatalf("input_modalities = %#v, want no audio when the routing catalog omits it", entry["input_modalities"])
	}
}

func TestCodexClientModelsResponse_AudioAndPersistentFollowClientVersion(t *testing.T) {
	if entry := buildAudioPersistentEntry(t, []string{"codex"}, "0.149.9"); hasAudioModality(entry) {
		t.Fatalf("0.149.9: input_modalities = %#v, want no audio", entry["input_modalities"])
	}
	if entry := buildAudioPersistentEntry(t, []string{"codex"}, "0.150.0"); !hasAudioModality(entry) {
		t.Fatalf("0.150.0: input_modalities = %#v, want audio", entry["input_modalities"])
	}
	for _, effort := range reasoningEfforts(buildAudioPersistentEntry(t, []string{"codex"}, "0.137.0")) {
		if effort == "persistent" || effort == "ultra" || effort == "max" {
			t.Fatalf("0.137.0: efforts include %q, want legacy levels only", effort)
		}
	}
}

func TestSupportsAudioInputModality(t *testing.T) {
	for version, want := range map[string]bool{
		"": true, "invalid": true, "0.144.0": false, "0.149.9": false, "0.150.0": true, "0.177.1": true, "v0.150.0-beta.1": true,
	} {
		if got := supportsAudioInputModality(version); got != want {
			t.Errorf("supportsAudioInputModality(%q) = %v, want %v", version, got, want)
		}
	}
}
