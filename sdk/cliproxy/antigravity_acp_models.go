package cliproxy

import (
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	sdkauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/modelcatalog/publication"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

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
