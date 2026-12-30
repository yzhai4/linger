# ReCue for Linger

This fork experiments with the cost of decisions about connected-app events.
It starts at upstream commit [ebf580c](https://github.com/simplexai-labs/linger/commit/ebf580c3e820849c92b17f46396a617fa5455a3b).
The independent [ReCue research project](https://github.com/yzhai4/recue) stays separate.

The [matched local comparison](recue-benchmark.md) found costly repeated
send attempts and an incorrect tracking closure despite smaller initial
prompts. Leave the switch off outside disposable test accounts.

## Try the switch

TeamHub starts with ReCue off. In an existing development installation with
TeamHub environment variables loaded, start one server from `apps/teamhub`
with `go run ./cmd/teamhub --recue`. Omit the flag to turn off prompt sharing
for new events. The usual delivery workers accept both old and new queued
records. A switch leaves pending events under their original policy.

The upstream `proactive-event` command runs its own event producer. Set its
flag independently of the server. Use a disposable Another Me account and
a test connection with an active grant. Avoid personal data. This example
assumes the normal TeamHub database, Node Services, connected Computer and
Agent are running. Set the three IDs to the matching test fixture.

```sh
cd apps/teamhub
go build -o /tmp/linger-event ./cmd/proactive-event
for number in 1 2; do
  /tmp/linger-event --tenant "$TENANT" --actor "$HUMAN" --connection "$CONNECTION" \
    --source slack --external-id "example-$number" --kind deploy \
    --summary "Test report $number" --recue
done
```

Check the direct Room and the delivered event rows after the normal quiet
window. The command confirms admission, before the model decides whether
to post. For an original-mode comparison, start from the same clean fixture
and remove `--recue`. Reusing the same IDs on an unchanged database tests
same-day deduplication.

For a test source with trustworthy kinds, the manual producer also accepts
`--recue-only-kind deploy --recue-version 2`. The operator must explicitly
authorize that restriction and supply the corresponding active personal rule
version. Outside that scope ordinary events are recorded as
`recue_archived` without scheduling a wake. Urgent events still pass. If
the version is stale or absent, keep the evidence. Natural-language chat
alone does not create a structured restriction. A wrong upstream kind can
hide a genuine issue, so do not infer it from message wording.

## What crosses the model boundary

1. TeamHub validates the event, grant and deduplication key. For an explicit
   restriction, it rechecks the grant, owner and guideline before archiving.
   The original summary stays in the day's potential-item record.
2. Retained events get the original Node Services judgment instructions and
   fenced evidence. A renderer-supplied byte offset travels beside the grant
   in its existing JSON envelope. Legacy workers ignore the extra field.
3. After the ordinary due-time, Room and grant checks, the delivery worker
   shares an identical instruction prefix only for adjacent, eligible
   events under the same authority in the same Room. It preserves order,
   complete evidence blocks and per-source delivery receipts. A single hidden
   Message can account for several source records. The size limit splits a
   group before it would require any new truncation.
4. Another Me uses the normal Agent Service, model, tools and message
   transaction. Read every visible Message for that Run when measuring
   interruptions. The proactive output table records only the first.

This experiment does not rejudge pending prompts when a new rule arrives,
classify ambiguous prose locally or implement the full multi-record planner.
The explicit scope only affects new events. A compatible group can still
change the model's interpretation of a message. Test misses and extra
notifications separately from cost.

## Verification

From `apps/teamhub`, with Go 1.26.5 and a managed test database for the last command:

```sh
go test ./internal/proactive ./internal/reminder ./tests/integration/layout -count=1
make fmt-check
go test ./tests/integration -count=1 -parallel 2 -run '^Test(ReCueSharesOnlyAuthorizedEvidence|FirstQuietWakeWaitsForOrdinaryAgentReply|ProactiveRecordsOnlyAnotherMesWakeAnswers|ProactiveQueuedEventsAndWakesRespectGrantRevocation|ProactiveRoutinesEventsAndListeners)$'
```

The database tests use the repository's isolated control database and run
token. They cover mixed modes, grant revocation, attribution, deduplication,
archiving and unchanged quiet-window behavior. No live email or messaging
account is required.
