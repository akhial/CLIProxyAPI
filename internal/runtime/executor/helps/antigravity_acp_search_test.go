package helps

import (
	"sync"
	"testing"
	"time"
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
