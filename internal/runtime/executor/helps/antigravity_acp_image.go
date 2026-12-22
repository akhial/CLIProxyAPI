package helps

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/antigravitycatalog"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

const (
	// acpImageGeneratorType is the built-in agy subagent that runs generate_image.
	// Prefix stops before the sentence ending so both 1.5.26 ("...generate_image.")
	// and 1.6.1 ("...generate_image (powered by Nano Banana).") match.
	acpImageGeneratorType         = "image-generator"
	acpImageGeneratorPromptPrefix = "<Instructions>\nYou generate and edit images for the main agent with generate_image"
	// acpImageTurnTTL bounds how long after an image-generator turn its
	// generate_image call is accepted and attributed to it.
	acpImageTurnTTL = 15 * time.Minute
)

// acpImageTurn is the latest image-generator turn of a caller. Native agy
// names its generate_image calls after the subagent trajectory and the tool
// step: the turn's last step, its model response, then the tool steps.
type acpImageTurn struct {
	trajectoryID string
	nextStep     int
	expiresAt    time.Time
}

func (c *acpSessionCorrelator) pruneExpiredImageTurnsLocked(now time.Time) {
	if len(c.imageTurnOrd) == 0 {
		c.imageTurnsNextExpiry = time.Time{}
		return
	}
	if !c.imageTurnsNextExpiry.IsZero() && now.Before(c.imageTurnsNextExpiry) {
		return
	}
	kept := c.imageTurnOrd[:0]
	var nextExpiry time.Time
	for _, caller := range c.imageTurnOrd {
		turn, ok := c.imageTurns[caller]
		if !ok || !now.Before(turn.expiresAt) {
			delete(c.imageTurns, caller)
			continue
		}
		if nextExpiry.IsZero() || turn.expiresAt.Before(nextExpiry) {
			nextExpiry = turn.expiresAt
		}
		kept = append(kept, caller)
	}
	clear(c.imageTurnOrd[len(kept):])
	c.imageTurnOrd = kept
	c.imageTurnsNextExpiry = nextExpiry
}

func (c *acpSessionCorrelator) recordImageTurn(caller, trajectoryID string, lastStep int) {
	if caller == "" || trajectoryID == "" {
		return
	}
	caller = strings.Clone(caller)
	trajectoryID = strings.Clone(trajectoryID)
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	c.pruneExpiredImageTurnsLocked(now)
	if _, exists := c.imageTurns[caller]; !exists {
		if len(c.imageTurnOrd) >= acpSessionCacheMaxEntries {
			delete(c.imageTurns, c.imageTurnOrd[0])
			copy(c.imageTurnOrd, c.imageTurnOrd[1:])
			c.imageTurnOrd[len(c.imageTurnOrd)-1] = ""
			c.imageTurnOrd = c.imageTurnOrd[:len(c.imageTurnOrd)-1]
		}
		c.imageTurnOrd = append(c.imageTurnOrd, caller)
	}
	expiresAt := now.Add(acpImageTurnTTL)
	if c.imageTurnsNextExpiry.IsZero() || expiresAt.Before(c.imageTurnsNextExpiry) {
		c.imageTurnsNextExpiry = expiresAt
	}
	c.imageTurns[caller] = acpImageTurn{trajectoryID: trajectoryID, nextStep: lastStep + 2, expiresAt: expiresAt}
}

func (c *acpSessionCorrelator) hasImageTurn(caller string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	turn, ok := c.imageTurns[caller]
	if !ok {
		return false
	}
	now := c.now()
	if !now.Before(turn.expiresAt) {
		c.pruneExpiredImageTurnsLocked(now)
		return false
	}
	return true
}

