package cliproxy

import (
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/antigravitycatalog"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	sdkauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/modelcatalog/publication"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

// The static catalog lists a single representative variant per family.
// Advertise its supported levels only while no account catalog is available.
func setAntigravityACPStaticLevels(models []*ModelInfo, excluded []string) {
	for _, model := range models {
		if model == nil {
			continue
		}
		family, variant, ok := antigravitycatalog.BareGeminiFamilyID(model.ID)
		if !ok || variant == "tiered" {
			continue
		}
		model.AntigravityDiscoveryLevels = []string{variant}
		if model.Thinking == nil || coreauth.AntigravityModelExcluded(family, excluded) {
			continue
		}
		for _, raw := range model.Thinking.Levels {
			level := antigravitycatalog.NormalizeThinkingLevelString(raw)
			if level != "" && level != variant && !coreauth.AntigravityModelExcluded(family+"-"+level, excluded) {
				model.AntigravityDiscoveryLevels = append(model.AntigravityDiscoveryLevels, level)
			}
		}
	}
}

// appendAntigravityACPFallbackModels registers on an Antigravity account the
// models API-key agy asks for where native agy uses the account catalog (see
// helps.AntigravityACPCatalogModel), as aliases of that catalog model, so the
// requests can route to the account. The executor sends the catalog model.
func appendAntigravityACPFallbackModels(models []*ModelInfo, tiered *sdkauth.AntigravityTieredModelConfig) []*ModelInfo {
	catalog := convertSDKTieredModelConfigToCore(tiered)
	if catalog == nil {
		return models
	}
	byID := make(map[string]*ModelInfo, len(models))
	for _, model := range models {
		if model != nil {
			byID[strings.ToLower(strings.TrimSpace(model.ID))] = model
		}
	}
	for _, id := range helps.AntigravityACPFallbackModelIDs() {
		if _, exists := byID[id]; exists {
			continue
		}
		source := byID[strings.ToLower(helps.AntigravityACPCatalogModel(id, catalog))]
		if source == nil {
			continue
		}
		routes := publication.ApplyOAuthAliases([]config.OAuthModelAlias{{Name: source.ID, Alias: id}}, []*ModelInfo{source})
		if len(routes) != 1 || routes[0] == nil || routes[0] == source {
			continue
		}
		models = append(models, routes[0])
		byID[id] = routes[0]
	}
	return models
}
