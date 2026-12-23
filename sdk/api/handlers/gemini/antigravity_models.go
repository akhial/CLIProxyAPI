package gemini

import (
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/antigravitycatalog"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	"golang.org/x/text/cases"
	"golang.org/x/text/language"
)

// AntigravityCatalogModels returns the Antigravity-scoped Gemini model catalog
// formatted for agy's AGY_LLM_GATEWAY_URL discovery endpoint
// (GET /antigravity/v1beta/models).
//
// agy groups suffixed Gemini variants into one family with thought_level
// options. A lone variant instead changes the selectable model ID. Restore
// the variants during lazy startup without probing accounts or adding routes.
func (h *GeminiAPIHandler) AntigravityCatalogModels() []map[string]any {
	modelRegistry := registry.GetGlobalRegistry()
	return FilterAntigravityCatalogModels(modelRegistry.GetAvailableModelsByProvider("antigravity"))
}

// AntigravityModels handles GET /antigravity/v1beta/models.
func (h *GeminiAPIHandler) AntigravityModels(c *gin.Context) {
	h.WriteModelListResponse(c, h.HandlerType(), gin.H{
		"models": h.AntigravityCatalogModels(),
	})
}

// AntigravityGetHandler handles GET /antigravity/v1beta/models/*action against
// the Antigravity-scoped Gemini catalog.
func (h *GeminiAPIHandler) AntigravityGetHandler(c *gin.Context) {
	var request struct {
		Action string `uri:"action" binding:"required"`
	}
	if err := c.ShouldBindUri(&request); err != nil {
		c.JSON(http.StatusBadRequest, handlers.ErrorResponse{
			Error: handlers.ErrorDetail{
				Message: fmt.Sprintf("Invalid request: %v", err),
				Type:    "invalid_request_error",
			},
		})
		return
	}
	action := strings.TrimPrefix(strings.TrimSpace(request.Action), "/")
	normalizedAction := strings.TrimPrefix(action, "models/")

	for _, model := range h.AntigravityCatalogModels() {
		name, _ := model["name"].(string)
		normalizedName := strings.TrimPrefix(name, "models/")
		if name == action || name == "models/"+action || (normalizedAction != "" && normalizedName == normalizedAction) {
			c.JSON(http.StatusOK, model)
			return
		}
	}

	c.JSON(http.StatusNotFound, handlers.ErrorResponse{
		Error: handlers.ErrorDetail{
			Message: "Not Found",
			Type:    "not_found",
		},
	})
}

