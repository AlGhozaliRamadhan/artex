package server

import (
	"context"
	"sync"
)

// WorkLine is ARTEX's smart wait line for worker admission.
//
// Instead of every worker goroutine racing ahead and spending LLM tokens at once
// (which drains a provider's per-session/free-tier allowance), a bounded number
// of workers is admitted at a time. Everyone else stays parked in the line and
// is released in order later, reused once a slot frees. Admission is before
// claiming, so a parked worker holds nothing; it is a pure in-memory scheduler
// that never drops a unit of work, it only reorders and paces admission.
//
// Ordering ("which one to go first"): higher intent priority first; ties break
// FIFO by arrival order. max is the number of workers admitted simultaneously
// (1 = strictly one at a time). A waiter whose context is cancelled leaves the
// line; nothing it carried is lost.
type WorkLine struct {
	mu      sync.Mutex
	max     int
	running int
	waiting []*workLineWaiter
	seq     uint64
}

// workLineWaiter is one parked worker in the line.
type workLineWaiter struct {
	priority int           // intent priority; higher goes first
	seq      uint64        // monotonic arrival order; FIFO tiebreak
	ready    chan struct{} // closed exactly once when a slot is granted
	admitted bool          // guarded by WorkLine.mu; slot granted
}

// WorkLineStats is a point-in-time snapshot of the line for observability.
type WorkLineStats struct {
	Max     int `json:"max"`     // max simultaneously admitted workers
	Running int `json:"running"` // currently admitted workers
	Waiting int `json:"waiting"` // parked workers in line
}

// defaultWorkLineMax is the admitted-worker count when no setting is saved.
// 1 = strictly serial: one worker goes first, the rest stay paused/waiting and
// are reused later, instead of too many running at once.
const defaultWorkLineMax = 1

// NewWorkLine returns a WorkLine admitting max workers at once (clamped to >=1).
func NewWorkLine(max int) *WorkLine {
	if max < 1 {
		max = defaultWorkLineMax
	}
	return &WorkLine{max: max}
}

// Max returns the current admitted-worker limit.
func (w *WorkLine) Max() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.max
}

// SetMax changes how many workers run at once (clamped to >=1) and immediately
// admits any waiting workers that now fit.
func (w *WorkLine) SetMax(max int) {
	if max < 1 {
		max = defaultWorkLineMax
	}
	w.mu.Lock()
	w.max = max
	w.admitLocked()
	w.mu.Unlock()
}

// Acquire parks the caller in the line and blocks until a slot is granted,
// the highest-priority waiter first (FIFO tiebreak), or ctx is cancelled.
//
// On success it returns release, which frees the slot and admits the next
// waiter; release is idempotent and safe to call once (defer). On ctx
// cancellation it returns ctx.Err() and leaves no trace in the line; if a slot
// was granted concurrently it is handed straight back to the next waiter.
func (w *WorkLine) Acquire(ctx context.Context, priority int) (release func(), err error) {
	waiter := &workLineWaiter{priority: priority, ready: make(chan struct{})}

	w.mu.Lock()
	w.seq++
	waiter.seq = w.seq
	w.waiting = append(w.waiting, waiter)
	w.admitLocked()
	w.mu.Unlock()

	select {
	case <-waiter.ready:
		var once sync.Once
		return func() { once.Do(w.releaseSlot) }, nil
	case <-ctx.Done():
		w.mu.Lock()
		if waiter.admitted {
			// A slot was granted concurrently with cancellation; hand it back.
			w.running--
			w.admitLocked()
			w.mu.Unlock()
			return nil, ctx.Err()
		}
		w.removeLocked(waiter)
		w.mu.Unlock()
		return nil, ctx.Err()
	}
}

// releaseSlot frees one admitted slot and admits the next waiting worker.
func (w *WorkLine) releaseSlot() {
	w.mu.Lock()
	if w.running > 0 {
		w.running--
	}
	w.admitLocked()
	w.mu.Unlock()
}

// admitLocked grants free slots to the best-ordered waiters. Caller holds w.mu.
func (w *WorkLine) admitLocked() {
	for w.running < w.max && len(w.waiting) > 0 {
		best := 0
		for i := 1; i < len(w.waiting); i++ {
			if betterWaiter(w.waiting[i], w.waiting[best]) {
				best = i
			}
		}
		wtr := w.waiting[best]
		w.waiting = append(w.waiting[:best], w.waiting[best+1:]...)
		wtr.admitted = true
		w.running++
		close(wtr.ready)
	}
}

// removeLocked drops a still-parked waiter. Caller holds w.mu.
func (w *WorkLine) removeLocked(wtr *workLineWaiter) {
	for i, cur := range w.waiting {
		if cur == wtr {
			w.waiting = append(w.waiting[:i], w.waiting[i+1:]...)
			return
		}
	}
}

// betterWaiter reports whether a should go before b: higher priority first,
// then earlier arrival (lower seq).
func betterWaiter(a, b *workLineWaiter) bool {
	if a.priority != b.priority {
		return a.priority > b.priority
	}
	return a.seq < b.seq
}

// Stats returns a snapshot of the line.
func (w *WorkLine) Stats() WorkLineStats {
	w.mu.Lock()
	defer w.mu.Unlock()
	return WorkLineStats{Max: w.max, Running: w.running, Waiting: len(w.waiting)}
}
