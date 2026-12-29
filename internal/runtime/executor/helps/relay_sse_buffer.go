package helps

import (
	"bytes"
	"errors"
)

const (
	// RelaySSEBufferMaxBytes bounds the maximum single SSE frame retained in
	// RelaySSEBuffer, matching StreamScannerBuffer so large media responses
	// pass through while unbounded unterminated streams fail explicitly.
	RelaySSEBufferMaxBytes = StreamScannerBuffer

	// relaySSEBufferShrinkThreshold is the backing-array capacity above which
	// a retained partial tail is copied into a right-sized slice after draining
	// complete frames, releasing the oversized buffer for GC.
	relaySSEBufferShrinkThreshold = 64 << 10
)

// ErrRelaySSEFrameTooLarge is returned via RelaySSEBuffer.Err when a single
// relay frame exceeds the configured buffer limit instead of silently dropping data.
var ErrRelaySSEFrameTooLarge = errors.New("relay SSE frame exceeds maximum buffer size")

var relaySSEPrefixes = [...][]byte{
	[]byte("data:"),
	[]byte("event:"),
	[]byte("id:"),
	[]byte("retry:"),
	[]byte(":"),
}

// RelaySSEBuffer reassembles SSE frames across arbitrary relay chunk boundaries.
// Bare JSON relay messages remain whole, including pretty-printed JSON.
type RelaySSEBuffer struct {
	pending   []byte
	sse       bool
	scan      int
	lineStart int
	maxBytes  int
	err       error
}

// Err returns the first sticky overflow error encountered while buffering frames.
func (b *RelaySSEBuffer) Err() error {
	if b == nil {
		return nil
	}
	return b.err
}

func (b *RelaySSEBuffer) effectiveMaxBytes() int {
	if b.maxBytes > 0 {
		return b.maxBytes
	}
	return RelaySSEBufferMaxBytes
}

func (b *RelaySSEBuffer) failTooLarge() {
	b.err = ErrRelaySSEFrameTooLarge
	b.pending = nil
	b.scan, b.lineStart = 0, 0
}

func matchRelaySSEPrefix(trimmed []byte) (isSSE bool, partialPrefix bool) {
	for _, prefix := range relaySSEPrefixes {
		if bytes.HasPrefix(trimmed, prefix) {
			return true, false
		}
		if bytes.HasPrefix(prefix, trimmed) {
			partialPrefix = true
		}
	}
	return false, partialPrefix
}

// Feed returns complete frames and retains an unfinished SSE frame for the next chunk.
// If a single frame exceeds the buffer limit, Err() becomes ErrRelaySSEFrameTooLarge
// and pending bytes are released immediately.
func (b *RelaySSEBuffer) Feed(chunk []byte) [][]byte {
	if len(chunk) == 0 || b.err != nil {
		return nil
	}
	maxBytes := b.effectiveMaxBytes()

	if !b.sse {
		if len(b.pending)+len(chunk) > maxBytes {
			// Inspect a small prefix without allocating an unbounded buffer.
			probeLen := min(len(chunk), 64)
			probe := make([]byte, 0, len(b.pending)+probeLen)
			probe = append(probe, b.pending...)
			probe = append(probe, chunk[:probeLen]...)
			trimmed := bytes.TrimLeft(probe, " \t\r\n")
			if len(trimmed) == 0 {
				// Trim leading whitespace before classifying, bounding whitespace-only chunks.
				rest := bytes.TrimLeft(chunk, " \t\r\n")
				if len(rest) == 0 {
					b.pending = nil
					return nil
				}
				chunk = rest
				b.pending = nil
				isSSE, partialPrefix := matchRelaySSEPrefix(chunk[:min(len(chunk), 64)])
				if !isSSE {
					if partialPrefix && len(chunk) <= maxBytes {
						b.pending = bytes.Clone(chunk)
						return nil
					}
					b.failTooLarge()
					return nil
				}
				b.sse = true
			} else {
				isSSE, partialPrefix := matchRelaySSEPrefix(trimmed)
				if !isSSE {
					if partialPrefix && len(trimmed) <= maxBytes {
						b.pending = bytes.Clone(trimmed)
						return nil
					}
					b.failTooLarge()
					return nil
				}
				b.sse = true
			}
		} else {
			b.pending = append(b.pending, chunk...)
			chunk = nil
			trimmed := bytes.TrimLeft(b.pending, " \t\r\n")
			if len(trimmed) == 0 {
				return nil
			}
			isSSE, partialPrefix := matchRelaySSEPrefix(trimmed)
			b.sse = isSSE
			if !b.sse {
				if partialPrefix {
					return nil
				}
				return b.Finish()
			}
		}
	}

	var frames [][]byte
	for {
		if len(chunk) > 0 {
			avail := maxBytes - len(b.pending)
			take := chunk
			if len(chunk) > avail {
				if avail <= 0 {
					b.failTooLarge()
					return frames
				}
				nl := bytes.IndexByte(chunk[:avail], '\n')
				if nl < 0 {
					b.failTooLarge()
					return frames
				}
				take = chunk[:nl+1]
			}
			chunk = chunk[len(take):]
			b.pending = append(b.pending, take...)
		}

		origCap := cap(b.pending)
		emitted := false
		for b.scan < len(b.pending) {
			offset := bytes.IndexByte(b.pending[b.scan:], '\n')
			if offset < 0 {
				b.scan = len(b.pending)
				break
			}
			end := b.scan + offset
			blank := end == b.lineStart || (end == b.lineStart+1 && b.pending[b.lineStart] == '\r')
			b.scan, b.lineStart = end+1, end+1
			if blank {
				frames = append(frames, bytes.Clone(b.pending[:end+1]))
				b.pending = b.pending[end+1:]
				b.scan, b.lineStart = 0, 0
				emitted = true
			}
		}
		if len(b.pending) == 0 {
			b.pending = nil
		} else if emitted && origCap > relaySSEBufferShrinkThreshold {
			b.pending = bytes.Clone(b.pending)
		}

		if len(chunk) == 0 {
			break
		}
	}
	return frames
}

// Finish flushes a final frame from relays that omit its trailing blank line.
func (b *RelaySSEBuffer) Finish() [][]byte {
	if b.err != nil || len(b.pending) == 0 {
		b.pending = nil
		b.scan, b.lineStart = 0, 0
		return nil
	}
	frame := b.pending
	b.pending = nil
	b.scan, b.lineStart = 0, 0
	return [][]byte{frame}
}
