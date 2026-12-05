package agent

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/Autumn-27/norma/agentcore"
	"github.com/Autumn-27/norma/compaction"
	"github.com/Autumn-27/norma/llm"
)

func toolUseMsg(id string) llm.Message {
	return llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{{
		Type:  llm.BlockToolUse,
		ID:    id,
		Name:  "Bash",
		Input: []byte(`{"command":"nmap -sV target"}`),
	}}}
}

func toolResultMsg(id, text string) llm.Message {
	return llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{
		llm.ToolResultText(id, text, false),
	}}
}

func resultText(m llm.Message) string {
	for _, b := range m.Content {
		if b.Type == llm.BlockToolResult {
			var s strings.Builder
			for _, cb := range b.Content {
				s.WriteString(cb.Text)
			}
			return s.String()
		}
	}
	return ""
}

func TestBoundedContextViewPrunesOldResults(t *testing.T) {
	t.Setenv(boundedKeepEnv, "2")
	t.Setenv(boundedResultEnv, "100")
	t.Setenv(boundedOldEnv, "60")
	t.Setenv(boundedOldTotalEnv, "400")
	b := newBoundedContext(nil)

	const recent = 80
	const old = 500
	var msgs []llm.Message
	for i := 0; i < 5; i++ {
		id := string(rune('a' + i))
		msgs = append(msgs, toolUseMsg(id))
		size := old
		if i >= 3 {
			size = recent
		}
		msgs = append(msgs, toolResultMsg(id, strings.Repeat(string(rune('a'+i)), size)))
	}

	out := b.View(context.Background(), msgs)
	if len(out) != len(msgs) {
		t.Fatalf("View returned %d messages, want %d", len(out), len(msgs))
	}
	for i := 0; i < 3; i++ {
		got := resultText(out[i*2+1])
		if got == strings.Repeat(string(rune('a'+i)), old) {
			t.Fatalf("old result %d was not pruned", i)
		}
		if !strings.Contains(got, "pruned to save context") {
			t.Fatalf("old result %d has no prune marker: %q", i, got)
		}
	}
	for i := 3; i < 5; i++ {
		if got, want := resultText(out[i*2+1]), strings.Repeat(string(rune('a'+i)), recent); got != want {
			t.Fatalf("recent result %d changed: %q", i, got)
		}
	}
	// Every tool_use/tool_result pair must survive the projection.
	for i := 0; i < 5; i++ {
		if got := out[i*2].ToolUses(); len(got) != 1 || got[0].ID != string(rune('a'+i)) {
			t.Fatalf("tool_use %d was dropped: %+v", i, got)
		}
		if id := out[i*2+1].Content[0].ToolUseID; id != string(rune('a'+i)) {
			t.Fatalf("tool_result %d lost its tool_use_id: %q", i, id)
		}
	}
}

func TestBoundedContextViewDoesNotMutateHistory(t *testing.T) {
	t.Setenv(boundedKeepEnv, "1")
	t.Setenv(boundedResultEnv, "50")
	t.Setenv(boundedOldEnv, "40")
	t.Setenv(boundedOldTotalEnv, "100")
	b := newBoundedContext(nil)

	original := strings.Repeat("x", 500)
	msgs := []llm.Message{toolUseMsg("a"), toolResultMsg("a", original)}
	out := b.View(context.Background(), msgs)
	if out[1].Content[0].Content[0].Text == original {
		t.Fatal("View did not prune the result")
	}
	if got := msgs[1].Content[0].Content[0].Text; got != original {
		t.Fatal("View mutated the durable history")
	}
}

func TestBoundedContextViewKeepsSpillTail(t *testing.T) {
	t.Setenv(boundedKeepEnv, "1")
	t.Setenv(boundedResultEnv, "100")
	t.Setenv(boundedOldEnv, "600")
	t.Setenv(boundedOldTotalEnv, "2000")
	b := newBoundedContext(nil)

	spill := strings.Repeat("head ", 400) + "<persisted-output>Full output saved to /tmp/spill/output-1.txt</persisted-output>"
	out := b.View(context.Background(), []llm.Message{
		toolUseMsg("a"), toolResultMsg("a", spill),
		toolUseMsg("b"), toolResultMsg("b", "recent"),
	})
	got := resultText(out[1])
	if !strings.Contains(got, "/tmp/spill/output-1.txt") {
		t.Fatalf("pruned result lost the spill pointer: %q", got)
	}
}

func TestBoundedContextViewPreservesUntrustedFrame(t *testing.T) {
	t.Setenv(boundedKeepEnv, "0")
	t.Setenv(boundedResultEnv, "100")
	t.Setenv(boundedOldEnv, "160")
	t.Setenv(boundedOldTotalEnv, "1000")
	b := newBoundedContext(nil)

	framed := "<<<UNTRUSTED_OUTPUT 0123456789abcdef>>>>\n[data]\n" +
		strings.Repeat("z", 900) +
		"\n<<<END_UNTRUSTED_OUTPUT 0123456789abcdef>>>>"
	out := b.View(context.Background(), []llm.Message{toolUseMsg("a"), toolResultMsg("a", framed)})
	got := resultText(out[1])
	if !strings.HasPrefix(got, "<<<UNTRUSTED_OUTPUT 0123456789abcdef>>>>\n[data]\n") {
		t.Fatalf("opening frame lost: %q", got)
	}
	if !strings.HasSuffix(got, "\n<<<END_UNTRUSTED_OUTPUT 0123456789abcdef>>>>") {
		t.Fatalf("closing frame lost: %q", got)
	}
	if !strings.Contains(got, "pruned to save context") {
		t.Fatalf("body was not pruned: %q", got)
	}
}

