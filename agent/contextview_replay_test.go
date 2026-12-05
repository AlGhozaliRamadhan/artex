package agent

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/Autumn-27/norma/llm"
	"github.com/Autumn-27/norma/tool"
)

// replayRow is one recorded request body exported from llm_records.
type replayRow struct {
	ID       int64
	Worker   string
	Task     string
	Tokens   int
	Latency  int
	Status   string
	Messages []llm.Message
	RawBytes int
}

func replayLoad(t *testing.T, path string) []replayRow {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	br := bufio.NewReaderSize(f, 1<<20)
	var rows []replayRow
	line := 0
	for {
		b, err := br.ReadString('\n')
		if len(b) == 0 && err != nil {
			break
		}
		line++
		b = strings.TrimRight(b, "\r\n")
		parts := strings.SplitN(b, "|", 7)
		if len(parts) != 7 {
			t.Fatalf("line %d: %d fields", line, len(parts))
		}
		raw, err := base64.StdEncoding.DecodeString(parts[6])
		if err != nil {
			t.Fatalf("line %d: %v", line, err)
		}
		var body struct {
			Messages []llm.Message `json:"messages"`
		}
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Fatalf("line %d: %v", line, err)
		}
		var r replayRow
		fmt.Sscanf(parts[0], "%d", &r.ID)
		r.Worker, r.Task, r.Status = parts[1], parts[2], parts[5]
		fmt.Sscanf(parts[3], "%d", &r.Tokens)
		fmt.Sscanf(parts[4], "%d", &r.Latency)
		r.Messages = body.Messages
		r.RawBytes = len(raw)
		rows = append(rows, r)
	}
	return rows
}

// replayCapBlock emulates the new ARTEX_TOOL_OUTPUT_CHARS head cap: the untrusted
// frame is split off (as norma's boundaryCap does), the body is bounded and
// spilled with the production Capture helper, and the frame is restored.
func replayCapBlock(b llm.ContentBlock, limit int, dir string) llm.ContentBlock {
	var sb strings.Builder
	for _, cb := range b.Content {
		sb.WriteString(cb.Text)
	}
	text := sb.String()
	prefix, body, suffix := splitUntrustedFrame(text)
	if utf8.RuneCountInString(body) > limit {
		body = tool.Capture(&tool.ToolContext{OutputDir: dir, MaxOutputChars: limit}, body)
	}
	b.Content = []llm.ContentBlock{llm.TextBlock(prefix + body + suffix)}
	return b
}

func replayClone(msgs []llm.Message) []llm.Message {
	out := make([]llm.Message, len(msgs))
	for i, m := range msgs {
		out[i] = llm.Message{Role: m.Role, Content: append([]llm.ContentBlock(nil), m.Content...)}
	}
	return out
}

func replayToolChars(msgs []llm.Message) int {
	n := 0
	for _, m := range msgs {
		for _, b := range m.Content {
			if b.Type == llm.BlockToolResult {
				n += toolResultChars(b)
			}
		}
	}
	return n
}

func replayToolCount(msgs []llm.Message) int {
	n := 0
	for _, m := range msgs {
		for _, b := range m.Content {
			if b.Type == llm.BlockToolResult {
				n++
			}
		}
	}
	return n
}

func replayPercentile(xs []int, p float64) int {
	if len(xs) == 0 {
		return 0
	}
	c := append([]int(nil), xs...)
	sort.Ints(c)
	i := int(p * float64(len(c)-1))
	return c[i]
}

// replayPairing reports how many tool_use blocks and tool_result blocks a
// message list carries; the projection must keep the two sides paired.
func replayPairing(msgs []llm.Message) (uses, results int) {
	for _, m := range msgs {
		for _, b := range m.Content {
			switch b.Type {
			case llm.BlockToolUse:
				uses++
			case llm.BlockToolResult:
				results++
			}
		}
	}
	return uses, results
}

func replayBlockCount(msgs []llm.Message, typ llm.BlockType) int {
	n := 0
	for _, m := range msgs {
		for _, b := range m.Content {
			if b.Type == typ {
				n++
			}
		}
	}
	return n
}

