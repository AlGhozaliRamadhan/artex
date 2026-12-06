package server

import (
	"context"
	"sync"
	"testing"
	"time"
)

// serial (max=1): a second Acquire cannot proceed until the first releases;
// others stay parked, then are reused later.
func TestWorkLineSerialAdmissionAndRelease(t *testing.T) {
	w := NewWorkLine(1)
	ctx := context.Background()

	rel1, err := w.Acquire(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	if got := w.Stats(); got.Running != 1 || got.Max != 1 {
		t.Fatalf("after first acquire: %+v", got)
	}

	secondAdmitted := make(chan func(), 1)
	go func() {
		rel, err := w.Acquire(ctx, 0)
		if err != nil {
			t.Error(err)
			return
		}
		secondAdmitted <- rel
	}()

	// While the first worker holds the slot the second must wait in line.
	select {
	case <-secondAdmitted:
		t.Fatal("second worker admitted while slot held")
	case <-time.After(100 * time.Millisecond):
	}
	if got := w.Stats(); got.Waiting != 1 {
		t.Fatalf("waiting count = %d, want 1", got.Waiting)
	}

	rel1() // free the slot -> the parked worker is reused later

	select {
	case rel := <-secondAdmitted:
		rel()
	case <-time.After(time.Second):
		t.Fatal("parked worker not admitted after release")
	}
	if got := w.Stats(); got.Running != 0 || got.Waiting != 0 {
		t.Fatalf("drained line: %+v", got)
	}
}

// ordering: when one slot opens, the highest-priority waiter goes first;
// ties break FIFO by arrival.
func TestWorkLineAdmitsHighestPriorityFirst(t *testing.T) {
	w := NewWorkLine(1)
	ctx := context.Background()

	hold, err := w.Acquire(ctx, 0) // occupy the only slot
	if err != nil {
		t.Fatal(err)
	}

	order := make(chan int, 3)
	var wg sync.WaitGroup
	enqueue := func(prio int, id int, started chan struct{}) {
		defer wg.Done()
		rel, err := w.Acquire(ctx, prio)
		if err != nil {
			t.Error(err)
			return
		}
		order <- id
		rel()
	}

	// Park three waiters while the slot is held, in known arrival order.
	startedA := make(chan struct{})
	startedB := make(chan struct{})
	startedC := make(chan struct{})
	wg.Add(3)
	go func() { close(startedA); enqueue(1, 1, startedA) }()
	<-startedA
	time.Sleep(10 * time.Millisecond)
	go func() { close(startedB); enqueue(5, 2, startedB) }()
	<-startedB
	time.Sleep(10 * time.Millisecond)
	go func() { close(startedC); enqueue(1, 3, startedC) }()
	<-startedC
	time.Sleep(20 * time.Millisecond)

	hold() // release one slot at a time as each admitted waiter finishes
	wg.Wait()
	close(order)

	var got []int
	for id := range order {
		got = append(got, id)
	}
	// highest priority (id 2, prio 5) first; then id 1 before id 3 (FIFO tiebreak on prio 1)
	want := []int{2, 1, 3}
	if len(got) != len(want) {
		t.Fatalf("admission order %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("admission order %v, want %v", got, want)
		}
	}
}

// cancellation: a parked waiter whose context is cancelled leaves the line
// without consuming a slot, and later waiters are admitted normally.
func TestWorkLineCancellationLeavesLineCleanly(t *testing.T) {
	w := NewWorkLine(1)
	ctx := context.Background()

	hold, _ := w.Acquire(ctx, 0)

	cancelCtx, cancel := context.WithCancel(ctx)
	cancelled := make(chan error, 1)
	go func() {
		_, err := w.Acquire(cancelCtx, 10) // high priority, but will bail
		cancelled <- err
	}()
	time.Sleep(20 * time.Millisecond)
	cancel()

	if err := <-cancelled; err == nil {
		t.Fatal("cancelled waiter returned nil error")
	}
	// give the cancellation a moment to unwind
	time.Sleep(20 * time.Millisecond)
	if got := w.Stats(); got.Waiting != 0 {
		t.Fatalf("cancelled waiter still parked: %+v", got)
	}

	// a normal waiter after cancellation is admitted once the slot frees
	next := make(chan func(), 1)
	go func() {
		rel, err := w.Acquire(ctx, 0)
		if err != nil {
			t.Error(err)
			return
		}
		next <- rel
	}()
	time.Sleep(20 * time.Millisecond)
	hold()
	select {
	case rel := <-next:
		rel()
	case <-time.After(time.Second):
		t.Fatal("waiter after cancellation not admitted")
	}
	if got := w.Stats(); got.Running != 0 {
		t.Fatalf("slot leaked after cancellation: %+v", got)
	}
}

// SetMax(>1) widens the line and immediately admits parked workers; raising
// from 1 to N lets N run at once instead of strictly serial.
func TestWorkLineSetMaxWidens(t *testing.T) {
	w := NewWorkLine(1)
	ctx := context.Background()

	rel1, _ := w.Acquire(ctx, 0)

	admitted := make(chan func(), 1)
	go func() {
		rel, err := w.Acquire(ctx, 0)
		if err != nil {
			t.Error(err)
			return
		}
		admitted <- rel
	}()
	time.Sleep(20 * time.Millisecond)
	if got := w.Stats(); got.Waiting != 1 {
		t.Fatalf("waiting = %d, want 1", got.Waiting)
	}

	w.SetMax(2)
	select {
	case rel2 := <-admitted:
		defer rel2()
	case <-time.After(time.Second):
		t.Fatal("raising max did not admit parked waiter")
	}
	if got := w.Stats(); got.Running != 2 {
		t.Fatalf("running = %d, want 2", got.Running)
	}
	rel1()
}

// release is idempotent: a double release never inflates free slots.
func TestWorkLineReleaseIdempotent(t *testing.T) {
	w := NewWorkLine(1)
	ctx := context.Background()

	rel, _ := w.Acquire(ctx, 0)
	rel()
	rel()
	if got := w.Stats(); got.Running != 0 {
		t.Fatalf("running = %d after double release, want 0", got.Running)
	}

	// exactly one slot available afterwards
	a, _ := w.Acquire(ctx, 0)
	b := make(chan func(), 1)
	go func() {
		r, _ := w.Acquire(ctx, 0)
		b <- r
	}()
	time.Sleep(20 * time.Millisecond)
	select {
	case <-b:
		t.Fatal("second admitted though only one slot")
	default:
	}
	a()
	select {
	case r := <-b:
		r()
	case <-time.After(time.Second):
		t.Fatal("parked waiter not admitted")
	}
}

// SetMax clamps to >=1; NewWorkLine(0) uses the serial default.
func TestWorkLineClampsMax(t *testing.T) {
	w := NewWorkLine(0)
	if got := w.Max(); got != defaultWorkLineMax {
		t.Fatalf("NewWorkLine(0).Max() = %d, want %d", got, defaultWorkLineMax)
	}
	w.SetMax(-5)
	if got := w.Max(); got != defaultWorkLineMax {
		t.Fatalf("SetMax(-5).Max() = %d, want %d", got, defaultWorkLineMax)
	}
}

// concurrency smoke under -race: many goroutines through a narrow line never
// exceed max simultaneously admitted.
func TestWorkLineNeverExceedsMaxUnderRace(t *testing.T) {
	w := NewWorkLine(2)
	ctx := context.Background()

	var mu sync.Mutex
	cur, peak := 0, 0
	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func(prio int) {
			defer wg.Done()
			rel, err := w.Acquire(ctx, prio)
			if err != nil {
				return
			}
			mu.Lock()
			cur++
			if cur > peak {
				peak = cur
			}
			mu.Unlock()
			time.Sleep(time.Millisecond)
			mu.Lock()
			cur--
			mu.Unlock()
			rel()
		}(i % 3)
	}
	wg.Wait()
	mu.Lock()
	defer mu.Unlock()
	if peak > 2 {
		t.Fatalf("peak concurrency %d exceeded max 2", peak)
	}
	if got := w.Stats(); got.Running != 0 {
		t.Fatalf("running %d after drain, want 0", got.Running)
	}
}
