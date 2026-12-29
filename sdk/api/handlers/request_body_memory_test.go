package handlers

import (
	"bytes"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestReadAllWithContentLengthHintLargeExactAvoidsDoubling(t *testing.T) {
	const payloadSize = 10 << 20 // 10 MiB (> 4 MiB prealloc cap, <= 64 MiB verified grow cap)
	payload := bytes.Repeat([]byte("M"), payloadSize)

	got, errRead := readAllWithContentLengthHint(bytes.NewReader(payload), int64(len(payload)), 0)
	if errRead != nil {
		t.Fatalf("readAllWithContentLengthHint: %v", errRead)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("got %d bytes, want %d bytes", len(got), len(payload))
	}
	if cap(got) != payloadSize+1 {
		t.Fatalf("cap(got) = %d, want exact %d (no doubling over-allocation)", cap(got), payloadSize+1)
	}

	res := testing.Benchmark(func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			out, errBench := readAllWithContentLengthHint(bytes.NewReader(payload), int64(len(payload)), 0)
			if errBench != nil || len(out) != len(payload) {
				b.Fatalf("read failed: len=%d err=%v", len(out), errBench)
			}
		}
	})
	// Expect at most initial 4 MiB buffer + exact 10 MiB target growth + small overhead.
	maxExpected := int64(maxRequestBodyPreallocBytes + payloadSize + (256 << 10))
	if res.AllocedBytesPerOp() > maxExpected {
		t.Fatalf("readAllWithContentLengthHint allocated %d B/op for 10 MiB payload, want <= %d", res.AllocedBytesPerOp(), maxExpected)
	}
}

func TestReadAllWithContentLengthHintSpoofedLargeHeaderCappedAt4MiB(t *testing.T) {
	tiny := []byte(`{"model":"gemini-2.5-pro","contents":[]}`)
	const spoofedLength = 32 << 20

	got, errRead := readAllWithContentLengthHint(bytes.NewReader(tiny), spoofedLength, 0)
	if errRead != nil {
		t.Fatalf("readAllWithContentLengthHint: %v", errRead)
	}
	if !bytes.Equal(got, tiny) {
		t.Fatalf("got %q, want %q", got, tiny)
	}
	if cap(got) > maxRequestBodyPreallocBytes {
		t.Fatalf("spoofed Content-Length caused cap(got)=%d, want <= %d", cap(got), maxRequestBodyPreallocBytes)
	}

	res := testing.Benchmark(func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			out, errBench := readAllWithContentLengthHint(bytes.NewReader(tiny), spoofedLength, 0)
			if errBench != nil || len(out) != len(tiny) {
				b.Fatalf("read failed: len=%d err=%v", len(out), errBench)
			}
		}
	})
	maxExpected := int64(maxRequestBodyPreallocBytes + (256 << 10))
	if res.AllocedBytesPerOp() > maxExpected {
		t.Fatalf("spoofed Content-Length allocated %d B/op, want <= %d", res.AllocedBytesPerOp(), maxExpected)
	}
}

func TestReadAllWithContentLengthHintLargeMaxBytesError(t *testing.T) {
	const limit = 5 << 20
	oversized := bytes.Repeat([]byte("Z"), 6<<20)

	rec := httptest.NewRecorder()
	limited := http.MaxBytesReader(rec, &nopReadCloser{Reader: bytes.NewReader(oversized)}, limit)
	defer func() {
		if errClose := limited.Close(); errClose != nil {
			t.Errorf("close limited reader: %v", errClose)
		}
	}()

	_, errRead := readAllWithContentLengthHint(limited, limit, limit)
	if errRead == nil {
		t.Fatal("expected *http.MaxBytesError for oversized body")
	}
	var maxBytesErr *http.MaxBytesError
	if !errors.As(errRead, &maxBytesErr) {
		t.Fatalf("error = %v (%T), want *http.MaxBytesError", errRead, errRead)
	}
	if maxBytesErr.Limit != limit {
		t.Fatalf("MaxBytesError.Limit = %d, want %d", maxBytesErr.Limit, limit)
	}
}

func TestReadAllWithContentLengthHintLargeBodyExceedingHintReadsCompletely(t *testing.T) {
	const hint = 5 << 20
	full := bytes.Repeat([]byte("Q"), 6<<20)

	got, errRead := readAllWithContentLengthHint(bytes.NewReader(full), hint, 0)
	if errRead != nil {
		t.Fatalf("readAllWithContentLengthHint: %v", errRead)
	}
	if !bytes.Equal(got, full) {
		t.Fatalf("got %d bytes, want %d bytes", len(got), len(full))
	}
}

type nopReadCloser struct {
	*bytes.Reader
}

func (n *nopReadCloser) Close() error { return nil }