// FilterAntigravityCatalogModels returns non-tiered Gemini thinking variants
// in family and effort order. Only the gateway sees reconstructed variants.
func FilterAntigravityCatalogModels(models []*registry.ModelInfo) []map[string]any {
	byFamily := make(map[string]map[string]*registry.ModelInfo)
	restored := make(map[string]*registry.ModelInfo)
	static := make(map[string]*registry.ModelInfo)
	add := func(family, level string, info *registry.ModelInfo) {
		if byFamily[family] == nil {
			byFamily[family] = make(map[string]*registry.ModelInfo)
		}
		if byFamily[family][level] == nil {
			byFamily[family][level] = info
		}
	}

	for _, info := range models {
		if info == nil {
			continue
		}
		id := strings.TrimPrefix(strings.TrimSpace(info.ID), "models/")
		if id == "" {
			id = strings.TrimPrefix(strings.TrimSpace(info.Name), "models/")
		}
		family, level, ok := antigravitycatalog.BareGeminiFamilyID(id)
		if len(info.AntigravityDiscoveryLevels) > 0 && antigravitycatalog.IsBareGeminiFamilyID(id) {
			// An alias counts only when it stands in for its own family.
			source, _, _ := antigravitycatalog.BareGeminiFamilyID(info.OAuthAliasSource)
			if !info.AntigravityDiscoveryStatic && (info.OAuthAlias == "" || strings.EqualFold(source, id)) {
				restored[strings.ToLower(id)] = info
			}
		} else if len(info.AntigravityDiscoveryLevels) > 0 && info.OAuthAlias == "" {
			if ok && level != "tiered" {
				static[family] = info
			}
		} else if ok && level != "tiered" {
			add(family, level, info)
		}
	}

	// Fill missing descriptors from the saved catalog. Static defaults are
	// only for a cold start with no account catalog at all.
	if len(restored) == 0 && len(byFamily) == 0 {
		restored = static
	}
	for family, info := range restored {
		for _, level := range info.AntigravityDiscoveryLevels {
			if byFamily[family][level] == nil {
				add(family, level, antigravityDiscoveryVariant(info, family, level))
			}
		}
	}

	hasMultiVariantFamily := false
	for _, variants := range byFamily {
		if len(variants) >= 2 {
			hasMultiVariantFamily = true
			break
		}
	}

	levels := antigravitycatalog.CanonicalThinkingLevelOrder()
	out := make([]map[string]any, 0, len(models))
	for _, family := range slices.Sorted(maps.Keys(byFamily)) {
		variants := byFamily[family]
		if hasMultiVariantFamily && len(variants) < 2 {
			continue
		}
		for _, level := range levels {
			if info := variants[level]; info != nil {
				out = append(out, formatAntigravityGeminiModel(info))
			}
		}
	}
	return out
}

// agy needs a display label to group variants. Restored descriptors may
// contain only the raw family ID, and static descriptions name one level.
func antigravityDiscoveryVariant(info *registry.ModelInfo, family, level string) *registry.ModelInfo {
	title := cases.Title(language.English)
	label := strings.TrimSpace(info.DisplayName)
	if label == "" || strings.EqualFold(label, family) {
		label = title.String(strings.ReplaceAll(family, "-", " "))
	}
	displayLevel := title.String(level)
	if level == "xhigh" {
		displayLevel = "XHigh"
	}
	clone := *info
	clone.ID = family + "-" + level
	clone.Name = clone.ID
	clone.DisplayName = label + " (" + displayLevel + ")"
	clone.Description = clone.DisplayName
	return &clone
}

func formatAntigravityGeminiModel(info *registry.ModelInfo) map[string]any {
	name := strings.TrimSpace(info.Name)
	if name == "" {
		name = strings.TrimSpace(info.ID)
	}
	if !strings.HasPrefix(name, "models/") {
		name = "models/" + name
	}
	displayName := strings.TrimSpace(info.DisplayName)
	if displayName == "" {
		displayName = strings.TrimPrefix(name, "models/")
	}
	description := strings.TrimSpace(info.Description)
	if description == "" {
		description = displayName
	}
	methods := info.SupportedGenerationMethods
	if len(methods) == 0 {
		methods = []string{"generateContent"}
	} else {
		methods = append([]string(nil), methods...)
	}

	model := map[string]any{
		"name":                       name,
		"displayName":                displayName,
		"description":                description,
		"supportedGenerationMethods": methods,
	}
	if info.Version != "" {
		model["version"] = info.Version
	}
	inputLimit := info.InputTokenLimit
	if inputLimit <= 0 {
		inputLimit = info.ContextLength
	}
	if inputLimit > 0 {
		model["inputTokenLimit"] = inputLimit
	}
	outputLimit := info.OutputTokenLimit
	if outputLimit <= 0 {
		outputLimit = info.MaxCompletionTokens
	}
	if outputLimit > 0 {
		model["outputTokenLimit"] = outputLimit
	}
	if len(info.SupportedInputModalities) > 0 {
		model["supportedInputModalities"] = append([]string(nil), info.SupportedInputModalities...)
	}
	if len(info.SupportedOutputModalities) > 0 {
		model["supportedOutputModalities"] = append([]string(nil), info.SupportedOutputModalities...)
	}
	return model
}
