package server

import (
	"context"
	"fmt"
	"log"
	"time"

	"github.com/Autumn-27/artex/db"
)

// A provider period cap — a free tier's allowance, a daily quota, a subscription
// wall — is reported as 429 and does not clear inside a retry ladder, so the
// intent is parked as db.IntentBlockedLLMQuota instead of spinning. Parking on
// its own leaves the task dead until a human reruns the intent, which is what an
// operator reads as "the task failed instantly", so a parked intent is reopened
// on a cooldown and the task resumes by itself.
//
// This is the backstop for a cap that really is closed. It is not the fix for the
// "failed instantly" report that prompted it: that was a gateway rejecting
// specific capitalized tool definitions and reporting it as an exhausted free
// tier, which is addressed by the tool aliases in agent/toolalias.go. This
// sweeper stays because a genuine period cap still parks here, and nothing else
// would ever reopen it.
//
// A free-tier 429 normally never reaches this sweeper: the worker holds its claim
// and retries the same intent after the window (quota_hold.go), so the line of
// work is not dropped and the frontier is not walked into the same wall. The
// throttle branch below still matters when that hold was interrupted (pause,
// kill, deadline) or when an explicit chain was exhausted, which keeps the
// deterministic park path.
//
// The window is deliberately coarse and cheap: one reopen attempt per task per
// interval, each attempt costing at most one planner round plus one worker call.
// Nothing is persisted per intent — the cooldown lives in completed_at, which
// reopening clears — so a restart cannot lose or double-fire a retry.
const (
	quotaAutoRetryTick     = time.Minute
	quotaAutoRetryCooldown = 10 * time.Minute
	// throttleAutoRetryCooldown is the free-tier throughput gate's cooldown. The
	// same request returns 200 on replay seconds later, so a minute is already
	// conservative; the period-cap cooldown turned a bump into a ten-minute stall.
	// The tick is a minute, so the effective wait is one to two minutes.
	throttleAutoRetryCooldown = time.Minute
)

// runQuotaAutoRetry sweeps parked quota intents until ctx is done. Started once
// from server New, next to the scheduler.
func (s *Server) runQuotaAutoRetry(ctx context.Context) {
	ticker := time.NewTicker(quotaAutoRetryTick)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.quotaAutoRetrySweep()
		}
	}
}

// quotaAutoRetrySweep reopens intents whose quota cooldown has elapsed and wakes
// the task so the planner dispatches them again. Terminal, paused and deleting
// tasks are skipped: a paused task must stay paused, and a settled one has no
// worker to run the reopened intent (see Manager.AssignTaskLLMProfiles).
func (s *Server) quotaAutoRetrySweep() {
	if s.m == nil || s.engine == nil {
		return
	}
	for _, task := range s.m.List() {
		state := task.lifecycleSnapshot()
		if isTerminalStatus(state.Status) || state.Paused || s.engine.IsDeleting(task.ID) {
			continue
		}
		n, err := task.Store.ReopenIntentsBlockedBefore(db.IntentBlockedLLMQuota, quotaAutoRetryCooldown)
		if err != nil {
			log.Printf("[quota-retry] task %s: reopen failed: %v", task.ID, err)
			continue
		}
		// The throughput gate reopens in seconds, not a period, so its intents are
		// eligible at the first sweep after a minute. Both classes are counted
		// separately because the activity row has to name the right window: calling
		// a one-minute throttle a "still closed after 10m0s" quota is what made a
		// recovered run read like a dead one.
		throttled, err := task.Store.ReopenIntentsBlockedBefore(db.IntentBlockedLLMThrottle, throttleAutoRetryCooldown)
		if err != nil {
			log.Printf("[quota-retry] task %s: throttle reopen failed: %v", task.ID, err)
			continue
		}
		if n+throttled == 0 {
			continue
		}
		// The row is the operator's only sign that the task did not silently
		// stall: without it a reopened intent looks like the run simply resumed.
		if n > 0 {
			s.engine.emitActivity(task, db.Activity{
				Worker:  "system",
				Kind:    "text",
				Summary: fmt.Sprintf("Provider quota window still closed after %s; retrying %d parked intent(s)", quotaAutoRetryCooldown, n),
			})
		}
		if throttled > 0 {
			s.engine.emitActivity(task, db.Activity{
				Worker:  "system",
				Kind:    "text",
				Summary: fmt.Sprintf("Provider throttling window reopened; retrying %d parked intent(s)", throttled),
			})
		}
		log.Printf("[quota-retry] task %s: reopened %d quota and %d throttled intent(s)", task.ID, n, throttled)
		task.Notify()
	}
}
