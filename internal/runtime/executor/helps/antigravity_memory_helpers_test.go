package helps

import (
	"bytes"
	"context"
	"runtime"
	"strings"
	"testing"
	"unsafe"

	"github.com/MoeForge/moego/ojson"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func stringPointsIntoRange(s string, baseAddr, baseLen uintptr) bool {
	if s == "" || baseLen == 0 {
		return false
	}
	ptr := uintptr(unsafe.Pointer(unsafe.StringData(s)))
	return ptr >= baseAddr && ptr < baseAddr+baseLen
}

func TestAntigravityAgentEnvelopeClonesStoredIDsNoSubstringPinning(t *testing.T) {
	bigText := strings.Repeat("a", 512<<10)
	cascadeID := "11111111-2222-3333-4444-" + t.Name()
	rootID := "aaaaaaaa-bbbb-cccc-dddd-" + t.Name()
	parentID := "eeeeeeee-ffff-0000-1111-" + t.Name()
	trajID := "22222222-3333-4444-5555-" + t.Name()
	promptID := "33333333-4444-5555-6666-" + t.Name()

	rawStr := `{"requestType":"agent","request":{"labels":{"cascade_id":"` + cascadeID +
		`","root_cascade_id":"` + rootID +
		`","parent_cascade_id":"` + parentID +
		`","trajectory_id":"` + trajID +
		`","prompt_id":"` + promptID +
		`"},"contents":[{"role":"user","parts":[{"text":"` + bigText + `"}]}]}}`
	baseAddr := uintptr(unsafe.Pointer(unsafe.StringData(rawStr)))
	baseLen := uintptr(len(rawStr))

	authA := &cliproxyauth.Auth{
		ID:       t.Name() + "-auth-a",
		Provider: "antigravity",
		Metadata: map[string]any{"project_id": "proj-pin-a"},
	}
	authB := &cliproxyauth.Auth{
		ID:       t.Name() + "-auth-b",
		Provider: "antigravity",
		Metadata: map[string]any{"project_id": "proj-pin-b"},
	}

	// Turn 1 on authA claims incoming IDs directly from rawStr.
	docA := ojson.NewDocString(rawStr)
	ApplyAntigravityAgentEnvelope(docA, authA, "sess-pin-a-"+t.Name(), "gemini-4-hydrogen-high", "MODEL_GEMINI_4H")

	// Turn 2 fails over to authB, triggering scoped remaps of all foreign IDs.
	docB := ojson.NewDocString(rawStr)
	ApplyAntigravityAgentEnvelope(docB, authB, "sess-pin-b-"+t.Name(), "gemini-4-hydrogen-high", "MODEL_GEMINI_4H", true)

	checkNotPinned := func(label, s string) {
		t.Helper()
		if stringPointsIntoRange(s, baseAddr, baseLen) {
			t.Fatalf("%s = %q pins backing storage of %d-byte payload string", label, s, len(rawStr))
		}
	}

	keyA := antigravityAgentSessionKey{
		authID:     authA.ID,
		sessionID:  "sess-pin-a-" + t.Name(),
		grantScope: antigravityAgentGrantScope(authA),
	}
	keyB := antigravityAgentSessionKey{
		authID:     authB.ID,
		sessionID:  "sess-pin-b-" + t.Name(),
		grantScope: antigravityAgentGrantScope(authB),
	}

	antigravityAgentOwnershipMu.Lock()
	defer antigravityAgentOwnershipMu.Unlock()

	for name, key := range map[string]antigravityAgentSessionKey{"sessionA": keyA, "sessionB": keyB} {
		sess, ok := antigravityAgentSessions.Peek(key)
		if !ok || sess == nil {
			t.Fatalf("expected %s to exist in antigravityAgentSessions", name)
		}
		checkNotPinned(name+".cascade", sess.cascade)
		checkNotPinned(name+".trajectory", sess.trajectory)
		checkNotPinned(name+".lastCascade", sess.lastCascade)
		checkNotPinned(name+".lastTrajectory", sess.lastTrajectory)
		checkNotPinned(name+".lastRoot", sess.lastRoot)
		checkNotPinned(name+".lastParent", sess.lastParent)
		checkNotPinned(name+".lastPromptID", sess.lastPromptID)
		checkNotPinned(name+".lastRawCascade", sess.lastRawCascade)
		checkNotPinned(name+".lastRawRoot", sess.lastRawRoot)
		checkNotPinned(name+".lastRawParent", sess.lastRawParent)
		checkNotPinned(name+".lastRawTraj", sess.lastRawTraj)
		checkNotPinned(name+".lastRawPromptID", sess.lastRawPromptID)
		for id := range sess.ownedIDs {
			checkNotPinned(name+".ownedID", id)
		}
		for id := range sess.ownedPromptIDs {
			checkNotPinned(name+".ownedPromptID", id)
		}
		for rk, rv := range sess.scopedRemaps {
			checkNotPinned(name+".scopedRemap.rawID", rk.rawID)
			checkNotPinned(name+".scopedRemap.mapped", rv)
		}
		for pk, pv := range sess.promptRemaps {
			checkNotPinned(name+".promptRemap.raw", pk)
			checkNotPinned(name+".promptRemap.mapped", pv)
		}
	}
	for id := range antigravityActiveSessionOwners {
		checkNotPinned("activeSessionOwner", id)
	}
	for id := range antigravityActivePromptOwners {
		checkNotPinned("activePromptOwner", id)
	}
}

func TestHasAntigravityWireContinuationTokenDocParityAndNoFullCopy(t *testing.T) {
	cases := []struct {
		name    string
		payload string
		mutate  func(*ojson.Doc)
		want    bool
	}{
		{
			name:    "nested camelCase token",
			payload: `{"project":"p","request":{"continuationToken":"tok-1","contents":[]}}`,
			want:    true,
		},
		{
			name:    "nested snake_case token",
			payload: `{"project":"p","request":{"continuation_token":"tok-2"}}`,
			want:    true,
		},
		{
			name:    "nested empty request blocks outer token",
			payload: `{"continuationToken":"outer","request":{}}`,
			want:    false,
		},
		{
			name:    "nested non-object request falls back to top-level token",
			payload: `{"continuationToken":"outer","request":null}`,
			want:    true,
		},
		{
			name:    "flat camelCase token",
			payload: `{"continuationToken":"flat-1"}`,
			want:    true,
		},
		{
			name:    "flat snake_case token",
			payload: `{"continuation_token":"flat-2"}`,
			want:    true,
		},
		{
			name:    "blank token returns false",
			payload: `{"request":{"continuationToken":"   "}}`,
			want:    false,
		},
		{
			name:    "duplicate request first lacks token second has token",
			payload: `{"request":{"labels":{"a":"1"}},"request":{"continuationToken":"second"}}`,
			want:    false,
		},
		{
			name:    "duplicate request first has token",
			payload: `{"request":{"continuationToken":"first"},"request":{"labels":{"a":"1"}}}`,
			want:    true,
		},
		{
			name:    "unicode escaped key",
			payload: `{"request":{"\u0063ontinuationToken":"esc-1"}}`,
			want:    true,
		},
		{
			name:    "mutated doc with token added via Set",
			payload: `{"project":"p","request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`,
			mutate: func(doc *ojson.Doc) {
				_ = doc.Set("request.model", "gemini-4-hydrogen-high")
				_ = doc.Set("request.continuationToken", "tok-mut")
			},
			want: true,
		},
		{
			name:    "mutated doc with token deleted",
			payload: `{"project":"p","request":{"continuationToken":"tok-del","contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`,
			mutate: func(doc *ojson.Doc) {
				_ = doc.Set("project", "p2")
				_ = doc.Delete("request.continuationToken")
			},
			want: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			doc := ojson.NewDocString(tc.payload)
			if tc.mutate != nil {
				tc.mutate(doc)
			}
			if got := HasAntigravityWireContinuationTokenDoc(doc); got != tc.want {
				t.Fatalf("HasAntigravityWireContinuationTokenDoc() = %v, want %v; doc=%s", got, tc.want, doc.String())
			}
		})
	}

	// Verify mutated large doc does not allocate a full copy during wire continuation,
	// deduplication, signature scrub, or v1internal/AICode framing.
	bigText := strings.Repeat("x", 1<<20)
	largePayload := `{"project":"p1","model":"gemini-4-hydrogen-high","request":{"contents":[{"role":"user","parts":[{"text":"` + bigText + `"}]}],"labels":{"cascade_id":"c1"},"aicode":{"experience":"exp-1"}}}`
	doc := ojson.NewDocString(largePayload)
	_ = doc.Set("project", "p2")
	_ = doc.Set("request.sessionId", "s1")

	measureAllocBytesPerOp := func(iters int, fn func()) uint64 {
		// Warm up once before measuring.
		fn()
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		for range iters {
			fn()
		}
		runtime.ReadMemStats(&after)
		return (after.TotalAlloc - before.TotalAlloc) / uint64(iters)
	}

	assertNoFullCopy := func(name string, fn func()) {
		t.Helper()
		allocBytes := measureAllocBytesPerOp(4, fn)
		if allocBytes >= 256<<10 {
			t.Fatalf("%s allocated %d bytes/op on 1 MiB mutated doc (expected < 256 KiB, no full-doc copy)", name, allocBytes)
		}
	}

	assertNoFullCopy("HasAntigravityWireContinuationTokenDoc", func() {
		if HasAntigravityWireContinuationTokenDoc(doc) {
			t.Fatal("unexpected continuation token")
		}
	})
	assertNoFullCopy("ExtractAntigravityRequestContinuationTokenDoc", func() {
		if ExtractAntigravityRequestContinuationTokenDoc(doc) != "" {
			t.Fatal("unexpected continuation token")
		}
	})
	assertNoFullCopy("AntigravityDocHasContents", func() {
		if !AntigravityDocHasContents(doc) {
			t.Fatal("expected contents")
		}
	})
	assertNoFullCopy("DeduplicateAntigravityPayloadObjectKeysDoc", func() {
		DeduplicateAntigravityPayloadObjectKeysDoc(doc)
	})
	assertNoFullCopy("IsAntigravityPromptCacheKeepaliveDoc", func() {
		if IsAntigravityPromptCacheKeepaliveDoc(doc) {
			t.Fatal("unexpected keepalive")
		}
	})
	assertNoFullCopy("ScrubForeignAntigravityThoughtSignaturesForScopeDoc", func() {
		ScrubForeignAntigravityThoughtSignaturesForScopeDoc(context.Background(), doc, "scope-a", "gemini-4-hydrogen-high", false)
	})
	assertNoFullCopy("AntigravityRequestSignaturesOwnedForModel", func() {
		if !AntigravityRequestSignaturesOwnedForModel(context.Background(), doc, "scope-a", "gemini-4-hydrogen-high") {
			t.Fatal("expected owned signatures")
		}
	})
	assertNoFullCopy("FrameAntigravityV1InternalDoc", func() {
		framed := FrameAntigravityV1InternalDoc(doc)
		if framed.Get("request.aicode").Exists() {
			t.Fatal("expected request.aicode to be stripped")
		}
	})
	assertNoFullCopy("ToAICodeGenerateContentDocWithOptions", func() {
		out, _, err := ToAICodeGenerateContentDocWithOptions(doc, AICodeFramingOptions{Experience: "exp-1"})
		if err != nil {
			t.Fatalf("ToAICodeGenerateContentDocWithOptions error: %v", err)
		}
		if !out.Get("contents").IsArray() {
			t.Fatal("expected contents to be hoisted")
		}
	})
	if !doc.Get("request.aicode.experience").Exists() {
		t.Fatal("framing unexpectedly mutated original doc")
	}
}

