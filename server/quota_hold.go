package server

import (
	"context"
	"time"

	"github.com/Autumn-27/artex/agent"
)

// A free-tier allowance verdict (the "Free usage limit reached" 429) is a
// provider-wide window, not a failure of the intent that happened to hit it.
// Parking the intent and letting the worker claim the next one therefore does
// real damage: the line of work that was mid-flight (the XSS sweep) is dropped,
// and every other intent is walked one by one into the same wall, each paying
// the full confirmation ladder. The operator reads that as "the worker moved on
// and stopped what I asked for".
//
// So the worker keeps its claim and retries the SAME intent after the window.
// The transcript is deterministic per intent, so each retry resumes the
// conversation where it stopped instead of restarting it; the claim heartbeat
// keeps the intent owned while the wait runs. Pause, kill, delete, shutdown and
// the task deadline all cancel the wait through the run context.
//
// The hold is deliberately narrow: only the free-tier verdict class is known to
// reopen. Billing/credit exhaustion and an exhausted explicit chain are
// deterministic for the period, so they keep the existing park path (the intent
// is blocked with an actionable reason, and a profile save/switch reopens it).
const (
	quotaHoldFirstWait = time.Minute
	quotaHoldMaxWait   = 15 * time.Minute
)

// quotaHoldBackoff is the wait before hold attempt `attempt` (0-based):
// 1m, 2m, 4m, 8m, then 15m. A per-minute window clears on the first or second
// retry; a free-tier window that is genuinely closed until the daily reset is
// retried a few times an hour instead of every minute. Exposed as a var so
// tests can zero it.
var quotaHoldBackoff = func(attempt int) time.Duration {
	if attempt < 0 {
		attempt = 0
	}
	if attempt > 4 {
		attempt = 4
	}
	return min(quotaHoldFirstWait<<attempt, quotaHoldMaxWait)
}

// retryableQuotaHold reports whether this run ended on a verdict the worker
// should wait out on the same intent. Chain-exhausted is excluded because the
// task router has already marked the chain dead; a retry would fail without
// reaching the provider.
func retryableQuotaHold(err error) bool {
	return err != nil &&
		!isTaskLLMChainExhausted(err) &&
		isQuotaExhaustedError(err) &&
		agent.MayBeSpuriousQuotaVerdict(err.Error())
}

// waitQuotaHold sleeps for wait in short slices, refreshing the task heartbeat
// so a deliberate provider wait does not read as a stalled task, and reports
// true when the run context ended first (pause/kill/delete/shutdown/deadline).
func (e *Engine) waitQuotaHold(ctx context.Context, t *Task, wait time.Duration) (stopped bool) {
	if wait <= 0 {
		return ctx.Err() != nil
	}
	deadline := time.Now().Add(wait)
	for {
		left := time.Until(deadline)
		if left <= 0 {
			return false
		}
		if sleepCtx(ctx, min(left, 30*time.Second)) {
			return true
		}
		e.touch(t.ID)
	}
}
