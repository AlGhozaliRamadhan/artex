package agent

import (
	"context"
	"errors"
	"iter"
	"sync"
	"testing"
	"time"

	"github.com/Autumn-27/norma/llm"
)

// freeTierVerdict is the exact shape the chat path used to die on: the gateway's
// 429 body, normalised to 402 by quotaAwareTransport.
func freeTierVerdict() error {
	return errors.New(`openai: status 402: {"error":{"message":"[429]: {\"type\":\"error\",` +
		`\"error\":{\"type\":\"FreeUsageLimitError\",\"message\":\"Free usage limit reached.` +
		` Free models work in OpenCode (https://opencode.ai)\"}}"}}`)
}

// quotaStep is one provider response: the events to deliver, optionally
// followed by an error.
type quotaStep struct {
	events []llm.StreamEvent
	err    error
}

// quotaScriptedProvider replays steps in order and keeps the last one for every
// call past the end, so a persistent failure is simply a single step.
type quotaScriptedProvider struct {
	mu    sync.Mutex
	steps []quotaStep
	calls int
}

func (p *quotaScriptedProvider) next() quotaStep {
	p.mu.Lock()
	defer p.mu.Unlock()
	i := p.calls
	p.calls++
	if i >= len(p.steps) {
		i = len(p.steps) - 1
	}
	return p.steps[i]
}

func (p *quotaScriptedProvider) callCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls
}

func (p *quotaScriptedProvider) Stream(context.Context, llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	step := p.next()
	return func(yield func(llm.StreamEvent, error) bool) {
		for _, ev := range step.events {
			if !yield(ev, nil) {
				return
			}
		}
		if step.err != nil {
			yield(llm.StreamEvent{}, step.err)
		}
	}
}

func (p *quotaScriptedProvider) Complete(ctx context.Context, req llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	step := p.next()
	if step.err != nil && len(step.events) == 0 {
		return llm.Message{}, "", llm.Usage{}, step.err
	}
	acc := llm.NewAccumulator()
	for _, ev := range step.events {
		acc.Add(ev)
	}
	return acc.Message(), acc.StopReason, acc.Usage, step.err
}

func withZeroQuotaBackoff(t *testing.T) {
	t.Helper()
	prev := QuotaVerdictBackoff
	QuotaVerdictBackoff = func(int) time.Duration { return 0 }
	t.Cleanup(func() { QuotaVerdictBackoff = prev })
}

func collectStream(seq iter.Seq2[llm.StreamEvent, error]) ([]llm.StreamEvent, error) {
	var (
		events []llm.StreamEvent
		outErr error
	)
	for ev, err := range seq {
		if err != nil {
			outErr = err
			break
		}
		events = append(events, ev)
	}
	return events, outErr
}

// The reported failure: one false verdict ended the chat turn. The replay must
// recover inside the turn and leave nothing for the operator to retry.
func TestChatProviderConfirmsFalseFreeTierVerdict(t *testing.T) {
	withZeroQuotaBackoff(t)
	inner := &quotaScriptedProvider{steps: []quotaStep{
		{err: freeTierVerdict()},
		{events: []llm.StreamEvent{{Type: llm.SETextDelta, Text: "recovered"}}},
	}}
	prov := ConfirmQuotaVerdicts(inner)

	events, err := collectStream(prov.Stream(context.Background(), llm.CompletionRequest{}))
	if err != nil {
		t.Fatalf("a replayed verdict surfaced as a terminal error: %v", err)
	}
	if len(events) != 1 || events[0].Text != "recovered" {
		t.Fatalf("unexpected events: %+v", events)
	}
	if got := inner.callCount(); got != 2 {
		t.Fatalf("provider calls = %d, want 2 (verdict + one confirmation)", got)
	}
}

// A verdict that survives every confirmation is real and is passed through, so
// the caller fails over exactly as before rather than stalling.
func TestChatProviderStopsConfirmingAPersistentVerdict(t *testing.T) {
	withZeroQuotaBackoff(t)
	inner := &quotaScriptedProvider{steps: []quotaStep{{err: freeTierVerdict()}}}
	prov := ConfirmQuotaVerdicts(inner)

	_, err := collectStream(prov.Stream(context.Background(), llm.CompletionRequest{}))
	if err == nil {
		t.Fatal("a persistent free-tier wall must surface as an error")
	}
	if want := QuotaVerdictConfirms + 1; inner.callCount() != want {
		t.Fatalf("provider calls = %d, want %d (verdict + confirmations)", inner.callCount(), want)
	}
}

