package server

import (
	"context"
	"errors"
	"iter"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/norma/llm"
)

// quotaHoldProvider fails its first failCalls stream attempts with failErr and
// then serves a single clean turn. blockedCall, when set, parks that call until
// the test releases it (or the run is cancelled), so the test can observe the
// frontier while the worker is holding its claim.
type quotaHoldProvider struct {
	mu          sync.Mutex
	calls       int
	failCalls   int
	failErr     error
	blockedCall int
	release     chan struct{}
}

func (p *quotaHoldProvider) Stream(ctx context.Context, _ llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	p.mu.Lock()
	p.calls++
	n := p.calls
	p.mu.Unlock()
	return func(yield func(llm.StreamEvent, error) bool) {
		if n <= p.failCalls {
			yield(llm.StreamEvent{}, p.failErr)
			return
		}
		if p.blockedCall > 0 && n == p.blockedCall {
			select {
			case <-p.release:
			case <-ctx.Done():
				return
			}
		}
		for _, ev := range []llm.StreamEvent{
			{Type: llm.SETextDelta, Text: "done"},
			{Type: llm.SEMessageDelta, StopReason: "end_turn"},
			{Type: llm.SEMessageStop},
		} {
			if !yield(ev, nil) {
				return
			}
		}
	}
}

func (p *quotaHoldProvider) Complete(ctx context.Context, req llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	return accumulateStreamForTest(ctx, p.Stream, req)
}

func (p *quotaHoldProvider) Calls() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls
}

// Only the free-tier verdict class is held. A billing/credit verdict cannot
// clear by waiting, and an exhausted chain has already stopped resolving a
// provider, so both keep the existing park path.
func TestRetryableQuotaHoldClassification(t *testing.T) {
	t.Parallel()
	if !retryableQuotaHold(freeUsageLimit()) {
		t.Fatal("the free-tier allowance verdict must be held and retried")
	}
	if retryableQuotaHold(errors.New("openai: status 402: insufficient_quota: credit balance is too low")) {
		t.Fatal("billing exhaustion must not be held")
	}
	if retryableQuotaHold(&taskLLMError{taskID: "7", chainExhausted: true, cause: freeUsageLimit()}) {
		t.Fatal("an exhausted chain must not be held")
	}
	if retryableQuotaHold(nil) {
		t.Fatal("a clean run must not be held")
	}
}

// TestWorkerHoldsIntentAndResumesAfterFreeTier429 is the regression for the
// reported behaviour: a free-tier 429 used to settle the XSS intent as blocked,
// after which the worker loop claimed the next intent and walked it into the
// same wall. The worker must instead keep its claim on the same intent, wait
// out the window, and resume it — leaving the other frontier intent untouched
// for as long as the wait lasts.
func TestWorkerHoldsIntentAndResumesAfterFreeTier429(t *testing.T) {
	skipWithoutDSN(t)
	prevBackoff := quotaHoldBackoff
	quotaHoldBackoff = func(int) time.Duration { return 40 * time.Millisecond }
	t.Cleanup(func() { quotaHoldBackoff = prevBackoff })

	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	e := NewEngine(m)
	t.Cleanup(func() {
		cancel()
		_ = m.Close()
	})

	created, err := m.CreateTaskWithOptions("quota hold", "keep working the XSS intent", db.TaskCreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = m.DeleteTask(created.ID, DeleteTaskOptions{}) })
	task, ok := m.Task(created.ID)
	if !ok {
		t.Fatal("task not found after creation")
	}

	xssID, err := task.Store.AddIntent(map[string]any{"summary": "enumerate and exploit reflected XSS"}, 5, nil, "planner")
	if err != nil {
		t.Fatal(err)
	}
	otherID, err := task.Store.AddIntent(map[string]any{"summary": "audit the admin panel"}, 1, nil, "planner")
	if err != nil {
		t.Fatal(err)
	}

	provider := &quotaHoldProvider{
		failCalls:   1,
		failErr:     freeUsageLimit(),
		blockedCall: 2,
		release:     make(chan struct{}),
	}
	worker := agent.NewWorker(provider, "test-model", m.dir, nil, 0, 3)
	e.SetAuthoritativeAgentResolver(func(*Task) (*agent.Planner, *agent.Worker) { return nil, worker })

	loopDone := make(chan struct{})
	go func() {
		defer close(loopDone)
		e.workerLoop(ctx, task, "work#1")
	}()

	// Call 2 is the in-place retry after the hold; it parks until released, so
	// the frontier can be inspected while the worker is deliberately waiting.
	waitUntil(t, "the worker to retry the held intent", func() bool { return provider.Calls() >= 2 })

	xss, err := task.Store.GetNode(xssID)
	if err != nil || xss == nil {
		t.Fatalf("GetNode(xss): %v %v", xss, err)
	}
	other, err := task.Store.GetNode(otherID)
	if err != nil || other == nil {
		t.Fatalf("GetNode(other): %v %v", other, err)
	}
	if xss.State != "running" {
		t.Fatalf("held intent state = %q, want running (still claimed)", xss.State)
	}
	if other.State != "open" {
		t.Fatalf("next intent state = %q, want open (not claimed while the first waits)", other.State)
	}

	close(provider.release)
	waitUntil(t, "the held intent to finish", func() bool {
		node, err := task.Store.GetNode(xssID)
		return err == nil && node != nil && node.State == "done"
	})
	if got := provider.Calls(); got < 2 {
		t.Fatalf("provider calls = %d, want the held intent to be retried", got)
	}

	acts, _, err := task.Store.ActivityList(&xssID, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	sawHold := false
	for _, a := range acts {
		if strings.Contains(a.Summary, "stays claimed") && strings.Contains(a.Summary, "resumes") {
			sawHold = true
		}
	}
	if !sawHold {
		t.Fatalf("no activity explained the hold; got %d rows", len(acts))
	}

	cancel()
	<-loopDone
}

