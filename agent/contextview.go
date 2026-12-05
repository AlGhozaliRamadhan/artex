package agent

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/Autumn-27/norma/agentcore"
	"github.com/Autumn-27/norma/compaction"
	"github.com/Autumn-27/norma/harness"
	"github.com/Autumn-27/norma/llm"
)

// Bounded context (Phase B of docs/context-telemetry.md).
//
// A worker session re-sends its whole transcript on every turn, and norma's
// built-in compaction only fires near the configured context window (200K by
// default), so on a real run the transcript grows until the run ends. The
// largest and least useful part of that transcript is old tool output: a
// scanner dump from turn 3 is re-sent on turns 4..N even when the model already
// extracted what it needed.
//
// boundedContext is a host-owned norma Compactor that also implements
// harness.ContextView. Instead of summarizing with another model call (which
// would spend a whole gateway session itself), it projects the request messages
// per turn: the newest few tool results stay verbatim, older ones keep a small
// head and tail, and once the older-output budget is spent they collapse to a
// short notice. The durable history is never mutated; only the bytes sent for
// this request are bounded.
//
// The knobs are env-configured so the default can be turned off or tuned
// without a code change:
//
//	ARTEX_BOUNDED_CONTEXT=0              disable (it is on by default)
//	ARTEX_BOUNDED_KEEP_RESULTS=3         newest tool results kept verbatim
//	ARTEX_BOUNDED_RESULT_CHARS=12000     hard cap for each of those results
//	ARTEX_BOUNDED_OLD_CHARS=600          head+tail kept for older results
//	ARTEX_BOUNDED_OLD_TOTAL_CHARS=12000  total budget for older results
//
// The result cap is above the default ARTEX_TOOL_OUTPUT_CHARS head (8,000) plus
// the untrusted frame and spill notice, so at the defaults the newest results
// pass through untouched; it only binds when the operator raises the head.

const (
	boundedContextEnv    = "ARTEX_BOUNDED_CONTEXT"
	boundedKeepEnv       = "ARTEX_BOUNDED_KEEP_RESULTS"
	boundedResultEnv     = "ARTEX_BOUNDED_RESULT_CHARS"
	boundedOldEnv        = "ARTEX_BOUNDED_OLD_CHARS"
	boundedOldTotalEnv   = "ARTEX_BOUNDED_OLD_TOTAL_CHARS"
	boundedKeepDefault   = 3
	boundedResultDefault = 12000
	boundedOldDefault    = 600
	boundedOldTotalDef   = 12000
	boundedPlaceholder   = 160
)

// BoundedContextEnabled reports whether the bounded context view is on. Exported
// for the startup configuration snapshot; the agents keep calling the private
// helper below.
func BoundedContextEnabled() bool { return boundedContextEnabled() }

// boundedContextEnabled reports whether the bounded context view is on. Unset
// (or any value other than 0/false/off/no) keeps it on; this is the token
// optimization, so the default is the useful behavior and the env is the
// escape hatch.
func boundedContextEnabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(boundedContextEnv))) {
	case "0", "false", "off", "no":
		return false
	}
	return true
}

type boundedContext struct {
	// fallback is the built-in summarizer compaction, kept as the overflow
	// safety net for the pathological case where the non-tool part of the
	// transcript still reaches the window. nil when the lane configures none.
	fallback    harness.Compactor
	keepResults int
	resultChars int
	oldChars    int
	oldTotal    int
}

func newBoundedContext(fallback harness.Compactor) *boundedContext {
	return &boundedContext{
		fallback:    fallback,
		keepResults: envPositiveInt(boundedKeepEnv, boundedKeepDefault),
		resultChars: envPositiveInt(boundedResultEnv, boundedResultDefault),
		oldChars:    envPositiveInt(boundedOldEnv, boundedOldDefault),
		oldTotal:    envPositiveInt(boundedOldTotalEnv, boundedOldTotalDef),
	}
}

// envPositiveInt reads a positive integer knob, falling back to def for unset,
// unparsable or non-positive values so a typo can never disable the bound.
func envPositiveInt(name string, def int) int {
	v := strings.TrimSpace(os.Getenv(name))
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil || n <= 0 {
		return def
	}
	return n
}

// applyContextManager installs the host context manager after the agent's own
// compactor choice (noa) is settled. It leaves another Compactor untouched. The
// configured built-in compaction is not dropped: it becomes the fallback inside
// the view, so the summarizer safety net still fires near the window (agentcore
// ignores Compaction when Compactor is set, so the only way to keep both is to
// delegate).
func applyContextManager(opts *agentcore.Options) {
	if opts.Compactor != nil || !boundedContextEnabled() {
		return
	}
	b := newBoundedContext(nil)
	if cfg := opts.Compaction; cfg != nil {
		b.fallback = compaction.New(*cfg, compaction.ProviderSummarizer(opts.Provider, opts.MaxTokens, opts.NonStreaming))
	}
	opts.Compactor = b
	opts.Compaction = nil
}

// Compile-time proof that the host compactor satisfies both norma interfaces.
var _ harness.Compactor = (*boundedContext)(nil)
var _ harness.ContextView = (*boundedContext)(nil)

// Pre defers to the built-in compaction fallback: the projection in View bounds
// every request, so the summarizer only has to run in the pathological case
// where the non-tool part of the transcript still reaches the window. When no
// fallback is configured (opts.Compaction was nil) it is a no-op.
func (b *boundedContext) Pre(ctx context.Context, msgs []llm.Message, lastInputTokens int) []llm.Message {
	if b.fallback == nil {
		return msgs
	}
	return b.fallback.Pre(ctx, msgs, lastInputTokens)
}

