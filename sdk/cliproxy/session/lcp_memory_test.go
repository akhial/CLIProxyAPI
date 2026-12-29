package session

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func legacyStripVolatileToolFields(value ojson.Result, stripText bool) string {
	if !value.IsObject() {
		return value.Raw
	}
	var pairs []string
	value.ForEach(func(key, val ojson.Result) bool {
		if key.Raw == "" || val.Raw == "" {
			return true
		}
		switch key.String() {
		case "thoughtSignature", "thought_signature":
			return true
		case "text":
			if stripText {
				return true
			}
		case "extra_content", "extraContent":
			if val.IsObject() {
				rebuiltExtra, keepExtra := legacyStripVolatileExtraContentObject(val)
				if !keepExtra {
					return true
				}
				pairs = append(pairs, key.Raw+":"+rebuiltExtra)
				return true
			}
		}
		pairs = append(pairs, key.Raw+":"+val.Raw)
		return true
	})
	return "{" + strings.Join(pairs, ",") + "}"
}

func legacyStripVolatileExtraContentObject(extra ojson.Result) (string, bool) {
	var pairs []string
	extra.ForEach(func(key, val ojson.Result) bool {
		if key.Raw == "" || val.Raw == "" {
			return true
		}
		switch key.String() {
		case "thoughtSignature", "thought_signature":
			return true
		case "google":
			if val.IsObject() {
				rebuiltGoogle, keepGoogle := legacyStripVolatileGoogleObject(val)
				if !keepGoogle {
					return true
				}
				pairs = append(pairs, key.Raw+":"+rebuiltGoogle)
				return true
			}
		}
		pairs = append(pairs, key.Raw+":"+val.Raw)
		return true
	})
	if len(pairs) == 0 {
		return "", false
	}
	return "{" + strings.Join(pairs, ",") + "}", true
}

func legacyStripVolatileGoogleObject(google ojson.Result) (string, bool) {
	var pairs []string
	google.ForEach(func(key, val ojson.Result) bool {
		if key.Raw == "" || val.Raw == "" {
			return true
		}
		switch key.String() {
		case "thoughtSignature", "thought_signature":
			return true
		}
		pairs = append(pairs, key.Raw+":"+val.Raw)
		return true
	})
	if len(pairs) == 0 {
		return "", false
	}
	return "{" + strings.Join(pairs, ",") + "}", true
}

func legacyCanonicalToolJSONPart(kind string, value ojson.Result, stripText bool) CanonicalPart {
	raw := legacyStripVolatileToolFields(value, stripText)
	if len(raw) > largePartThreshold {
		sum := sha256.Sum256([]byte(raw))
		return CanonicalPart{
			Kind:         strings.Clone(kind),
			Value:        strings.Clone(sparseSample(raw, sparseFingerprintBytes)),
			Digest:       hex.EncodeToString(sum[:]),
			OriginalSize: len(raw),
			Sampled:      true,
		}
	}
	return canonicalJSONPartRaw(kind, raw)
}

