package runner

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"cloud-runner/internal/config"
)

// With a wide prep pool, no more than cfg.Parallel HCP runs may be in flight.
func TestWithRunSlotCapsConcurrentRuns(t *testing.T) {
	const slots, workers = 3, 20
	r := newRunner(&recordingCloudClient{}, &config.Config{Parallel: slots}, "p", "")

	var inFlight, peak int32
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = r.withRunSlot(context.Background(), func() error {
				n := atomic.AddInt32(&inFlight, 1)
				for {
					p := atomic.LoadInt32(&peak)
					if n <= p || atomic.CompareAndSwapInt32(&peak, p, n) {
						break
					}
				}
				time.Sleep(10 * time.Millisecond)
				atomic.AddInt32(&inFlight, -1)
				return nil
			})
		}()
	}
	wg.Wait()
	if peak != slots {
		t.Fatalf("peak concurrent runs = %d, want %d", peak, slots)
	}
}
