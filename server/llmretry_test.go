package server

import (
	"fmt"
	"testing"
	"time"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
)

// With no configuration at all, the resolved result must be all zeros — i.e. the
// built-in defaults of the SDK and task_llm, byte-for-byte identical to before the "configurable retries" feature landed.
func TestResolveRetryUnconfigured(t *testing.T) {
	got := resolveRetry(db.RetryOverride{}, db.LLMRetryPolicy{})
	if got != (agent.RetryConfig{}) {
		t.Fatalf("resolveRetry=%+v, want zero", got)
	}
	retries, backoff := sameProviderRetryPolicy(got)
	if retries != sameProviderStreamRetries {
		t.Fatalf("retries=%d, want %d", retries, sameProviderStreamRetries)
	}
	if d := backoff(1); d != time.Second {
		t.Fatalf("backoff(1)=%v, want 1s (the default ladder)", d)
	}
}

// A recoverable rate-limit window (RPM/TPM) is waited out on the quota ladder.
// The sub-second jitter ladder always expires inside a window measured in
// minutes, which is what turned a temporary 429 into a hard model_error. The
// budget is bounded: a window that never clears must surface, not spin forever.
func TestSameProviderAttemptPolicyQuotaWindow(t *testing.T) {
	windowErr := fmt.Errorf(`openai: status 429: {"error":{"message":"Rate limit reached for requests per minute (RPM)"}}`)
	retries, backoff := sameProviderAttemptPolicy(sameProviderStreamRetries, sameProviderRetryBackoff, 0, windowErr)
	if retries != quotaWindowRetries {
		t.Fatalf("retries=%d, want %d", retries, quotaWindowRetries)
	}
	if backoff != 30*time.Second {
		t.Fatalf("backoff(0)=%v, want 30s", backoff)
	}
	if got := quotaWindowBackoff(10); got != 5*time.Minute {
		t.Fatalf("quotaWindowBackoff cap=%v, want 5m", got)
	}

	// A plain transient failure keeps the configured policy untouched.
	jitter := fmt.Errorf("openai: status 500: internal server error")
	retries, backoff = sameProviderAttemptPolicy(sameProviderStreamRetries, sameProviderRetryBackoff, 1, jitter)
	if retries != sameProviderStreamRetries {
		t.Fatalf("retries=%d, want the configured %d", retries, sameProviderStreamRetries)
	}
	if backoff != time.Second {
		t.Fatalf("backoff(1)=%v, want the default 1s ladder", backoff)
	}

	// An explicitly disabled retry layer stays disabled even for a usage window.
	retries, _ = sameProviderAttemptPolicy(-1, sameProviderRetryBackoff, 0, windowErr)
	if retries != -1 {
		t.Fatalf("retries=%d, want the disabled -1 to be respected", retries)
	}

	// A period cap is not a window: it must not buy the long ladder at all, or a
	// limit that resets tomorrow would hold the worker for the whole budget.
	capErr := fmt.Errorf(`openai: status 429: {"error":{"type":"FreeUsageLimitError","message":"Free usage limit reached. Free models work in OpenCode"}}`)
	if agent.IsQuotaWindowMessage(capErr.Error()) {
		t.Fatal("a free-tier period cap must not be classified as a recoverable window")
	}
	if !agent.IsQuotaExhaustedMessage(capErr.Error()) {
		t.Fatal("a free-tier period cap must be classified as exhaustion")
	}
}

// The global policy applies to a profile that overrides nothing.
func TestResolveRetryFromGlobal(t *testing.T) {
	pol := db.LLMRetryPolicy{
		Connect: db.RetryRule{Attempts: 5, IntervalMS: 2000},
		Empty:   db.RetryRule{Attempts: -1},
		Stream:  db.RetryRule{Attempts: 4, IntervalMS: 1500},
	}
	got := resolveRetry(db.RetryOverride{}, pol)
	want := agent.RetryConfig{
		ConnectAttempts: 5, ConnectInterval: 2 * time.Second,
		EmptyAttempts:  -1,
		StreamAttempts: 4, StreamInterval: 1500 * time.Millisecond,
	}
	if got != want {
		t.Fatalf("resolveRetry=%+v, want %+v", got, want)
	}
	retries, backoff := sameProviderRetryPolicy(got)
	if retries != 4 {
		t.Fatalf("retries=%d, want 4", retries)
	}
	for _, attempt := range []int{0, 3} {
		if d := backoff(attempt); d != 1500*time.Millisecond {
			t.Fatalf("backoff(%d)=%v, want a fixed 1.5s", attempt, d)
		}
	}
}

// A profile override wins field by field: the pinned count replaces the global
// one, while the interval it left alone still comes from the global policy.
func TestResolveRetryProfileOverridesPerField(t *testing.T) {
	pol := db.LLMRetryPolicy{
		Connect: db.RetryRule{Attempts: 5, IntervalMS: 2000},
		Stream:  db.RetryRule{Attempts: 4, IntervalMS: 1500},
	}
	over := db.RetryOverride{
		Connect: db.RetryRule{Attempts: 1},
		Stream:  db.RetryRule{IntervalMS: 250},
	}
	got := resolveRetry(over, pol)
	if got.ConnectAttempts != 1 || got.ConnectInterval != 2*time.Second {
		t.Fatalf("connect=%d/%v, want 1 attempt inheriting the 2s interval", got.ConnectAttempts, got.ConnectInterval)
	}
	if got.StreamAttempts != 4 || got.StreamInterval != 250*time.Millisecond {
		t.Fatalf("stream=%d/%v, want the global 4 attempts with a pinned 250ms", got.StreamAttempts, got.StreamInterval)
	}
}

// -1 turns the same-provider layer off entirely (0 retries), rather than being
// mistaken for "unset".
func TestSameProviderRetryDisabled(t *testing.T) {
	retries, _ := sameProviderRetryPolicy(agent.RetryConfig{StreamAttempts: -1})
	if retries != 0 {
		t.Fatalf("retries=%d, want 0 (disabled)", retries)
	}
}

// Values beyond the sane range are clamped on the way into the DB, so a hostile
// or fat-fingered payload can't park a worker for a day.
func TestRetryRuleClamp(t *testing.T) {
	pol := db.LLMRetryPolicy{
		Connect: db.RetryRule{Attempts: -50, IntervalMS: -1},
		Stream:  db.RetryRule{Attempts: 9999, IntervalMS: 99_999_999},
	}
	got := resolveRetry(db.RetryOverride{}, pol.Clamped())
	if got.ConnectAttempts != -1 || got.ConnectInterval != 0 {
		t.Fatalf("connect=%d/%v, want -1 attempts and no interval", got.ConnectAttempts, got.ConnectInterval)
	}
	if got.StreamAttempts != 20 || got.StreamInterval != time.Hour {
		t.Fatalf("stream=%d/%v, want the 20-attempt / 1h caps", got.StreamAttempts, got.StreamInterval)
	}
}
