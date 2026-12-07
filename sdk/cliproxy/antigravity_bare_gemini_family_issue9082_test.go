package cliproxy

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	sdkAuth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

func TestAntigravityBareGeminiFamilyRegistrationIssue9082(t *testing.T) {
	resetAntigravityCapabilityCache()
	t.Cleanup(resetAntigravityCapabilityCache)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{
			"models": {
				"gemini-4-neon-low": {"model": "MODEL_PLACEHOLDER_M534", "displayName": "Gemini 4 Neon (Low)", "maxTokens": 1048576, "maxOutputTokens": 65536},
				"gemini-4-neon-medium": {"model": "MODEL_PLACEHOLDER_M533", "displayName": "Gemini 4 Neon (Medium)", "maxTokens": 1048576, "maxOutputTokens": 65536},
				"gemini-4-neon-high": {"model": "MODEL_PLACEHOLDER_M532", "displayName": "Gemini 4 Neon (High)", "maxTokens": 1048576, "maxOutputTokens": 65536},
				"gemini-4-neon-xhigh": {"model": "MODEL_PLACEHOLDER_M535", "displayName": "Gemini 4 Neon (XHigh)", "maxTokens": 1048576, "maxOutputTokens": 65536},
				"gemini-4-carbon-low": {"model": "MODEL_PLACEHOLDER_M661", "displayName": "Gemini 4 Carbon (Low)", "maxTokens": 1048576, "maxOutputTokens": 65536},
				"gemini-4-carbon-high": {"model": "MODEL_PLACEHOLDER_M660", "displayName": "Gemini 4 Carbon (High)", "maxTokens": 1048576, "maxOutputTokens": 65536},
				"gemini-4-hydrogen-high": {"model": "MODEL_PLACEHOLDER_M650", "displayName": "Gemini 4 Hydrogen (High)", "maxTokens": 1048576, "maxOutputTokens": 65536},
				"gemini-4-hydrogen-tiered-high": {"model": "MODEL_PLACEHOLDER_M651", "displayName": "Gemini 4 Hydrogen Tiered (High)", "maxTokens": 1048576, "maxOutputTokens": 65536},
				"gemini-4-hydrogen-sonar": {"model": "MODEL_PLACEHOLDER_M652", "displayName": "Gemini 4 Hydrogen Sonar", "maxTokens": 1048576, "maxOutputTokens": 65536},
				"gemini-3.8-flash-tiered": {"model": "MODEL_PLACEHOLDER_M323", "displayName": "Gemini 3.8 Flash (Tiered)", "maxTokens": 1048576, "maxOutputTokens": 65536},
				"gemini-3.1-flash-lite": {"model": "MODEL_PLACEHOLDER_M201", "displayName": "Gemini 3.1 Flash Lite", "maxTokens": 1048576, "maxOutputTokens": 65536},
				"claude-opus-5-5-high": {"model": "MODEL_PLACEHOLDER_M801", "displayName": "Claude Opus 5.5 (High)", "maxTokens": 200000, "maxOutputTokens": 32000},
				"gpt-oss-120b-medium": {"model": "MODEL_PLACEHOLDER_M901", "displayName": "GPT OSS 120B (Medium)", "maxTokens": 131072, "maxOutputTokens": 32768},
				"gemini-5-future-low": {"model": "MODEL_PLACEHOLDER_M950", "displayName": "Gemini 5 Future (Low)", "maxTokens": 1048576, "maxOutputTokens": 65536},
				"gemini-5-future-high": {"model": "MODEL_PLACEHOLDER_M951", "displayName": "Gemini 5 Future (High)", "maxTokens": 1048576, "maxOutputTokens": 65536}
			},
			"groupedModels": {
				"gemini-4-neon": {"supportedThinkingLevels": [{"thinkingSuffix": "low"}, {"thinkingSuffix": "medium"}, {"thinkingSuffix": "high"}, {"thinkingSuffix": "xhigh"}]},
				"gemini-4-carbon": {"supportedThinkingLevels": [{"thinkingSuffix": "low"}, {"thinkingSuffix": "high"}]},
				"gemini-5-future": {"supportedThinkingLevels": [{"thinkingSuffix": "low"}, {"thinkingSuffix": "high"}]}
			}
		}`)
	}))
	t.Cleanup(srv.Close)

	cfg := &config.Config{AuthDir: t.TempDir()}
	manager := coreauth.NewManager(nil, nil, nil)
	svc := &Service{cfg: cfg, coreManager: manager}
	auth, errReg := manager.Register(t.Context(), antigravityTestAuth("issue-9082-bare-families", srv.URL))
	if errReg != nil {
		t.Fatalf("manager.Register: %v", errReg)
	}
	t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(auth.ID) })

	svc.registerModelsForAuth(t.Context(), auth)
	svc.WaitAntigravityProbes()

	models := GlobalModelRegistry().GetModelsForClient(auth.ID)
	byID := make(map[string]*ModelInfo, len(models))
	for _, m := range models {
		byID[m.ID] = m
	}

	for _, wantBare := range []string{"gemini-4-neon", "gemini-4-carbon", "gemini-4-hydrogen", "gemini-3.8-flash", "gemini-5-future"} {
		m := byID[wantBare]
		if m == nil {
			t.Fatalf("missing synthesized bare Gemini family model %q in registered models", wantBare)
		}
		if m.Type != "antigravity" || m.OwnedBy != "antigravity" {
			t.Fatalf("model %q metadata = type:%q owned_by:%q, want antigravity", wantBare, m.Type, m.OwnedBy)
		}
	}

	neon := byID["gemini-4-neon"]
	if neon.DisplayName != "Gemini 4 Neon" {
		t.Fatalf("gemini-4-neon DisplayName = %q, want %q", neon.DisplayName, "Gemini 4 Neon")
	}
	if neon.Thinking == nil || !slices.Equal(neon.Thinking.Levels, []string{"low", "medium", "high", "xhigh"}) {
		t.Fatalf("gemini-4-neon Thinking = %+v, want levels [low medium high xhigh]", neon.Thinking)
	}
	if !neon.SupportsWebSearch {
		t.Fatalf("gemini-4-neon SupportsWebSearch = false, want true")
	}

	future := byID["gemini-5-future"]
	if future.DisplayName != "Gemini 5 Future" {
		t.Fatalf("gemini-5-future DisplayName = %q, want %q", future.DisplayName, "Gemini 5 Future")
	}
	if future.Thinking == nil || !slices.Equal(future.Thinking.Levels, []string{"low", "high"}) {
		t.Fatalf("gemini-5-future Thinking = %+v, want levels [low high]", future.Thinking)
	}

	for _, forbidden := range []string{"claude-opus-5-5", "gpt-oss-120b", "gemini-4-hydrogen-tiered", "gemini-3.1-flash"} {
		if byID[forbidden] != nil {
			t.Fatalf("unexpectedly published bare model %q", forbidden)
		}
	}
}

func TestAntigravityBareGeminiFamilyExclusionsAliasesAndPrefixesIssue9082(t *testing.T) {
	auth := &coreauth.Auth{ID: "ag-issue-9082-rules", Provider: "antigravity", Prefix: "agy"}
	hints := antigravityModelCapabilityHints{
		ModelIDs: map[string]struct{}{
			"gemini-4-neon-low":       {},
			"gemini-4-neon-high":      {},
			"gemini-4-carbon-high":    {},
			"gemini-4-hydrogen-high":  {},
			"gemini-3.8-flash-tiered": {},
		},
		unavailableModelIDs: map[string]struct{}{
			"gemini-4-hydrogen": {},
		},
		catalogModels: map[string]sdkAuth.AntigravityCatalogModel{
			"gemini-4-neon-low":       {DisplayName: "Gemini 4 Neon (Low)", InputTokenLimit: 1048576, OutputTokenLimit: 65536},
			"gemini-4-neon-high":      {DisplayName: "Gemini 4 Neon (High)", InputTokenLimit: 1048576, OutputTokenLimit: 65536},
			"gemini-4-carbon-high":    {DisplayName: "Gemini 4 Carbon (High)", InputTokenLimit: 1048576, OutputTokenLimit: 65536},
			"gemini-4-hydrogen-high":  {DisplayName: "Gemini 4 Hydrogen (High)", InputTokenLimit: 1048576, OutputTokenLimit: 65536},
			"gemini-3.8-flash-tiered": {DisplayName: "Gemini 3.8 Flash (Tiered)", InputTokenLimit: 1048576, OutputTokenLimit: 65536},
		},
	}

	cfg := &config.Config{
		OAuthExcludedModels: map[string][]string{
			"antigravity": {"gemini-4-neon-high", "gemini-4-carbon"},
		},
		OAuthModelAlias: map[string][]config.OAuthModelAlias{
			"antigravity": {{Name: "gemini-3.8-flash-tiered", Alias: "gemini-3.8-flash", Fork: true, DisplayName: "Custom 3.8 Flash"}},
		},
	}
	svc := &Service{}
	models, _ := svc.antigravityModelsAndCandidatesForHintsWithConfig(auth, hints, cfg)

	counts := make(map[string]int, len(models))
	byID := make(map[string]*ModelInfo, len(models))
	for _, m := range models {
		counts[m.ID]++
		byID[m.ID] = m
	}

	// Excluding neon-high still publishes bare gemini-4-neon (and prefixed agy/gemini-4-neon) via neon-low.
	if byID["gemini-4-neon"] == nil || byID["agy/gemini-4-neon"] == nil {
		t.Fatalf("expected gemini-4-neon and agy/gemini-4-neon to remain published via neon-low; got keys=%v", counts)
	}
	if byID["gemini-4-neon"].Thinking == nil || !slices.Equal(byID["gemini-4-neon"].Thinking.Levels, []string{"low"}) {
		t.Fatalf("gemini-4-neon Thinking = %+v, want only non-excluded [low]", byID["gemini-4-neon"].Thinking)
	}
	// Explicitly excluded bare gemini-4-carbon must not be published.
	if byID["gemini-4-carbon"] != nil || byID["agy/gemini-4-carbon"] != nil {
		t.Fatalf("explicitly excluded bare gemini-4-carbon should not be published")
	}
	// Upstream-unavailable bare gemini-4-hydrogen must not be published.
	if byID["gemini-4-hydrogen"] != nil || byID["agy/gemini-4-hydrogen"] != nil {
		t.Fatalf("upstream-unavailable bare gemini-4-hydrogen should not be published")
	}
	// Explicit user alias for gemini-3.8-flash wins without creating duplicate entries.
	if counts["gemini-3.8-flash"] != 1 || byID["gemini-3.8-flash"].DisplayName != "Custom 3.8 Flash" {
		t.Fatalf("explicit alias collision handling failed: count=%d model=%+v", counts["gemini-3.8-flash"], byID["gemini-3.8-flash"])
	}
}

func TestAntigravityBareGeminiFamilyReviewRegressionsIssue9082(t *testing.T) {
	t.Run("explicit_alias_to_excluded_target_does_not_synthesize_bare_family", func(t *testing.T) {
		auth := &coreauth.Auth{ID: "ag-alias-excl-9082", Provider: "antigravity"}
		hints := antigravityModelCapabilityHints{
			ModelIDs: map[string]struct{}{
				"gemini-4-neon-low":  {},
				"gemini-4-neon-high": {},
			},
			catalogModels: map[string]sdkAuth.AntigravityCatalogModel{
				"gemini-4-neon-low":  {DisplayName: "Gemini 4 Neon (Low)", InputTokenLimit: 1048576, OutputTokenLimit: 65536},
				"gemini-4-neon-high": {DisplayName: "Gemini 4 Neon (High)", InputTokenLimit: 1048576, OutputTokenLimit: 65536},
			},
		}
		cfg := &config.Config{
			OAuthExcludedModels: map[string][]string{
				"antigravity": {"gemini-4-neon-high"},
			},
			OAuthModelAlias: map[string][]config.OAuthModelAlias{
				"antigravity": {{Name: "gemini-4-neon-high", Alias: "gemini-4-neon"}},
			},
		}
		svc := &Service{cfg: cfg}
		models, _ := svc.antigravityModelsAndCandidatesForHintsWithConfig(auth, hints, cfg)
		for _, m := range models {
			if m != nil && m.ID == "gemini-4-neon" {
				t.Fatalf("bare family gemini-4-neon must not be synthesized when reserved by explicit alias to excluded target; got %+v", m)
			}
		}

		// Per-auth alias attribute must also block synthesis when its target is excluded.
		authAttr := &coreauth.Auth{
			ID:       "ag-alias-attr-excl-9082",
			Provider: "antigravity",
			Attributes: map[string]string{
				"model_aliases": `[{"name":"gemini-4-neon-high","alias":"gemini-4-neon"}]`,
			},
		}
		cfgAttr := &config.Config{
			OAuthExcludedModels: map[string][]string{
				"antigravity": {"gemini-4-neon-high"},
			},
		}
		modelsAttr, _ := svc.antigravityModelsAndCandidatesForHintsWithConfig(authAttr, hints, cfgAttr)
		for _, m := range modelsAttr {
			if m != nil && m.ID == "gemini-4-neon" {
				t.Fatalf("per-auth explicit alias to excluded target must not synthesize gemini-4-neon; got %+v", m)
			}
		}
	})

	t.Run("persisted_cold_start_synthesizes_dynamic_families_and_respects_unavailable", func(t *testing.T) {
		auth := &coreauth.Auth{ID: "ag-persisted-cold-9082", Provider: "antigravity"}
		persistedVal := buildPersistedAntigravityCapabilityHintsValue("proj-cold", "https://catalog.example.invalid", antigravityModelCapabilityHints{
			ModelIDs: map[string]struct{}{
				"gemini-4-neon-low":      {},
				"gemini-4-neon-high":     {},
				"gemini-5-future-high":   {},
				"gemini-4-hydrogen-high": {},
			},
			unavailableModelIDs: map[string]struct{}{
				"gemini-4-hydrogen": {},
			},
			WebSearchModelIDs: map[string]struct{}{
				"gemini-4-neon-high": {},
			},
		})
		parsed, ok := parsePersistedAntigravityCapabilityHints(map[string]any{
			sdkAuth.AntigravityPersistedHintsMetaKey: persistedVal,
		}, "proj-cold", "https://catalog.example.invalid")
		if !ok {
			t.Fatal("parsePersistedAntigravityCapabilityHints() = false, want true")
		}
		if _, blocked := parsed.unavailableModelIDs["gemini-4-hydrogen"]; !blocked {
			t.Fatalf("parsed unavailableModelIDs = %v, want gemini-4-hydrogen", parsed.unavailableModelIDs)
		}

		svc := &Service{cfg: &config.Config{}}
		models, _ := svc.antigravityModelsAndCandidatesForHintsWithConfig(auth, parsed, &config.Config{})
		byID := make(map[string]*ModelInfo, len(models))
		for _, m := range models {
			if m != nil {
				byID[m.ID] = m
			}
		}
		neon, okNeon := byID["gemini-4-neon"]
		if !okNeon {
			t.Fatalf("expected persisted cold-start to register bare gemini-4-neon; got %v", byID)
		}
		if !neon.SupportsWebSearch {
			t.Fatalf("gemini-4-neon SupportsWebSearch = false, want true")
		}
		if neon.DisplayName != "gemini-4-neon" {
			t.Fatalf("gemini-4-neon DisplayName = %q, want gemini-4-neon", neon.DisplayName)
		}
		if _, okFuture := byID["gemini-5-future"]; !okFuture {
			t.Fatalf("expected persisted cold-start to register bare gemini-5-future; got %v", byID)
		}
		if _, okBlocked := byID["gemini-4-hydrogen"]; okBlocked {
			t.Fatalf("unavailable bare family gemini-4-hydrogen must not be synthesized on persisted cold-start")
		}
	})

	t.Run("missing_display_name_uses_bare_family_id", func(t *testing.T) {
		auth := &coreauth.Auth{ID: "ag-display-9082", Provider: "antigravity"}
		hints := antigravityModelCapabilityHints{
			ModelIDs: map[string]struct{}{"gemini-5-future-high": {}},
			catalogModels: map[string]sdkAuth.AntigravityCatalogModel{
				"gemini-5-future-high": {InputTokenLimit: 1048576, OutputTokenLimit: 65536},
			},
		}
		svc := &Service{cfg: &config.Config{}}
		models, _ := svc.antigravityModelsAndCandidatesForHintsWithConfig(auth, hints, &config.Config{})
		for _, m := range models {
			if m != nil && m.ID == "gemini-5-future" {
				if m.DisplayName != "gemini-5-future" {
					t.Fatalf("DisplayName = %q, want gemini-5-future", m.DisplayName)
				}
				return
			}
		}
		t.Fatal("missing synthesized gemini-5-future model")
	})

	t.Run("thinking_groups_zero_limit_and_undeclared_members_filtered_at_registration", func(t *testing.T) {
		auth := &coreauth.Auth{ID: "ag-group-filter-9082", Provider: "antigravity"}
		hints := antigravityModelCapabilityHints{
			ModelIDs: map[string]struct{}{
				"gemini-4-neon-high":    {},
				"gemini-4-carbon-high":  {},
				"gemini-4-carbon-xhigh": {},
				"gemini-4-carbon-low":   {},
			},
			catalogModels: map[string]sdkAuth.AntigravityCatalogModel{
				"gemini-4-neon-high":    {DisplayName: "Gemini 4 Neon (High)", InputTokenLimit: 1048576, OutputTokenLimit: 0},
				"gemini-4-carbon-high":  {DisplayName: "Gemini 4 Carbon (High)", InputTokenLimit: 1048576, OutputTokenLimit: 0},
				"gemini-4-carbon-xhigh": {DisplayName: "Gemini 4 Carbon (XHigh)", InputTokenLimit: 1048576, OutputTokenLimit: 65536},
				"gemini-4-carbon-low":   {DisplayName: "Gemini 4 Carbon (Low)", InputTokenLimit: 1048576, OutputTokenLimit: 65536},
			},
			thinkingGroups: map[string]map[string]int{
				"gemini-4-neon":   {"high": 0},
				"gemini-4-carbon": {"high": 0, "low": 65536},
			},
		}
		svc := &Service{cfg: &config.Config{}}
		models, _ := svc.antigravityModelsAndCandidatesForHintsWithConfig(auth, hints, &config.Config{})
		byID := make(map[string]*ModelInfo, len(models))
		for _, m := range models {
			if m != nil {
				byID[m.ID] = m
			}
		}
		if _, okNeon := byID["gemini-4-neon"]; okNeon {
			t.Fatalf("bare gemini-4-neon must not be registered when all group members have zero limit")
		}
		carbon, okCarbon := byID["gemini-4-carbon"]
		if !okCarbon {
			t.Fatalf("expected bare gemini-4-carbon to be registered from eligible low member; got %v", byID)
		}
		if carbon.Thinking == nil || len(carbon.Thinking.Levels) != 1 || carbon.Thinking.Levels[0] != "low" {
			t.Fatalf("gemini-4-carbon Thinking.Levels = %+v, want [low]", carbon.Thinking)
		}
	})

	t.Run("deprecated_reroute_alias_does_not_synthesize_bare_family", func(t *testing.T) {
		auth := &coreauth.Auth{ID: "ag-deprecated-9082", Provider: "antigravity"}
		hints := antigravityModelCapabilityHints{
			ModelIDs: map[string]struct{}{
				"gemini-4-neon-high": {},
			},
			catalogModels: map[string]sdkAuth.AntigravityCatalogModel{
				"gemini-4-neon-high": {DisplayName: "Gemini 4 Neon (High)", InputTokenLimit: 1048576, OutputTokenLimit: 65536},
			},
			deprecatedModelReroutes: map[string]string{
				"gemini-3-legacy-high": "gemini-4-neon-high",
			},
		}
		svc := &Service{cfg: &config.Config{}}
		models, _ := svc.antigravityModelsAndCandidatesForHintsWithConfig(auth, hints, &config.Config{})
		byID := make(map[string]*ModelInfo, len(models))
		for _, m := range models {
			if m != nil {
				byID[m.ID] = m
			}
		}
		if _, okNeon := byID["gemini-4-neon"]; !okNeon {
			t.Fatalf("expected bare gemini-4-neon from real catalog variant")
		}
		if _, okLegacyBare := byID["gemini-3-legacy"]; okLegacyBare {
			t.Fatalf("deprecated reroute alias gemini-3-legacy-high must not synthesize bare gemini-3-legacy")
		}
	})

	t.Run("static_fallback_without_catalog_model_ids_does_not_synthesize_bare_families", func(t *testing.T) {
		auth := &coreauth.Auth{ID: "ag-no-catalog-9082", Provider: "antigravity"}
		svc := &Service{cfg: &config.Config{}}
		models, _ := svc.antigravityModelsAndCandidatesForHintsWithConfig(auth, antigravityModelCapabilityHints{}, &config.Config{})
		for _, m := range models {
			if m != nil && m.ID == "gemini-3.8-flash" {
				t.Fatalf("bare family gemini-3.8-flash must not be synthesized without authoritative hints.ModelIDs")
			}
		}
	})

	t.Run("aicode_mixed_enum_catalog_preserves_enumless_member_in_thinking_group", func(t *testing.T) {
		merged := sdkAuth.MergeAICodeConfigIntoCapabilityHints(
			sdkAuth.AntigravityModelCapabilityHints{},
			&sdkAuth.AICodeConfigResponse{
				AvailableModels: []sdkAuth.AICodeConfigModel{
					{
						ModelID:             "gemini-5-mixed-low",
						BaseModelID:         "gemini-5-mixed",
						ClientModelEnumName: "MODEL_M910",
						DisplayName:         "Gemini 5 Mixed (Low)",
						InputTokenLimit:     1048576,
						OutputTokenLimit:    65536,
					},
					{
						ModelID:          "gemini-5-mixed-high",
						BaseModelID:      "gemini-5-mixed",
						DisplayName:      "Gemini 5 Mixed (High)",
						InputTokenLimit:  1048576,
						OutputTokenLimit: 65536,
					},
				},
			},
			nil,
			false,
		)
		if merged.ThinkingGroups["gemini-5-mixed"]["high"] != 65536 || merged.ThinkingGroups["gemini-5-mixed"]["low"] != 65536 {
			t.Fatalf("AICode ThinkingGroups = %+v, want both high=65536 and low=65536", merged.ThinkingGroups)
		}
		hints := convertSDKCapabilityHints(merged)
		coreCaps := buildCoreModelCatalogCapabilities(hints)
		auth := &coreauth.Auth{
			ID:         "ag-aicode-mixed-9082",
			Provider:   "antigravity",
			Attributes: make(map[string]string),
			Metadata:   map[string]any{"refresh_token": "refresh-aicode-mixed-9082"},
		}
		manager := coreauth.NewManager(nil, nil, nil)
		regAuth, errReg := manager.Register(t.Context(), auth)
		if errReg != nil {
			t.Fatalf("manager.Register: %v", errReg)
		}
		if !manager.StoreAntigravityModelCatalogWithCapabilities(
			t.Context(),
			regAuth,
			hints.modelEnums,
			hints.thinkingGroups,
			hints.thinkingWebSearch,
			nil, nil, nil,
			coreCaps,
		) {
			t.Fatal("StoreAntigravityModelCatalogWithCapabilities() = false")
		}
		selHigh := coreauth.SelectAntigravityModel(t.Context(), regAuth, "gemini-5-mixed", "high", nil)
		if selHigh.ID != "gemini-5-mixed-high" || selHigh.Enum != "" || selHigh.MaxOutputTokens != 65536 {
			t.Fatalf("SelectAntigravityModel(mixed high) = %+v, want gemini-5-mixed-high / empty enum / MaxOutputTokens=65536", selHigh)
		}
		selLow := coreauth.SelectAntigravityModel(t.Context(), regAuth, "gemini-5-mixed", "low", nil)
		if selLow.ID != "gemini-5-mixed-low" || selLow.Enum != "MODEL_M910" || selLow.MaxOutputTokens != 65536 {
			t.Fatalf("SelectAntigravityModel(mixed low) = %+v, want gemini-5-mixed-low / MODEL_M910 / MaxOutputTokens=65536", selLow)
		}
	})
}
