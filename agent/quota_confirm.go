package agent

import (
	"context"
	"iter"
	"log/slog"
	"time"

	"github.com/Autumn-27/norma/llm"
)

// A free-tier allowance verdict is not always true. Gateways front several
// upstreams and answer a request with an instant 429 whose body reads like an
// exhausted free tier while the very same request, replayed seconds later, is
// served normally — measured at 483ms on a payload that returned 200 on replay,
// on a model that kept answering every other call.
//
// The task LLM path confirms the verdict before trusting it (server/task_llm.go).
// The chat path does not go through that path at all — ChatAgent calls the
// provider directly — so without this wrapper a single false verdict ended the
// chat turn with model_error, which is exactly what the operator saw as "the
// chat died with a free usage limit" while tasks kept running.
//
// A real period cap keeps failing across every attempt; a gate that let the
// request through once resolves on the first or second repeat. The ladder is
// bounded and short relative to the cost of being wrong.
const QuotaVerdictConfirms = 3

// QuotaVerdictBackoff is the wait before confirmation number `attempt`
// (0-based). Exposed as a var so tests can zero it out.
var QuotaVerdictBackoff = func(attempt int) time.Duration {
	ladder := [...]time.Duration{2 * time.Second, 5 * time.Second, 12 * time.Second}
	if attempt < len(ladder) {
		return ladder[attempt]
	}
	return ladder[len(ladder)-1]
}

// ConfirmQuotaVerdict reports whether an explicit quota-exhaustion error should
// be replayed on the same provider, and how long to wait first. verdicts counts
// the confirmations already spent on this logical call.
func ConfirmQuotaVerdict(verdicts int) (wait time.Duration, again bool) {
	if verdicts >= QuotaVerdictConfirms {
		return 0, false
	}
	return QuotaVerdictBackoff(verdicts), true
}

// QuotaVerdictNeedsConfirmation reports whether this failure is a cap verdict
// worth replaying before it is trusted. Only the free-tier allowance class
// qualifies: a billing or credit verdict is real, so it keeps its immediate
// failover.
func QuotaVerdictNeedsConfirmation(err error) bool {
	return err != nil && IsQuotaExhaustedMessage(err.Error()) && MayBeSpuriousQuotaVerdict(err.Error())
}

// quotaConfirmProvider replays a free-tier allowance verdict before surfacing
// it. It sits above the transport: the rejected request never reached the
// model, so replaying the identical completion is safe and cannot duplicate
// output or tool execution.
type quotaConfirmProvider struct {
	llm.Provider
}

// ConfirmQuotaVerdicts wraps prov so a free-tier allowance verdict is
// confirmed by replay before the caller sees it. Applied to the chat agent,
// whose provider is not the task runtime that already performs this
// confirmation. nil is returned unchanged so callers can wrap unconditionally.
func ConfirmQuotaVerdicts(prov llm.Provider) llm.Provider {
	if prov == nil {
		return nil
	}
	if _, ok := prov.(*quotaConfirmProvider); ok {
		return prov // already wrapped; a second ladder would double the wait
	}
	return &quotaConfirmProvider{Provider: prov}
}

func (p *quotaConfirmProvider) Complete(ctx context.Context, req llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	var total llm.Usage
	for verdicts := 0; ; {
		msg, stop, usage, err := p.Provider.Complete(ctx, req)
		total.Add(usage)
		if err == nil || ctx.Err() != nil || !QuotaVerdictNeedsConfirmation(err) {
			return msg, stop, total, err
		}
		wait, again := ConfirmQuotaVerdict(verdicts)
		if !again {
			return msg, stop, total, err
		}
		verdicts++
		slog.Warn("provider reported a free-tier quota verdict; replaying before trusting it",
			"attempt", verdicts, "of", QuotaVerdictConfirms, "wait", wait, "err", err)
		if sleepUntil(ctx, wait) {
			return llm.Message{}, "", total, ctx.Err()
		}
	}
}

// Stream confirms a verdict only when it arrives before anything has been
// delivered. Once an event has reached the caller the turn is committed and a
// replay could duplicate output, so the error is passed through unchanged.
func (p *quotaConfirmProvider) Stream(ctx context.Context, req llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	return func(yield func(llm.StreamEvent, error) bool) {
		for verdicts := 0; ; {
			delivered := false
			var (
				verdict error
				wait    time.Duration
			)
			for ev, err := range p.Provider.Stream(ctx, req) {
				if err != nil {
					if !delivered && ctx.Err() == nil && QuotaVerdictNeedsConfirmation(err) {
						if w, again := ConfirmQuotaVerdict(verdicts); again {
							verdict, wait = err, w
							break
						}
					}
					yield(llm.StreamEvent{}, err)
					return
				}
				delivered = true
				if !yield(ev, err) {
					return
				}
			}
			if verdict == nil {
				return // the stream ended on its own
			}
			verdicts++
			slog.Warn("provider reported a free-tier quota verdict on a stream; replaying before trusting it",
				"attempt", verdicts, "of", QuotaVerdictConfirms, "wait", wait, "err", verdict)
			if sleepUntil(ctx, wait) {
				yield(llm.StreamEvent{}, ctx.Err())
				return
			}
		}
	}
}

// sleepUntil waits d unless ctx ends first; it reports whether the wait was
// cancelled.
func sleepUntil(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() != nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return true
	case <-t.C:
		return false
	}
}
