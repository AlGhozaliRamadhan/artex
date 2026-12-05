package agent

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/db"
)

// saturatedWorkerOverview builds the late-task shape that used to put ~39 KB
// into every worker turn: many goals, intents, facts, findings and digests.
func saturatedWorkerOverview() map[string]any {
	long := strings.Repeat("s", 160)
	goals := make([]map[string]any, 0, 20)
	for i := 0; i < 20; i++ {
		goals = append(goals, map[string]any{"id": int64(i + 1), "state": "open", "text": fmt.Sprintf("goal-%d %s", i, long)})
	}
	open := make([]map[string]any, 0, 30)
	for i := 0; i < 30; i++ {
		open = append(open, map[string]any{"id": int64(100 + i), "state": "open", "summary": fmt.Sprintf("open-%d", i), "parents": []int64{1, 2}, "yields": []int64{3}})
	}
	running := make([]map[string]any, 0, 20)
	for i := 0; i < 20; i++ {
		running = append(running, map[string]any{"id": int64(200 + i), "state": "running", "summary": fmt.Sprintf("run-%d", i)})
	}
	done := make([]map[string]any, 0, 12)
	for i := 0; i < 12; i++ {
		done = append(done, map[string]any{"id": int64(300 + i), "state": "done", "summary": fmt.Sprintf("done-%d", i)})
	}
	facts := make([]map[string]any, 0, 20)
	for i := 0; i < 20; i++ {
		facts = append(facts, map[string]any{"id": int64(400 + i), "summary": fmt.Sprintf("fact-%d", i), "confidence": "observed"})
	}
	findings := make([]map[string]any, 0, 10)
	for i := 0; i < 10; i++ {
		findings = append(findings, map[string]any{"id": int64(500 + i), "summary": fmt.Sprintf("finding-%d", i), "status": "confirmed"})
	}
	digests := make([]map[string]any, 0, 15)
	for i := 0; i < 15; i++ {
		digests = append(digests, map[string]any{"id": int64(600 + i), "body": strings.Repeat("d", 800), "member_count": 12})
	}
	hints := make([]map[string]any, 0, 20)
	creds := make([]map[string]any, 0, 20)
	hypotheses := make([]map[string]any, 0, 20)
	closedHypotheses := make([]map[string]any, 0, 20)
	held := make([]map[string]any, 0, 20)
	required := make([]map[string]any, 0, 20)
	closed := make([]map[string]any, 0, 20)
	gates := make([]map[string]any, 0, 20)
	for i := 0; i < 20; i++ {
		hints = append(hints, map[string]any{"id": int64(700 + i), "state": "active", "text": long, "origin": "human"})
		creds = append(creds, map[string]any{"domain": "t.example", "username": fmt.Sprintf("u%d", i), "source": "agent"})
		hypotheses = append(hypotheses, map[string]any{"id": int64(800 + i), "hypothesis": long})
		closedHypotheses = append(closedHypotheses, map[string]any{"id": int64(850 + i), "hypothesis": long, "close_reason": "refuted"})
		held = append(held, map[string]any{"id": int64(900 + i), "holder": "w", "verb": "v", "object": "o", "verified": true})
		required = append(required, map[string]any{"id": int64(1000 + i), "verb": "v", "object": "o"})
		closed = append(closed, map[string]any{"id": int64(1100 + i), "verb": "v", "object": "o", "close_reason": "done"})
		gates = append(gates, map[string]any{"id": int64(1200 + i), "host": "t.example", "path": "/login", "fact_id": int64(i)})
	}
	return map[string]any{
		"task":                  map[string]any{"description": "task", "goal": "goal"},
		"goals":                 goals,
		"open_intents":          open,
		"running_intents":       running,
		"recent_done_intents":   done,
		"done_intents_total":    400,
		"frontier_open":         120,
		"recent_facts":          facts,
		"finding_list":          findings,
		"findings_total":        10,
		"facts":                 900,
		"cold_digests":          digests,
		"hints":                 hints,
		"task_credentials":      creds,
		"open_hypotheses":       hypotheses,
		"closed_hypotheses":     closedHypotheses,
		"capabilities_held":     held,
		"capabilities_required": required,
		"capabilities_closed":   closed,
		"gate_constants":        gates,
		"coverage":              map[string]any{"pct": 40},
	}
}

