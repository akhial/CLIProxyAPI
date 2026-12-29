package cliproxy

import (
	"container/list"
	"net/http"
	"strings"
	"sync"

	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/proxyutil"
	log "github.com/sirupsen/logrus"
)

// defaultRoundTripperCacheCapacity bounds the number of cached proxy transports
// retained by defaultRoundTripperProvider.
const defaultRoundTripperCacheCapacity = 128

type rtCacheEntry struct {
	key string
	rt  http.RoundTripper
}

// defaultRoundTripperProvider returns a per-auth HTTP RoundTripper based on
// the Auth.ProxyURL value. It caches transports per proxy URL string using a
// bounded LRU and closes idle connections on evicted transports.
type defaultRoundTripperProvider struct {
	mu       sync.Mutex
	capacity int
	order    *list.List
	cache    map[string]*list.Element
}

func newDefaultRoundTripperProvider() *defaultRoundTripperProvider {
	return &defaultRoundTripperProvider{
		capacity: defaultRoundTripperCacheCapacity,
		order:    list.New(),
		cache:    make(map[string]*list.Element),
	}
}

// RoundTripperFor implements coreauth.RoundTripperProvider.
func (p *defaultRoundTripperProvider) RoundTripperFor(auth *coreauth.Auth) http.RoundTripper {
	if auth == nil {
		return nil
	}
	proxyStr := strings.TrimSpace(auth.ProxyURL)
	if proxyStr == "" {
		return nil
	}
	p.mu.Lock()
	if elem, ok := p.cache[proxyStr]; ok {
		p.order.MoveToFront(elem)
		rt := elem.Value.(*rtCacheEntry).rt
		p.mu.Unlock()
		return rt
	}
	p.mu.Unlock()

	transport, _, errBuild := proxyutil.BuildHTTPTransport(proxyStr)
	if errBuild != nil {
		log.Errorf("%v", errBuild)
		return nil
	}
	if transport == nil {
		return nil
	}

	var toClose []http.RoundTripper
	p.mu.Lock()
	if p.cache == nil {
		p.cache = make(map[string]*list.Element)
	}
	if p.order == nil {
		p.order = list.New()
	}
	if p.capacity <= 0 {
		p.capacity = defaultRoundTripperCacheCapacity
	}
	if elem, ok := p.cache[proxyStr]; ok {
		p.order.MoveToFront(elem)
		existing := elem.Value.(*rtCacheEntry).rt
		p.mu.Unlock()
		transport.CloseIdleConnections()
		return existing
	}
	p.cache[proxyStr] = p.order.PushFront(&rtCacheEntry{key: proxyStr, rt: transport})
	for p.order.Len() > p.capacity {
		oldest := p.order.Back()
		if oldest == nil {
			break
		}
		p.order.Remove(oldest)
		entry := oldest.Value.(*rtCacheEntry)
		delete(p.cache, entry.key)
		toClose = append(toClose, entry.rt)
	}
	p.mu.Unlock()

	for _, rt := range toClose {
		if closer, ok := rt.(interface{ CloseIdleConnections() }); ok {
			closer.CloseIdleConnections()
		}
	}
	return transport
}