// nextImageCall returns the trajectory and step of the caller's next
// generate_image call.
func (c *acpSessionCorrelator) nextImageCall(caller string) (string, int, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	turn, ok := c.imageTurns[caller]
	if !ok {
		return "", 0, false
	}
	now := c.now()
	if !now.Before(turn.expiresAt) {
		c.pruneExpiredImageTurnsLocked(now)
		return "", 0, false
	}
	step := turn.nextStep
	turn.nextStep++
	c.imageTurns[caller] = turn
	return turn.trajectoryID, step, true
}

// recordRoot remembers a conversation's root so nested subagents name it.
func (c *acpSessionCorrelator) recordRoot(scope, conversation, root string) {
	if conversation == "" || root == "" {
		return
	}
	key := scope + "\x00" + conversation
	root = strings.Clone(root)
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, exists := c.roots[key]; !exists {
		if len(c.rootOrd) >= acpSessionCacheMaxEntries {
			delete(c.roots, c.rootOrd[0])
			c.rootOrd = c.rootOrd[1:]
		}
		c.rootOrd = append(c.rootOrd, key)
	}
	c.roots[key] = root
}

func (c *acpSessionCorrelator) rootOf(scope, conversation string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if root := c.roots[scope+"\x00"+conversation]; root != "" {
		return root
	}
	return conversation
}

// isAntigravityACPImageResult matches the request API-key agy's generate_image
// sends: user contents of text and images, and a generation config asking
// only for an image, with no system instruction or tools.
func isAntigravityACPImageResult(root ojson.Result) bool {
	if req := root.Get("request"); req.IsObject() {
		root = req
	}
	if !root.IsObject() {
		return false
	}
	valid := true
	root.ForEach(func(key, _ ojson.Result) bool {
		switch key.Str {
		case "contents", "generationConfig", "generation_config":
		default:
			valid = false
		}
		return valid
	})
	if !valid {
		return false
	}
	contents := root.Get("contents")
	if !contents.IsArray() || len(contents.Array()) == 0 {
		return false
	}
	for _, content := range contents.Array() {
		if content.Get("role").String() != "user" {
			return false
		}
		parts := content.Get("parts")
		if !parts.IsArray() || len(parts.Array()) == 0 {
			return false
		}
		for _, part := range parts.Array() {
			part.ForEach(func(key, _ ojson.Result) bool {
				switch key.Str {
				case "text", "inlineData", "inline_data":
				default:
					valid = false
				}
				return valid
			})
			if !valid {
				return false
			}
		}
	}
	gen := root.Get("generationConfig")
	if !gen.Exists() {
		gen = root.Get("generation_config")
	}
	if !gen.IsObject() {
		return false
	}
	modalities := gen.Get("responseModalities")
	if !modalities.Exists() {
		modalities = gen.Get("response_modalities")
	}
	items := modalities.Array()
	if len(items) != 1 || !strings.EqualFold(items[0].String(), "image") {
		return false
	}
	gen.ForEach(func(key, _ ojson.Result) bool {
		switch key.Str {
		case "responseModalities", "response_modalities", "imageConfig", "image_config":
		default:
			valid = false
		}
		return valid
	})
	return valid
}

// IsAntigravityACPImageRequest reports whether the request is API-key agy's
// generate_image call.
func IsAntigravityACPImageRequest(req executor.Request, opts executor.Options) bool {
	source := opts.OriginalRequest
	if len(source) == 0 {
		source = req.Payload
	}
	return len(source) > 0 && ojson.ValidBytes(source) && isAntigravityACPImageResult(util.ParseGJSONBytesNoCopy(source))
}

// isACPImageSource matches the client's request: translation adds fields
// (such as safety settings) agy never sent.
func isACPImageSource(opts executor.Options, doc *ojson.Doc) bool {
	if len(opts.OriginalRequest) > 0 && ojson.ValidBytes(opts.OriginalRequest) {
		return isAntigravityACPImageResult(util.ParseGJSONBytesNoCopy(opts.OriginalRequest))
	}
	return isAntigravityACPImageResult(doc.Get("request"))
}

