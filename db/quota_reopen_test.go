package db

import (
	"testing"
	"time"
)

// TestReopenIntentsBlockedBefore pins the cooldown semantics the quota auto-retry
// sweep depends on: an intent parked a moment ago is left alone, one parked past
// the cooldown reopens, and intents parked for a different reason are untouched.
func TestReopenIntentsBlockedBefore(t *testing.T) {
	d, err := Open(testDSN(t))
	if err != nil {
		SkipPGUnavailable(t, err)
	}
	t.Cleanup(func() { d.Close() })

	expID, err := d.CreateExploration("quota cooldown", "reopen only past the cooldown")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Exec(`DELETE FROM explorations WHERE id=$1`, expID) })
	store := d.Exploration(expID)

	add := func(summary, reason string) int64 {
		t.Helper()
		id, err := store.AddIntent(map[string]any{"summary": summary}, 1, nil, "planner")
		if err != nil {
			t.Fatal(err)
		}
		token, err := store.ClaimIntentToken(id, "work#1")
		if err != nil || token == "" {
			t.Fatalf("claim %s: token=%q err=%v", summary, token, err)
		}
		if err := store.SettleIntentClaimBlocked(id, token, reason); err != nil {
			t.Fatal(err)
		}
		return id
	}
	ageBlock := func(id int64, age time.Duration) {
		t.Helper()
		if _, err := d.Exec(`UPDATE exploration_nodes SET completed_at = now() - make_interval(secs => $2) WHERE id=$1`, id, age.Seconds()); err != nil {
			t.Fatal(err)
		}
	}

	fresh := add("just parked", IntentBlockedLLMQuota)
	aged := add("parked a while ago", IntentBlockedLLMQuota)
	other := add("parked for another reason", "target_unreachable")
	ageBlock(aged, 11*time.Minute)
	ageBlock(other, 11*time.Minute)

	n, err := store.ReopenIntentsBlockedBefore(IntentBlockedLLMQuota, 10*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("reopened=%d, want 1 (only the aged quota block)", n)
	}

	if row := readClaimRow(t, d, fresh); row.state != "blocked" || !row.blockedReason.Valid {
		t.Fatalf("fresh block state=%q reason=%v, want still blocked with its reason", row.state, row.blockedReason)
	}
	if row := readClaimRow(t, d, aged); row.state != "open" || row.blockedReason.Valid {
		t.Fatalf("aged block state=%q reason=%v, want open with the reason cleared", row.state, row.blockedReason)
	}
	if row := readClaimRow(t, d, other); row.state != "blocked" || !row.blockedReason.Valid {
		t.Fatalf("other reason state=%q reason=%v, want untouched", row.state, row.blockedReason)
	}

	// Reopening cleared completed_at, so re-blocking starts a fresh cooldown rather
	// than reopening again on the very next tick.
	again, err := store.ReopenIntentsBlockedBefore(IntentBlockedLLMQuota, 10*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if again != 0 {
		t.Fatalf("second sweep reopened=%d, want 0", again)
	}
}

// The free-tier throughput gate is parked under its own reason so it can reopen
// after a minute instead of waiting out the period-cap cooldown. The two reasons
// must stay independent: a short sweep must not touch a real quota block, and a
// long sweep must still honour its own cooldown.
func TestReopenIntentsBlockedBeforeThrottleCooldown(t *testing.T) {
	d, err := Open(testDSN(t))
	if err != nil {
		SkipPGUnavailable(t, err)
	}
	t.Cleanup(func() { d.Close() })

	expID, err := d.CreateExploration("throttle cooldown", "reopen throttled intents after a minute")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Exec(`DELETE FROM explorations WHERE id=$1`, expID) })
	store := d.Exploration(expID)

	add := func(summary, reason string, age time.Duration) int64 {
		t.Helper()
		id, err := store.AddIntent(map[string]any{"summary": summary}, 1, nil, "planner")
		if err != nil {
			t.Fatal(err)
		}
		token, err := store.ClaimIntentToken(id, "work#1")
		if err != nil || token == "" {
			t.Fatalf("claim %s: token=%q err=%v", summary, token, err)
		}
		if err := store.SettleIntentClaimBlocked(id, token, reason); err != nil {
			t.Fatal(err)
		}
		if _, err := d.Exec(`UPDATE exploration_nodes SET completed_at = now() - make_interval(secs => $2) WHERE id=$1`, id, age.Seconds()); err != nil {
			t.Fatal(err)
		}
		return id
	}

	throttled := add("throttled a while ago", IntentBlockedLLMThrottle, 2*time.Minute)
	quota := add("really out of quota", IntentBlockedLLMQuota, 2*time.Minute)
	fresh := add("throttled just now", IntentBlockedLLMThrottle, 10*time.Second)

	n, err := store.ReopenIntentsBlockedBefore(IntentBlockedLLMThrottle, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("reopened=%d, want 1 (only the aged throttle block)", n)
	}
	if row := readClaimRow(t, d, throttled); row.state != "open" || row.blockedReason.Valid {
		t.Fatalf("throttled state=%q reason=%v, want open with the reason cleared", row.state, row.blockedReason)
	}
	if row := readClaimRow(t, d, fresh); row.state != "blocked" {
		t.Fatalf("fresh throttle state=%q, want still blocked inside the cooldown", row.state)
	}
	if row := readClaimRow(t, d, quota); row.state != "blocked" || row.blockedReason.String != IntentBlockedLLMQuota {
		t.Fatalf("quota state=%q reason=%q, want untouched by the short sweep", row.state, row.blockedReason.String)
	}
}
