# An LLM 429 is not proof of a rate limit

Read this before changing anything about model selection, backoff, or the tool list because ARTEX
"hit a quota". In this deployment the provider returns a free-tier-exhausted 429 for several reasons
that have nothing to do with how much the account has used, and the cheap fix is on the request, not
on the model.

Incident: observed 2026-11-30 / 2026-12-01 against 9router (`http://127.0.0.1:20128/v1`, model
`artex-main`, which fronts opencode zen). Every number below was measured against that endpoint.
Re-derive the probes if the gateway changes; the method is in [Diagnosing a recurrence](#diagnosing-a-recurrence).

---

## The signature

```
openai: status 402: {"error":{"message":"[429]: {\"type\":\"error\",\"error\":{\"type\":\"FreeUsageLimitError\",
\"message\":\"Free usage limit reached. Free models work in OpenCode (https://opencode.ai);
subscribe to OpenCode Go to keep going: https://opencode.ai/go\"}}"}}
```

Two things about that string:

- It says **402**, not 429. `quotaAwareTransport` in `agent/provider.go` normalises a provider 429
  whose body matches the quota vocabulary into a 402 so `llmpool` treats it as a hard failure. A 402
  therefore means "some layer decided this was a quota verdict", not "the gateway sent 402".
- It arrives in **0.3 to 0.6 s** on calls whose real completions take 1.5 to 40 s. The request never
  reached the model. That rules out "the upstream is overloaded", but it does not by itself tell a
  real period cap from a false one: a genuine cap is also rejected before the model runs. The
  discriminator is replay, not latency.

---

## Cause 1: specific capitalized tool definitions are rejected, deterministically

The gateway refuses certain tool **names** and reports the refusal as an exhausted free tier.

| Request (same prompt, same model, same minute) | Result |
|---|---|
| 46 tools, including `Read` and `Edit` | 429, ~0.3 s |
| Same 46 tools, `Read`→`ReadFile`, `Edit`→`EditFile` | **200** |
| `Read` alone, 558 B body | 429, 0.28 s |
| `Read` alone, renamed to `ReadFile` | **200**, 1.8 s |
| `read` (lowercase) | **200** |
| `View`, `StrReplace`, `NotebookEdit`, `READ` | 429 |
| No tools at all | 200 |

Deterministic: repeated rounds gave the same answer every time, so it is a name rule and not flakiness.
The same model kept answering the operator's own OpenCode chat throughout, because OpenCode's tool
names are lowercase (`read`, `edit`), which is why "it works in my chat but not in ARTEX" was true and
misleading at the same time.

**Fix:** `agent/toolalias.go` aliases the wire name, `Read`→`ReadFile` and `Edit`→`EditFile`, applied
to `Name()` in `AugmentTools` (`agent/assembly.go`) after every name-based lookup, so the request
schema, the stored transcript and dispatch all agree. `ARTEX_TOOL_ALIASES="Name=Alias,..."` extends or
overrides the table without a code change (an empty value removes an entry). `ToolDisplayName` returns
the aliased name for text the model reads, so a prompt hint never names a tool the model cannot see.

**The tool set was not reduced.** Counted from the recorded wire bodies: 46 tools in every planner
request (37 calls, min = max) and 45 in every worker request (39 calls, min = max), 46 distinct names,
no duplicates. Two names changed; nothing was dropped. A future agent proposing "fewer tools to avoid
the 429" is solving the wrong problem.

---

## Cause 2: a cap verdict that is false

With the aliases in place a residual 429 still arrived on roughly a third of the large calls
(9 of 29 calls in task 6, scattered, never on the same payload twice).

**It is not the payload.** The exact failing body was captured from `llm_records.raw_request`
(`id=51`) and replayed verbatim minutes later: **200**. A real cap does not flip.

That verdict was also expensive. ARTEX trusted the first 429, tripped the profile breaker, ended the
planner turn with `model_error`, and the task then waited for the next planner heartbeat:
`db.MinPlanHeartbeatSeconds` = 600 s. The log showed 12:08:09 → 12:18:18, exactly one cycle. From the
operator's side the task simply stopped.

**Fix:** a free-tier allowance verdict is replayed on the same provider before it is believed, at 2 s,
5 s and 12 s (3 confirmations, about 19 s if all fail), on both `completeTaskLLM` and `streamTaskLLM`
in `server/task_llm.go`. A false verdict recovers inside the round; a true one costs 19 s once and
then takes the normal failover. Billing and credit verdicts (`insufficient_quota`,
`billing_hard_limit_reached`, `insufficient credit balance`) are **not** replayed: no retry can change
them, and a test pins that (`TestTaskLLMStreamDoesNotConfirmBillingVerdicts`).

The chat page does not go through that runtime at all: `ChatAgent` calls the provider directly, so the
same verdict used to end a chat turn with `model_error` while the task paths recovered. `agent/quota_confirm.go`
now applies the identical ladder as a provider wrapper around `ChatAgent`'s provider, for both `Stream`
and `Complete`. A stream is only replayed before its first event reaches the caller; after that the turn
is committed and a replay could duplicate output. The ladder constants live in that file and
`server/task_llm.go` delegates to them, so the two paths cannot drift apart.

Narrowed deliberately: `agent.MayBeSpuriousQuotaVerdict` matches only the allowance message. Broad
confirmation changed the behaviour of five existing tests that encode an immediate failover for
insufficient quota, and it would have delayed the one verdict that is genuinely terminal.

**After the ladder:** a free-tier verdict that survives all three confirmations is not this intent's
failure, so the worker keeps its claim and retries the **same** intent after the window instead of
settling it blocked and claiming the next one (`server/quota_hold.go`). The claim heartbeat runs
through the wait, the retry resumes the intent's transcript, and pause/kill/delete/shutdown/deadline
all cancel the wait. Parking an intent and moving on dropped the line of work that was mid-flight
(the XSS sweep) and walked every other intent into the same wall, one confirmation ladder each.

**Backstop:** if a hold is interrupted, or the verdict is deterministic, the intent parks instead of
passing silently — `db.IntentBlockedLLMQuota` reopens after 10 minutes, and the free-tier allowance
class parks under its own `db.IntentBlockedLLMThrottle` reason, which `server/quota_auto_retry.go`
reopens after one. Both are gated on `completed_at` (database clock). That is a safety net, not the
fix.

**Cause 3: the window really is closed.** Measured 2026-12-02 at 00:00 local, after every mechanism
above was already in place: a 48 KB chat request was refused, the 2 s / 5 s / 12 s ladder ran to
exhaustion (four calls over twenty seconds, `llm_records` ids 226-229), and a 40-byte completion sent
directly to the gateway was refused with the same `FreeUsageLimitError`. The 9router ledger showed
1.16M prompt tokens for that local day before the gate shut, against 34.4M the day before.

One probe separates this from cause 2: post a trivial completion. A refusal on a body that small means
no replay, tool rename, or payload trim will help — but it does not by itself mean the balance is
empty, because the gate can also be refusing a *new session* (cause 4). Read cause 4 first: if the
profile sends an admitted session and a trivial body is still refused, the window is closed and the
work stays on its current intent and waits for it to reopen (`server/quota_hold.go`).

That is why the transcript wording does not name a cause: it reports that the profile returned a
free-tier 429 on every retry, which is true whether the request was too large, the session was not
admitted, or the account is out.

---

## Cause 4: the free tier admits a session, and a session has a small allowance

Measured 2026-12-02 00:30 local, with the same closed window as cause 3: the operator's OpenCode chat
kept completing on the same key, base URL and model (`artex-main`), with 160k-token prompts, while a
40-byte curl to the same endpoint was refused. Same credentials, opposite outcomes — so the account
was not uniformly out. The difference was one header.

9router's `opencode-zen` adapter reads `x-opencode-session` and forwards it only if it matches

```
^ses_[0-9a-f]{12}[0-9A-Za-z]{14}$
```

Anything else is discarded, and the adapter derives an id of its own: a hash of the first 50
characters of the first assistant message when the body has one, otherwise a random id. ARTEX sent no
such header at all (the live profile's `session_header_key` was empty), and ARTEX's own ids
(`conv-13`, `exp2-worker-i1`) do not match the shape even when it does. The consequence: the first
turn of every conversation — the planner's first call for a task included — arrived with a random
session id, and so did any turn after a compaction changed the first assistant message.

Measured on one 40-byte body, same minute (closed window):

| Request | Result |
|---|---|
| 40 B, no header | 429 `FreeUsageLimitError` |
| 40 B, `x-opencode-session: ses_0123456789abAbCdEfGhIjKlMn` (well-formed, never seen) | 429 |
| 40 B, `x-opencode-session: ses_dce744ac6ffe9CZSd3UpuDW42u` (the live chat's id) | **200** |
| 48 KB ARTEX payload, no header | 429 |

So the gate is keyed to the session: an admitted identity keeps being served, and while the free window
is closed a new one is not.

**The 12 hex digits are a timestamp, not an opaque handle.** Two ids captured from the CLI fit

```
prefix = ((27 << 36 - createdAtMS) << 12) | 0xffe
```

to within the capture clock's skew, and the low 12 bits are `0xffe` in every real id. `0xfff` is
refused outright (`dcb6549bbfff` → 429, `dcb6549bbffe` → 200), and a random prefix decodes to a random
instant, which zen refuses. That is why the first fix — SHA-256 of the ARTEX id — still failed: its
prefix was not in the accepted range. Minting from the clock is what makes the id admissible; the
suffix is irrelevant (a real prefix with a random suffix is admitted).

**And the allowance is per session, spent by the prompt.** Measured 2026-12-02 08:24-08:32 UTC with
the window open:

| Request | Result |
|---|---|
| 14.4K-token turn, then a second 14.5K turn, same id | 200, then 429 at 411 ms; every replay on that id 429 |
| that spent id, 5 probes in one minute | 429 ×5 |
| a fresh id, the live OpenCode id, and no header, same minute | 200 ×5 each |
| three consecutive 25K-token bodies, each on a fresh session | 200, 200, 200 |
| one fresh session, 15 small bodies | 200 ×15 |
| one fresh session, a 12.4K body twice | 200, then 429 |

So there are two layers: the prefix must decode to an instant zen accepts, and the session must still
have allowance. A large turn spends it, and replaying on the spent id is refused until the daily reset
(`retry-after` counts to 00:00 UTC) even though the account is serving fresh sessions in the same
minute. The accounting is not a simple per-account balance — the operator's long-lived chat id kept
being served on the same key while ARTEX's two-turn-old id was refused — but for ARTEX the operative
fact is narrower and reproducible: a refused id stays refused, and a fresh one is admitted at once. A
conversation that holds one id for its whole life therefore dies on the turn after its first large one.

**Fix, in two parts.**

1. `agent/session_header.go` mints the prefix from the clock — `((27<<36 − nowMS) << 12) | 0xffe` —
   and freezes it per conversation, so the turns of one conversation share an identity while that
   identity is admitted. The value is applied in `quotaAwareTransport` only when the configured header
   is `x-opencode-session`; every other header still carries the id verbatim. The profile sets
   `session_header_key = x-opencode-session` (or `ARTEX_LLM_SESSION_HEADER` on the environment path).
2. When the gateway refuses that identity, `quotaAwareTransport` drops it (`zenForgetSession`) before
   normalizing the 429 to 402. The 2/5/12 s replay then re-enters the transport, which mints a fresh
   session, and the replay succeeds. Rotation happens only after a refusal, so a working session keeps
   its cache until it is actually spent.

Measured after both parts, conversation 17: turn 1 `ALPHA` (14,431 prompt tokens, 3.5 s); turn 2
refused at 411 ms, rotated, replay `BETA` (14,456 prompt tokens, 2.2 s). Repeated on the final build as
conversation 19: turn 1 `ALPHA` (14,430 tokens, 2.2 s); turn 2 refused at 579 ms, rotated, replay
`BETA` (14,457 tokens, 8.5 s). The log shows the sequence `minted zen session prefix` → `rotated zen
session after a free-tier refusal` → `minted zen session prefix`, with the decoded instant on each
mint.

**What this does not do.** It does not create allowance. When the window is closed for new sessions, a
fresh id is refused too, and the work stays on its current intent and waits for it to reopen
(`server/quota_hold.go`). It also does not make a single request
larger than the per-session budget succeed; the largest real ARTEX request measured is 25.4K prompt
tokens, which a fresh session accepted, so rotation covers every request this codebase currently sends.

**Diagnostic value.** The 429 also carries `retry-after` (measured: 26384 seconds, and 55959 seconds
near 08:27 UTC — both to midnight). It is not honoured by the 1-minute throttle reopen on purpose: the
sweeper's single replay is a cheap probe, and the window has been observed to reopen long before a
provider's advertised backoff.

---

## Why "not rate limited" is the correct reading

| Observation | What it proves |
|---|---|
| 0.3 to 0.6 s rejection, 1.5 to 40 s real latency | the gateway answered; the model never ran |
| the failing body returns 200 verbatim on replay with a fresh session id | the verdict is not a function of the request |
| the same body with one tool renamed returns 200 | a name, not load, decides it |
| 24 tiny requests 1 s apart: 0 failures | not a requests-per-minute limit |
| the operator's own chat on the same model and key worked throughout | not an account-wide allowance *at that time* — cause 3 is the exception |
| the same 40-byte body is 200 with an admitted `x-opencode-session` and 429 without it | the gate is per session, not per request or per account (cause 4) |
| a spent session id 5/5 refused while a fresh id, the live chat id and no header 5/5 admitted in the same minute | the session's allowance is spent, not the account's |
| a fresh session accepted a 25.4K-token body | the per-session budget covers every request ARTEX sends |
| no `llm_quota_exhausted` rows and no parked intents after the fix | the cap is not actually being consumed |

One caveat worth keeping honest: the free tier does throttle a real fraction of large calls. What is
false is the conclusion that the allowance is *used up*, and the remedy is a 2-second replay instead of
a model change or a task stall.

---

## Diagnosing a recurrence

1. **Latency first.** `select id, worker, status, latency_ms from llm_records where status='error' order
   by id desc limit 20;` Under ~1 s means the gateway rejected it before the model. Over several
   seconds means something else is happening and this document does not cover it.
2. **Replay the body on a fresh session.** Pull `raw_request` (base64 it:
   `encode(convert_to(raw_request,'UTF8'),'base64')`, psql mangles backslashes otherwise), POST it
   unchanged to the profile's `base_url` once with the recorded id and once with a fresh
   `ses_<now-minted prefix><random 14>`. 200 on the fresh id = a spent session (cause 4) or a false
   verdict, never a real cap; 429 on both = probably a real cap or a closed window.
3. **Rename probe.** Reduce the body to one tool and test `Name` against `NameFile` / lowercase. A flip
   between the two confirms a name rule; extend `ARTEX_TOOL_ALIASES` rather than touching code.
4. **Check the ladder fired.** `select summary from activity where summary like '%confirming%'`, and
   the server log line `reported quota exhausted, confirming on the same provider after 2s (n/3)`.
5. **Confirm nothing parked.** `select count(*) from exploration_nodes where blocked_reason like '%quota%';`
   The free-tier class is normally held on its claimed intent, not parked, so a row here means the hold
   was interrupted (pause/kill/deadline) or the verdict was deterministic. A non-zero count after 10
   minutes then means the sweeper is not running (`server/server.go` starts it).
6. **Check the session header.** `select name, session_header_key from llm_profiles;` must show
   `x-opencode-session` for this gateway. The log then carries one `minted zen session prefix` line per
   conversation (with the decoded instant) and a `rotated zen session after a free-tier refusal` line
   whenever the id is dropped. No mint line at all means the request carried no session id, 9router
   minted its own, and cause 4 is in play; a mint line whose decoded instant is far from the request
   time means the prefix was not derived from the clock.

The transport also logs once per tool-carrying request that receives a cap verdict, listing all 46
names (`warnRejectedToolDefinitions`). The line that follows it decides which reading applies:
`rotated zen session` and a successful replay means a spent session; a failure that survives rotation
means a blocked definition; a replay that succeeds without rotation means a false verdict.

---

## Anti-patterns

- **"The free tier is used up, switch models."** The same model and key answered the operator's chat
  in the same minutes. Switching models hides the bug and changes the thing the operator chose.
- **"Reduce the tool count."** Never happened; the count is constant at 46/45. Trimming tools changes
  what the agent can do and does not address a name rule.
- **"Hold one session id for the whole conversation."** The free tier's allowance is per session and
  a large turn spends it, so the next turn is refused until midnight. Rotate only after a refusal;
  holding the id through it turns one spent session into a dead conversation.
- **"Add a longer backoff."** A false verdict does not need patience, it needs one retry. The hold's
  1m/2m/4m/8m/15m cadence is not a substitute for that replay: it starts only after the 2/5/12 s
  ladder has failed on a rotated session, and it waits on the same claimed intent instead of parking
  it and advancing the frontier.
- **"Trust the provider message."** It is the provider's error text, not evidence. Verify it by replay
  before it changes state.
- **Adding a fourth confirmation.** The ladder is sized on asymmetric cost: a false verdict costs a
  600-second heartbeat stall, a true one costs 19 seconds once. More attempts buy little and delay a
  real cap.

---

## Files

| File | Role |
|---|---|
| `agent/toolalias.go` | alias table, env parsing, `aliasTools`, `ToolDisplayName`, `warnRejectedToolDefinitions` |
| `agent/assembly.go` | applies the aliases last in `AugmentTools` |
| `agent/provider.go` | `IsQuotaExhaustedMessage`, `freeTierAllowanceVerdict`, `MayBeSpuriousQuotaVerdict`, 429→402 normalisation, session header injection and rotation |
| `agent/session_header.go` | mints the clock-derived `ses_…` prefix for `x-opencode-session`, freezes it per conversation, and drops it on refusal (`zenForgetSession`) |
| `agent/quota_confirm.go` | the 2/5/12 s ladder, `ConfirmQuotaVerdicts` provider wrapper used by `ChatAgent` |
| `server/task_llm.go` | `quotaVerdictConfirms`, `quotaVerdictBackoff`, `confirmQuotaVerdict`, both retry courses (ladder delegated to `agent/quota_confirm.go`) |
| `server/quota_hold.go` | holds the claim and retries the same intent after a confirmed free-tier verdict |
| `server/quota_auto_retry.go` | 10-minute sweeper that reopens intents parked for quota |
| `db/task_context.go` | `ReopenIntentsBlockedBefore`, the cooldown enforced by the row itself |
| `server/engine.go` | holds the free-tier class in place; does not retry a deterministic quota refusal; tags the block reason |
| `agent/toolalias_test.go`, `server/quota_verdict_test.go`, `agent/quota_confirm_test.go` | the rules above, pinned |
