package logging

import (
	"bytes"
	"fmt"
	"io"
	"runtime"
	"testing"
	"time"
)

type memoryTestDeferredRenderer struct {
	payload []byte
}

func (r memoryTestDeferredRenderer) Render() []byte { return r.payload }

func (r memoryTestDeferredRenderer) WriteTo(w io.Writer) (int64, error) {
	n, errWrite := w.Write(r.payload)
	return int64(n), errWrite
}

func TestDeferredAPICaptureTruncatesLargeUpstreamBody(t *testing.T) {
	largePayload := bytes.Repeat([]byte("A"), 4<<20) // 4 MiB (> 512 KiB cap)

	t.Run("RecordRequest_truncates_at_cap_and_exhausts_budget", func(t *testing.T) {
		capture := NewDeferredAPICapture()
		defer capture.Close()

		var firstCaptured []byte
		var firstEmpty, firstTruncated bool
		_, bytesUsed, ok := capture.RecordRequest(largePayload, func(_ int, _ time.Time, capturedBody []byte, bodyEmpty, bodyTruncated bool) DeferredAPIRequest {
			firstCaptured = capturedBody
			firstEmpty = bodyEmpty
			firstTruncated = bodyTruncated
			return func() []byte { return capturedBody }
		})
		if !ok {
			t.Fatal("first RecordRequest returned ok=false")
		}
		if bytesUsed != MaxDeferredAPIRequestBodyBytes {
			t.Fatalf("bytesUsed = %d, want %d", bytesUsed, MaxDeferredAPIRequestBodyBytes)
		}
		if len(firstCaptured) != MaxDeferredAPIRequestBodyBytes || cap(firstCaptured) != MaxDeferredAPIRequestBodyBytes {
			t.Fatalf("captured body len=%d cap=%d, want %d", len(firstCaptured), cap(firstCaptured), MaxDeferredAPIRequestBodyBytes)
		}
		if firstEmpty || !firstTruncated {
			t.Fatalf("firstEmpty=%v firstTruncated=%v, want false/true", firstEmpty, firstTruncated)
		}
		if !bytes.Equal(firstCaptured, largePayload[:MaxDeferredAPIRequestBodyBytes]) {
			t.Fatal("captured prefix does not match input prefix")
		}

		var secondCaptured []byte
		var secondEmpty, secondTruncated bool
		_, bytesUsed2, ok2 := capture.RecordRequest([]byte(`{"retry":2}`), func(_ int, _ time.Time, capturedBody []byte, bodyEmpty, bodyTruncated bool) DeferredAPIRequest {
			secondCaptured = capturedBody
			secondEmpty = bodyEmpty
			secondTruncated = bodyTruncated
			return func() []byte { return capturedBody }
		})
		if !ok2 {
			t.Fatal("second RecordRequest returned ok=false")
		}
		if bytesUsed2 != MaxDeferredAPIRequestBodyBytes {
			t.Fatalf("second bytesUsed = %d, want %d", bytesUsed2, MaxDeferredAPIRequestBodyBytes)
		}
		if len(secondCaptured) != 0 || secondEmpty || !secondTruncated {
			t.Fatalf("second capture len=%d empty=%v truncated=%v, want 0/false/true", len(secondCaptured), secondEmpty, secondTruncated)
		}
	})

	t.Run("RecordRequestRenderer_bounds_allocations_for_large_payload", func(t *testing.T) {
		const iterations = 16
		runtime.GC()
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)

		for range iterations {
			capture := NewDeferredAPICapture()
			var gotTruncated bool
			var gotLen int
			_, bytesUsed, ok := capture.RecordRequestRenderer(largePayload, func(_ int, _ time.Time, capturedBody []byte, _ bool, bodyTruncated bool) DeferredAPIRequestRenderer {
				gotLen = len(capturedBody)
				gotTruncated = bodyTruncated
				return memoryTestDeferredRenderer{payload: capturedBody}
			})
			if !ok || bytesUsed != MaxDeferredAPIRequestBodyBytes || gotLen != MaxDeferredAPIRequestBodyBytes || !gotTruncated {
				capture.Close()
				t.Fatalf("ok=%v bytesUsed=%d gotLen=%d truncated=%v", ok, bytesUsed, gotLen, gotTruncated)
			}
			capture.Close()
			if !capture.IsClosed() || capture.HasRequests() {
				t.Fatal("Close did not release capture state")
			}
		}

		runtime.ReadMemStats(&after)
		avgAlloc := (after.TotalAlloc - before.TotalAlloc) / iterations
		const maxAvgAlloc = uint64(MaxDeferredAPIRequestBodyBytes) + (256 << 10)
		if avgAlloc > maxAvgAlloc {
			t.Fatalf("average allocation per 4 MiB RecordRequestRenderer = %d bytes, want <= %d", avgAlloc, maxAvgAlloc)
		}
	})

	t.Run("RecordRequestRendererFromWriterTo_truncates_at_cap", func(t *testing.T) {
		capture := NewDeferredAPICapture()
		defer capture.Close()

		reader := bytes.NewReader(largePayload)
		var gotLen int
		var gotEmpty, gotTruncated bool
		_, bytesUsed, ok := capture.RecordRequestRendererFromWriterTo(len(largePayload), reader, func(index int, _ time.Time, capturedBody []byte, bodyEmpty, bodyTruncated bool) DeferredAPIRequestRenderer {
			gotLen = len(capturedBody)
			gotEmpty = bodyEmpty
			gotTruncated = bodyTruncated
			return memoryTestDeferredRenderer{
				payload: []byte(fmt.Sprintf("attempt=%d len=%d truncated=%t", index, len(capturedBody), bodyTruncated)),
			}
		})
		if !ok || bytesUsed != MaxDeferredAPIRequestBodyBytes || gotLen != MaxDeferredAPIRequestBodyBytes || gotEmpty || !gotTruncated {
			t.Fatalf("ok=%v bytesUsed=%d gotLen=%d empty=%v truncated=%v", ok, bytesUsed, gotLen, gotEmpty, gotTruncated)
		}
		rendered := string(capture.RenderAPIRequests())
		want := fmt.Sprintf("attempt=1 len=%d truncated=true", MaxDeferredAPIRequestBodyBytes)
		if rendered != want {
			t.Fatalf("rendered = %q, want %q", rendered, want)
		}
	})
}
