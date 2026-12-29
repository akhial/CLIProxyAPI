package helps

import (
	"bufio"
	"compress/flate"
	"compress/gzip"
	"compress/zlib"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"

	"github.com/andybalholm/brotli"
	"github.com/klauspost/compress/zstd"
	log "github.com/sirupsen/logrus"
)

type compositeReadCloser struct {
	io.Reader
	closers []func() error
}

func (c *compositeReadCloser) Close() error {
	var firstErr error
	for i := range c.closers {
		if c.closers[i] == nil {
			continue
		}
		if errClose := c.closers[i](); errClose != nil && firstErr == nil {
			firstErr = errClose
		}
	}
	return firstErr
}

// peekableBody wraps a bufio.Reader around the original ReadCloser so that
// magic bytes can be inspected without consuming them from the stream.
type peekableBody struct {
	*bufio.Reader
	closer io.Closer
}

func (p *peekableBody) Close() error {
	return p.closer.Close()
}

// DecodeResponseBody decodes declared encodings in reverse order, or sniffs gzip/zstd without a header.
// Closing the returned body also closes all decoders and the original body, including on setup errors.
func DecodeResponseBody(body io.ReadCloser, header http.Header) (io.ReadCloser, error) {
	contentEncoding := strings.Join(header.Values("Content-Encoding"), ",")
	if body == nil {
		return nil, fmt.Errorf("response body is nil")
	}
	if contentEncoding == "" {
		// No Content-Encoding header.  Attempt best-effort magic-byte detection to
		// handle misbehaving upstreams that compress without setting the header.
		// Only gzip (1f 8b) and zstd (28 b5 2f fd) have reliable magic sequences;
		// br and deflate have none and are left as-is.
		// The bufio wrapper preserves unread bytes so callers always see the full
		// stream regardless of whether decompression was applied.
		// Detection waits for the first Read: a streaming upstream may send headers long
		// before its first byte, and peeking here would block the caller until then.
		return &sniffedResponseBody{body: &peekableBody{Reader: bufio.NewReader(body), closer: body}}, nil
	}
	encodings := strings.Split(contentEncoding, ",")
	reader := io.Reader(body)
	decoderClosers := make([]func() error, 0, len(encodings))
	cleanup := func() {
		for i := len(decoderClosers) - 1; i >= 0; i-- {
			if errClose := decoderClosers[i](); errClose != nil {
				log.Errorf("response decoder: close decoder error: %v", errClose)
			}
		}
		if errClose := body.Close(); errClose != nil {
			log.Errorf("response decoder: close body error: %v", errClose)
		}
	}
	for index := len(encodings) - 1; index >= 0; index-- {
		encoding := strings.TrimSpace(strings.ToLower(encodings[index]))
		switch encoding {
		case "", "identity":
			continue
		case "gzip":
			gzipReader, errGzip := gzip.NewReader(reader)
			if errGzip != nil {
				cleanup()
				return nil, fmt.Errorf("failed to create gzip reader: %w", errGzip)
			}
			reader = gzipReader
			decoderClosers = append(decoderClosers, gzipReader.Close)
		case "deflate":
			deflateReader, errDeflate := newResponseDeflateReader(reader)
			if errDeflate != nil {
				cleanup()
				return nil, errDeflate
			}
			reader = deflateReader
			decoderClosers = append(decoderClosers, deflateReader.Close)
		case "br":
			reader = brotli.NewReader(reader)
		case "zstd":
			decoder, errZstd := acquireResponseZstdReader(reader)
			if errZstd != nil {
				cleanup()
				return nil, fmt.Errorf("failed to create zstd reader: %w", errZstd)
			}
			reader = decoder
			decoderClosers = append(decoderClosers, decoder.Close)
		default:
			cleanup()
			return nil, fmt.Errorf("unsupported content encoding %q", encoding)
		}
	}
	if len(decoderClosers) == 0 && reader == body {
		return body, nil
	}
	closers := make([]func() error, 0, len(decoderClosers)+1)
	// Close the underlying body first to unblock any in-flight Read before releasing pooled decoders.
	closers = append(closers, body.Close)
	for index := len(decoderClosers) - 1; index >= 0; index-- {
		closers = append(closers, decoderClosers[index])
	}
	return &compositeReadCloser{Reader: reader, closers: closers}, nil
}

func newResponseDeflateReader(reader io.Reader) (io.ReadCloser, error) {
	buffered := bufio.NewReader(reader)
	header, errPeek := buffered.Peek(2)
	if errPeek == nil && isZlibHeader(header) {
		zlibReader, errZlib := zlib.NewReader(buffered)
		if errZlib != nil {
			return nil, fmt.Errorf("failed to create zlib deflate reader: %w", errZlib)
		}
		return zlibReader, nil
	}
	return flate.NewReader(buffered), nil
}

func isZlibHeader(header []byte) bool {
	if len(header) < 2 {
		return false
	}
	cmf, flg := header[0], header[1]
	return cmf&0x0f == 8 && cmf>>4 <= 7 && (uint16(cmf)<<8|uint16(flg))%31 == 0
}

const maxResponseZstdWindowBytes = 8 << 20 // 8 MiB: covers every zstd level up to 19

