# Running-task reports (heartbeat and hello)

The control plane keeps a task's lease alive while the agent says it is running the task, and
lets a task the agent no longer runs (a ghost) expire and be requeued. The server's rules are the
selfhost backend's `docs/agents-and-heartbeats.md`, "Task lease renewal (#7625)"; this page is
hostlink's half (selfhost #7740).

## Where the list comes from

`TaskJob.RunningTasks()` (`app/jobs/taskjob/running.go`) lists every attempt the task runner
holds: each task ID it reserved, with the execution attempt ID it was reserved with. A task is
reserved when it is queued (`Enqueue`: WebSocket push, heartbeat responses) or when the HTTP poll
loop picks it up, and released when its run ends. Queued tasks are listed too, and so is a poll
loop run beside a pushed task (the poll loop runs its tasks inline, so two can run at once). If a
task arrives again under a new attempt while it runs, the duplicate is skipped and the list keeps
the attempt being run.

The list never comes from the local task store, which records starts only while local delivery
is on.

## Heartbeat

Every `POST /api/v1/agents/:id/heartbeat` carries `running_tasks`
(`app/services/heartbeat/running_tasks.go`):

```json
{"running_tasks":[{"task_id":"tsk_…","execution_attempt_id":"…"}]}
```

- The key is sent on every heartbeat, as `[]` when nothing runs. The server renews only the
  attempts named.
- The list is the runner's attempts plus, when the WebSocket client is enabled, every attempt
  whose final waits in the local outbox for the server's acknowledgement
  (`Store.UnackedFinalAttempts`). Such a run has ended, but the server may not have its result
  yet (a final written to a socket that died before the server read it is replayed only on
  reconnect), and letting its lease lapse would requeue a task that finished. A task is named
  once: with the runner's attempt, else with its newest unacknowledged final. Unless the
  WebSocket client started, nothing drains the outbox, so its finals are not reported.
- An attempt without an execution attempt ID is left out: the server cannot match it. Such a run
  is a task the poll loop fetched while it was pending, and the server renews `in_progress`
  tasks only.
- The key is left out when the unacknowledged finals cannot be read or
  the merged list is over 33 attempts (`task.MaxReportedAttempts`, the server's cap). The server
  then renews every lease the agent holds, as it did before. Cutting the list would let the
  attempts left out lapse and be requeued while they run or wait for their result. The runner's
  queue holds 16 tasks, so the cap is not expected to be reached. A warning is logged when
  heartbeats stop carrying the key, and an info line when they carry it again, not on every
  beat.
- With no runner wired, the key is left out (old behaviour).

## Hello

`agent.hello` (`app/services/wsclient/hello.go`) carries `running_tasks` (the same list and
shape) and, when the snapshot is complete, `capabilities.complete_task_snapshot: true`. With
the capability and `delivery_enabled: true`, the server releases every `in_progress` task of
this agent that the hello names nowhere.

The capability is set only when all of these hold:

- the local task store was read (`Snapshot()` succeeded; a store that is missing or fails to
  read leaves it out, while `delivery_enabled` and the runner's list are still sent);
- a task runner is wired;
- every attempt the runner holds has an execution attempt ID;
- the heartbeat's report would fit the 33 cap, counting the runner's attempts and the
  unacknowledged finals (heartbeats send no report over the cap, so a task the server released
  would never be taken back).

Otherwise it is omitted, and `hostlink.agent_ws.hello.incomplete_task_snapshot` is written
with the reason (`store_unavailable`, `store_read_failed`, `no_task_runner`,
`attempt_without_id`, `over_report_cap`).

The runner is asked before and after the store is read, and every (task, attempt) pair of both
answers is named. A run that ended before the first ask recorded its final before the runner
let it go (a run that panicked too: its interrupted final is queued before its reservation is
released), so the store read names it. A run the runner took up after the first ask came from a heartbeat or a poll (the
session is closed while the hello is built), which hand out pending tasks, and the release
touches `in_progress` tasks only.

Setting the capability commits the agent to sending `running_tasks` on every heartbeat (above):
a task the server released is taken back only by a heartbeat that names it.

## A run that panics

`processTaskSafe` recovers a panic in a run. A script that had started and was not yet waited
on is killed and reaped: every task runs in its own process group (`Setpgid`; `systemd-run
--scope` execs the command in place, so the group is the scope's processes), and the whole
group is killed, so processes the script started go too, unless they left the group. Before
its reservation is released, the runner asks the result channel to end the attempt's local
record (`AbandonedRunFinalizer`, implemented by the WebSocket client). A
`received` or `running` record becomes `interrupted`, with an interrupted final (exit code -1,
error `AbandonedRunError`) queued in the outbox. The final is sent at once when the result
channel is on and the session active; otherwise it goes with the next hello's `unacked_finals`
and replay, as a final queued at startup does. Without this, the record stayed `running` and
every later hello named it, so the server kept renewing it.

A run without an execution attempt ID has no local record, and nothing is finalized for it.
Without a local task store, finalizing does nothing.

Running every task in its own process group has side effects beyond the panic path:
- A background process a task started dies with its own task's group, on a panic or a failed
  start, and with nothing else; one that left the group (`setsid`) survives.
- `kill 0` in a task script signals the task's group only; it used to reach the agent too.
- Ctrl-C in a terminal running the agent in development no longer reaches running tasks.

A panic before the script starts (for example in opening its sealed env) also finalizes the
`received` record. The server then fails the task as not retryable, where it used to redeliver
it once the lease lapsed: a panic there is most likely to recur.

## Older servers

Both fields are additive. A server without #7625 ignores `running_tasks` and
`complete_task_snapshot`.

An idle heartbeat now posts a body, `{"running_tasks":[]}`, where it used to post none. Older
servers ignore the unknown parameter, as they already did for `slow_requests`.
