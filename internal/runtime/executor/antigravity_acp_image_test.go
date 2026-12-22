package executor

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/misc"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/session"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

const (
	acpImageParentConv    = "cccccccc-cccc-4ccc-8ccc-cccccccccccc"
	acpImageGeneratorConv = "dddddddd-dddd-4ddd-8ddd-dddddddddddd"
	acpImageTestImageData = "/9j/4AAQSkZJRg=="
)

// newFakeAntigravityImageServer answers streams with text and generateContent
// with an image, as Cloud Code does for agent and image_gen calls.
func newFakeAntigravityImageServer(t *testing.T, captured *[]capturedUpstreamRequest, mu *sync.Mutex) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		*captured = append(*captured, capturedUpstreamRequest{Path: r.URL.RequestURI(), Headers: r.Header.Clone(), Body: body})
		mu.Unlock()
		if strings.Contains(r.URL.Path, "streamGenerateContent") {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"response\":{\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"ok\"}]},\"finishReason\":\"STOP\"}]}}\n\n")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"response":{"candidates":[{"content":{"role":"model","parts":[{"thoughtSignature":"c2ln","inlineData":{"mimeType":"image/jpeg","data":"`+acpImageTestImageData+`"}}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":42,"candidatesTokenCount":1120,"totalTokenCount":1535},"modelVersion":"gemini-nano-banana-3"},"traceId":"t","metadata":{}}`)
	}))
}

// seedAntigravityImageCatalog stores the catalog native agy 1.5.26 read over
// OAuth: the flash tier and Nano Banana 3 as the image model.
func seedAntigravityImageCatalog(t *testing.T, auth *cliproxyauth.Auth) {
	t.Helper()
	models := map[string]string{
		"gemini-4-hydrogen-tiered-high": "MODEL_PLACEHOLDER_M530",
		"gemini-3.8-flash-tiered":       "MODEL_PLACEHOLDER_M531",
		"gemini-3.5-flash-lite":         "MODEL_PLACEHOLDER_M50",
		"gemini-nano-banana-3":          "MODEL_PLACEHOLDER_M600",
		"gemini-3.1-flash-image":        "MODEL_PLACEHOLDER_M21",
	}
	caps := &cliproxyauth.AntigravityModelCatalogCapabilities{
		ModelThinkingLevels: map[string]string{"gemini-4-hydrogen-tiered-high": "high", "gemini-3.5-flash-lite": "low"},
		TieredModelIDs: &cliproxyauth.AntigravityTieredModelConfig{
			FlashLite:       []string{"gemini-3.5-flash-lite"},
			Flash:           []string{"gemini-4-hydrogen-tiered-high", "gemini-3.8-flash-tiered"},
			ImageGeneration: []string{"gemini-nano-banana-3"},
		},
	}
	if !cliproxyauth.StoreAntigravityModelCatalogWithCapabilities(t.Context(), auth, models, nil, nil, nil, nil, nil, caps) {
		t.Fatal("store catalog failed")
	}
	registry.GetGlobalRegistry().RegisterClient(auth.ID, "antigravity", []*registry.ModelInfo{
		{ID: "gemini-4-hydrogen-tiered-high", MaxCompletionTokens: 262144},
		{ID: "gemini-nano-banana-3", MaxCompletionTokens: 65536},
	})
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(auth.ID) })
}

