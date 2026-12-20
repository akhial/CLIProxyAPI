package helps

import (
	"net/http"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func sampleACPSessionDoc(convID string, extraContents ...string) *ojson.Doc {
	sysPrompt := "<user_information>\nThe USER's OS version is linux.\nApp Data Directory: /home/user/.gemini/antigravity-acp\nConversation ID: " + convID + "\nArtifact Directory Path: /home/user/.gemini/antigravity-acp/brain/" + convID + "\n</user_information>"
	doc := ojson.NewDocString(`{"request":{"contents":[{"role":"user","parts":[{"text":"<USER_REQUEST>Hello</USER_REQUEST>"}]}],"systemInstruction":{"parts":[{}]}}}`)
	_ = doc.Set("request.systemInstruction.parts.0.text", sysPrompt)
	for i, raw := range extraContents {
		_ = doc.SetRaw("request.contents."+strconv.Itoa(1+i), raw)
	}
	return doc
}

func TestACPSessionCorrelator_NextCallUsesStepFloorAndStaysMonotonic(t *testing.T) {
	c := newACPSessionCorrelator()

	// Fresh correlator starting mid-conversation at step 4 (minSeq = 5).
	_, seq1 := c.nextCall("conv-a", 5)
	if seq1 != 5 {
		t.Fatalf("first seq after cold start = %d, want 5", seq1)
	}

	// Retry at the same step still increments monotonically.
	_, seq2 := c.nextCall("conv-a", 5)
	if seq2 != 6 {
		t.Fatalf("retry seq = %d, want 6", seq2)
	}

	// Jumping ahead to step 9 (minSeq = 10) tracks last_step_index + 1.
	_, seq3 := c.nextCall("conv-a", 10)
	if seq3 != 10 {
		t.Fatalf("advanced seq = %d, want 10", seq3)
	}

	// Lower minSeq never moves backward.
	_, seq4 := c.nextCall("conv-a", 2)
	if seq4 != 11 {
		t.Fatalf("lower floor seq = %d, want 11", seq4)
	}
}

// TestApplyAntigravityACPRequestDoc_RequestIDStepFloorAcrossRestart verifies
// that the step-derived floor (last_step_index + 1) prevents requestId sequences
// from resetting to /1 after a restart, while in-memory retries within a process
// still advance monotonically.
func TestApplyAntigravityACPRequestDoc_RequestIDStepFloorAcrossRestart(t *testing.T) {
	origCorrelator := defaultACPSessionCorrelator
	defaultACPSessionCorrelator = newACPSessionCorrelator()
	t.Cleanup(func() {
		defaultACPSessionCorrelator = origCorrelator
	})

	convID := "12121212-1212-4121-8121-121212121212"
	account := &auth.Auth{
		ID:       "auth-restart-seq",
		Metadata: map[string]any{"email": "restart@example.com"},
	}
	opts := executor.Options{
		SourceFormat: sdktranslator.FormatGemini,
		Metadata:     map[string]any{executor.CallerScopeMetadataKey: "worker-restart-seq"},
	}

	// Turn 1: last_step_index=0 -> .../1
	doc1 := sampleACPSessionDoc(convID)
	meta1, err1 := ApplyAntigravityACPRequestDoc(doc1, opts, account, "proj-1", "gemini-4-hydrogen-high", "MODEL_PLACEHOLDER_M99")
	if err1 != nil || !meta1.Matched {
		t.Fatalf("turn 1 ApplyAntigravityACPRequestDoc = (%+v, %v), want matched nil error", meta1, err1)
	}
	trajID := doc1.Get("request.labels.trajectory_id").String()
	if got := doc1.Get("requestId").String(); !strings.HasSuffix(got, "/"+trajID+"/1") {
		t.Fatalf("turn 1 requestId = %q, want suffix /%s/1", got, trajID)
	}

	// Turn 2: 1 model turn + 1 tool result => last_step_index=2 -> .../3
	modelCall1 := `{"role":"model","parts":[{"functionCall":{"id":"c1","name":"read_file","args":{}}}]}`
	toolResp1 := `{"role":"user","parts":[{"functionResponse":{"id":"c1","name":"read_file","response":{"output":"ok"}}}]}`
	doc2 := sampleACPSessionDoc(convID, modelCall1, toolResp1)
	if _, err2 := ApplyAntigravityACPRequestDoc(doc2, opts, account, "proj-1", "gemini-4-hydrogen-high", "MODEL_PLACEHOLDER_M99"); err2 != nil {
		t.Fatalf("turn 2 error: %v", err2)
	}
	if got := doc2.Get("requestId").String(); !strings.HasSuffix(got, "/"+trajID+"/3") {
		t.Fatalf("turn 2 requestId = %q, want suffix /%s/3", got, trajID)
	}

	// Simulate proxy restart by replacing the in-memory correlator.
	defaultACPSessionCorrelator = newACPSessionCorrelator()

	// Turn 3 after restart: 2 model turns + 2 tool results => last_step_index=4 -> .../5 (not /1)
	modelCall2 := `{"role":"model","parts":[{"functionCall":{"id":"c2","name":"write_file","args":{}}}]}`
	toolResp2 := `{"role":"user","parts":[{"functionResponse":{"id":"c2","name":"write_file","response":{"output":"ok"}}}]}`
	doc3 := sampleACPSessionDoc(convID, modelCall1, toolResp1, modelCall2, toolResp2)
	if _, err3 := ApplyAntigravityACPRequestDoc(doc3, opts, account, "proj-1", "gemini-4-hydrogen-high", "MODEL_PLACEHOLDER_M99"); err3 != nil {
		t.Fatalf("turn 3 error: %v", err3)
	}
	if got := doc3.Get("request.labels.last_step_index").String(); got != "4" {
		t.Fatalf("turn 3 last_step_index = %q, want 4", got)
	}
	if got := doc3.Get("requestId").String(); !strings.HasSuffix(got, "/"+trajID+"/5") {
		t.Fatalf("turn 3 requestId after restart = %q, want suffix /%s/5", got, trajID)
	}

	// Retry of Turn 3 at the same step still advances to .../6.
	doc3Retry := sampleACPSessionDoc(convID, modelCall1, toolResp1, modelCall2, toolResp2)
	if _, errRetry := ApplyAntigravityACPRequestDoc(doc3Retry, opts, account, "proj-1", "gemini-4-hydrogen-high", "MODEL_PLACEHOLDER_M99"); errRetry != nil {
		t.Fatalf("turn 3 retry error: %v", errRetry)
	}
	if got := doc3Retry.Get("requestId").String(); !strings.HasSuffix(got, "/"+trajID+"/6") {
		t.Fatalf("turn 3 retry requestId = %q, want suffix /%s/6", got, trajID)
	}

	// Caller-supplied last_step_index higher than history is respected as the floor.
	docCustomStep := sampleACPSessionDoc(convID)
	_ = docCustomStep.Set("request.labels.last_step_index", "10")
	if _, errCustom := ApplyAntigravityACPRequestDoc(docCustomStep, opts, account, "proj-1", "gemini-4-hydrogen-high", "MODEL_PLACEHOLDER_M99"); errCustom != nil {
		t.Fatalf("custom step error: %v", errCustom)
	}
	if got := docCustomStep.Get("requestId").String(); !strings.HasSuffix(got, "/"+trajID+"/11") {
		t.Fatalf("custom last_step_index requestId = %q, want suffix /%s/11", got, trajID)
	}

	// Caller-supplied requestId is preserved untouched and does not advance callSeq.
	docPresetID := sampleACPSessionDoc(convID)
	_ = docPresetID.Set("requestId", "agent/preset-id")
	if _, errPreset := ApplyAntigravityACPRequestDoc(docPresetID, opts, account, "proj-1", "gemini-4-hydrogen-high", "MODEL_PLACEHOLDER_M99"); errPreset != nil {
		t.Fatalf("preset requestId error: %v", errPreset)
	}
	if got := docPresetID.Get("requestId").String(); got != "agent/preset-id" {
		t.Fatalf("preset requestId = %q, want agent/preset-id", got)
	}
	docNext := sampleACPSessionDoc(convID)
	if _, errNext := ApplyAntigravityACPRequestDoc(docNext, opts, account, "proj-1", "gemini-4-hydrogen-high", "MODEL_PLACEHOLDER_M99"); errNext != nil {
		t.Fatalf("post-preset request error: %v", errNext)
	}
	if got := docNext.Get("requestId").String(); !strings.HasSuffix(got, "/"+trajID+"/12") {
		t.Fatalf("post-preset requestId = %q, want suffix /%s/12", got, trajID)
	}
}

func TestAntigravityACPTitleModelUsesCatalogFlashLiteTier(t *testing.T) {
	tiered := &auth.AntigravityTieredModelConfig{FlashLite: []string{" ", "gemini-9-flash-lite"}}
	if got := AntigravityACPTitleModel(tiered); got != "gemini-9-flash-lite" {
		t.Fatalf("title model = %q, want catalog flash-lite tier", got)
	}
	for _, tiered := range []*auth.AntigravityTieredModelConfig{nil, {}} {
		if got := AntigravityACPTitleModel(tiered); got != "gemini-3.5-flash-lite" {
			t.Fatalf("title model without tier = %q, want gemini-3.5-flash-lite", got)
		}
	}
}

func TestACPSessionCorrelatorImageTurnsDetachStringsAndPruneExpired(t *testing.T) {
	t.Run("detaches_zero_copy_caller_and_trajectory_id", func(t *testing.T) {
		origCorrelator := defaultACPSessionCorrelator
		defaultACPSessionCorrelator = newACPSessionCorrelator()
		t.Cleanup(func() {
			defaultACPSessionCorrelator = origCorrelator
		})

		const (
			parentConv = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
			subConv    = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
			wantCaller = "worker-image-turn-zero-copy"
			wantTrajID = "99999999-9999-4999-8999-999999999999"
		)

		callerBuf := []byte(`{"caller":"` + wantCaller + `","padding":"` + strings.Repeat("c", 4096) + `"}`)
		zeroCopyCaller := ojson.GetBytesNoCopy(callerBuf, "caller").String()
		if !stringAliasesBytes(zeroCopyCaller, callerBuf) {
			t.Fatal("test setup: expected zero-copy caller to alias callerBuf")
		}

		sysPrompt := "<Instructions>\nYou generate and edit images for the main agent with generate_image (powered by Nano Banana).\n</Instructions>\n" +
			"<user_information>\nThe USER's OS version is linux.\nApp Data Directory: /fixture/app\nConversation ID: " + subConv + "\nArtifact Directory Path: /fixture/app/brain/" + subConv + "\n</user_information>\n" +
			"<subagent_reminder>\nYou are running as a subagent, invoked by a caller agent (name: \"parent\", id: \"" + parentConv + "\").\n</subagent_reminder>"

		reqDoc := ojson.NewDocString(`{"request":{"contents":[{"role":"user","parts":[{"text":"Generate a cube"}]}],"labels":{"trajectory_id":"` + wantTrajID + `"},"systemInstruction":{"parts":[{}]},"tools":[{"functionDeclarations":[{"name":"generate_image"}]}]},"padding":"` + strings.Repeat("p", 4096) + `"}`)
		_ = reqDoc.Set("request.systemInstruction.parts.0.text", sysPrompt)
		reqBuf := reqDoc.Bytes()

		doc := ojson.NewDoc(reqBuf)
		if !stringAliasesBytes(doc.Get("request.labels.trajectory_id").String(), reqBuf) {
			t.Fatal("test setup: expected ojson.NewDoc trajectory_id to alias reqBuf")
		}

		opts := executor.Options{
			SourceFormat: sdktranslator.FormatGemini,
			Metadata:     map[string]any{executor.CallerScopeMetadataKey: zeroCopyCaller},
		}
		account := &auth.Auth{ID: "auth-image-pin", Metadata: map[string]any{"email": "img@example.com"}}
		meta, errApply := ApplyAntigravityACPRequestDoc(doc, opts, account, "proj-1", "gemini-4-hydrogen-high", "MODEL_PLACEHOLDER_M99")
		if errApply != nil || !meta.Matched {
			t.Fatalf("ApplyAntigravityACPRequestDoc = (%+v, %v), want matched nil error", meta, errApply)
		}

		for i := range reqBuf {
			reqBuf[i] = 'X'
		}
		for i := range callerBuf {
			callerBuf[i] = 'Y'
		}

		defaultACPSessionCorrelator.mu.Lock()
		turn, ok := defaultACPSessionCorrelator.imageTurns[wantCaller]
		ord := append([]string(nil), defaultACPSessionCorrelator.imageTurnOrd...)
		var storedKey string
		for k := range defaultACPSessionCorrelator.imageTurns {
			storedKey = k
		}
		defaultACPSessionCorrelator.mu.Unlock()

		if !ok {
			t.Fatalf("expected imageTurns entry for %q after buffer mutation", wantCaller)
		}
		if turn.trajectoryID != wantTrajID {
			t.Fatalf("stored trajectoryID = %q, want %q", turn.trajectoryID, wantTrajID)
		}
		if stringAliasesBytes(turn.trajectoryID, reqBuf) {
			t.Fatal("stored trajectoryID aliases original request buffer")
		}
		if stringAliasesBytes(storedKey, callerBuf) {
			t.Fatal("stored imageTurns map key aliases callerBuf")
		}
		if len(ord) != 1 || ord[0] != wantCaller || stringAliasesBytes(ord[0], callerBuf) {
			t.Fatalf("stored imageTurnOrd = %q (aliases=%v), want detached %q", ord, len(ord) > 0 && stringAliasesBytes(ord[0], callerBuf), wantCaller)
		}
		gotTraj, gotStep, gotOK := defaultACPSessionCorrelator.nextImageCall(wantCaller)
		if !gotOK || gotTraj != wantTrajID || gotStep != 2 {
			t.Fatalf("nextImageCall() = (%q, %d, %v), want (%q, 2, true)", gotTraj, gotStep, gotOK, wantTrajID)
		}
	})

	t.Run("prunes_expired_entries_deterministically", func(t *testing.T) {
		c := newACPSessionCorrelator()
		now := time.Unix(10_000, 0)
		c.nowFunc = func() time.Time { return now }

		// Record caller-1 at t=0 (expires at t=15m) and caller-2 at t=10m (expires at t=25m).
		c.recordImageTurn("caller-1", "traj-1", 0)
		now = now.Add(10 * time.Minute)
		c.recordImageTurn("caller-2", "traj-2", 0)

		// At t=15m, caller-1 is expired at the boundary and pruned on read; caller-2 remains.
		now = now.Add(5 * time.Minute)
		if c.hasImageTurn("caller-1") {
			t.Fatal("hasImageTurn(caller-1) = true at expiry boundary, want false")
		}
		c.mu.Lock()
		if len(c.imageTurns) != 1 || len(c.imageTurnOrd) != 1 || c.imageTurnOrd[0] != "caller-2" {
			c.mu.Unlock()
			t.Fatalf("after expired read: map=%v ord=%v, want only caller-2", c.imageTurns, c.imageTurnOrd)
		}
		c.mu.Unlock()

		// Record caller-3 at t=16m (expires at t=31m), advance to t=26m (caller-2 expired),
		// then record caller-4 and verify expired caller-2 is pruned on write.
		now = now.Add(1 * time.Minute)
		c.recordImageTurn("caller-3", "traj-3", 0)
		now = now.Add(10 * time.Minute)
		c.recordImageTurn("caller-4", "traj-4", 0)

		c.mu.Lock()
		_, hasCaller2 := c.imageTurns["caller-2"]
		mapLen := len(c.imageTurns)
		ordLen := len(c.imageTurnOrd)
		c.mu.Unlock()
		if hasCaller2 || mapLen != 2 || ordLen != 2 {
			t.Fatalf("after write prune: hasCaller2=%v mapLen=%d ordLen=%d, want false/2/2", hasCaller2, mapLen, ordLen)
		}

		// Advance past both remaining expiries; nextImageCall prunes all expired entries.
		now = now.Add(acpImageTurnTTL + time.Second)
		if traj, step, ok := c.nextImageCall("caller-3"); ok || traj != "" || step != 0 {
			t.Fatalf("nextImageCall(expired) = (%q, %d, %v), want empty/false", traj, step, ok)
		}
		c.mu.Lock()
		if len(c.imageTurns) != 0 || len(c.imageTurnOrd) != 0 {
			c.mu.Unlock()
			t.Fatalf("after nextImageCall expiry prune: mapLen=%d ordLen=%d, want 0/0", len(c.imageTurns), len(c.imageTurnOrd))
		}
		c.mu.Unlock()

		// Fill to capacity, let every entry expire, then add one new caller:
		// all expired entries are pruned instead of lingering until FIFO overwrite.
		for i := 0; i < acpSessionCacheMaxEntries; i++ {
			c.recordImageTurn("bulk-"+strconv.Itoa(i), "traj-"+strconv.Itoa(i), 0)
		}
		now = now.Add(acpImageTurnTTL)
		c.recordImageTurn("fresh-caller", "traj-fresh", 0)
		c.mu.Lock()
		defer c.mu.Unlock()
		if len(c.imageTurns) != 1 || len(c.imageTurnOrd) != 1 || c.imageTurnOrd[0] != "fresh-caller" {
			t.Fatalf("after bulk expiry prune: mapLen=%d ord=%v, want 1/[fresh-caller]", len(c.imageTurns), c.imageTurnOrd)
		}
	})
}

func TestInspectAntigravityACPRequestClassificationAndNoFullPayloadCopy(t *testing.T) {
	origCorrelator := defaultACPSessionCorrelator
	defaultACPSessionCorrelator = newACPSessionCorrelator()
	t.Cleanup(func() {
		defaultACPSessionCorrelator = origCorrelator
	})

	const (
		convID = "13131313-1313-4131-8131-131313131313"
		caller = "worker-inspect-acp"
	)

	largePadding := strings.Repeat("z", 256<<10) // 256 KiB

	mainDoc := ojson.NewDocString(`{"contents":[{"role":"user","parts":[{"text":""}]}],"generationConfig":{"thinkingConfig":{"thinkingBudget":1024}},"systemInstruction":{"parts":[{}]}}`)
	_ = mainDoc.Set("contents.0.parts.0.text", "<USER_REQUEST>"+largePadding+"</USER_REQUEST>")
	_ = mainDoc.Set("systemInstruction.parts.0.text", "<user_information>\nThe USER's OS version is linux.\nApp Data Directory: /fixture/app\nConversation ID: "+convID+"\nArtifact Directory Path: /fixture/app/brain/"+convID+"\n</user_information>")
	mainPayload := mainDoc.Bytes()
	mainReq := executor.Request{Model: "gemini-helium-high", Payload: mainPayload}
	mainOpts := executor.Options{
		SourceFormat:    sdktranslator.FormatGemini,
		OriginalRequest: mainPayload,
		Metadata:        map[string]any{executor.CallerScopeMetadataKey: caller},
	}

	info, errInspect := InspectAntigravityACPRequest("gemini-helium-high", mainReq, mainOpts)
	if errInspect != nil {
		t.Fatalf("InspectAntigravityACPRequest(main) error = %v", errInspect)
	}
	if !info.Validated || info.IsImage || info.IsSearch {
		t.Fatalf("InspectAntigravityACPRequest(main) = %+v, want Validated=true IsImage=false IsSearch=false", info)
	}
	if errVal := ValidateAntigravityACPRequest("gemini-helium-high", mainReq, mainOpts); errVal != nil {
		t.Fatalf("ValidateAntigravityACPRequest(main) error = %v", errVal)
	}
	if IsAntigravityACPImageRequest(mainReq, mainOpts) {
		t.Fatal("IsAntigravityACPImageRequest(main) = true, want false")
	}
	if IsAntigravityACPSearchRequest(mainPayload, mainOpts) {
		t.Fatal("IsAntigravityACPSearchRequest(main) = true, want false")
	}
	if !acpSourceUsesThinkingBudgetFallback(mainPayload) {
		t.Fatal("acpSourceUsesThinkingBudgetFallback(main) = false, want true")
	}

	// Authorized image request classification.
	imageDoc := ojson.NewDocString(`{"contents":[{"role":"user","parts":[{"text":""}]}],"generationConfig":{"imageConfig":{"aspectRatio":"1:1"},"responseModalities":["image"]}}`)
	_ = imageDoc.Set("contents.0.parts.0.text", largePadding)
	imagePayload := imageDoc.Bytes()
	imageReq := executor.Request{Model: "gemini-3.1-flash-image", Payload: imagePayload}
	imageOpts := executor.Options{
		SourceFormat:    sdktranslator.FormatGemini,
		OriginalRequest: imagePayload,
		Metadata:        map[string]any{executor.CallerScopeMetadataKey: caller},
	}
	if _, errUnauth := InspectAntigravityACPRequest("gemini-3.1-flash-image", imageReq, imageOpts); errUnauth == nil {
		t.Fatal("expected unauthorized image request to fail")
	}
	defaultACPSessionCorrelator.recordImageTurn(caller, "traj-img-inspect", 0)
	imgInfo, errImg := InspectAntigravityACPRequest("gemini-3.1-flash-image", imageReq, imageOpts)
	if errImg != nil || !imgInfo.Validated || !imgInfo.IsImage || imgInfo.IsSearch {
		t.Fatalf("InspectAntigravityACPRequest(image) = (%+v, %v), want Validated=true IsImage=true", imgInfo, errImg)
	}
	if !IsAntigravityACPImageRequest(imageReq, imageOpts) {
		t.Fatal("IsAntigravityACPImageRequest(image) = false, want true")
	}

	// Authorized search request classification.
	searchPayload := []byte(`{"contents":[{"parts":[{"text":"example query"}],"role":"user"}],"generationConfig":{},"systemInstruction":{"parts":[{"text":"` + acpSearchPrompt + `"}],"role":"user"},"tools":[{"googleSearch":{}}]}`)
	searchReq := executor.Request{Model: "gemini-3.5-flash-lite", Payload: searchPayload}
	searchOpts := executor.Options{
		SourceFormat:    sdktranslator.FormatGemini,
		OriginalRequest: searchPayload,
		Metadata:        map[string]any{executor.CallerScopeMetadataKey: caller},
	}
	if _, errUnauth := InspectAntigravityACPRequest("gemini-3.5-flash-lite", searchReq, searchOpts); errUnauth == nil {
		t.Fatal("expected unauthorized search request to fail")
	}
	searchKey := acpPromptKey(caller, "example query")
	defaultACPSessionCorrelator.mu.Lock()
	pushPendingLocked(defaultACPSessionCorrelator.searches, searchKey, acpPendingSession{
		sessionID: "sess-search-inspect",
		expiresAt: defaultACPSessionCorrelator.now().Add(acpPendingPromptTTL),
	}, defaultACPSessionCorrelator.now())
	defaultACPSessionCorrelator.mu.Unlock()
	searchInfo, errSearch := InspectAntigravityACPRequest("gemini-3.5-flash-lite", searchReq, searchOpts)
	if errSearch != nil || !searchInfo.Validated || searchInfo.IsImage || !searchInfo.IsSearch {
		t.Fatalf("InspectAntigravityACPRequest(search) = (%+v, %v), want Validated=true IsSearch=true", searchInfo, errSearch)
	}
	if !IsAntigravityACPSearchRequest(searchPayload, searchOpts) {
		t.Fatal("IsAntigravityACPSearchRequest(search) = false, want true")
	}

	// Explicit X-ACP-Conversation-ID header preserves image detection and skips search.
	explicitOpts := executor.Options{
		SourceFormat:    sdktranslator.FormatGemini,
		OriginalRequest: imagePayload,
		Headers:         http.Header{acpConversationHeader: {convID}},
		Metadata:        map[string]any{executor.CallerScopeMetadataKey: caller},
	}
	explicitInfo, errExplicit := InspectAntigravityACPRequest("gemini-3.1-flash-image", imageReq, explicitOpts)
	if errExplicit != nil || !explicitInfo.Validated || !explicitInfo.IsImage || explicitInfo.IsSearch {
		t.Fatalf("InspectAntigravityACPRequest(explicit image) = (%+v, %v), want Validated=true IsImage=true", explicitInfo, errExplicit)
	}

	// Regression guard: read-only inspection helpers must not copy the 256 KiB payload.
	imageOJSONDoc := ojson.NewDocString(`{"request":{}}`)
	maxAllowedBytes := uint64(len(mainPayload) / 4)
	const iters = 20
	for _, tc := range []struct {
		name string
		fn   func()
	}{
		{
			name: "InspectAntigravityACPRequest_main",
			fn: func() {
				if _, err := InspectAntigravityACPRequest("gemini-helium-high", mainReq, mainOpts); err != nil {
					t.Fatalf("InspectAntigravityACPRequest error: %v", err)
				}
			},
		},
		{
			name: "ValidateAntigravityACPRequest_main",
			fn: func() {
				if err := ValidateAntigravityACPRequest("gemini-helium-high", mainReq, mainOpts); err != nil {
					t.Fatalf("ValidateAntigravityACPRequest error: %v", err)
				}
			},
		},
		{
			name: "IsAntigravityACPImageRequest_image",
			fn: func() {
				if !IsAntigravityACPImageRequest(imageReq, imageOpts) {
					t.Fatal("IsAntigravityACPImageRequest = false")
				}
			},
		},
		{
			name: "isACPImageSource_image",
			fn: func() {
				if !isACPImageSource(imageOpts, imageOJSONDoc) {
					t.Fatal("isACPImageSource = false")
				}
			},
		},
		{
			name: "IsAntigravityACPSearchRequest_main",
			fn: func() {
				if IsAntigravityACPSearchRequest(mainPayload, mainOpts) {
					t.Fatal("IsAntigravityACPSearchRequest = true")
				}
			},
		},
		{
			name: "acpSourceUsesThinkingBudgetFallback_main",
			fn: func() {
				if !acpSourceUsesThinkingBudgetFallback(mainPayload) {
					t.Fatal("acpSourceUsesThinkingBudgetFallback = false")
				}
			},
		},
	} {
		t.Run("no_full_copy/"+tc.name, func(t *testing.T) {
			tc.fn() // warm up once
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			for range iters {
				tc.fn()
			}
			runtime.ReadMemStats(&after)
			got := (after.TotalAlloc - before.TotalAlloc) / iters
			if got >= maxAllowedBytes {
				t.Fatalf("%s allocated %d B/op for %d B payload (limit < %d B/op); likely copying full payload",
					tc.name, got, len(mainPayload), maxAllowedBytes)
			}
		})
	}
}