func TestWorkerOverviewWindowCapsEveryList(t *testing.T) {
	data := saturatedWorkerOverview()
	workerOverviewView(data)

	cases := []struct {
		key string
		cap int
	}{
		{"goals", workerOverviewGoalsCap},
		{"open_intents", workerOverviewOpenCap},
		{"running_intents", workerOverviewRunningCap},
		{"recent_done_intents", workerOverviewDoneCap},
		{"recent_facts", workerOverviewFactsCap},
		{"finding_list", workerOverviewFindingsCap},
		{"cold_digests", workerOverviewDigestsCap},
		{"hints", workerOverviewHintsCap},
		{"task_credentials", workerOverviewCredentialsCap},
		{"open_hypotheses", workerOverviewHypothesesCap},
		{"closed_hypotheses", workerOverviewHypothesesCap},
		{"capabilities_held", workerOverviewCapabilitiesCap},
		{"capabilities_required", workerOverviewCapabilitiesCap},
		{"capabilities_closed", workerOverviewCapabilitiesCap},
		{"gate_constants", workerOverviewGateConstCap},
	}
	for _, tc := range cases {
		if got := len(data[tc.key].([]map[string]any)); got != tc.cap {
			t.Errorf("%s: %d entries, want %d", tc.key, got, tc.cap)
		}
	}
	// The window keeps the newest-first order, not an arbitrary subset.
	if got := data["goals"].([]map[string]any)[0]["text"]; !strings.HasPrefix(got.(string), "goal-0 ") {
		t.Errorf("goals window dropped the first entry: %v", got)
	}
	if got := data["recent_facts"].([]map[string]any)[0]["summary"]; got != "fact-0" {
		t.Errorf("facts window dropped the first entry: %v", got)
	}
	// Real totals survive the cut, so the model knows more exists.
	for key, want := range map[string]any{
		"goals_total":                 20,
		"running_intents_total":       20,
		"hints_total":                 20,
		"task_credentials_total":      20,
		"open_hypotheses_total":       20,
		"closed_hypotheses_total":     20,
		"capabilities_held_total":     20,
		"capabilities_required_total": 20,
		"capabilities_closed_total":   20,
		"gate_constants_total":        20,
		"frontier_open":               120,
		"done_intents_total":          400,
		"facts":                       900,
		"findings_total":              10,
	} {
		if got := data[key]; got != want {
			t.Errorf("%s = %v, want %v", key, got, want)
		}
	}
	// Dropped digest bodies keep addressable ids.
	more, _ := data["cold_digests_more"].([]int64)
	if len(more) != 15-workerOverviewDigestsCap {
		t.Fatalf("cold_digests_more has %d ids, want %d", len(more), 15-workerOverviewDigestsCap)
	}
	if more[0] != 605 {
		t.Errorf("cold_digests_more[0] = %d, want 605", more[0])
	}
}

func TestWorkerOverviewStaysUnderLaunchBudget(t *testing.T) {
	out := renderWorkerGraphOverview(saturatedWorkerOverview(), newDataEnvelope())
	if len(out) > 20000 {
		t.Fatalf("worker overview is %d bytes on a saturated task, want <= 20000", len(out))
	}
	if strings.Contains(out, `"coverage"`) {
		t.Fatalf("coverage leaked into the worker overview")
	}
	// Every category still has a representative.
	for _, want := range []string{"goal-0 ", "open-0", "run-0", "fact-0", "finding-0", "cold_digests"} {
		if !strings.Contains(out, want) {
			t.Errorf("worker overview lost %q", want)
		}
	}
}

func saturatedTaskBrief() TaskBrief {
	long := strings.Repeat("b", 160)
	brief := TaskBrief{
		ActiveGoals:           make([]map[string]any, 0, 20),
		OpenAndRunningIntents: make([]map[string]any, 0, 100),
		OpenHypotheses:        make([]map[string]any, 0, 20),
		CapabilitiesHeld:      make([]map[string]any, 0, 20),
		CapabilitiesRequired:  make([]map[string]any, 0, 20),
		LastFacts:             make([]map[string]any, 0, 5),
		LastFindings:          make([]map[string]any, 0, 5),
	}
	for i := 0; i < 20; i++ {
		brief.ActiveGoals = append(brief.ActiveGoals, map[string]any{"id": int64(i), "state": "open", "summary": long})
		brief.OpenHypotheses = append(brief.OpenHypotheses, map[string]any{"id": int64(i), "hypothesis": long})
		brief.CapabilitiesHeld = append(brief.CapabilitiesHeld, map[string]any{"id": int64(i), "holder": "w", "verb": "v", "object": "o"})
		brief.CapabilitiesRequired = append(brief.CapabilitiesRequired, map[string]any{"id": int64(i), "verb": "v", "object": "o"})
	}
	for i := 0; i < 100; i++ {
		state := "open"
		if i%10 == 0 {
			state = "running"
		}
		brief.OpenAndRunningIntents = append(brief.OpenAndRunningIntents, map[string]any{"id": int64(i), "state": state, "summary": long, "holder": "work#9"})
	}
	for i := 0; i < 5; i++ {
		brief.LastFacts = append(brief.LastFacts, map[string]any{"id": int64(i), "summary": long})
		brief.LastFindings = append(brief.LastFindings, map[string]any{"id": int64(i), "summary": long})
	}
	return brief
}