func TestCanonicalToolJSONPartMatchesLegacyStripAndSHA256(t *testing.T) {
	largeAudio := strings.Repeat("AbCdEf0123456789+/", 16000) // ~288 KiB
	largeSig := strings.Repeat("S", 24*1024)

	cases := []struct {
		name      string
		kind      string
		stripText bool
		jsonText  string
	}{
		{
			name:      "large_inline_audio",
			kind:      "media",
			stripText: false,
			jsonText:  `{"inlineData":{"mimeType":"audio/mp3","data":"` + largeAudio + `"}}`,
		},
		{
			name:      "large_inline_audio_with_volatile_signatures_and_nested_extra",
			kind:      "tool:function_call",
			stripText: true,
			jsonText:  `{"text":"stripped","thoughtSignature":"` + largeSig + `","functionCall":{"name":"transcribe","args":{"audio":"` + largeAudio + `"}},"extra_content":{"thought_signature":"drop","google":{"thoughtSignature":"drop2","keep":"yes"}},"extraContent":{"google":{"thought_signature":"drop3"}}}`,
		},
		{
			name:      "large_raw_shrinks_below_threshold_after_stripping_signature",
			kind:      "tool:function_call",
			stripText: true,
			jsonText:  `{"text":"ignored","thoughtSignature":"` + largeSig + `","functionCall":{"name":"ping","args":{"n":1}}}`,
		},
		{
			name:      "large_multi_field_crossing_sample_boundaries",
			kind:      "media",
			stripText: false,
			jsonText:  `{"a":"` + strings.Repeat("1", 5000) + `","b":"` + strings.Repeat("2", 8000) + `","c":"` + strings.Repeat("3", 7000) + `","thought_signature":"drop"}`,
		},
		{
			name:      "large_non_object_array",
			kind:      "json",
			stripText: false,
			jsonText:  `["` + largeAudio + `"]`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			val := ojson.Parse(tc.jsonText)
			got := canonicalToolJSONPart(tc.kind, val, tc.stripText)
			want := legacyCanonicalToolJSONPart(tc.kind, val, tc.stripText)
			if got != want {
				t.Fatalf("canonicalToolJSONPart mismatch:\ngot  = %+v\nwant = %+v", got, want)
			}
			gotFP := FastTurnFingerprint(CanonicalTurn{Role: "user", Parts: []CanonicalPart{got}})
			wantFP := FastTurnFingerprint(CanonicalTurn{Role: "user", Parts: []CanonicalPart{want}})
			if gotFP != wantFP {
				t.Fatalf("FastTurnFingerprint mismatch: got %s, want %s", gotFP, wantFP)
			}
		})
	}
}

func TestExtractCanonicalTurnsLargeInlineDataLowAlloc(t *testing.T) {
	prefix := []byte(`{"contents":[{"role":"user","parts":[{"text":"transcribe this audio"},{"inlineData":{"mimeType":"audio/mp3","data":"`)
	suffix := []byte(`"}}]}]}`)
	payload := make([]byte, 0, len(prefix)+(4<<20)+len(suffix))
	payload = append(payload, prefix...)
	payload = append(payload, bytes.Repeat([]byte("A"), 4<<20)...)
	payload = append(payload, suffix...)

	turns := ExtractCanonicalTurns(sdktranslator.FormatGemini, payload)
	if len(turns) != 1 || len(turns[0].Parts) != 2 {
		t.Fatalf("unexpected turns extracted: %+v", turns)
	}
	mediaPart := turns[0].Parts[1]
	if mediaPart.Kind != "media" || !mediaPart.Sampled || mediaPart.Digest == "" {
		t.Fatalf("unexpected media part: %+v", mediaPart)
	}

	// Verify streaming SHA-256 matches legacy computation on the exact extracted part.
	partJSON := ojson.GetBytesNoCopy(payload, "contents.0.parts.1")
	wantPart := legacyCanonicalToolJSONPart("media", partJSON, false)
	if mediaPart.Digest != wantPart.Digest || mediaPart.Value != wantPart.Value || mediaPart.OriginalSize != wantPart.OriginalSize {
		t.Fatalf("extracted media part mismatch vs legacy:\ngot  = %+v\nwant = %+v", mediaPart, wantPart)
	}

	res := testing.Benchmark(func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			out := ExtractCanonicalTurns(sdktranslator.FormatGemini, payload)
			if len(out) != 1 || len(out[0].Parts) != 2 {
				b.Fatalf("unexpected turns: %d", len(out))
			}
		}
	})
	// Before streaming SHA-256, 4 MiB inlineData caused ~12 MiB of transient copies per call.
	if res.AllocedBytesPerOp() >= 512<<10 {
		t.Fatalf("ExtractCanonicalTurns allocated %d B/op for 4 MiB inlineData, want < 512 KiB", res.AllocedBytesPerOp())
	}
}
