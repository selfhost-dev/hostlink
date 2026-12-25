# A delivered task's start and its redelivery

A task delivered over the WebSocket runs once, including when the agent stops between the ack
and the run (selfhost #7814). This page covers how the agent records the start, when a
redelivery queues the task, and what a restart does at each point. Startup recovery and adopted
runs are in `running-task-reports.md`, "Agent restarts".

## The local record

A delivery is acked (`task_received`) and its local record says `received`. The runner records
the start (`running`) and later the final (`final`, or `interrupted` when the agent ends it).
A redelivery of a `running` attempt answers `task_started`, and a redelivery of an ended one
replays its final.

A record only moves forward: `received`, then `running`, then ended (`final` or `interrupted`).
A late start record, an adoption, or output racing the final never moves an ended record back to
`running`; its status and exit code stay, and only the output truncation flags are added. The
first end recorded locally wins: a final recorded after the agent ended the attempt as
interrupted leaves the record `interrupted`. The server may still get the real final first (an
adopted run that exited just as startup recovery ended old records sends its spooled final
live, while the interrupted one waits in the outbox); the local record's end is not reported,
so this changes nothing the server sees. No path needs to move back: an ended attempt
never runs again, because its redelivery replays the final.

## When a delivery queues the task

The WebSocket client queues a delivery when the record says `received` and this agent process
holds no claim on the attempt. It takes the claim under the lock it also holds to record the
start, so a delivery racing the start sees either the claim or the `running` record. A
duplicate delivery while the attempt waits in the queue is not queued again. The claim is
dropped:
- when the start is recorded: from then on the `running` record stops a requeue;
- when the enqueue fails, or the runner already holds the task ID (`TaskJob.TryEnqueue`
  reports it did not queue it);
- when the run ends (`ReleaseQueuedRun`). An attempt whose record still says `received` then
  never launched (an early failure, such as a sealed env that does not open), so a later
  delivery queues it again. A panic ends the record as interrupted
  (`finalizeAbandonedRun`), so a later delivery replays that final rather than running it.

A record a previous agent process left `received` is queued on its first redelivery to the new
process.

## An attempt the server discards on reconnect

The hello lists every `received` record, and the hello ack may discard some as stale: the server
has moved on (a new attempt, a terminal task, or another agent's lease). The agent removes such a
record only while it still says `received` (`DiscardReceived`); one that started since keeps its
state. The start of a queued delivery (the attempt holds a claim) is recorded only while its
record says `received` (`StartReceived`, one statement, so it cannot interleave with the
discard). A copy of a discarded attempt still in the runner's queue is therefore refused
(`ErrStaleAttempt`): its claim is dropped, no record is created, the script is not launched, and
nothing is reported, neither over the WebSocket nor over HTTP, because the server has already
moved on from that attempt. A task with no claim (from the poll loop or a heartbeat, which has
no record) is recorded as started as before.

## The start is recorded before the launch

The runner records the start (`RecordStarted`, a local write only) before it launches the
script, and sends `task_started` (`SendStarted`) once the script runs. If the record cannot be
written, the script is not launched and the task fails over HTTP. If the script fails to
start, its failed final goes through the result channel (over HTTP when that fails), so the
record does not stay `running`.

## What a restart does

| The agent stopped | The record at restart | What happens |
|---|---|---|
| before the runner took the task | `received`, no exit code | the redelivery runs it, once |
| after the start record, before the launch | `running`, no run, no exit code | ended as interrupted at startup; the redelivery replays that final; the task does not run |
| after the launch, the run still alive | `running` | adopted by its markers |
| after the launch, the run ended before the restart | `running`, exit code in its spool | its spooled result is reported |

An agent older than this change recorded the start after the launch, so the first restart after
an upgrade may find a `received` record whose run was launched. With live markers the run is
adopted (the record becomes `running`). With an exit code in its spool it is recorded as
started and its spooled result reported, even when `/proc` cannot be listed. Either way the
redelivery does not run it again.

## Remaining windows

- At most once, not exactly once: a stop between the start record and the launch ends the
  attempt as interrupted although it never ran. The server fails it rather than runs it.
- Only for a `received` record left by an older agent, the task runs again when nothing shows
  that its run was launched: the run is still alive but `/proc` cannot be listed, or it ended
  without an exit code in its spool (its shell was killed, or it had no spool).
- A queued attempt whose start is recorded between the hello (which listed it `received`) and
  the hello ack that discards it still runs: the discard leaves a started record alone. When the
  ack discarded it because the task moved on to a new attempt, the stale run's final matches no
  active attempt, so every later hello that carries it is refused (`invalid_snapshot`) and the
  WebSocket stays down until the new attempt ends. This predates the discard fix, which only
  narrows the window.
