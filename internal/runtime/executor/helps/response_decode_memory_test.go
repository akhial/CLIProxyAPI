package helps

import (
	"bytes"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/klauspost/compress/zstd"
)

func TestDecodeResponseBodyPooledZstdConcurrentAndRepeatedClose(t *testing.T) {
	const (
		goroutines = 24
		rounds     = 16
	)

	plainPayloads := make([][]byte, goroutines)
	wirePayloads := make([][]byte, goroutines)
	for g := range goroutines {
		plain := []byte(fmt.Sprintf("worker=%d payload=%s\n", g, strings.Repeat("stream-delta-", 64)))
		plainPayloads[g] = plain
		wirePayloads[g] = encodeResponseDecodeTestBody(t, "zstd", plain)
	}

	var wg sync.WaitGroup
	errCh := make(chan error, goroutines)

	for g := range goroutines {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			plain := plainPayloads[workerID]
			wire := wirePayloads[workerID]
			for r := range rounds {

				var header http.Header
				if r%2 == 0 {
					header = http.Header{"Content-Encoding": {"zstd"}}
				} else {
					header = http.Header{}
				}

				decoded, errDecode := DecodeResponseBody(io.NopCloser(bytes.NewReader(wire)), header)
				if errDecode != nil {
					errCh <- fmt.Errorf("worker %d round %d DecodeResponseBody: %w", workerID, r, errDecode)
					return
				}

				got, errRead := io.ReadAll(decoded)
				if errRead != nil {
					_ = decoded.Close()
					errCh <- fmt.Errorf("worker %d round %d ReadAll: %w", workerID, r, errRead)
					return
				}
				if !bytes.Equal(got, plain) {
					_ = decoded.Close()
					errCh <- fmt.Errorf("worker %d round %d decoded mismatch: got %d bytes, want %d", workerID, r, len(got), len(plain))
					return
				}

				// Repeated Close calls must be idempotent and never double-pool or corrupt decoders.
				for closeAttempt := range 3 {
					if errClose := decoded.Close(); errClose != nil {
						errCh <- fmt.Errorf("worker %d round %d close #%d: %w", workerID, r, closeAttempt+1, errClose)
						return
					}
				}
			}
		}(g)
	}

	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}

	t.Run("concurrent_close", func(t *testing.T) {
		plain := []byte(strings.Repeat("concurrent-close-check-", 128))
		wire := encodeResponseDecodeTestBody(t, "zstd", plain)

		for _, header := range []http.Header{
			{"Content-Encoding": {"zstd"}},
			{},
		} {
			decoded, errDecode := DecodeResponseBody(io.NopCloser(bytes.NewReader(wire)), header)
			if errDecode != nil {
				t.Fatalf("DecodeResponseBody: %v", errDecode)
			}
			got, errRead := io.ReadAll(decoded)
			if errRead != nil || !bytes.Equal(got, plain) {
				t.Fatalf("ReadAll: err=%v len=%d want=%d", errRead, len(got), len(plain))
			}

			var closeWG sync.WaitGroup
			for range 8 {
				closeWG.Add(1)
				go func() {
					defer closeWG.Done()
					if errClose := decoded.Close(); errClose != nil {
						t.Errorf("concurrent Close error: %v", errClose)
					}
				}()
			}
			closeWG.Wait()

			// Confirm subsequent pooled decode still works cleanly.
			verify, errVerify := DecodeResponseBody(io.NopCloser(bytes.NewReader(wire)), header)
			if errVerify != nil {
				t.Fatalf("subsequent DecodeResponseBody: %v", errVerify)
			}
			gotVerify, errReadVerify := io.ReadAll(verify)
			errCloseVerify := verify.Close()
			if errReadVerify != nil || errCloseVerify != nil || !bytes.Equal(gotVerify, plain) {
				t.Fatalf("subsequent decode failed: read=%v close=%v len=%d", errReadVerify, errCloseVerify, len(gotVerify))
			}
		}
	})
}

func TestDecodeResponseBodyPooledZstdCloseBeforeReadAndSetupError(t *testing.T) {
	plain := []byte(`{"status":"ok"}`)
	wire := encodeResponseDecodeTestBody(t, "zstd", plain)

	// Closing a sniffed response body before any Read must close the underlying body cleanly.
	body := &responseDecodeTestBody{Reader: bytes.NewReader(wire)}
	decoded, errDecode := DecodeResponseBody(body, http.Header{})
	if errDecode != nil {
		t.Fatalf("DecodeResponseBody: %v", errDecode)
	}
	if errClose := decoded.Close(); errClose != nil {
		t.Fatalf("Close before Read: %v", errClose)
	}
	if errClose := decoded.Close(); errClose != nil {
		t.Fatalf("second Close before Read: %v", errClose)
	}
	if body.closeCount < 1 {
		t.Fatalf("underlying body closeCount = %d, want >= 1", body.closeCount)
	}

	// Setup error after acquiring a zstd decoder must close the original body and release the decoder.
	errBody := &responseDecodeTestBody{Reader: bytes.NewReader(wire)}
	if _, errSetup := DecodeResponseBody(errBody, http.Header{"Content-Encoding": {"unsupported, zstd"}}); errSetup == nil {
		t.Fatal("expected error for unsupported outer encoding")
	}
	if errBody.closeCount != 1 {
		t.Fatalf("setup error closeCount = %d, want 1", errBody.closeCount)
	}
}

func TestDecodeResponseBodyPooledZstdRejectsOversizedWindowAndRecovers(t *testing.T) {
	// Zstd frame declaring a 16 MiB window (> maxResponseZstdWindowBytes = 8 MiB).
	oversizedFrame, errHex := hex.DecodeString("28b52ffd0470b900007b226d6f64656c223a226770742d362e312d736f6c227d2a82afeb")
	if errHex != nil {
		t.Fatalf("hex decode: %v", errHex)
	}

	decoded, errDecode := DecodeResponseBody(io.NopCloser(bytes.NewReader(oversizedFrame)), http.Header{"Content-Encoding": {"zstd"}})
	if errDecode != nil {
		t.Fatalf("DecodeResponseBody: %v", errDecode)
	}
	_, errRead := io.ReadAll(decoded)
	if !errors.Is(errRead, zstd.ErrWindowSizeExceeded) {
		_ = decoded.Close()
		t.Fatalf("ReadAll err = %v, want %v", errRead, zstd.ErrWindowSizeExceeded)
	}
	if errClose := decoded.Close(); errClose != nil {
		t.Fatalf("Close after oversized window error: %v", errClose)
	}

	// A pooled decoder returned after an error must still decode valid frames cleanly.
	plain := []byte(`{"message":"recovered after oversized window"}`)
	validWire := encodeResponseDecodeTestBody(t, "zstd", plain)
	next, errNext := DecodeResponseBody(io.NopCloser(bytes.NewReader(validWire)), http.Header{"Content-Encoding": {"zstd"}})
	if errNext != nil {
		t.Fatalf("next DecodeResponseBody: %v", errNext)
	}
	got, errNextRead := io.ReadAll(next)
	errNextClose := next.Close()
	if errNextRead != nil || errNextClose != nil || !bytes.Equal(got, plain) {
		t.Fatalf("recovery decode failed: read=%v close=%v got=%q", errNextRead, errNextClose, got)
	}
}