// responseZstdDecoderPool reuses synchronous low-memory zstd decoders across upstream responses
// so each active stream avoids allocating multi-megabyte default decoder windows and workers.
var responseZstdDecoderPool = sync.Pool{
	New: func() any {
		decoder, errNewReader := zstd.NewReader(
			nil,
			zstd.WithDecoderLowmem(true),
			zstd.WithDecoderConcurrency(1),
			zstd.WithDecoderMaxWindow(maxResponseZstdWindowBytes),
		)
		if errNewReader != nil {
			log.Errorf("response decoder: create pooled zstd decoder error: %v", errNewReader)
			return nil
		}
		return decoder
	},
}

type pooledZstdReader struct {
	mu      sync.Mutex
	decoder *zstd.Decoder
}

func (r *pooledZstdReader) Read(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.decoder == nil {
		return 0, io.ErrClosedPipe
	}
	return r.decoder.Read(p)
}

// Close detaches the upstream reader and returns the decoder to responseZstdDecoderPool at most once.
func (r *pooledZstdReader) Close() error {
	r.mu.Lock()
	decoder := r.decoder
	r.decoder = nil
	r.mu.Unlock()
	if decoder == nil {
		return nil
	}
	if errReset := decoder.Reset(nil); errReset != nil {
		decoder.Close()
		return nil
	}
	responseZstdDecoderPool.Put(decoder)
	return nil
}

// acquireResponseZstdReader takes a pooled synchronous low-memory zstd decoder and resets it to reader.
func acquireResponseZstdReader(reader io.Reader) (*pooledZstdReader, error) {
	decoder, _ := responseZstdDecoderPool.Get().(*zstd.Decoder)
	if decoder == nil {
		var errNewReader error
		decoder, errNewReader = zstd.NewReader(
			reader,
			zstd.WithDecoderLowmem(true),
			zstd.WithDecoderConcurrency(1),
			zstd.WithDecoderMaxWindow(maxResponseZstdWindowBytes),
		)
		if errNewReader != nil {
			return nil, errNewReader
		}
		return &pooledZstdReader{decoder: decoder}, nil
	}
	if errReset := decoder.Reset(reader); errReset != nil {
		decoder.Close()
		return nil, errReset
	}
	return &pooledZstdReader{decoder: decoder}, nil
}

// sniffedResponseBody decodes a body that arrived without Content-Encoding but starts with
// gzip or zstd magic bytes. Detection runs on the first Read and waits for more than one byte
// only when the first byte can start a gzip or zstd frame.
type sniffedResponseBody struct {
	body    *peekableBody
	once    sync.Once
	mu      sync.Mutex
	reader  io.Reader
	decoder func() error
	closed  bool
	err     error
}

func (s *sniffedResponseBody) detect() {
	reader := io.Reader(s.body)
	var closeDecoder func() error
	defer func() {
		var leakCloser func() error
		s.mu.Lock()
		if s.closed {
			leakCloser = closeDecoder
		} else {
			s.reader, s.decoder = reader, closeDecoder
		}
		s.mu.Unlock()
		if leakCloser != nil {
			if errClose := leakCloser(); errClose != nil {
				log.Errorf("response decoder: close leaked sniffed decoder error: %v", errClose)
			}
		}
	}()
	first, _ := s.body.Peek(1)
	if len(first) == 0 || (first[0] != 0x1f && first[0] != 0x28) {
		return
	}
	magic, errPeek := s.body.Peek(4)
	if errPeek != nil && !(errPeek == io.EOF && len(magic) >= 2) {
		return
	}
	switch {
	case len(magic) >= 2 && magic[0] == 0x1f && magic[1] == 0x8b:
		gzipReader, errGzip := gzip.NewReader(s.body)
		if errGzip != nil {
			s.err = fmt.Errorf("magic-byte gzip: failed to create reader: %w", errGzip)
			return
		}
		reader, closeDecoder = gzipReader, gzipReader.Close
	case len(magic) >= 4 && magic[0] == 0x28 && magic[1] == 0xb5 && magic[2] == 0x2f && magic[3] == 0xfd:
		decoder, errZstd := acquireResponseZstdReader(s.body)
		if errZstd != nil {
			s.err = fmt.Errorf("magic-byte zstd: failed to create reader: %w", errZstd)
			return
		}
		reader, closeDecoder = decoder, decoder.Close
	}
}

func (s *sniffedResponseBody) Read(p []byte) (int, error) {
	s.once.Do(s.detect)
	if s.err != nil {
		return 0, s.err
	}
	s.mu.Lock()
	reader := s.reader
	s.mu.Unlock()
	if reader == nil {
		return 0, io.ErrClosedPipe
	}
	return reader.Read(p)
}

func (s *sniffedResponseBody) Close() error {
	errClose := s.body.Close()
	s.mu.Lock()
	s.closed = true
	closeDecoder := s.decoder
	s.decoder = nil
	s.reader = nil
	s.mu.Unlock()
	var errDecoder error
	if closeDecoder != nil {
		errDecoder = closeDecoder()
	}
	if errClose != nil {
		return errClose
	}
	return errDecoder
}