// Billing and credit verdicts do not clear by retrying, so they stay immediate:
// replaying them would only delay the failover that can actually help.
func TestChatProviderDoesNotConfirmBillingVerdict(t *testing.T) {
	withZeroQuotaBackoff(t)
	billing := errors.New(`openai: status 402: {"error":{"code":"insufficient_quota"}}`)
	inner := &quotaScriptedProvider{steps: []quotaStep{
		{err: billing},
		{events: []llm.StreamEvent{{Type: llm.SETextDelta, Text: "should not be reached"}}},
	}}
	prov := ConfirmQuotaVerdicts(inner)

	if _, err := collectStream(prov.Stream(context.Background(), llm.CompletionRequest{})); !errors.Is(err, billing) {
		t.Fatalf("billing verdict surfaced as %v, want the original error", err)
	}
	if got := inner.callCount(); got != 1 {
		t.Fatalf("provider calls = %d, want 1 (no replay for a billing verdict)", got)
	}
}

// The non-streaming chat path is equally capable of losing a turn to a blip.
func TestChatProviderConfirmsInComplete(t *testing.T) {
	withZeroQuotaBackoff(t)
	inner := &quotaScriptedProvider{steps: []quotaStep{
		{err: freeTierVerdict()},
		{events: []llm.StreamEvent{{Type: llm.SETextDelta, Text: "ok"}}},
	}}
	prov := ConfirmQuotaVerdicts(inner)

	msg, _, _, err := prov.Complete(context.Background(), llm.CompletionRequest{})
	if err != nil {
		t.Fatalf("a replayed verdict surfaced as a terminal error: %v", err)
	}
	if got := msg.Text(); got != "ok" {
		t.Fatalf("message = %q, want %q", got, "ok")
	}
	if got := inner.callCount(); got != 2 {
		t.Fatalf("provider calls = %d, want 2", got)
	}
}

// Once output reached the caller the turn is committed; replaying could
// duplicate it, so a late verdict is passed straight through.
func TestChatProviderDoesNotReplayAfterOutput(t *testing.T) {
	withZeroQuotaBackoff(t)
	inner := &quotaScriptedProvider{steps: []quotaStep{
		{events: []llm.StreamEvent{{Type: llm.SETextDelta, Text: "partial"}}, err: freeTierVerdict()},
		{events: []llm.StreamEvent{{Type: llm.SETextDelta, Text: "duplicate"}}},
	}}
	prov := ConfirmQuotaVerdicts(inner)

	events, err := collectStream(prov.Stream(context.Background(), llm.CompletionRequest{}))
	if err == nil {
		t.Fatal("a post-output failure must surface")
	}
	if len(events) != 1 || events[0].Text != "partial" {
		t.Fatalf("unexpected events: %+v", events)
	}
	if got := inner.callCount(); got != 1 {
		t.Fatalf("provider calls = %d, want 1 (no replay after output)", got)
	}
}

// The chat agent is the path that had no confirmation; a ChatAgent built from a
// raw provider must carry the wrapper, and wrapping twice must not stack ladders.
func TestChatAgentWrapsProviderOnce(t *testing.T) {
	inner := &quotaScriptedProvider{steps: []quotaStep{
		{events: []llm.StreamEvent{{Type: llm.SETextDelta, Text: "ok"}}},
	}}
	ca := NewChatAgent(inner, "test-model", t.TempDir(), nil, 1000)
	if _, ok := ca.prov.(*quotaConfirmProvider); !ok {
		t.Fatalf("chat agent provider = %T, want the quota-confirmation wrapper", ca.prov)
	}
	if _, ok := ConfirmQuotaVerdicts(ca.prov).(*quotaConfirmProvider); !ok {
		t.Fatalf("re-wrapping changed the provider type: %T", ConfirmQuotaVerdicts(ca.prov))
	}
	if got := ConfirmQuotaVerdicts(inner).(*quotaConfirmProvider).Provider; got != inner {
		t.Fatalf("wrapper does not wrap the supplied provider")
	}
}
