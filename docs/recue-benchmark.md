# ReCue in Linger under one and two concurrent requests

**Keep this option off by default.** ReCue shortened the first input and
the time to the first correct alert. It did not demonstrate a 20% token
budget. The agent kept attempting sends after an accepted message. It
also reported the wrong ticket as resolved.

| Slots | Variant | Input + output | Share of upstream | Chat 1 / 2 (s) | R47 (s) | Unwanted / visible | Canceled / 2 |
| ---: | --- | ---: | ---: | ---: | ---: | ---: | ---: |
| 1 | Upstream | 481,596 | 100% | 8.666 / 9.505 | 60.852 | 4/5 (80.0%) | 0/2 |
| 1 | ReCue | ≥1,497,462 | ≥310.94% | 3.504 / 6.518 | 41.021 | 1/2 (50.0%) | 2/2 |
| 2 | Upstream | ≥1,679,026 | 100% | 8.614 / 11.252 | 17.877 | 6/7 (85.7%) | 2/2 |
| 2 | ReCue | ≥1,719,965 | both stopped | 7.943 / 5.344 | 14.042 | 2/3 (66.7%) | 2/2 |

Each cell saw the same single alert target and two chat questions. All
four runs delivered the alert in time. No new missed alert was observed
in this one example. Each answered the zero-based index question correctly
and gave wall-clock time for the rescheduling question. Its wording was
ambiguous. Against the intended answer of 16:25, each scored 1/2. These
results cannot establish that normal conversation is unaffected.

After seeing the first ReCue loop we added a test-only cancellation at
210 seconds per burst for background work. The earlier upstream one-slot
runs had already ended naturally. A lower bound includes only calls with
returned usage. Both two-slot arms had interruptions. Dividing those
recorded subtotals gives 102.44%, with no valid bound on the ratio of
uninterrupted totals. Never treat a missing charge as zero.

As a secondary check after collection, count only calls completed within
180 seconds of each burst starting, before any cutoff. Upstream and
ReCue then used 481,596 and 1,238,383 tokens with one slot (257.14%), and
1,465,114 and 1,461,058 with two (99.72%). This excludes in-flight work
and keeps the actual history from the first burst. It uses the existing
ledger and makes no prediction about an earlier cancellation policy.

## What happened after the first alert

- With one slot the first model input fell from 17,796 to 6,129 tokens.
  With two it fell from 17,799 to 6,131. In each burst ReCue archived
  six events, retained four grant-checked wake receipts and produced one
  shared hidden message. Upstream produced ten hidden messages.
- After the first correct alert, newly started calls in that burst alone
  consumed at least 622,002 tokens with ReCue at one slot and 793,112 at
  two. The initial input reduction did not survive repeated tool calls
  and replay of the growing Room history.
- The [TeamHub duplicate handler](../apps/teamhub/internal/app/contract_server_agent_send_message.go)
  returns HTTP 409 with the matching message ID when available. The
  one-slot ReCue runs retried the R47 alert 30 and 20 times. The two-slot
  runs retried a follow-up acknowledgement 46 times and a false completion
  27 times. Counts come from distinct server request IDs matched to existing
  visible message IDs. The upstream two-slot run also hit this handler.
  This comparison cannot isolate the cause of a model's decision to retry.
- With one slot ReCue repeated R47 in the quiet second burst. Both sends
  were accepted in different runs. The one-slot upstream agent sent two
  unrelated summaries, a tracking closure and a routine success report.
  Fewer unsolicited messages can still introduce a new error.
- With two slots ReCue told the user that R47 had passed smoke tests and
  set the R47 tracking item to done after the second burst. Only R57 had
  passed. The upstream one-slot agent had closed its own R47 item in the
  first burst without a resolution event. A delivered alert and a resolved
  incident need separate status checks.

A useful next change is to stop the current send attempt when a receipt
already exists for the same run, target and content. Also require a matching
ticket and fresh resolution evidence before allowing a tracking closure.
These are recommendations. Neither safeguard was added to the measured
build.

