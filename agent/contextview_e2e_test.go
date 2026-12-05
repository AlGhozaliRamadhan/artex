package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"iter"
	"os"
	"strings"
	"testing"

	"github.com/Autumn-27/norma/agentcore"
	"github.com/Autumn-27/norma/llm"
	"github.com/Autumn-27/norma/permission"
	"github.com/Autumn-27/norma/tool"
)

// scriptedProvider drives a fixed tool-call script and records every
// CompletionRequest the harness actually built. It is a fake model, not a fake
// context: the requests it receives have gone through norma's real request
// assembly, including the host ContextView, which is the thing under test.
type scriptedProvider struct {
	toolCalls int
	calls     int
	requests  []llm.CompletionRequest
}

func (p *scriptedProvider) Stream(_ context.Context, req llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	p.requests = append(p.requests, req)
	p.calls++
	call := p.calls
	return func(yield func(llm.StreamEvent, error) bool) {
		if call <= p.toolCalls {
			events := []llm.StreamEvent{
				{Type: llm.SEToolUseStart, ToolID: fmt.Sprintf("call-%d", call), ToolName: "BigOutput"},
				{Type: llm.SEToolInputJSON, Text: `{}`},
				{Type: llm.SEMessageDelta, StopReason: "tool_use"},
			}
			for _, ev := range events {
				if !yield(ev, nil) {
					return
				}
			}
			return
		}
		for _, ev := range []llm.StreamEvent{
			{Type: llm.SETextDelta, Text: "done"},
			{Type: llm.SEMessageDelta, StopReason: "end_turn"},
		} {
			if !yield(ev, nil) {
				return
			}
		}
	}
}

func (p *scriptedProvider) Complete(ctx context.Context, req llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	acc := llm.NewAccumulator()
	for ev, err := range p.Stream(ctx, req) {
		if err != nil {
			return llm.Message{}, "", llm.Usage{}, err
		}
		acc.Add(ev)
	}
	return acc.Message(), acc.StopReason, acc.Usage, nil
}

// requestToolResults returns the text of every tool result in a request, in
// transcript order.
func requestToolResults(req llm.CompletionRequest) []string {
	var out []string
	for _, m := range req.Messages {
		for _, b := range m.Content {
			if b.Type != llm.BlockToolResult {
				continue
			}
			var sb strings.Builder
			for _, cb := range b.Content {
				sb.WriteString(cb.Text)
			}
			out = append(out, sb.String())
		}
	}
	return out
}

func sumLen(in []string) int {
	n := 0
	for _, s := range in {
		n += len(s)
	}
	return n
}