// TestWorkerParksGenuineBillingVerdict pins the other half: a verdict that
// waiting cannot clear must keep the existing park path instead of being held.
func TestWorkerParksGenuineBillingVerdict(t *testing.T) {
	skipWithoutDSN(t)
	prevBackoff := quotaHoldBackoff
	quotaHoldBackoff = func(int) time.Duration { return 10 * time.Millisecond }
	t.Cleanup(func() { quotaHoldBackoff = prevBackoff })

	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	e := NewEngine(m)
	t.Cleanup(func() {
		cancel()
		_ = m.Close()
	})

	created, err := m.CreateTaskWithOptions("billing park", "park on a real balance verdict", db.TaskCreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = m.DeleteTask(created.ID, DeleteTaskOptions{}) })
	task, ok := m.Task(created.ID)
	if !ok {
		t.Fatal("task not found after creation")
	}

	intentID, err := task.Store.AddIntent(map[string]any{"summary": "sweep the API"}, 5, nil, "planner")
	if err != nil {
		t.Fatal(err)
	}
	token, err := task.Store.ClaimIntentToken(intentID, "work#1")
	if err != nil || token == "" {
		t.Fatalf("ClaimIntentToken: token=%q err=%v", token, err)
	}
	intent, err := task.Store.GetNode(intentID)
	if err != nil || intent == nil {
		t.Fatalf("GetNode: %v %v", intent, err)
	}

	provider := &quotaHoldProvider{
		failCalls: 1,
		failErr:   errors.New("openai: status 402: insufficient_quota: credit balance is too low"),
	}
	worker := agent.NewWorker(provider, "test-model", m.dir, nil, 0, 3)

	if !e.beginTaskOperation(task.ID) {
		t.Fatal("beginTaskOperation failed")
	}
	ok = e.runIntent(ctx, task, "work#1", worker, intent, token, "", "")
	e.decInflight(task.ID)
	if !ok {
		t.Fatal("runIntent returned false")
	}

	node, err := task.Store.GetNode(intentID)
	if err != nil || node == nil {
		t.Fatalf("GetNode after run: %v %v", node, err)
	}
	if node.State != "blocked" || node.BlockedReason != db.IntentBlockedLLMQuota {
		t.Fatalf("state=%q reason=%q, want blocked/%s", node.State, node.BlockedReason, db.IntentBlockedLLMQuota)
	}
	if got := provider.Calls(); got != 1 {
		t.Fatalf("provider calls = %d, want 1 (a balance verdict must not be replayed)", got)
	}
}
