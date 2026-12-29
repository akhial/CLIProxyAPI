package middleware

import (
	"bytes"
	"io"
	"net/http"
	"sync"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
)

func TestDeferredRequestBodyCaptureReleasesMemBufAfterSpill(t *testing.T) {
	payload := bytes.Repeat([]byte("Z"), (1<<20)+512*1024)
	logger := logging.NewFileRequestLogger(false, t.TempDir(), "", 10)
	req, errReq := http.NewRequest(http.MethodPost, "http://example.com/v1/responses", io.NopCloser(bytes.NewReader(payload)))
	if errReq != nil {
		t.Fatalf("NewRequest: %v", errReq)
	}
	req.ContentLength = int64(len(payload))
	info := &RequestInfo{}
	capture := attachDeferredRequestBodyCapture(req, logger, info, false, false)
	if capture == nil {
		t.Fatal("expected deferredRequestBodyCapture")
	}
	defer capture.Cleanup()

	readAll, errRead := io.ReadAll(req.Body)
	if errRead != nil {
		t.Fatalf("ReadAll: %v", errRead)
	}
	if !bytes.Equal(readAll, payload) {
		t.Fatalf("read %d bytes, want %d", len(readAll), len(payload))
	}
	if capture.source == nil {
		t.Fatal("expected capture to spill to disk")
	}
	if gotCap := capture.memBuf.Cap(); gotCap != 0 {
		t.Fatalf("memBuf.Cap() after disk spill = %d, want 0 so backing slice is reclaimable", gotCap)
	}

	gotBytes, marker, errBytes := capture.Bytes()
	if errBytes != nil {
		t.Fatalf("capture.Bytes: %v", errBytes)
	}
	if marker != "" {
		t.Fatalf("unexpected status marker: %q", marker)
	}
	if !bytes.Equal(gotBytes, payload) {
		t.Fatalf("captured bytes mismatch: len=%d want=%d", len(gotBytes), len(payload))
	}

	capture.Cleanup()
	if gotCap := capture.memBuf.Cap(); gotCap != 0 {
		t.Fatalf("memBuf.Cap() after Cleanup = %d, want 0", gotCap)
	}
}

func TestReleasingBytesReadCloserConcurrentReadAndClose(t *testing.T) {
	payload := bytes.Repeat([]byte("R"), 128<<10)
	for range 16 {
		rc := &releasingBytesReadCloser{data: append([]byte(nil), payload...)}
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			buf := make([]byte, 4096)
			for {
				_, errRead := rc.Read(buf)
				if errRead == io.EOF {
					return
				}
				if errRead != nil {
					t.Errorf("unexpected Read error: %v", errRead)
					return
				}
			}
		}()
		go func() {
			defer wg.Done()
			if errClose := rc.Close(); errClose != nil {
				t.Errorf("unexpected Close error: %v", errClose)
			}
		}()
		wg.Wait()
		rc.mu.Lock()
		released := rc.data == nil && rc.off == 0
		rc.mu.Unlock()
		if !released {
			t.Fatal("expected releasingBytesReadCloser to release backing slice after concurrent Read/Close")
		}
	}
}