// TestBoundedContextCapsTheRealRequest runs six oversized tool calls through the
// real harness loop and compares the request bodies with the view on and off.
// This is the end-to-end proof that the projection reaches the model: the unit
// tests on View() only prove the function, and the launch tests only prove the
// renderer.
func TestBoundedContextCapsTheRealRequest(t *testing.T) {
	payload := "BEGIN-" + strings.Repeat("x", 20000) + "-END"
	const toolCalls = 6

	run := func(t *testing.T, bounded bool) []llm.CompletionRequest {
		t.Helper()
		if bounded {
			t.Setenv(boundedContextEnv, "1")
		} else {
			t.Setenv(boundedContextEnv, "0")
		}
		spill := t.TempDir()
		prov := &scriptedProvider{toolCalls: toolCalls}
		big := tool.Build(tool.Spec{
			Name:   "BigOutput",
			Schema: map[string]any{"type": "object"},
			Run: func(context.Context, json.RawMessage, *tool.ToolContext) (tool.Result, error) {
				return tool.Text(payload), nil
			},
		})
		opts := agentcore.Options{
			Provider:           prov,
			Tools:              []tool.CoreTool{big},
			MaxTurns:           toolCalls + 2,
			WorkingDir:         t.TempDir(),
			ToolOutputDir:      spill,
			MaxToolOutputChars: 8000,
			PermissionMode:     permission.ModeBypass,
		}
		applyContextManager(&opts)
		if _, _, err := captureRun(context.Background(), opts, "go", nil); err != nil {
			t.Fatalf("run (bounded=%v): %v", bounded, err)
		}
		if len(prov.requests) != toolCalls+1 {
			t.Fatalf("bounded=%v: %d model calls, want %d", bounded, len(prov.requests), toolCalls+1)
		}
		t.Logf("bounded=%v: %d calls, tool-text per request: %s",
			bounded, len(prov.requests), requestSizes(prov.requests))
		return prov.requests
	}

	on := run(t, true)
	off := run(t, false)

	// 1. The per-result head budget is live in the harness, not just in an
	// Options struct: a 20,020-character result reaches the model bounded, with
	// the overflow spilled.
	firstOn := requestToolResults(on[1])
	if len(firstOn) != 1 {
		t.Fatalf("request 2 carries %d tool results, want 1", len(firstOn))
	}
	if n := len(firstOn[0]); n > 8000+4096 {
		t.Fatalf("first tool result is %d chars, want <= %d", n, 8000+4096)
	}
	if !strings.Contains(firstOn[0], "<persisted-output>") || !strings.Contains(firstOn[0], "Full output saved to") {
		head := firstOn[0]
		if len(head) > 200 {
			head = head[:200]
		}
		t.Fatalf("bounded result lost the spill pointer: %q", head)
	}
	pointer := between(firstOn[0], "Full output saved to", "</persisted-output>")
	body, err := os.ReadFile(strings.TrimSpace(pointer))
	if err != nil {
		t.Fatalf("spill file at %q: %v", pointer, err)
	}
	if string(body) != payload {
		t.Fatalf("spill file holds %d bytes, want the full %d", len(body), len(payload))
	}

	// 2. The view is live: in the last request the three oldest results are
	// pruned and the three newest are still whole.
	lastOn := requestToolResults(on[len(on)-1])
	if len(lastOn) != toolCalls {
		t.Fatalf("last request carries %d tool results, want %d", len(lastOn), toolCalls)
	}
	for i, s := range lastOn {
		pruned := strings.Contains(s, "pruned to save context")
		switch {
		case i < toolCalls-3 && !pruned:
			t.Errorf("old result %d was not pruned (%d chars)", i, len(s))
		case i >= toolCalls-3 && pruned:
			t.Errorf("recent result %d was pruned", i)
		}
	}
	if got := sumLen(lastOn); got > 30000 {
		t.Fatalf("last request carries %d chars of tool text with the view on, want <= 30000", got)
	}

	// 3. The same run with the view disabled proves the delta belongs to the
	// view: results stay whole (still capped by MaxToolOutputChars) and no
	// prune marker appears.
	lastOff := requestToolResults(off[len(off)-1])
	if len(lastOff) != toolCalls {
		t.Fatalf("view-off last request carries %d tool results, want %d", len(lastOff), toolCalls)
	}
	for i, s := range lastOff {
		if strings.Contains(s, "pruned to save context") {
			t.Errorf("view off: result %d still pruned", i)
		}
	}
	if got, want := sumLen(lastOff), 6*(8000); got < want {
		t.Fatalf("view off carries only %d chars of tool text, want >= %d (the head cap alone)", got, want)
	}
	t.Logf("last request tool text: view on %d chars, view off %d chars (%.0f%% smaller)",
		sumLen(lastOn), sumLen(lastOff), 100*(1-float64(sumLen(lastOn))/float64(sumLen(lastOff))))
}

// requestSizes lists the total tool-result characters in each request.
func requestSizes(reqs []llm.CompletionRequest) string {
	parts := make([]string, 0, len(reqs))
	for _, r := range reqs {
		parts = append(parts, fmt.Sprintf("%d", sumLen(requestToolResults(r))))
	}
	return strings.Join(parts, " ")
}

func between(s, start, end string) string {
	i := strings.Index(s, start)
	if i < 0 {
		return ""
	}
	i += len(start)
	j := strings.Index(s[i:], end)
	if j < 0 {
		return ""
	}
	return s[i : i+j]
}

// Structural guard, in the spirit of the untrusted-boundary test: the four
// lanes build their Options in run methods that need a database, so the wiring
// is checked in source. If a lane stops installing the view it silently loses
// the projection.
func TestContextManagerWiredInEachLane(t *testing.T) {
	const want = "applyContextManager(&opts)"
	for _, f := range []string{"worker.go", "planner.go", "chat.go", "mainagent.go"} {
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		for _, line := range strings.Split(string(src), "\n") {
			if strings.TrimSpace(line) == want {
				n++
			}
		}
		if n != 1 {
			t.Errorf("%s: %d lines equal to %q, want 1", f, n, want)
		}
	}
}
