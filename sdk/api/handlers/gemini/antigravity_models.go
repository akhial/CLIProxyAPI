package gemini

import (
	"fmt"
	"net/http"
	"sort"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/antigravitycatalog"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
)

// AntigravityCatalogModels returns the Antigravity-scoped Gemini model catalog
// formatted for agy's AGY_LLM_GATEWAY_URL discovery endpoint
// (GET /antigravity/v1beta/models).
//
// Only concrete suffixed non-tiered Gemini thinking variants registered under
// provider "antigravity" are returned. Excluding bare family IDs lets agy group
// variants cleanly (for example gemini-helium-{low,medium,high,xhigh} into a
// single Gemini Helium picker entry with its thought_level options). When at
// least one multi-variant family is present (probed live catalog), stale
// single-variant static fallback families from unprobed lazy accounts are
// omitted.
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

// FilterAntigravityCatalogModels filters provider-scoped ModelInfo entries down
// to deterministically ordered concrete suffixed non-tiered Gemini thinking
// variants formatted as Gemini API model objects.
func FilterAntigravityCatalogModels(models []*registry.ModelInfo) []map[string]any {
	type variantEntry struct {
		info    *registry.ModelInfo
		variant string
		id      string
	}

	byFamily := make(map[string][]variantEntry)
	seenID := make(map[string]struct{}, len(models))
	for _, info := range models {
		if info == nil {
			continue
		}
		id := strings.TrimPrefix(strings.TrimSpace(info.ID), "models/")
		if id == "" {
			id = strings.TrimPrefix(strings.TrimSpace(info.Name), "models/")
		}
		if id == "" {
			continue
		}
		lowerID := strings.ToLower(id)
		if _, dup := seenID[lowerID]; dup {
			continue
		}
		family, variant, ok := antigravitycatalog.BareGeminiFamilyID(id)
		if !ok || variant == "" || variant == "tiered" {
			continue
		}
		seenID[lowerID] = struct{}{}
		byFamily[family] = append(byFamily[family], variantEntry{
			info:    info,
			variant: variant,
			id:      id,
		})
	}

	hasMultiVariantFamily := false
	for _, entries := range byFamily {
		if len(entries) >= 2 {
			hasMultiVariantFamily = true
			break
		}
	}

	families := make([]string, 0, len(byFamily))
	for family, entries := range byFamily {
		if hasMultiVariantFamily && len(entries) < 2 {
			continue
		}
		families = append(families, family)
	}
	sort.Strings(families)

	levelOrder := antigravitycatalog.CanonicalThinkingLevelOrder()
	levelRank := make(map[string]int, len(levelOrder))
	for i, level := range levelOrder {
		levelRank[level] = i
	}
	rankOf := func(variant string) int {
		if rank, ok := levelRank[variant]; ok {
			return rank
		}
		return len(levelOrder)
	}

	out := make([]map[string]any, 0, len(models))
	for _, family := range families {
		entries := byFamily[family]
		sort.Slice(entries, func(i, j int) bool {
			ri, rj := rankOf(entries[i].variant), rankOf(entries[j].variant)
			if ri != rj {
				return ri < rj
			}
			return entries[i].id < entries[j].id
		})
		for _, entry := range entries {
			out = append(out, formatAntigravityGeminiModel(entry.info, entry.id))
		}
	}
	return out
}

func formatAntigravityGeminiModel(info *registry.ModelInfo, id string) map[string]any {
	name := strings.TrimSpace(info.Name)
	if name == "" {
		name = id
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
