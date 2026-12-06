# The smart wait line (worker admission)

## The problem

`Engine.Run` starts `workers` concurrent work-agent goroutines per task
(`Manager.Workers()`, setting `workers`, default 3), and nothing bounds how many
are actually spending LLM tokens at the same instant. On a token-metered or
free-tier provider a burst of N workers racing ahead **drains the allowance**:
each worker holds a large context and issues model calls independently, so the
provider's per-session / per-day budget is spent on N parallel fronts at once.
This is orthogonal to [llm-provider-verdicts](llm-provider-verdicts.md): no
provider verdict is involved — the tokens are simply spent too fast. And when
the budget runs out, every in-flight worker hits the wall together.

## The answer: a smart wait line

A bounded, ordered admission queue in front of the workers. Instead of every
worker racing ahead, at most `work_line` workers are admitted **at once**; the
rest **stay parked** — nothing they hold is claimed or lost — and are **reused
later** as slots free. Order is smart, not arbitrary:

1. **Which goes first:** higher intent `priority` first (the same ordering
   `db.ExplorationStore.Frontier` already uses for claiming: `priority DESC`,
   `id ASC` FIFO tiebreak). `Engine.peekFrontierPriority` reads the top open
   intent *without claiming it* to order the line.
2. **FIFO fairness:** equal priority breaks ties by arrival order.
3. **Bounded concurrency:** `work_line` (default `1` = strictly one worker at a
   time; the others stay paused/waiting and run later). Raise it to allow K at
   once. `workers` (number of worker goroutines) is independent: extra workers
   simply sit in the line, ready to be reused.

`workers` still sizes the pool; `work_line` paces it. The N worker goroutines
are never destroyed — non-admitted ones wait and are reused.

## What parks where

| Parked thing | Mechanism | Reused later |
|---|---|---|
| A worker not in the line | `WorkLine.Acquire` blocks; nothing claimed yet | `Release` admits next in order |
| A parked intent (`state='paused'`) | per-intent pause (`applyIntentControl` pause) | resume → `paused→open`, or `ClaimPausedIntentToken` |
| A claimed intent not yet started | never happens: admission is **before** claiming, so a claimed intent is always immediately running and registered for `ControlWork` | — |
| A task not admitted (concurrency) | task-level FIFO queue `reconcileConcurrency` + `Queued`/`QueuedAt`, incl. parked-on-LLM-unavailable | `EnqueueTask`, `startAdmittedTask` |
| An intent parked for provider quota | `db.IntentBlockedLLMQuota` / `IntentBlockedLLMThrottle` | `ReopenIntentsBlockedBefore` + `quota_auto_retry` sweeper |

Admission before claiming is deliberate: it keeps every existing invariant
(claimed ⇒ registered `e.work` ⇒ `ControlWork` pause/cancel works; claim
heartbeat + `ResetRunningIntents` recovery unaffected; nothing claimed while
parked in line, so cancellation while parked has nothing to roll back).

## Settings

| Setting | Where | Default | Effect |
|---|---|---|---|
| `work_line` | `Manager` setting `settingWorkLine`, API `GET/PUT /api/settings`, JSON `work_line` | `1` | max workers admitted at once; `<=0` clamps to `1`. Applies **immediately** to a running engine (`workLine.SetMax`) and on each `Engine.Run`. |
| `workers` | `settingWorkers`, JSON `workers` | `3` | number of worker goroutines (pool size); unchanged |

Observability: `GET /api/settings` returns `work_line` and live
`work_line_status` `{max, running, waiting}` (`Engine.WorkLineStats`,
`WorkLine.Stats`).

## Scope boundary

The line gates the **pool worker** path (`runWorkerStep`). Human-driven detached
runs (`sendWorkerMessage` → `runDetachedIntent`), which intentionally bypass
the pool "even when every pool slot is busy", and the planner are not gated —
this serializes autonomous worker fan-out, not a human explicitly driving one
intent. Provider-level protection against token drain inside a single worker is
unchanged (`server/task_llm.go` confirm-and-replay, session rotation, per-run
budgets `engine_budget.go`, `agent` run budgets).

## Files

| File | Role |
|---|---|
| `server/workline.go` | `WorkLine` ordered admission scheduler + `WorkLineStats`; `defaultWorkLineMax=1` |
| `server/workline_test.go` | ordering (priority, FIFO), serial admission, park→release reuse, cancellation-clean, `SetMax`, idempotent release, `-race` peak ≤ max |
| `server/engine.go` | `Engine.workLine`; `runWorkerStep` acquires before claiming; `peekFrontierPriority`; `WorkLineStats()`; `Engine.Run` applies `work_line` |
| `server/manager.go` | `settingWorkLine`; `WorkLineMax()`; `SetWorkLineMax()` |
| `server/server.go` | `work_line` + `work_line_status` in `GET /api/settings`; `work_line` in `PUT /api/settings` (applies live) |