// normalizeACPImageRequest aligns API-key generate_image with native agy's
// image_gen call: no labels or session, one candidate and the image config.
func normalizeACPImageRequest(doc *ojson.Doc) {
	_ = doc.Delete("request.labels")
	_ = doc.Delete("request.sessionId")
	_ = doc.Delete("request.session_id")
	gen := doc.Get("request.generationConfig")
	if !gen.Exists() {
		gen = doc.Get("request.generation_config")
	}
	imageConfig := gen.Get("imageConfig")
	if !imageConfig.Exists() {
		imageConfig = gen.Get("image_config")
	}
	_ = doc.Delete("request.generation_config")
	_ = doc.SetRaw("request.generationConfig", `{"candidateCount":1}`)
	if imageConfig.IsObject() {
		_ = doc.SetRaw("request.generationConfig.imageConfig", imageConfig.Raw)
	}
}

// applyACPImageRequestDoc names an API-key generate_image call after the
// caller's latest image-generator turn, as native agy does.
func applyACPImageRequestDoc(doc *ojson.Doc, opts executor.Options, account *auth.Auth, caller string) AntigravityACPRequestMeta {
	trajectoryID, step, ok := defaultACPSessionCorrelator.nextImageCall(caller)
	if !ok {
		trajectoryID, step = uuid.NewString(), 0
	}
	if strings.TrimSpace(doc.Get("requestId").String()) == "" {
		_ = doc.Set("requestId", fmt.Sprintf("image_gen/%d/%s/%d", defaultACPSessionCorrelator.now().UnixMilli(), trajectoryID, step))
	}
	_ = doc.Set("requestType", "image_gen")
	normalizeACPImageRequest(doc)
	return AntigravityACPRequestMeta{
		Matched:   true,
		IsImage:   true,
		UserAgent: resolveACPUserAgent(doc, opts, caller, acpAuthID(account)),
	}
}

// acpImageGeneratorParent returns the caller agent of an image-generator
// subagent turn, or "" when the request is not one.
func acpImageGeneratorParent(doc *ojson.Doc) string {
	parts := doc.Get("request.systemInstruction.parts")
	if !parts.IsArray() || len(parts.Array()) != 1 {
		return ""
	}
	text := parts.Get("0.text").String()
	if !strings.HasPrefix(text, acpImageGeneratorPromptPrefix) || !acpDeclaresTool(doc, "generate_image") {
		return ""
	}
	_, reminder, ok := strings.Cut(text, "<subagent_reminder>")
	if !ok {
		return ""
	}
	_, rest, ok := strings.Cut(reminder, "invoked by a caller agent (name: \"")
	if !ok {
		return ""
	}
	_, rest, ok = strings.Cut(rest, "\", id: \"")
	if !ok {
		return ""
	}
	id, _, ok := strings.Cut(rest, "\")")
	if !ok {
		return ""
	}
	return acpUUID(id)
}

func acpDeclaresTool(doc *ojson.Doc, name string) bool {
	for _, tool := range doc.Get("request.tools").Array() {
		for _, decl := range tool.Get("functionDeclarations").Array() {
			if decl.Get("name").String() == name {
				return true
			}
		}
	}
	return false
}

