package api

import (
	"net/http"
	"slices"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers/gemini"
)

// registerAntigravityRoutes mounts the Antigravity-scoped Gemini API routes
// used by agy's AGY_LLM_GATEWAY_URL discovery endpoint.
func (s *Server) registerAntigravityRoutes(geminiHandlers *gemini.GeminiAPIHandler) {
	antigravityV1Beta := s.engine.Group("/antigravity/v1beta")
	antigravityV1Beta.Use(AuthMiddleware(s.accessManager))
	{
		antigravityV1Beta.GET("/models", s.antigravityGeminiModelsHandler(geminiHandlers))
		antigravityV1Beta.POST("/models/*action", geminiHandlers.GeminiHandler)
		antigravityV1Beta.GET("/models/*action", s.antigravityGeminiGetHandler(geminiHandlers))
	}
}

func (s *Server) antigravityGeminiModelsHandler(geminiHandler *gemini.GeminiAPIHandler) gin.HandlerFunc {
	return func(c *gin.Context) {
		if cfg := s.getConfig(); cfg != nil && cfg.Home.Enabled {
			s.handleHomeAntigravityGeminiModels(c)
			return
		}
		geminiHandler.AntigravityModels(c)
	}
}

func (s *Server) antigravityGeminiGetHandler(geminiHandler *gemini.GeminiAPIHandler) gin.HandlerFunc {
	return func(c *gin.Context) {
		if cfg := s.getConfig(); cfg != nil && cfg.Home.Enabled {
			s.handleHomeAntigravityGeminiModel(c)
			return
		}
		geminiHandler.AntigravityGetHandler(c)
	}
}

func (s *Server) handleHomeAntigravityGeminiModels(c *gin.Context) {
	entries, ok := s.loadHomeModelEntries(c)
	if !ok {
		return
	}
	s.writeModelListResponse(c, "gemini", gin.H{
		"models": formatHomeAntigravityGeminiModels(entries),
	})
}

func (s *Server) handleHomeAntigravityGeminiModel(c *gin.Context) {
	entries, ok := s.loadHomeModelEntries(c)
	if !ok {
		return
	}
	action := strings.TrimPrefix(strings.TrimSpace(c.Param("action")), "/")
	normalizedAction := strings.TrimPrefix(action, "models/")
	for _, model := range formatHomeAntigravityGeminiModels(entries) {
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

func formatHomeAntigravityGeminiModels(entries []homeModelEntry) []map[string]any {
	infos := make([]*registry.ModelInfo, 0, len(entries))
	for _, entry := range entries {
		if !slices.Contains(entry.providers, "antigravity") {
			continue
		}
		infos = append(infos, &registry.ModelInfo{
			ID:                        entry.id,
			Name:                      entry.id,
			DisplayName:               entry.displayName,
			Description:               entry.description,
			ContextLength:             entry.contextLength,
			MaxCompletionTokens:       entry.maxCompletionTokens,
			SupportedInputModalities:  append([]string(nil), entry.supportedInputModalities...),
			SupportedOutputModalities: append([]string(nil), entry.supportedOutputModalities...),
		})
	}
	return gemini.FilterAntigravityCatalogModels(infos)
}
