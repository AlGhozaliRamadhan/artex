package server

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/norma/llm"
)

// freeUsageLimit mimics what the gateway actually returns: a 429 whose body
// reads like an exhausted free tier, normalized to 402 by the transport.
func freeUsageLimit() error {
	return errors.New(`openai: status 402: {"error":{"message":"[429]: {\"type\":\"error\",` +
		`\"error\":{\"type\":\"FreeUsageLimitError\",\"message\":\"Free usage limit reached.` +
		` Free models work in OpenCode (https://opencode.ai)\"}}"}}`)
}

// A verdict that a replay overturns must leave the chain untouched: this is the
// observed production failure — an instant 429 on a payload that the very same
// endpoint served 200 on the next attempt.
func TestQuotaVerdictBlipDoesNotExhaustProfile(t *testing.T) {
	defer withZeroRetryBackoff()()
	verdict := freeUsageLimit()
	if !isQuotaExhaustedError(verdict) {
		t.Fatal("fixture no longer classifies as quota exhaustion")
	}
	provider := &flakyThenOKProvider{
		failCount: 1,
		failErr:   verdict,
		okEvents:  []llm.StreamEvent{{Type: llm.SETextDelta, Text: "recovered"}},
	}
	exhausted, transitions := 0, 0
	hooks := taskLLMStreamHooks{
		current: func(context.Context) (taskLLMSelection, error) {
			return taskLLMSelection{profileID: 11, provider: provider}, nil
		},
		exhaust: func(taskLLMSelection, error) (db.TaskLLMTransition, error) {
			exhausted++
			return db.TaskLLMTransition{}, nil
		},
		transition: func(taskLLMSelection, db.TaskLLMTransition, error) { transitions++ },
	}

	events, err := collectTaskLLMStream(streamTaskLLM(context.Background(), "7", llm.CompletionRequest{}, hooks))
	if err != nil {
		t.Fatalf("a replayed verdict surfaced as a terminal error: %v", err)
	}
	if len(events) != 1 || events[0].Text != "recovered" {
		t.Fatalf("unexpected events: %+v", events)
	}
	if provider.calls != 2 {
		t.Fatalf("calls = %d, want 2 (first verdict + one confirmation)", provider.calls)
	}
	if exhausted != 0 || transitions != 0 {
		t.Fatalf("blip marked the profile exhausted (exhaust=%d transitions=%d)", exhausted, transitions)
	}
}

// A verdict that survives every confirmation is trusted, and the call goes on to
// fail over exactly as before.
func TestQuotaVerdictConfirmedEndsInChainExhausted(t *testing.T) {
	defer withZeroRetryBackoff()()
	provider := &flakyThenOKProvider{failCount: 1 << 20, failErr: freeUsageLimit()}
	exhausted := 0
	hooks := taskLLMStreamHooks{
		current: func(context.Context) (taskLLMSelection, error) {
			return taskLLMSelection{profileID: 11, provider: provider}, nil
		},
		exhaust: func(selection taskLLMSelection, _ error) (db.TaskLLMTransition, error) {
			if selection.profileID != 11 {
				t.Fatalf("exhausted the wrong profile: %d", selection.profileID)
			}
			exhausted++
			return db.TaskLLMTransition{PreviousProfileID: 11, ChainExhausted: true}, nil
		},
	}

	_, err := collectTaskLLMStream(streamTaskLLM(context.Background(), "7", llm.CompletionRequest{}, hooks))
	if err == nil {
		t.Fatal("a persistent quota wall must surface as an error")
	}
	if !isTaskLLMChainExhausted(err) {
		t.Fatalf("error is not chain-exhausted: %v", err)
	}
	if want := quotaVerdictConfirms + 1; provider.calls != want {
		t.Fatalf("calls = %d, want %d (verdict + confirmations)", provider.calls, want)
	}
	if exhausted != 1 {
		t.Fatalf("exhaust = %d, want 1", exhausted)
	}
}

// The non-streaming path gets the same treatment: it is equally capable of
// turning a blip into a dead intent.
func TestQuotaVerdictBlipRetriedInComplete(t *testing.T) {
	defer withZeroRetryBackoff()()
	provider := &flakyThenOKProvider{
		failCount: 1,
		failErr:   freeUsageLimit(),
		okEvents:  []llm.StreamEvent{{Type: llm.SETextDelta, Text: "ok"}},
	}
	exhausted := 0
	hooks := taskLLMStreamHooks{
		current: func(context.Context) (taskLLMSelection, error) {
			return taskLLMSelection{profileID: 11, provider: provider}, nil
		},
		exhaust: func(taskLLMSelection, error) (db.TaskLLMTransition, error) {
			exhausted++
			return db.TaskLLMTransition{}, nil
		},
	}

	msg, _, _, err := completeTaskLLM(context.Background(), "7", llm.CompletionRequest{}, hooks)
	if err != nil {
		t.Fatalf("a replayed verdict surfaced as a terminal error: %v", err)
	}
	if got := llmTextOf(msg); !strings.Contains(got, "ok") {
		t.Fatalf("unexpected message: %q", got)
	}
	if provider.calls != 2 || exhausted != 0 {
		t.Fatalf("calls=%d exhausted=%d, want 2 and 0", provider.calls, exhausted)
	}
}

func TestConfirmQuotaVerdictLadderIsBounded(t *testing.T) {
	defer withZeroRetryBackoff()()
	for attempt := 0; attempt < quotaVerdictConfirms; attempt++ {
		wait, again := confirmQuotaVerdict(attempt)
		if !again {
			t.Fatalf("confirmation %d was refused", attempt)
		}
		if wait < 0 {
			t.Fatalf("negative wait %v", wait)
		}
	}
	if wait, again := confirmQuotaVerdict(quotaVerdictConfirms); again || wait != 0 {
		t.Fatalf("verdict confirmed past the budget: again=%v wait=%v", again, wait)
	}
}

// The ladder is a few seconds at most, so a genuine cap cannot turn into a stall.
func TestQuotaVerdictBackoffStaysShort(t *testing.T) {
	var total time.Duration
	for attempt := 0; attempt < quotaVerdictConfirms; attempt++ {
		total += quotaVerdictBackoff(attempt)
	}
	if total > 30*time.Second {
		t.Fatalf("confirmation ladder waits %v before failing over", total)
	}
	// Ascending, so a gate that clears slowly still gets a longer second chance.
	for attempt := 1; attempt < quotaVerdictConfirms; attempt++ {
		if quotaVerdictBackoff(attempt) < quotaVerdictBackoff(attempt-1) {
			t.Fatalf("ladder is not monotonic at %d", attempt)
		}
	}
}

func llmTextOf(msg llm.Message) string {
	var b strings.Builder
	for _, block := range msg.Content {
		b.WriteString(block.Text)
	}
	return b.String()
}