// Reactive defers to the built-in compaction fallback: a provider overflow that
// the projection did not prevent is still recoverable by summarizing.
func (b *boundedContext) Reactive(ctx context.Context, msgs []llm.Message) ([]llm.Message, bool) {
	if b.fallback == nil {
		return msgs, false
	}
	return b.fallback.Reactive(ctx, msgs)
}

// IsOverflow reports the fallback's verdict, so an overflow error reaches the
// same reactive path it would have without the projection.
func (b *boundedContext) IsOverflow(err error) bool {
	if b.fallback == nil {
		return false
	}
	return b.fallback.IsOverflow(err)
}

// View projects the request messages without touching the durable history.
func (b *boundedContext) View(_ context.Context, msgs []llm.Message) []llm.Message {
	working := llm.MessagesForAPI(msgs)
	out := make([]llm.Message, len(working))
	seen := 0
	oldLeft := b.oldTotal
	for i := len(working) - 1; i >= 0; i-- {
		msg := working[i]
		if !hasToolResult(msg) {
			out[i] = msg
			continue
		}
		content := make([]llm.ContentBlock, len(msg.Content))
		copy(content, msg.Content)
		for j := len(content) - 1; j >= 0; j-- {
			blk := content[j]
			if blk.Type != llm.BlockToolResult {
				continue
			}
			size := toolResultChars(blk)
			limit := b.resultChars
			switch {
			case seen < b.keepResults:
				// Newest results stay verbatim up to the hard cap.
			case oldLeft > boundedPlaceholder:
				limit = b.oldChars
				if size < limit {
					limit = size
				}
				oldLeft -= limit
			default:
				limit = boundedPlaceholder
			}
			if size > limit {
				content[j] = pruneToolResult(blk, limit)
			}
			seen++
		}
		out[i] = llm.Message{Role: msg.Role, Content: content}
	}
	return out
}

func hasToolResult(m llm.Message) bool {
	for _, b := range m.Content {
		if b.Type == llm.BlockToolResult {
			return true
		}
	}
	return false
}

// toolResultChars is the character footprint of a tool result, counted in runes
// so the *_CHARS knobs mean characters and not bytes when the output is CJK or
// Cyrillic. A non-text block contributes nothing, so a provider addition cannot
// make this loop panic.
func toolResultChars(b llm.ContentBlock) int {
	n := 0
	for _, cb := range b.Content {
		n += utf8.RuneCountInString(cb.Text)
	}
	return n
}

// pruneToolResult keeps a head and a tail, so a spill pointer that norma appends
// at the end of an oversized output survives the cut. The returned block keeps
// the original tool_use_id and error flag: the tool_use/tool_result pairing must
// stay intact or the provider rejects the request.
func pruneToolResult(b llm.ContentBlock, limit int) llm.ContentBlock {
	var text strings.Builder
	for _, cb := range b.Content {
		text.WriteString(cb.Text)
	}
	b.Content = []llm.ContentBlock{llm.TextBlock(pruneMiddle(text.String(), limit))}
	return b
}

// pruneMiddle returns at most ~limit runes, split between the head and the tail,
// with a marker that says how much was dropped and how to recover it. Norma's
// untrusted-output frame is split off first and kept whole: the system note says
// a frame ends only at the matching END marker, so a cut through it would leave
// the model reading later results as one long frame.
func pruneMiddle(s string, limit int) string {
	prefix, body, suffix := splitUntrustedFrame(s)
	r := []rune(body)
	frame := utf8.RuneCountInString(prefix) + utf8.RuneCountInString(suffix)
	if frame+len(r) <= limit {
		return s
	}
	// Reserve room for the notice so the result stays near the requested limit.
	budget := limit - frame - 120
	if budget < 40 {
		budget = 40
	}
	head := budget * 3 / 4
	tail := budget - head
	if head+tail >= len(r) {
		return s
	}
	dropped := len(r) - head - tail
	notice := fmt.Sprintf("\n\n[... older tool output: %d of %d characters pruned to save context. Re-run the command or read its spilled file if the detail is still needed.]\n\n", dropped, len(r))
	out := prefix + string(r[:head]) + notice + string(r[len(r)-tail:]) + suffix
	if len(out) >= len(s) {
		// A result only just over the limit can be shorter than the notice
		// itself; pruning it would grow the request, so leave it untouched.
		return s
	}
	return out
}

const (
	untrustedOpenMarker  = "<<<UNTRUSTED_OUTPUT "
	untrustedCloseMarker = "\n<<<END_UNTRUSTED_OUTPUT "
)

// splitUntrustedFrame separates norma's untrusted-output frame into the header,
// the body and the closing marker. Text without the frame is returned whole as
// the body. The markers are ASCII, so splitting on byte offsets is safe.
func splitUntrustedFrame(s string) (prefix, body, suffix string) {
	if !strings.HasPrefix(s, untrustedOpenMarker) {
		return "", s, ""
	}
	first := strings.IndexByte(s, '\n')
	if first < 0 {
		return "", s, ""
	}
	second := strings.IndexByte(s[first+1:], '\n')
	if second < 0 {
		return "", s, ""
	}
	end := first + 1 + second + 1
	close := strings.LastIndex(s, untrustedCloseMarker)
	if close < end {
		return "", s, ""
	}
	return s[:end], s[end:close], s[close:]
}
