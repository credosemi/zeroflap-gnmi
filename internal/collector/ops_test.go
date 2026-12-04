package collector

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/credosemi/zf-gnmi/internal/config"
	"github.com/credosemi/zf-gnmi/internal/model"
	"github.com/credosemi/zf-gnmi/internal/store"
)

// txCounter tracks how many module transactions (worker tx bodies) are running
// at once, across all modules, plus the peak and the total begun.
type txCounter struct {
	mu       sync.Mutex
	inFlight int
	peak     int
	begun    int
}

// enter is called at the start of a transaction body and returns the matching
// exit.
func (c *txCounter) enter() func() {
	c.mu.Lock()
	c.inFlight++
	c.begun++
	c.peak = max(c.peak, c.inFlight)
	c.mu.Unlock()
	return func() {
		c.mu.Lock()
		c.inFlight--
		c.mu.Unlock()
	}
}

func (c *txCounter) stats() (peak, begun int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.peak, c.begun
}

// countingTransport wraps a registerTransport and counts overlapping register
// ops. With the op slot held for a whole module transaction, the peak overlap
// of ops is bounded by -concurrency just as transactions are.
type countingTransport struct {
	registerTransport
	txCounter
}

func (c *countingTransport) read(ctx context.Context, module, page, offset, length int) ([]byte, error) {
	defer c.enter()()
	return c.registerTransport.read(ctx, module, page, offset, length)
}

func (c *countingTransport) write(ctx context.Context, module, page, offset int, data []byte) error {
	defer c.enter()()
	return c.registerTransport.write(ctx, module, page, offset, data)
}

// TestOpSlotsCapTransactionsAcrossModules verifies -concurrency caps how many
// modules are mid-transaction at once, daemon-wide, while still allowing up to
// that many in parallel.
func TestOpSlotsCapTransactionsAcrossModules(t *testing.T) {
	for _, conc := range []int{1, 2} {
		c := New(&config.Config{Concurrency: conc}, store.New())
		ft := newFakeTransport()
		var ct txCounter

		_ = ft
		var tasks []*task
		for m := 0; m < 6; m++ {
			u := newTask(0, model.OpClearCounters, func(ctx context.Context, w *moduleWorker, _ cableInfo) {
				_ = w.tx(ctx, func() error {
					defer ct.enter()()
					time.Sleep(20 * time.Millisecond)
					return nil
				})
			})
			u.bookkeeping = true // synthetic: no module behind it
			c.worker(m).submit(context.Background(), u)
			tasks = append(tasks, u)
		}
		waitAll(tasks)

		if peak, begun := ct.stats(); peak != conc || begun != 6 {
			t.Errorf("concurrency %d: peak in-flight = %d, begun = %d; want %d and 6", conc, peak, begun, conc)
		}
	}
}

// TestOpSlotWaiterHonoursCancel verifies a transaction waiting for an op slot
// returns ctx's error when ctx ends, without starting the transaction.
func TestOpSlotWaiterHonoursCancel(t *testing.T) {
	c := New(&config.Config{Concurrency: 1}, store.New())
	var ct txCounter

	release, err := c.acquireOp(context.Background()) // every slot taken
	if err != nil {
		t.Fatalf("acquireOp: %v", err)
	}
	defer release()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	err = c.worker(0).tx(ctx, func() error { defer ct.enter()(); return nil })
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("tx err = %v, want context deadline exceeded", err)
	}
	if _, begun := ct.stats(); begun != 0 {
		t.Errorf("begun = %d, want 0 (no transaction started without a slot)", begun)
	}
}

// TestWorkerCheckTakesSlotOnlyForWireReads verifies the worker's module check
// waits for an op slot when it must read the wire, and that a characterized
// module within its identity TTL costs no reads and no slot.
func TestWorkerCheckTakesSlotOnlyForWireReads(t *testing.T) {
	c := New(&config.Config{ModuleRange: "0-0", Concurrency: 1, ProbeInterval: time.Hour, StateTTL: time.Hour}, store.New())
	f := newFakeTransport()
	f.setCable("CREDO", "CFZ8D8S2M12BA1HW")
	c.useTransport(f)
	ctx := context.Background()

	release, err := c.acquireOp(ctx) // every slot taken before the worker starts
	if err != nil {
		t.Fatalf("acquireOp: %v", err)
	}
	w := c.worker(0)
	time.Sleep(50 * time.Millisecond)
	f.mu.Lock()
	reads := f.reads
	f.mu.Unlock()
	if reads != 0 {
		t.Fatalf("worker issued %d reads while every op slot was held, want 0", reads)
	}
	if _, ok := w.peek(); ok {
		t.Fatal("module characterized without a slot")
	}

	release()
	deadline := time.Now().Add(2 * time.Second)
	for {
		if info, ok := w.peek(); ok && info.ready() {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("worker did not characterize the module once a slot was free")
		}
		time.Sleep(5 * time.Millisecond)
	}
	f.mu.Lock()
	after := f.reads
	f.mu.Unlock()

	// Within the identity TTL: a task runs with no further reads from the check.
	done := make(chan struct{})
	u := newTask(0, model.OpClearCounters, func(context.Context, *moduleWorker, cableInfo) { close(done) })
	w.submit(ctx, u)
	u.wait()
	f.mu.Lock()
	if f.reads != after {
		t.Errorf("reads = %d after a task on a fresh module, want %d (no re-check)", f.reads, after)
	}
	f.mu.Unlock()
}