// sampleACPImageGeneratorPayload is the first turn API-key agy 1.5.26 sends
// for its built-in image-generator subagent.
func sampleACPImageGeneratorPayload() []byte {
	doc := ojson.NewDocString(`{
		"contents": [{"role": "user", "parts": [{"text": "<SYSTEM_MESSAGE>\nGenerate one image: a red cube.\n</SYSTEM_MESSAGE>"}]}],
		"generationConfig": {"maxOutputTokens": 65536, "thinkingConfig": {"includeThoughts": true, "thinkingLevel": "MEDIUM"}},
		"systemInstruction": {"role": "user", "parts": [{"text": ""}]},
		"tools": [{"functionDeclarations": [
			{"name": "generate_image", "description": "Generate an image, or edit existing images, from a text prompt.", "parametersJsonSchema": {"type": "object", "properties": {"Prompt": {"type": "string", "minLength": 1}, "ImageName": {"type": "string", "minLength": 1}}, "required": ["Prompt", "ImageName"]}},
			{"name": "send_message", "description": "Send a message to another agent.", "parametersJsonSchema": {"type": "object", "properties": {"Message": {"type": "string"}}}}
		]}]
	}`)
	prompt := "<Instructions>\nYou generate and edit images for the main agent with generate_image (powered by Nano Banana).\n- Write a detailed prompt.\n</Instructions>\n" +
		"<user_information>\nThe USER's OS version is linux.\nApp Data Directory: /fixture/app\nConversation ID: " + acpImageGeneratorConv + "\nArtifact Directory Path: /fixture/app/brain/" + acpImageGeneratorConv + "\n</user_information>\n" +
		"<subagent_reminder>\nYou are running as a subagent, invoked by a caller agent (name: \"parent\", id: \"" + acpImageParentConv + "\"). You MUST use send_message.\n</subagent_reminder>"
	_ = doc.Set("systemInstruction.parts.0.text", prompt)
	return doc.Bytes()
}

// sampleACPImagePayload is API-key agy 1.5.26's generate_image call.
const sampleACPImagePayload = `{"contents":[{"parts":[{"text":"A single solid red cube on a plain white background."}],"role":"user"}],"generationConfig":{"imageConfig":{"aspectRatio":"1:1"},"responseModalities":["image"]}}`

func acpImageOptions(worker, requestedModel string, body []byte, stream bool) cliproxyexecutor.Options {
	return cliproxyexecutor.Options{
		Stream:          stream,
		SourceFormat:    sdktranslator.FormatGemini,
		OriginalRequest: body,
		Headers:         http.Header{"User-Agent": {"google-genai-sdk/1.80.0 gl-go/go1.28"}},
		Metadata: map[string]any{
			cliproxyexecutor.CallerScopeMetadataKey:    session.CallerScope(worker),
			cliproxyexecutor.RequestedModelMetadataKey: requestedModel,
		},
	}
}