func TestSerializeAntigravityPayloadInPlaceParityAndSingleCopy(t *testing.T) {
	bigText := strings.Repeat(`payload chunk with \"escaped\" text; `, 28000) // ~1 MiB
	cases := []struct {
		name string
		raw  string
	}{
		{
			name: "giant contents moved to front and request moved in envelope",
			raw:  `{"requestType":"agent","userAgent":"antigravity","model":"gemini-4-hydrogen-high","request":{"labels":{"trajectory_id":"t1","cascade_id":"c1"},"generationConfig":{"thinkingConfig":{"thinkingLevel":"HIGH","includeThoughts":true},"maxOutputTokens":1024},"contents":[{"parts":[{"functionCall":{"args":{"z":2,"a":1},"name":"read","id":"c1"}},{"text":"` + bigText + `"}],"role":"model"}],"systemInstruction":{"parts":[{"text":"sys"}],"role":"user"}},"project":"proj-1","requestId":"req-1"}`,
		},
		{
			name: "giant span already first with trailing siblings reordered",
			raw:  `{"request":{"contents":[{"role":"user","parts":[{"text":"` + bigText + `"}]}],"sessionId":"s1","labels":{"used_claude":"false","cascade_id":"c1"},"tools":[{"functionDeclarations":[{"parameters":{"required":["b"],"properties":{"z":{"type":"string"},"a":{"type":"number"}},"type":"object"},"description":"d","name":"t"}]}]},"project":"proj-1"}`,
		},
		{
			name: "giant span moved to end of dictionary",
			raw:  `{"project":"proj-1","request":{"contents":[{"role":"model","parts":[{"functionCall":{"id":"1","name":"fn","args":{"z":"` + bigText + `","m":2,"a":1}}}]}]}}`,
		},
		{
			name: "whitespace compacted before in-place reorder",
			raw:  "{\n  \"userAgent\" : \"antigravity\",\n  \"request\" : {\n    \"labels\" : { \"trajectory_id\" : \"t1\", \"cascade_id\" : \"c1\" },\n    \"contents\" : [ { \"parts\" : [ { \"text\" : \"" + bigText + "\" } ], \"role\" : \"user\" } ]\n  },\n  \"project\" : \"proj-1\"\n}\n",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Reference output using emit directly on a separate copy.
			refBytes := []byte(tc.raw)
			refOrderer := agentOrderer{raw: refBytes}
			refOrderer.compactWhitespace()
			refOrderer.pos = 0
			changes := refOrderer.plan()
			want := refOrderer.raw
			if changes.first != 0 {
				want = refOrderer.emit(changes.first)
			}

			doc := ojson.NewDocString(tc.raw)
			got := SerializeAntigravityPayload(doc, true)
			if !bytes.Equal(got, want) {
				t.Fatalf("in-place reorder mismatch (got len=%d, want len=%d)", len(got), len(want))
			}
			if !ojson.ValidBytes(got) {
				t.Fatal("serialized output is not valid JSON")
			}
			if doc.String() != tc.raw {
				t.Fatal("SerializeAntigravityPayload mutated source doc")
			}
		})
	}

	// Verify SerializeAntigravityPayload allocates ~1x payload (doc.Bytes()) instead
	// of 2x payload (doc.Bytes() + emit copy) on a ~1 MiB unsorted agent payload.
	doc := ojson.NewDocString(cases[0].raw)
	payloadLen := uint64(len(cases[0].raw))
	// Warm up once before measuring.
	if out := SerializeAntigravityPayload(doc, true); len(out) == 0 {
		t.Fatal("empty output")
	}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	const iters = 4
	for range iters {
		if out := SerializeAntigravityPayload(doc, true); len(out) == 0 {
			t.Fatal("empty output")
		}
	}
	runtime.ReadMemStats(&after)
	allocBytes := (after.TotalAlloc - before.TotalAlloc) / iters
	if allocBytes >= payloadLen*3/2 {
		t.Fatalf("SerializeAntigravityPayload allocated %d bytes/op for %d-byte payload (expected < %d, single payload copy)", allocBytes, payloadLen, payloadLen*3/2)
	}
}