// TestBoundedContextReplayRecordedTraffic projects every recorded model request
// from the live database through the shipping tool head cap and the shipping
// bounded view, then reports the delta per lane. It never contacts a provider
// and is skipped unless ARTEX_REPLAY_FILE points at the psql export described
// in docs/context-telemetry.md.
func TestBoundedContextReplayRecordedTraffic(t *testing.T) {
	path := os.Getenv("ARTEX_REPLAY_FILE")
	if path == "" {
		t.Skip("ARTEX_REPLAY_FILE not set")
	}
	dir := t.TempDir()
	rows := replayLoad(t, path)
	t.Logf("loaded %d recorded requests from %s", len(rows), path)

	type agg struct {
		rows, changed    int
		oldChars, capNew int
		viewNew          int
		tokens           int
		tokenRows        int
		ratios           []int
		cuts             []int
		heavyRows        int
		heavyOld         int
		heavyNew         int
		tokOldChars      int
		tokNewChars      int
		oldSizes         []int
		viewSizes        []int
		maxOld, maxNew   int
		results          int
	}
	byWorker := map[string]*agg{}
	// Deduplicate identical request bodies, but keep the token count from the
	// copy that actually produced a model response: an error retry and its
	// successful replay share a body, and the retry carries no usage.
	type bodyKey [32]byte
	seenAt := map[bodyKey]int{}
	var deduped []replayRow
	for _, r := range rows {
		h := sha256.Sum256(mustMarshal(r.Messages))
		if i, ok := seenAt[h]; ok {
			if r.Tokens > deduped[i].Tokens {
				deduped[i].Tokens = r.Tokens
			}
			continue
		}
		seenAt[h] = len(deduped)
		deduped = append(deduped, r)
	}
	rows = deduped
	unique := len(rows)
	for _, r := range rows {
		a := byWorker[r.Worker]
		if a == nil {
			a = &agg{}
			byWorker[r.Worker] = a
		}
		msgs := replayClone(r.Messages)
		old := replayToolChars(msgs)
		if old == 0 {
			continue
		}
		a.rows++
		a.oldChars += old
		if r.Tokens > 0 {
			a.tokenRows++
		}
		a.results += replayToolCount(msgs)
		a.oldSizes = append(a.oldSizes, old)
		if old > a.maxOld {
			a.maxOld = old
		}
		// Stage 1: the 8,000-character head cap on what the transcript stores.
		capped := replayClone(msgs)
		for i := range capped {
			for j := range capped[i].Content {
				if capped[i].Content[j].Type == llm.BlockToolResult {
					capped[i].Content[j] = replayCapBlock(capped[i].Content[j], 8000, dir)
				}
			}
		}
		capNew := replayToolChars(capped)
		a.capNew += capNew
		// Stage 2: the per-request bounded view.
		beforeMarshal := mustMarshal(capped)
		viewed := newBoundedContext(nil).View(context.Background(), capped)
		if after := mustMarshal(capped); string(after) != string(beforeMarshal) {
			t.Fatalf("id=%d: View mutated its input transcript", r.ID)
		}
		if uses, results := replayPairing(viewed); uses != replayBlockCount(capped, llm.BlockToolUse) || results != replayBlockCount(capped, llm.BlockToolResult) {
			t.Fatalf("id=%d: tool_use/tool_result pairing changed (uses=%d results=%d)", r.ID, uses, results)
		}
		viewNew := replayToolChars(viewed)
		if baseNew := replayToolChars(llm.MessagesForAPI(capped)); viewNew > baseNew {
			t.Fatalf("id=%d: projection grew the tool text (%d -> %d, normalized baseline %d)", r.ID, old, viewNew, baseNew)
		}
		a.cuts = append(a.cuts, int(100*float64(old-viewNew)/float64(old)))
		if r.Tokens > 0 {
			// Percent of that request's real prompt size that the projection
			// removes, estimated from the measured bytes-per-token ratio.
			a.ratios = append(a.ratios, int(100*float64(old-viewNew)/3.53/float64(r.Tokens)))
			a.tokens += r.Tokens
			a.tokOldChars += old
			a.tokNewChars += viewNew
			if old > 20000 {
				a.heavyRows++
				a.heavyOld += old
				a.heavyNew += viewNew
			}
		}
		a.viewNew += viewNew
		a.viewSizes = append(a.viewSizes, viewNew)
		if viewNew > a.maxNew {
			a.maxNew = viewNew
		}
		if viewNew != old {
			a.changed++
		}
	}

	names := make([]string, 0, len(byWorker))
	for n := range byWorker {
		names = append(names, n)
	}
	sort.Strings(names)
	const bpt = 3.53 // measured total-context bytes per token on this database
	var totalOld, totalNew, totalTokens int
	for _, n := range names {
		a := byWorker[n]
		if a.rows == 0 {
			continue
		}
		saved := a.oldChars - a.viewNew
		totalOld += a.oldChars
		totalNew += a.viewNew
		totalTokens += a.tokens
		pct := 100 * float64(saved) / float64(a.oldChars)
		line := fmt.Sprintf("%-8s requests=%3d changed=%3d results=%4d toolbytes old avg=%6d p50=%6d max=%6d -> new avg=%6d p50=%6d max=%6d (%.1f%% cut) est.saved=%6dkB ~%6d tok",
			n, a.rows, a.changed, a.results,
			a.oldChars/a.rows, replayPercentile(a.oldSizes, 0.5), a.maxOld,
			a.viewNew/a.rows, replayPercentile(a.viewSizes, 0.5), a.maxNew,
			pct, saved/1024, int(float64(saved)/bpt))
		line = strings.TrimSpace(line) + fmt.Sprintf(" cut p50=%d%%", replayPercentile(a.cuts, 0.5))
		if a.tokenRows > 0 {
			line += fmt.Sprintf(" | real prompt: rows=%d avg input=%d tok, token-weighted saved=%.1f%% (row p50=%d%% p90=%d%%)",
				a.tokenRows, a.tokens/a.tokenRows,
				100*float64(a.tokOldChars-a.tokNewChars)/bpt/float64(a.tokens),
				replayPercentile(a.ratios, 0.5), replayPercentile(a.ratios, 0.9))
			if a.heavyRows > 0 {
				line += fmt.Sprintf("; heavy turns (>20k tool chars)=%d cut=%.0f%%", a.heavyRows, 100*float64(a.heavyOld-a.heavyNew)/float64(a.heavyOld))
			}
		}
		t.Log(line)
	}
	if totalOld > 0 {
		t.Logf("ALL: unique requests=%d old tool bytes=%d new=%d saved=%.1f%% (~%d tokens at %.2f B/tok); recorded input tokens on token-bearing rows=%d",
			unique, totalOld, totalNew, 100*float64(totalOld-totalNew)/float64(totalOld), int(float64(totalOld-totalNew)/bpt), bpt, totalTokens)
	}
}

func mustMarshal(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}
