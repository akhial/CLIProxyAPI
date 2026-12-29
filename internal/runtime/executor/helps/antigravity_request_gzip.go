package helps

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
)

var antigravityGzipWriterPool = sync.Pool{
	New: func() any {
		return gzip.NewWriter(io.Discard)
	},
}

// AntigravityGzipTransport compresses replayable generation requests only. The original
// request is never mutated, so a 415 can replay exactly the original payload and headers.
type AntigravityGzipTransport struct {
	Base     http.RoundTripper
	MinBytes int
}

func (rt AntigravityGzipTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	base := rt.Base
	if base == nil {
		base = http.DefaultTransport
	}
	const maxBytes = 128 << 20
	path := req.URL.Path
	if rt.MinBytes < 0 || req.Method != http.MethodPost || !(strings.HasSuffix(path, ":generateContent") || strings.HasSuffix(path, ":streamGenerateContent")) || req.Header.Get("Content-Encoding") != "" || req.GetBody == nil || req.ContentLength <= 0 || req.ContentLength > maxBytes || req.ContentLength < int64(rt.MinBytes) {
		return base.RoundTrip(req)
	}
	reader, err := req.GetBody()
	if err != nil {
		return base.RoundTrip(req)
	}
	var buf bytes.Buffer
	if growHint := int(min(req.ContentLength/2, 4<<20)); growHint > 0 {
		buf.Grow(growHint)
	}
	zw, _ := antigravityGzipWriterPool.Get().(*gzip.Writer)
	if zw == nil {
		zw = gzip.NewWriter(&buf)
	} else {
		zw.Reset(&buf)
	}
	n, errCopy := io.Copy(zw, io.LimitReader(reader, maxBytes+1))
	errClose := zw.Close()
	zw.Reset(io.Discard)
	if errCopy == nil && errClose == nil {
		antigravityGzipWriterPool.Put(zw)
	}
	errBodyClose := reader.Close()
	if errCopy != nil || errClose != nil || errBodyClose != nil || n != req.ContentLength || int64(buf.Len())*16 > n*15 {
		return base.RoundTrip(req)
	}
	compressedBytes := buf.Bytes()
	compressed := req.Clone(req.Context())
	compressed.Header.Set("Content-Encoding", "gzip")
	compressed.Header.Del("Content-Length")
	compressed.ContentLength = int64(len(compressedBytes))
	// Wrap the compressed upload in streamUpload and an atomic replay holder so
	// real net/http transports (which retain a private shallow copy of the
	// request until response EOF) release compressedBytes upon upload EOF and
	// RoundTrip return without mutating transport-owned request fields.
	rawGetBody := func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(compressedBytes)), nil
	}
	var replay atomic.Pointer[func() (io.ReadCloser, error)]
	replay.Store(&rawGetBody)
	defer replay.Store(nil)
	compressed.GetBody = func() (io.ReadCloser, error) {
		get := replay.Load()
		if get == nil {
			return nil, io.ErrClosedPipe
		}
		body, errGet := (*get)()
		if errGet != nil {
			return nil, errGet
		}
		return newStreamUpload(body), nil
	}
	compressed.Body = newStreamUpload(io.NopCloser(bytes.NewReader(compressedBytes)))
	resp, err := base.RoundTrip(compressed)
	if err == nil && resp.StatusCode == http.StatusUnsupportedMediaType && req.Context().Err() == nil {
		_ = resp.Body.Close()
		return base.RoundTrip(req)
	}
	if req.Body != nil {
		_ = req.Body.Close()
	}
	return resp, err
}
