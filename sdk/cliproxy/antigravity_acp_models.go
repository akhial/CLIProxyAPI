package cliproxy

import (
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	sdkauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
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
		clone := cloneModelInfoForCatalogRoute(source)
		clone.ID = id
		clone.OAuthAlias = id
		clone.OAuthAliasSource = source.ID
		if clone.MetadataModelID == "" {
			clone.MetadataModelID = source.ID
		}
		if clone.Name != "" {
			clone.Name = rewriteModelInfoName(clone.Name, source.ID, id)
		}
		models = append(models, &clone)
		byID[id] = &clone
	}
	return models
}