func TestInlineBriefCapsLaunchBlock(t *testing.T) {
	brief := saturatedTaskBrief()
	rendered := renderWorkerTaskBrief(brief, newDataEnvelope())
	if len(rendered) > 9000 {
		t.Fatalf("inline task_brief is %d bytes, want <= 9000", len(rendered))
	}
	for _, want := range []string{
		`"active_goals_total":20`,
		`"open_and_running_intents_total":100`,
		`"open_hypotheses_total":20`,
		`"capabilities_held_total":20`,
		`"capabilities_required_total":20`,
	} {
		if !strings.Contains(rendered, want) {
			t.Errorf("inline task_brief missing %s", want)
		}
	}
	// The full snapshot the task_brief tool reads is unchanged; only the inline
	// copy is windowed.
	if len(brief.ActiveGoals) != 20 || len(brief.OpenAndRunningIntents) != 100 {
		t.Fatalf("inlineBrief mutated the caller's snapshot")
	}
	if brief.OpenAndRunningIntents[1]["state"] != "open" {
		t.Fatalf("inlineBrief reordered the caller's slice")
	}
}

func TestOrderBriefIntentsRunningFirst(t *testing.T) {
	in := []map[string]any{
		{"id": int64(1), "state": "open"},
		{"id": int64(2), "state": "running"},
		{"id": int64(3), "state": "paused"},
		{"id": int64(4), "state": "running"},
	}
	got := orderBriefIntents(in)
	want := []int64{2, 4, 3, 1}
	for i, id := range want {
		if got[i]["id"] != id {
			t.Fatalf("position %d = %v, want %d", i, got[i]["id"], id)
		}
	}
	if in[0]["id"] != int64(1) {
		t.Fatalf("orderBriefIntents mutated its input")
	}
}

func TestWorkerIntentAssetsDropBookkeepingAndCap(t *testing.T) {
	assets := make([]*db.Asset, 0, 20)
	for i := 1; i <= 20; i++ {
		assets = append(assets, &db.Asset{
			ID:        int64(i),
			Type:      "endpoint",
			URL:       fmt.Sprintf("https://t.example/api/%d", i),
			TaskIDs:   []int64{1, 2, 3, 4},
			LastSeen:  "2026-12-05",
			PageTitle: "title",
			Auth:      []map[string]any{{"type": "bearer", "token": "t"}},
		})
	}
	js, err := json.Marshal(assets)
	if err != nil {
		t.Fatal(err)
	}
	out, err := workerIntentAssetRecords(js)
	if err != nil {
		t.Fatal(err)
	}
	var payload struct {
		Assets  []map[string]any `json:"assets"`
		More    int              `json:"more_assets"`
		MoreIDs []int64          `json:"more_asset_ids"`
		Note    string           `json:"more_note"`
	}
	if err := json.Unmarshal(out, &payload); err != nil {
		t.Fatal(err)
	}
	if len(payload.Assets) != workerIntentAssetCap || payload.More != 20-workerIntentAssetCap {
		t.Fatalf("window = %d assets + %d more, want %d + %d", len(payload.Assets), payload.More, workerIntentAssetCap, 20-workerIntentAssetCap)
	}
	if len(payload.MoreIDs) != 20-workerIntentAssetCap || payload.MoreIDs[0] != 17 {
		t.Fatalf("more_asset_ids = %v", payload.MoreIDs)
	}
	if payload.Note == "" {
		t.Fatal("missing retrieval note")
	}
	first := payload.Assets[0]
	for _, key := range []string{"task_ids", "last_seen", "task_source", "task_source_summary", "task_source_node_id", "extra"} {
		if _, ok := first[key]; ok {
			t.Errorf("bookkeeping field %q survived", key)
		}
	}
	for _, key := range []string{"id", "url", "page_title", "auth"} {
		if _, ok := first[key]; !ok {
			t.Errorf("target field %q was dropped", key)
		}
	}
}
