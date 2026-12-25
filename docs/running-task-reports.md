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
  would never be taken back);
- startup recovery (below) listed `/proc`, and no run it killed is still alive.

Otherwise it is omitted, and `hostlink.agent_ws.hello.incomplete_task_snapshot` is written
with the reason (`store_unavailable`, `store_read_failed`, `no_task_runner`,
`attempt_without_id`, `over_report_cap`, `leftover_scan_failed`, `leftover_task_alive`).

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

## Agent restarts: runs the previous agent process left behind

A task outlives the agent: with a working systemd it runs in its own transient scope
(`systemd-run --scope`), and `hostlink.service` uses `KillMode=process`, so restarting the agent
does not stop it. Before #7778 the new agent process ended every `running` record as
interrupted at startup while the run went on (the server recorded "interrupted during Hostlink
restart" for a live command), and with a wiped store its hello claimed a complete snapshot with
an empty list, so the server released a live task and would requeue it 30 minutes later: two
runs at once.

Every task's environment now carries markers (`task.MarkerEnv`): `HOSTLINK_TASK_ID`,
`HOSTLINK_EXECUTION_ATTEMPT_ID` and `HOSTLINK_AGENT_PID`. Scripts can read them; a value from a
sealed env cannot override them. At startup, before the store's running records are touched,
before registration and before the first heartbeat or hello, `taskrecovery.Recover`
(`app/services/taskrecovery`) reads `/proc`:

- **A run** is a process group whose leader carries the markers (every task runs in its own
  group). A process left in a group whose leader has exited is not a run. An agent older than
  the markers left unmarked runs: a process in a `hostlink-task-*.scope` cgroup whose arguments
  name a task script (`*_script.sh`), with its descendants.
- **Adopted:** a marked run whose task and attempt have a `received` or `running` record. The
  record stays `running` (a `received` one becomes `running`). The task runner reserves the
  attempt before anything reports (`TaskJob.Adopt`), so heartbeats and hellos list it and a
  redelivery of the task is skipped. When the run's leader exits, the attempt is finalized as
  interrupted, with the error `AdoptedRunError`: the run's output and exit code went with the
  previous agent process, which held its pipes. The final goes through the WebSocket client as
  for a panic, or over HTTP (`failed`, exit code -1) without one. The server fails the task; it
  does not run it again. On shutdown the record stays `running` for the next process to adopt.
- **Killed:** any other run that is clearly a task: a marked run whose leader is a task script,
  or an unmarked run. A marked run is killed by process group, an unmarked one by its tree (it
  shares its group with the old agent). The processes are not the agent's children; systemd
  reaps them. Recovery waits up to 10 seconds for them to disappear. This includes runs that
  never had a record (local delivery off, or a poll-loop run): nothing can report their result
  any more, and the server would hand the task out again while they ran. Without a local store
  at all, every such run is killed and nothing is adopted.
- **Left alone:** a marked process group whose leader is not a task script and matches no
  record. This is what a daemon a task started (`setsid`) looks like, and killing it could stop
  a service. A task whose script `exec`s another program has the same shape, so after a wiped
  store it is not recognized either.
- Only then are the remaining `running` records ended as interrupted, as before.

The hello does not claim a complete snapshot (`TaskSnapshotGate`) while a killed run is still
alive (`leftover_task_alive`) or if `/proc` could not be listed (`leftover_scan_failed`). In the
second case the running records are still ended as interrupted, which the server fails rather
than requeues. Off Linux there is no `/proc` to read and nothing is recovered.

## Older servers

Both fields are additive. A server without #7625 ignores `running_tasks` and
`complete_task_snapshot`.

An idle heartbeat now posts a body, `{"running_tasks":[]}`, where it used to post none. Older
servers ignore the unknown parameter, as they already did for `slow_requests`.
