package helps

import (
	"bytes"
	"errors"
	"strings"
	"testing"
)

func TestSSEJSONAssemblerEnforcesAggregateCandidateByteBudget(t *testing.T) {
	const maxBytes = 512
	asm := NewSSEJSONAssembler(maxBytes)

	// Start a raw JSON object with a ~200-byte key so forking multiple candidates
	// would exceed maxBytes if each candidate were budgeted independently.
	keyLine := []byte(`{"` + strings.Repeat("k", 190) + `"`)
	if got := asm.Push(keyLine); got != nil {
		t.Fatalf("initial key line returned premature frame %q", string(got))
	}

	forkLines := []string{
		":",
		`: {"` + strings.Repeat("n", 180) + `"`,
		":",
		": 1700000000",
		": 1700000001",
		`: {"` + strings.Repeat("m", 120) + `"`,
	}
	for i, line := range forkLines {
		if got := asm.Push([]byte(line)); got != nil {
			t.Fatalf("fork line %d returned premature frame %q", i, string(got))
		}
		if len(asm.rawCandidates) > maxRawJSONCandidates {
			t.Fatalf("step %d: candidate count = %d, want <= %d", i, len(asm.rawCandidates), maxRawJSONCandidates)
		}
		if total := totalRawCandidateBytes(asm.rawCandidates); total > maxBytes {
			t.Fatalf("step %d: aggregate candidate bytes = %d, want <= %d", i, total, maxBytes)
		}
	}

	// Completing the stream after reset still works cleanly.
	asm.Reset()
	if asm.HasPending() {
		t.Fatal("HasPending() = true after Reset, want false")
	}
	if got := asm.Push([]byte(`data: {"ok":true}`)); string(got) != `{"ok":true}` {
		t.Fatalf("post-reset Push = %q, want %q", string(got), `{"ok":true}`)
	}
}

func TestSSEJSONAssemblerReleasesOversizedBufferAfterLargeFrame(t *testing.T) {
	asm := NewSSEJSONAssembler(8 << 20)

	// Construct a >1 MiB multiline SSE JSON frame where incremental append growth
	// produces significant excess capacity in the backing array.
	chunkText := strings.Repeat("a", 256<<10)
	if got := asm.Push([]byte(`data: {"parts":[`)); got != nil {
		t.Fatalf("opening line returned premature payload")
	}
	for i := 0; i < 6; i++ {
		sep := ","
		if i == 5 {
			sep = ""
		}
		line := []byte(`data: "` + chunkText + `"` + sep)
		if got := asm.Push(line); got != nil {
			t.Fatalf("chunk %d returned premature payload", i)
		}
	}
	emitted := asm.Push([]byte(`data: ]}`))
	if len(emitted) < sseOversizedFrameReleaseThreshold {
		t.Fatalf("emitted frame len = %d, want >= %d", len(emitted), sseOversizedFrameReleaseThreshold)
	}
	if slack := cap(emitted) - len(emitted); slack > sseOversizedFrameReleaseThreshold/4 {
		t.Fatalf("emitted oversized frame kept excess capacity slack = %d (len=%d cap=%d), want <= %d",
			slack, len(emitted), cap(emitted), sseOversizedFrameReleaseThreshold/4)
	}
	if asm.HasPending() {
		t.Fatal("HasPending() = true after emitting large frame, want false")
	}
	if cap(asm.pending) != 0 || cap(asm.rawCandidates) != 0 {
		t.Fatalf("assembler retained buffers after large frame: cap(pending)=%d cap(rawCandidates)=%d",
			cap(asm.pending), cap(asm.rawCandidates))
	}

	// Subsequent small frame works normally.
	small := asm.Push([]byte(`data: {"small":1}`))
	if string(small) != `{"small":1}` {
		t.Fatalf("small follow-up frame = %q, want %q", string(small), `{"small":1}`)
	}
}

func TestRelaySSEBufferBoundsOversizedFrameAndReleasesTailBackingArray(t *testing.T) {
	t.Run("releases oversized backing array when small tail remains", func(t *testing.T) {
		var buf RelaySSEBuffer
		largeFrame := "data: " + strings.Repeat("x", 128<<10) + "\n\n"
		tail := "data: {\"t"
		frames := buf.Feed([]byte(largeFrame + tail))
		if len(frames) != 1 || string(frames[0]) != largeFrame {
			t.Fatalf("Feed returned %d frames, want 1 large frame", len(frames))
		}
		if string(buf.pending) != tail {
			t.Fatalf("pending tail = %q, want %q", string(buf.pending), tail)
		}
		if cap(buf.pending) > relaySSEBufferShrinkThreshold {
			t.Fatalf("pending tail retained oversized backing array: cap=%d, want <= %d",
				cap(buf.pending), relaySSEBufferShrinkThreshold)
		}
	})

	t.Run("rejects oversized frame with explicit error and releases pending buffer", func(t *testing.T) {
		buf := RelaySSEBuffer{maxBytes: 1024}
		// Feed an unterminated frame exceeding maxBytes without any blank line.
		if frames := buf.Feed([]byte("data: " + strings.Repeat("y", 600) + "\n")); len(frames) != 0 {
			t.Fatalf("unexpected frames before overflow: %q", frames)
		}
		if buf.Err() != nil {
			t.Fatalf("unexpected error before overflow: %v", buf.Err())
		}
		if frames := buf.Feed([]byte("data: " + strings.Repeat("z", 600) + "\n")); len(frames) != 0 {
			t.Fatalf("unexpected frames on overflow: %q", frames)
		}
		if !errors.Is(buf.Err(), ErrRelaySSEFrameTooLarge) {
			t.Fatalf("Err() = %v, want %v", buf.Err(), ErrRelaySSEFrameTooLarge)
		}
		if len(buf.pending) != 0 || cap(buf.pending) != 0 {
			t.Fatalf("pending buffer retained after overflow: len=%d cap=%d", len(buf.pending), cap(buf.pending))
		}
		// Subsequent feeds do not silently resume after an oversized frame error.
		if frames := buf.Feed([]byte("data: {\"ok\":true}\n\n")); len(frames) != 0 {
			t.Fatalf("post-error Feed emitted frames: %q", frames)
		}
		if !errors.Is(buf.Err(), ErrRelaySSEFrameTooLarge) {
			t.Fatalf("post-error Err() = %v, want %v", buf.Err(), ErrRelaySSEFrameTooLarge)
		}
	})

	t.Run("allows multi-frame chunk larger than maxBytes when each frame fits", func(t *testing.T) {
		buf := RelaySSEBuffer{maxBytes: 512}
		f1 := "data: " + strings.Repeat("a", 300) + "\n\n"
		f2 := "data: " + strings.Repeat("b", 300) + "\n\n"
		f3 := "data: " + strings.Repeat("c", 300) + "\n\n"
		frames := buf.Feed([]byte(f1 + f2 + f3))
		if buf.Err() != nil {
			t.Fatalf("unexpected Err(): %v", buf.Err())
		}
		if len(frames) != 3 || !bytes.Equal(frames[0], []byte(f1)) || !bytes.Equal(frames[1], []byte(f2)) || !bytes.Equal(frames[2], []byte(f3)) {
			t.Fatalf("got %d frames, want 3 exact frames", len(frames))
		}
	})
}