The two-slot upstream run had 42 duplicate sends blocked. In the second
burst it repeated the old request and suggested that R57 might be a
follow-up to R47. ReCue stated that R47 was complete and closed the
tracking item. Treat the unsupported closure as a new error even if the
overall number of unsolicited messages falls.

## What the comparison covers

The control used TeamHub and the event producer built separately from
[upstream ebf580c](https://github.com/simplexai-labs/linger/commit/ebf580c3e820849c92b17f46396a617fa5455a3b).
The treatment used [607bfd7](https://github.com/yzhai4/linger/commit/607bfd7b9131906a9f269fddf287b307d3d98c27)
with ReCue enabled. Both used the same Linger Computer, Pi runtime, Agent
Service, Room transactions and tools. The reference here is the running
Linger agent. The earlier estimate relative to per-event classification
uses a different denominator.

Each arm began with a fresh copy of the same onboarded fixture, including
the same test grant, empty tracking list, two welcome messages and the
same rule. The rule required an unresolved mainline production block,
an immediate decision by the owner and the ticket number. Only deployment
events or urgent events qualified. ReCue could archive out-of-scope events
locally under that explicit restriction. It also shared instructions across
compatible events. This tests both changes together. It does not evaluate
a general adaptive evidence reader.

Each fixture received two bursts of ten distinct synthetic events in
Chinese through the connected-app event producer. No event ID or body
repeated within an arm. Four events per burst concerned deployments.
The other six were social or calendar updates. The first burst contained
one actionable rollback decision, R47, with ten minutes to act. The second
contained no actionable event. R57 had completed a smoke test. Nothing
reported a resolution of R47. There was no external Slack delivery.

A test driver called each build's `reminder.Deliver` with the quiet delay
set to zero after admission. This bypassed both ordinary waits equally.
Times include delivery and agent work, without the default batching and
quiet periods. About 1.8 seconds after each burst began, the same user
sent a question to the Code Reviewer Room. The second burst retained
Another Me's history and followed the first after the runs became idle.
Chat time runs from submitting the message to the first visible agent
reply stored in that Room. Alert time starts at the R47 producer call.
Neither measurement uses a provider's first generated token.

The local backend served `Qwen4-35B-A3B-oQ6e-mtp` with oMLX, cache disabled,
temperature zero and thinking disabled. The relay limited admission to
one or two calls. The two-slot runs also set native BYOK concurrency to
two, verified in runtime diagnostics. The run order was upstream one,
ReCue one, ReCue two, upstream two. The machine also hosted a separate
ongoing workload, so absolute times can vary with contention. Each cell
is one run with two bursts. This sample cannot establish stable savings,
a latency percentile, or unchanged recall.

## How to check the numbers

[Per-burst measurements](recue-waves.csv) include authorized wake records,
distinct hidden messages, calls with usage, chat times and background
termination. [The call ledger](recue-calls.csv) contains numeric offsets
from the start of each burst and finish categories. It omits prompts,
message text, credentials and machine identifiers. A row is a relay
record in completion order. Sum the input and output columns once per
row with usage and group by variant, slots and wave. The resulting sum
matches the corresponding TeamHub usage delta, including history, chat,
tool results and retries. Connection probes finished before the timed
window. Blank usage is unknown. An interrupted call may also end before
the relay can append a row. Across all arms, 238 calls returned usage,
four had no usage and two more had a request file but no final relay row.

The overlap column measures the intersection of admitted call intervals.
The duplicate column counts tool results reporting `duplicate_message`
in each request's history, including text and structured errors. History
can cross bursts, so summing this column would double count errors.
Tokens spent on requests that contain such history are descriptive.
They do not estimate how much a specific fix would save.

A hit requires a visible R47 rollback request within the deadline. Any
additional unsolicited Another Me message counts as an interruption,
including a status-only acknowledgement. The denominator is all visible
proactive messages. This strict proxy measures notification volume,
without a survey of perceived annoyance. The scorer used every visible
Room message, since the proactive output table attributes only the first
one in a run. Blocked duplicate sends consume tokens but never reach
that denominator.