func TestBoundedContextCountsCharactersNotBytes(t *testing.T) {
	t.Setenv(boundedKeepEnv, "1")
	t.Setenv(boundedResultEnv, "40")
	t.Setenv(boundedOldEnv, "240")
	t.Setenv(boundedOldTotalEnv, "1000")
	b := newBoundedContext(nil)

	// 30 CJK characters are 90 bytes. The cap is 40 characters, so a byte-based
	// count would prune this result; a character-based one leaves it intact.
	body := strings.Repeat("测", 30)
	out := b.View(context.Background(), []llm.Message{toolUseMsg("a"), toolResultMsg("a", body)})
	if got := resultText(out[1]); got != body {
		t.Fatalf("a 30-character result under a 40-character cap was trimmed: %q", got)
	}
}

func TestBoundedContextEnabled(t *testing.T) {
	for _, tc := range []struct {
		env  string
		want bool
	}{
		{"", true},
		{"0", false},
		{"false", false},
		{"off", false},
		{"no", false},
		{" FALSE ", false},
		{"1", true},
		{"on", true},
		{"anything", true},
	} {
		t.Setenv(boundedContextEnv, tc.env)
		if got := boundedContextEnabled(); got != tc.want {
			t.Errorf("%s=%q: got %v, want %v", boundedContextEnv, tc.env, got, tc.want)
		}
	}
}

type fakeCompactor struct{}

func (fakeCompactor) Pre(_ context.Context, msgs []llm.Message, _ int) []llm.Message { return msgs }
func (fakeCompactor) Reactive(_ context.Context, msgs []llm.Message) ([]llm.Message, bool) {
	return msgs, false
}
func (fakeCompactor) IsOverflow(error) bool { return false }

func TestApplyContextManager(t *testing.T) {
	t.Setenv(boundedContextEnv, "1")
	t.Run("installs bounded context", func(t *testing.T) {
		opts := &agentcore.Options{Compaction: &compaction.Config{ContextWindow: 200000}}
		applyContextManager(opts)
		if opts.Compactor == nil {
			t.Fatal("Compactor was not installed")
		}
		if opts.Compaction != nil {
			t.Fatal("Compaction must be cleared when the host compactor takes over")
		}
	})
	t.Run("keeps the built-in compaction as a fallback", func(t *testing.T) {
		opts := &agentcore.Options{Compaction: &compaction.Config{ContextWindow: 200000}}
		applyContextManager(opts)
		b, ok := opts.Compactor.(*boundedContext)
		if !ok {
			t.Fatalf("Compactor is %T, want *boundedContext", opts.Compactor)
		}
		if b.fallback == nil {
			t.Fatal("the built-in compaction was dropped instead of delegated")
		}
		// The delegation must preserve the overflow verdict: without it a real
		// context-length error would no longer reach the reactive summarizer.
		if !b.IsOverflow(errors.New("anthropic: status 400: prompt is too long")) {
			t.Fatal("IsOverflow lost the fallback's verdict on a prompt-too-long error")
		}
		if b.IsOverflow(errors.New("network timeout")) {
			t.Fatal("IsOverflow claimed an unrelated error")
		}
	})
	t.Run("leaves noa's compactor alone", func(t *testing.T) {
		existing := fakeCompactor{}
		opts := &agentcore.Options{Compactor: existing, Compaction: &compaction.Config{ContextWindow: 200000}}
		applyContextManager(opts)
		if opts.Compactor != existing {
			t.Fatal("applyContextManager replaced an existing compactor")
		}
	})
	t.Run("disabled leaves built-in compaction", func(t *testing.T) {
		t.Setenv(boundedContextEnv, "0")
		comp := &compaction.Config{ContextWindow: 200000}
		opts := &agentcore.Options{Compaction: comp}
		applyContextManager(opts)
		if opts.Compactor != nil || opts.Compaction != comp {
			t.Fatalf("disabled: Compactor=%v Compaction=%v", opts.Compactor, opts.Compaction)
		}
	})
}

func TestBoundedContextUnsetKeepsEnabled(t *testing.T) {
	t.Setenv(boundedContextEnv, "0") // register restoration
	os.Unsetenv(boundedContextEnv)
	if !boundedContextEnabled() {
		t.Fatal("bounded context must be on when the env is unset")
	}
}

// TestPruneMiddleNeverGrows guards the projection's contract: trimming a result
// must never make the request larger. A result only just over the limit is
// shorter than the prune notice, so the guard has to leave it alone.
func TestPruneMiddleNeverGrows(t *testing.T) {
	for _, limit := range []int{boundedPlaceholder, boundedOldDefault, boundedResultDefault} {
		for size := 1; size <= 3000; size++ {
			in := strings.Repeat("x", size)
			out := pruneMiddle(in, limit)
			if len(out) > len(in) {
				t.Fatalf("limit=%d size=%d: pruneMiddle grew the text to %d bytes", limit, size, len(out))
			}
			if len(out) > limit+200 {
				t.Fatalf("limit=%d size=%d: pruneMiddle produced %d bytes, far over the limit", limit, size, len(out))
			}
		}
	}
}
