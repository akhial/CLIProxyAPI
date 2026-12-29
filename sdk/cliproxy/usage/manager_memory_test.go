package usage

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"
)

type blockingQueueBoundPlugin struct {
	blockID     string
	entered     chan struct{}
	enterOnce   sync.Once
	release     chan struct{}
	releaseOnce sync.Once
	mu          sync.Mutex
	delivered   []string
}

func (p *blockingQueueBoundPlugin) releaseBarrier() {
	p.releaseOnce.Do(func() { close(p.release) })
}

func (p *blockingQueueBoundPlugin) HandleUsage(_ context.Context, record Record) {
	if p.blockID != "" && record.RequestID == p.blockID {
		p.enterOnce.Do(func() { close(p.entered) })
		<-p.release
	}
	p.mu.Lock()
	p.delivered = append(p.delivered, record.RequestID)
	p.mu.Unlock()
}

func (p *blockingQueueBoundPlugin) ids() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.delivered...)
}

func TestManagerRespectsConfiguredBufferBound(t *testing.T) {
	const capacity = 4
	mgr := NewManager(capacity)
	plugin := &blockingQueueBoundPlugin{
		blockID: "rec-0",
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	t.Cleanup(plugin.releaseBarrier)
	t.Cleanup(mgr.Stop)
	mgr.Register(plugin)

	// Block the dispatcher on rec-0 so subsequent publishes accumulate in the queue.
	mgr.Publish(context.Background(), Record{RequestID: "rec-0"})
	select {
	case <-plugin.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for dispatcher to enter plugin")
	}

	// Publish 20 more records while blocked: only the newest `capacity` items
	// must be retained in the bounded queue.
	for i := 1; i <= 20; i++ {
		mgr.Publish(context.Background(), Record{RequestID: fmt.Sprintf("rec-%d", i)})
	}

	mgr.mu.Lock()
	queuedCount := mgr.count
	queueLen := len(mgr.queue)
	dropped := mgr.droppedCount
	mgr.mu.Unlock()

	if queuedCount != capacity {
		t.Fatalf("queued count = %d, want %d", queuedCount, capacity)
	}
	if queueLen > capacity {
		t.Fatalf("queue backing length = %d, want <= %d", queueLen, capacity)
	}
	if dropped != 20-capacity {
		t.Fatalf("droppedCount = %d, want %d", dropped, 20-capacity)
	}

	mgr.Stop()
	plugin.releaseBarrier()

	select {
	case <-mgr.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for manager to drain")
	}

	mgr.mu.Lock()
	idleLen := len(mgr.queue)
	idleCount := mgr.count
	mgr.mu.Unlock()
	if idleLen != 0 || idleCount != 0 {
		t.Fatalf("after drain queue len=%d count=%d, want 0/0", idleLen, idleCount)
	}

	got := plugin.ids()
	want := []string{"rec-0", "rec-17", "rec-18", "rec-19", "rec-20"}
	if len(got) != len(want) {
		t.Fatalf("delivered = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("delivered[%d] = %q, want %q (all=%v)", i, got[i], want[i], got)
		}
	}
}

func TestManagerNonPositiveBufferUsesDefaultBound(t *testing.T) {
	for _, buf := range []int{0, -1, -128} {
		mgr := NewManager(buf)
		t.Cleanup(mgr.Stop)
		if mgr.maxQueue != defaultManagerQueueCapacity {
			t.Fatalf("NewManager(%d).maxQueue = %d, want %d", buf, mgr.maxQueue, defaultManagerQueueCapacity)
		}
		if len(mgr.queue) != 0 || cap(mgr.queue) != 0 {
			t.Fatalf("NewManager(%d) eagerly allocated queue (len=%d cap=%d), want lazy 0/0", buf, len(mgr.queue), cap(mgr.queue))
		}
	}
}

type usageSinkRecorder struct {
	mu             sync.Mutex
	ids            []string
	stateOnlyCount int
}

func (s *usageSinkRecorder) HandleUsage(_ context.Context, rec Record) {
	s.mu.Lock()
	s.ids = append(s.ids, rec.RequestID)
	if rec.Fail.StateOnly {
		s.stateOnlyCount++
	}
	s.mu.Unlock()
}

func TestManagerQueueSinkNeverDropsStateOnlyUnderPluginOverflow(t *testing.T) {
	const capacity = 4
	mgr := NewManager(capacity)
	plugin := &blockingQueueBoundPlugin{
		blockID: "rec-0",
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	t.Cleanup(plugin.releaseBarrier)
	t.Cleanup(mgr.Stop)
	mgr.Register(plugin)

	sink := &usageSinkRecorder{}
	mgr.SetQueueSink(sink)

	// Block the dispatcher on rec-0 inside the slow plugin.
	mgr.Publish(context.Background(), Record{RequestID: "rec-0"})
	select {
	case <-plugin.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for dispatcher to enter plugin")
	}

	// Overflow the bounded plugin queue while interleaving StateOnly feedback records.
	const totalExtra = 20
	wantStateOnly := 0
	for i := 1; i <= totalExtra; i++ {
		stateOnly := i%2 == 0
		if stateOnly {
			wantStateOnly++
		}
		mgr.Publish(context.Background(), Record{
			RequestID: fmt.Sprintf("rec-%d", i),
			Fail:      Failure{StateOnly: stateOnly},
		})
	}

	mgr.Stop()
	plugin.releaseBarrier()

	select {
	case <-mgr.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for manager to drain")
	}

	sink.mu.Lock()
	gotSinkCount := len(sink.ids)
	gotStateOnly := sink.stateOnlyCount
	sink.mu.Unlock()

	if gotSinkCount != totalExtra+1 {
		t.Fatalf("queueSink received %d records, want all %d without drops", gotSinkCount, totalExtra+1)
	}
	if gotStateOnly != wantStateOnly {
		t.Fatalf("queueSink received %d StateOnly records, want %d", gotStateOnly, wantStateOnly)
	}
	if gotPlugin := plugin.ids(); len(gotPlugin) != capacity+1 {
		t.Fatalf("plugin delivered %d records (%v), want bounded %d", len(gotPlugin), gotPlugin, capacity+1)
	}
}
