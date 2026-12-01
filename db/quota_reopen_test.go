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