// API-key agy runs generate_image in an image-generator subagent on its flash
// fallback and asks for gemini-3.1-flash-image. Native agy (OAuth, captured on
// 1.5.26) runs the subagent on the catalog's flash tier at its thinking level,
// labels it with its parent, and sends one non-streaming image_gen call to the
// catalog image model named after the subagent's trajectory and tool step.
func TestAntigravityACPImageGenerationMatchesNative(t *testing.T) {
	var mu sync.Mutex
	var captured []capturedUpstreamRequest
	srv := newFakeAntigravityImageServer(t, &captured, &mu)
	defer srv.Close()

	exec := NewAntigravityExecutor(&config.Config{})
	auth := testAntigravityACPAuth(srv.URL)
	auth.ID = t.Name()
	seedAntigravityImageCatalog(t, auth)
	worker := "worker-acp-image"

	subagent := sampleACPImageGeneratorPayload()
	stream, errStream := exec.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{Model: "gemini-3.8-flash-high", Payload: subagent}, acpImageOptions(worker, "gemini-3.8-flash", subagent, true))
	if errStream != nil {
		t.Fatalf("subagent ExecuteStream: %v", errStream)
	}
	drainStream(t, stream)

	image := []byte(sampleACPImagePayload)
	resp, errImage := exec.Execute(context.Background(), auth, cliproxyexecutor.Request{Model: "gemini-3.1-flash-image", Payload: image}, acpImageOptions(worker, "gemini-3.1-flash-image", image, false))
	if errImage != nil {
		t.Fatalf("image Execute: %v", errImage)
	}
	if got := ojson.GetBytes(resp.Payload, "candidates.0.content.parts.0.inlineData.data").String(); got != acpImageTestImageData {
		t.Fatalf("image response = %s, want the generated image", resp.Payload)
	}

	if len(captured) != 2 {
		t.Fatalf("captured %d upstream requests, want 2", len(captured))
	}
	turn := ojson.ParseBytes(captured[0].Body)
	if got := turn.Get("model").String(); got != "gemini-4-hydrogen-tiered-high" {
		t.Fatalf("subagent model = %q, want the catalog flash tier", got)
	}
	if got := turn.Get("requestType").String(); got != "agent" {
		t.Fatalf("subagent requestType = %q, want agent", got)
	}
	if got := turn.Get("request.generationConfig").Raw; got != `{"maxOutputTokens":262144,"thinkingConfig":{"includeThoughts":true,"thinkingLevel":"HIGH"}}` {
		t.Fatalf("subagent generationConfig = %s", got)
	}
	labels := turn.Get("request.labels")
	for key, want := range map[string]string{
		"cascade_id":        acpImageGeneratorConv,
		"parent_cascade_id": acpImageParentConv,
		"root_cascade_id":   acpImageParentConv,
		"subagent_type":     "image-generator",
		"model_enum":        "MODEL_PLACEHOLDER_M530",
		"last_step_index":   "0",
	} {
		if got := labels.Get(key).String(); got != want {
			t.Errorf("subagent label %s = %q, want %q", key, got, want)
		}
	}

	if captured[1].Path != "/v1internal:generateContent" {
		t.Fatalf("image path = %q, want non-streaming generateContent", captured[1].Path)
	}
	wantUA := misc.AntigravityCLIUserAgent("linux", "amd64", misc.AntigravityDefaultHostPath)
	if got := captured[1].Headers.Get("User-Agent"); got != wantUA {
		t.Fatalf("image User-Agent = %q, want %q", got, wantUA)
	}
	trajectory := labels.Get("trajectory_id").String()
	raw := string(captured[1].Body)
	wantPrefix := `{"project":"proj-acp-test","requestId":"image_gen/`
	wantRest := `/` + trajectory + `/2","request":{"contents":[{"role":"user","parts":[{"text":"A single solid red cube on a plain white background."}]}],"generationConfig":{"candidateCount":1,"imageConfig":{"aspectRatio":"1:1"}}},"model":"gemini-nano-banana-3","userAgent":"antigravity","requestType":"image_gen"}`
	stamp, rest, ok := strings.Cut(strings.TrimPrefix(raw, wantPrefix), "/")
	if !strings.HasPrefix(raw, wantPrefix) || !ok || "/"+rest != wantRest {
		t.Fatalf("image request:\n got %s\nwant %s<ms>%s", raw, wantPrefix, wantRest)
	}
	if _, errStamp := strconv.ParseInt(stamp, 10, 64); errStamp != nil {
		t.Fatalf("image requestId timestamp = %q", stamp)
	}
}

