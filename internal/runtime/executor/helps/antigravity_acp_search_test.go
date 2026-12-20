package helps

import (
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func TestACPSearchAuthorization(t *testing.T) {
	c := newACPSessionCorrelator()
	now := time.Unix(1000, 0)
	c.nowFunc = func() time.Time { return now }
	for _, session := range []string{"expired", "live"} {
		pushPendingLocked(c.searches, "query", acpPendingSession{sessionID: session, expiresAt: now.Add(acpPendingPromptTTL)}, now)
		now = now.Add(acpPendingPromptTTL/2 + time.Second)
	}
	if !c.hasSearch("query") || !c.hasSearch("query") {
		t.Fatal("validation consumed a pending search")
	}
	var wg sync.WaitGroup
	results := make(chan string, 8)
	for range cap(results) {
		wg.Go(func() { results <- c.takeSearch("query") })
	}
	wg.Wait()
	close(results)
	successes := 0
	for id := range results {
		if id == "live" {
			successes++
		} else if id != "" {
			t.Fatalf("accepted expired session %q", id)
		}
	}
	if successes != 1 || c.hasSearch("query") {
		t.Fatalf("search granted %d times", successes)
	}
}

func TestRecordAntigravityACPSearchCallsDetachesSessionID(t *testing.T) {
	origCorrelator := defaultACPSessionCorrelator
	defaultACPSessionCorrelator = newACPSessionCorrelator()
	t.Cleanup(func() {
		defaultACPSessionCorrelator = origCorrelator
	})

	const (
		caller      = "worker-search-pinning"
		wantSession = "session-zero-copy-search-1234567890"
		query       = "weather forecast"
		domain      = "example.org"
	)

	reqBuf := []byte(`{"requestType":"agent","request":{"sessionId":"` + wantSession + `","tools":[{"functionDeclarations":[{"name":"search_web"}]}]},"padding":"` + strings.Repeat("r", 4096) + `"}`)
	respBuf := []byte(`{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"search_web","args":{"query":"` + query + `","domain":"` + domain + `"}}}]}}],"padding":"` + strings.Repeat("s", 4096) + `"}`)

	if !stringAliasesBytes(ojson.NewDoc(reqBuf).Get("request.sessionId").String(), reqBuf) {
		t.Fatal("test setup: expected ojson.NewDoc sessionId to alias reqBuf")
	}

	opts := executor.Options{
		Metadata: map[string]any{executor.CallerScopeMetadataKey: caller},
	}
	RecordAntigravityACPSearchCalls(opts, reqBuf, respBuf)

	// Overwrite both request and response buffers in place.
	for i := range reqBuf {
		reqBuf[i] = 'X'
	}
	for i := range respBuf {
		respBuf[i] = 'Y'
	}

	key := acpPromptKey(caller, query+" site:"+domain)
	defaultACPSessionCorrelator.mu.Lock()
	entries := append([]acpPendingSession(nil), defaultACPSessionCorrelator.searches[key]...)
	defaultACPSessionCorrelator.mu.Unlock()
	if len(entries) != 1 {
		t.Fatalf("stored search entries = %d, want 1", len(entries))
	}
	if entries[0].sessionID != wantSession {
		t.Fatalf("stored sessionID = %q, want %q", entries[0].sessionID, wantSession)
	}
	if stringAliasesBytes(entries[0].sessionID, reqBuf) {
		t.Fatal("stored search sessionID aliases original request buffer")
	}

	if got := defaultACPSessionCorrelator.takeSearch(key); got != wantSession {
		t.Fatalf("takeSearch() = %q, want %q", got, wantSession)
	}
}
