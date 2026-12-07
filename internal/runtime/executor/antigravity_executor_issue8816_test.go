package executor

import (
	"context"
	"io"

	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

type issue8816PartialReadCloser struct {
	data []byte
	pos  int
	err  error
}

func (r *issue8816PartialReadCloser) Read(p []byte) (int, error) {
	if r.pos < len(r.data) {
		n := copy(p, r.data[r.pos:])
		r.pos += n
		return n, nil
	}
	return 0, r.err
}

func (*issue8816PartialReadCloser) Close() error { return nil }

type issue8816StreamResultHook struct {
	cliproxyauth.NoopHook
	resultCh chan cliproxyauth.Result
}

func (h *issue8816StreamResultHook) OnResult(_ context.Context, res cliproxyauth.Result) {
	select {
	case h.resultCh <- res:
	default:
	}
}

type issue8816GatedStreamBody struct {
	firstFrame  []byte
	secondFrame []byte
	release     <-chan struct{}
	step        int
}

func (b *issue8816GatedStreamBody) Read(p []byte) (int, error) {
	switch b.step {
	case 0:
		b.step = 1
		return copy(p, b.firstFrame), nil
	case 1:
		<-b.release
		b.step = 2
		return copy(p, b.secondFrame), nil
	default:
		return 0, io.EOF
	}
}

func (*issue8816GatedStreamBody) Close() error { return nil }