// In gateway mode agy 1.6.1 sees only text models in the catalog route, so its
// generate_image call names one of them. The call must still reach the account's
// image model: a text model answers it without an image, or rejects aspectRatio.
func TestAntigravityACPGatewayImageUsesCatalogImageModel(t *testing.T) {
	const promptOnly = `{"contents":[{"parts":[{"text":"A red cube."}],"role":"user"}],"generationConfig":{"responseModalities":["image"]}}`
	for _, tc := range []struct {
		name, model, body, want, wantConfig string
		noCatalog                           bool
	}{
		{name: "aspect ratio", model: "gemini-4-hydrogen-low", body: sampleACPImagePayload, want: "gemini-nano-banana-3", wantConfig: `{"candidateCount":1,"imageConfig":{"aspectRatio":"1:1"}}`},
		{name: "prompt only", model: "gemini-4-hydrogen-low", body: promptOnly, want: "gemini-nano-banana-3", wantConfig: `{"candidateCount":1}`},
		{name: "other placeholder", model: "gemini-4-carbon-low", body: promptOnly, want: "gemini-nano-banana-3", wantConfig: `{"candidateCount":1}`},
		{name: "image model", model: "gemini-nano-banana-3", body: promptOnly, want: "gemini-nano-banana-3", wantConfig: `{"candidateCount":1}`},
		{name: "no catalog", model: "gemini-4-hydrogen-low", body: promptOnly, want: "gemini-3.1-flash-image", wantConfig: `{"candidateCount":1}`, noCatalog: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var captured []capturedUpstreamRequest
			srv := newFakeAntigravityImageServer(t, &captured, &mu)
			defer srv.Close()

			exec := NewAntigravityExecutor(&config.Config{})
			auth := testAntigravityACPAuth(srv.URL)
			auth.ID = t.Name()
			if !tc.noCatalog {
				seedAntigravityImageCatalog(t, auth)
			}
			worker := t.Name()

			subagent := sampleACPImageGeneratorPayload()
			stream, errStream := exec.ExecuteStream(t.Context(), auth, cliproxyexecutor.Request{Model: "gemini-4-hydrogen-high", Payload: subagent}, acpImageOptions(worker, "gemini-4-hydrogen-high", subagent, true))
			if errStream != nil {
				t.Fatalf("subagent ExecuteStream: %v", errStream)
			}
			drainStream(t, stream)

			body := []byte(tc.body)
			if _, errImage := exec.Execute(t.Context(), auth, cliproxyexecutor.Request{Model: tc.model, Payload: body}, acpImageOptions(worker, tc.model, body, false)); errImage != nil {
				t.Fatalf("image Execute: %v", errImage)
			}
			if len(captured) != 2 {
				t.Fatalf("captured %d upstream requests, want 2", len(captured))
			}
			image := ojson.ParseBytes(captured[1].Body)
			if got := image.Get("model").String(); got != tc.want {
				t.Errorf("image model = %q, want %q", got, tc.want)
			}
			if got := image.Get("requestType").String(); got != "image_gen" {
				t.Errorf("image requestType = %q, want image_gen", got)
			}
			if got := image.Get("request.generationConfig").Raw; got != tc.wantConfig {
				t.Errorf("image generationConfig = %s, want %s", got, tc.wantConfig)
			}
		})
	}
}

// generate_image carries no conversation, so Antigravity serves it only right
// after the same caller's image-generator subagent.
func TestAntigravityACPImageRequiresImageGeneratorTurn(t *testing.T) {
	image := []byte(sampleACPImagePayload)
	opts := acpImageOptions("worker-acp-image-unrelated", "gemini-3.1-flash-image", image, false)
	if errACP := validateACP(t, "gemini-3.1-flash-image", image, opts); errACP == nil {
		t.Fatal("image request without an image-generator turn was accepted")
	}
	withText := ojson.NewDocString(sampleACPImagePayload)
	_ = withText.SetRaw("generationConfig.responseModalities", `["TEXT","IMAGE"]`)
	opts = acpImageOptions("worker-acp-image-unrelated", "gemini-3.1-flash-image", withText.Bytes(), false)
	if errACP := validateACP(t, "gemini-3.1-flash-image", withText.Bytes(), opts); errACP == nil {
		t.Fatal("non-agy image request was accepted")
	}
}

func validateACP(t *testing.T, model string, body []byte, opts cliproxyexecutor.Options) error {
	t.Helper()
	exec := NewAntigravityExecutor(&config.Config{})
	_, err := exec.Execute(context.Background(), testAntigravityACPAuth("http://127.0.0.1:1"), cliproxyexecutor.Request{Model: model, Payload: body}, opts)
	return err
}