// SelectAntigravityACPCatalogModel replaces a model API-key agy asked for in
// place of an account catalog entry with the catalog model native agy uses,
// at that model's catalog thinking level (none for image generation).
//
// In gateway mode, agy 1.6.1 also sends unknown suffixed catalog variants such
// as gemini-helium-{low,medium,high,xhigh} with a numeric thinkingBudget
// fallback instead of thinkingLevel; keep the requested variant and apply its
// catalog thinking level so ConvertBudgetToLevel cannot downgrade it.
//
// The gateway catalog lists only text models, so gateway generate_image calls
// name one of those; they go to the account's image model all the same.
func SelectAntigravityACPCatalogModel(ctx context.Context, cfg *config.Config, account *auth.Auth, model AntigravityRequestModel, reqModel, baseModel string, source []byte, opts executor.Options, isImage bool) AntigravityRequestModel {
	requested := strings.TrimSpace(baseModel)
	if requested == "" {
		requested = model.ID
	}
	requestedHasSuffix := thinking.ParseSuffix(reqModel).HasSuffix
	if raw, ok := opts.Metadata[executor.RequestedModelMetadataKey].(string); ok && strings.TrimSpace(raw) != "" {
		parsed := thinking.ParseSuffix(raw)
		requested = parsed.ModelName
		requestedHasSuffix = requestedHasSuffix || parsed.HasSuffix
	}
	target := AntigravityACPCatalogModel(requested, model.TieredModelIDs)
	if isImage && target == "" {
		target = antigravityACPImageModel(requested, model.TieredModelIDs)
	}
	if target != "" && !strings.EqualFold(target, model.ID) {
		selection := auth.SelectAntigravityModel(ctx, account, target, "", cfg)
		out := AntigravityRequestModel{AntigravityModelSelection: selection}
		if isImage {
			return out
		}
		out.Level = thinking.ThinkingLevel(selection.ModelThinkingLevel)
		if out.MaxOutputTokens <= 0 {
			// Catalog models outside a thinking group carry their limit in the registry.
			if info := registry.LookupModelInfo(selection.ID, "antigravity"); info != nil {
				out.MaxOutputTokens = info.MaxCompletionTokens
			}
		}
		return out
	}

	if isImage || requestedHasSuffix {
		return model
	}
	_, variant, ok := antigravitycatalog.BareGeminiFamilyID(requested)
	if !ok || variant == "" || variant == "tiered" {
		return model
	}
	if !acpSourceUsesThinkingBudgetFallback(source) {
		return model
	}

	targetModel := strings.TrimSpace(baseModel)
	if targetModel == "" {
		targetModel = requested
	}
	selection := auth.SelectAntigravityModel(ctx, account, targetModel, variant, cfg)
	level := antigravitycatalog.NormalizeThinkingLevelString(selection.ModelThinkingLevel)
	if level == "" {
		level = variant
	}
	out := AntigravityRequestModel{
		AntigravityModelSelection: selection,
		Level:                     thinking.ThinkingLevel(level),
		ForceApplyLevel:           true,
	}
	if out.MaxOutputTokens <= 0 {
		if info := registry.LookupModelInfo(selection.ID, "antigravity"); info != nil && info.MaxCompletionTokens > 0 {
			out.MaxOutputTokens = info.MaxCompletionTokens
		}
	}
	return out
}

// acpSourceUsesThinkingBudgetFallback reports whether a Gemini/Antigravity ACP
// request carries a positive numeric thinkingBudget without an explicit
// thinkingLevel, matching agy 1.6.1's fallback for unknown gateway models.
func acpSourceUsesThinkingBudgetFallback(source []byte) bool {
	if len(source) == 0 || !ojson.ValidBytes(source) {
		return false
	}
	root := util.ParseGJSONBytesNoCopy(source)
	if req := root.Get("request"); req.IsObject() {
		root = req
	}
	hasBudget := false
	for _, genKey := range []string{"generationConfig", "generation_config"} {
		gen := root.Get(genKey)
		if !gen.IsObject() {
			continue
		}
		for _, tcKey := range []string{"thinkingConfig", "thinking_config"} {
			tc := gen.Get(tcKey)
			if !tc.IsObject() {
				continue
			}
			for _, levelKey := range []string{"thinkingLevel", "thinking_level"} {
				v := tc.Get(levelKey)
				if v.Type == ojson.Number || (v.Type == ojson.String && strings.TrimSpace(v.Str) != "") {
					return false
				}
			}
			for _, budgetKey := range []string{"thinkingBudget", "thinking_budget"} {
				v := tc.Get(budgetKey)
				if v.Type == ojson.Number && v.Int() > 0 {
					hasBudget = true
				}
			}
		}
	}
	return hasBudget
}
