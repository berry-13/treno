package providers

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// The per-source gate admits FIFO, never more than 2 in flight, and spaces
// admissions by minInterval (http.ts gate/pump/release).
func TestGateSpacingConcurrencyFIFO(t *testing.T) {
	const src = "test-gate"
	var inflight, maxIn int32
	var mu sync.Mutex
	var order []int
	var admits []time.Time
	var wg sync.WaitGroup
	ws := make([]*Waiter, 6)
	for i := range ws {
		ws[i] = Enqueue(src, 50)
	}
	for i, w := range ws {
		wg.Add(1)
		go func(i int, w *Waiter) {
			defer wg.Done()
			w.Wait()
			n := atomic.AddInt32(&inflight, 1)
			for {
				m := atomic.LoadInt32(&maxIn)
				if n <= m || atomic.CompareAndSwapInt32(&maxIn, m, n) {
					break
				}
			}
			mu.Lock()
			order = append(order, i)
			admits = append(admits, time.Now())
			mu.Unlock()
			time.Sleep(120 * time.Millisecond)
			atomic.AddInt32(&inflight, -1)
			release(src)
		}(i, w)
	}
	wg.Wait()
	if maxIn > 2 {
		t.Errorf("max in flight %d > 2", maxIn)
	}
	for i := range order {
		if order[i] != i {
			t.Errorf("not FIFO: %v", order)
			break
		}
	}
	for i := 1; i < len(admits); i++ {
		if d := admits[i].Sub(admits[i-1]); d < 45*time.Millisecond {
			t.Errorf("admissions %d,%d only %v apart", i-1, i, d)
		}
	}
	if q := GateQueueDepth(); len(q) != 0 {
		t.Errorf("queue not drained: %v", q)
	}
}
