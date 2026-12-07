package executor

import (
	"context"
	"io"
	"sync/atomic"
	"time"

	homekv "github.com/router-for-me/CLIProxyAPI/v8/internal/home"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func newIssue7786TestAuth(id string) *cliproxyauth.Auth {
	return &cliproxyauth.Auth{
		ID:       id,
		Provider: "antigravity",
		Metadata: map[string]any{
			"access_token":  "token-" + id,
			"refresh_token": "refresh-" + id,
			"project_id":    "project-1",
			"expired":       time.Now().Add(time.Hour).Format(time.RFC3339),
		},
	}
}

type trackingLimitBody struct {
	prefix    []byte
	totalSize int
	pos       int
	bytesRead atomic.Int64
	closed    atomic.Bool
}

func (b *trackingLimitBody) Read(p []byte) (int, error) {
	if b.pos >= b.totalSize {
		return 0, io.EOF
	}
	remaining := b.totalSize - b.pos
	n := len(p)
	if n > remaining {
		n = remaining
	}
	for i := 0; i < n; i++ {
		idx := b.pos + i
		if idx < len(b.prefix) {
			p[i] = b.prefix[idx]
		} else {
			p[i] = 'a'
		}
	}
	b.pos += n
	b.bytesRead.Add(int64(n))
	return n, nil
}

func (b *trackingLimitBody) Close() error {
	b.closed.Store(true)
	return nil
}

type hookedKVClient struct {
	*fakeAntigravityKVClient
	onSet func(key string)
}

func (c *hookedKVClient) KVSet(ctx context.Context, key string, value []byte, opts homekv.KVSetOptions) (bool, error) {
	if c.onSet != nil {
		c.onSet(key)
	}
	return c.fakeAntigravityKVClient.KVSet(ctx, key, value, opts)
}
