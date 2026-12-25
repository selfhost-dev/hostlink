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
- startup recovery (below) listed `/proc`, and no run it could not match to a record (an older
  agent's unmarked run, or a run adopted by its markers alone) is alive.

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
  start, and with nothing else; one that left the group (`setsid`) survives. An agent restart
  kills nothing.
- `kill 0` in a task script signals the task's group only; it used to reach the agent too.
- Ctrl-C in a terminal running the agent in development no longer reaches running tasks.

A panic before the script starts (for example in opening its sealed env) also finalizes the
`received` record. The server then fails the task as not retryable, where it used to redeliver
it once the lease lapsed: a panic there is most likely to recur.

## Agent restarts: runs the previous agent process left behind

A task outlives the agent: with a working systemd it runs in its own transient scope
(`systemd-run --scope`), and `hostlink.service` uses `KillMode=process`, so restarting or
upgrading the agent does not stop it. **The agent never kills a run a previous agent process left behind** (it kills only its own run, after a panic in it, above). Before #7778
the new agent process ended every `running` record as interrupted at startup while the run went
on (the server recorded "interrupted during Hostlink restart" for a live command), and with a
wiped store its hello claimed a complete snapshot with an empty list, so the server released a
live task and would requeue it 30 minutes later: two runs at once.

### Task output spool (selfhost #7787)

A run's output does not go through a pipe to the agent. Until #7787 the agent held the only read
end of each run's stdout and stderr pipes, so once a restart closed them the kernel killed the
run (SIGPIPE, exit 141) at its next write: only silent runs outlived a restart. Now every run
writes to files in its own spool directory, and a small shell records its exit code there:

- The spool is `<HOSTLINK_TASK_OUTPUT_DIR>/run_<task id>_<hash of task and attempt>/`
  (`app/services/taskoutput`). The default directory is `<HOSTLINK_STATE_PATH>/task_output`
  (`/var/lib/hostlink/task_output`). A missing root is created `0700`. An existing root must be
  a directory (not a symlink) owned by the agent's user, with no group or other bits and no
  sticky bit; it is never chmodded, so `HOSTLINK_TASK_OUTPUT_DIR=/tmp` is refused (pipes). Each
  run's directory is made with `mkdir` and its files opened `O_EXCL|O_NOFOLLOW`, mode `0600`.
  The task script is written there too, mode `0700` (with pipes: in TMPDIR, `0700`). Both the agent that started the run and a restarted one find a spool from the
  task and attempt IDs. A task runner with no output directory configured (`OutputDir` empty;
  the agent always sets it) runs every task with pipes, as before #7787.
- With the result channel, stdout and stderr go to `stdout` and `stderr`. The agent reads the
  files while the run goes on (every 50 ms, and once more when it exits) and streams the chunks
  as it streamed the pipes. Over HTTP, both go to one `output` file, interleaved as
  `CombinedOutput` interleaved them.
- The run's leader is `/bin/sh -c '/bin/sh -c "$0"; status=$?; printf … >"$1"; exit
  "$status"' <script> <spool>/exit`. It runs the script as before, writes its exit code to
  `exit`, and exits with that code. A script killed by a signal now reports `128+N` (for example
  137, error `exit status 137`) where it reported -1 (`signal: killed`).
- A run ends when its leader exits. A background process the script left writing to the same
  files no longer holds the run open, as it did by holding the pipe; what it writes after the
  leader exits is not reported: it goes to a deleted file once the spool is removed, which uses
  disk until that process exits.
- Every result read from a spool, and the live path's in-memory copies, keep at most 1 MiB
  per field, marker included (`taskoutput.MaxFieldBytes`, the server's own cap): the head and
  tail, with `[hostlink: N bytes of output truncated]` between them. Live chunks that cannot be
  sent are kept up to 1 MiB; past that the oldest half is dropped. So a run that prints gigabytes
  cannot make the agent, which has `MemoryMax=512M`, run out of memory while it reports the
  result, nor fall into a crash loop on every restart before the spool is deleted.
- The agent truncates the spool's files, then deletes the spool, once it has handed the result
  to the result channel or reported it over HTTP, and when it kills a run after a panic.
  Truncating frees the blocks even while a leftover background process still holds a file
  open. On agent shutdown (the runner's context cancelled) a spooled run is left running with
  its spool (and its script inside it), and no result is reported: the next agent adopts it. At startup, recovery (below) deletes every
  `run_*` spool that no adopted run, ended run or deferred record needs, so a spool left by an
  agent that died before deleting it, or by a reboot, goes at the next start.
- If the spool cannot be created (the directory is not writable, the disk is full, a bad
  `HOSTLINK_TASK_OUTPUT_DIR`), the task still runs, with pipes as before #7787: an error is
  logged and `hostlink.task_runner.spool_unavailable` is written. Such a run dies at its next
  write if the agent restarts.
- Output used to be held in memory only; it is now on disk while the run lasts, so a run that
  prints a lot also uses that much disk under the state directory. If the disk fills during the
  run, the script's writes fail with `ENOSPC` where a pipe never failed: a script under
  `set -e` stops at a failed `echo`. The agent runs as root, so the blocks ext4 reserves for
  root usually absorb this.
- After a downgrade to an agent older than #7787, nothing deletes the spools left on disk; they
  stay (under the `0700` state directory, like the local task store's outbox) until an agent
  with #7787 starts again.

A restarted agent reads an adopted run's result from its spool (below). Runs started by an
agent older than #7787 (including the #7778 release candidate) still write to pipes and still
die at their next write after a restart; they are reported interrupted as before.

Every task's environment now carries markers (`task.MarkerEnv`): `HOSTLINK_TASK_ID`,
`HOSTLINK_EXECUTION_ATTEMPT_ID` and `HOSTLINK_AGENT_PID`. Scripts can read them; a value from a
sealed env cannot override them. At startup, before the store's running records are touched,
before registration and before the first heartbeat or hello, `taskrecovery.Recover`
(`app/services/taskrecovery`) reads `/proc`:

- **A marked run** is a process group led by a task script (`<digits>_script.sh`, in the
  run's spool or TMPDIR) that carries the markers. A group whose leader exited, or whose
  leader is not a task script (a daemon a task started with `setsid`, or a script that `exec`ed
  another program), is not a run.
- **An unmarked run** is a task script of an agent older than the markers: a process in a
  `hostlink-task-*.scope` cgroup whose arguments name such a script, with its descendants.
- **Every marked run is adopted**, by its markers. With a `received` or `running` record, the
  record stays `running` (a `received` one becomes `running`). With no record (a wiped store,
  local delivery off) a `running` record is created when the store can write one; a record that
  says the attempt ended is left as it is. The task runner reserves the attempt before anything
  reports (`TaskJob.Adopt`), so heartbeats and hellos list it and a redelivery of the task, or a
  poll of it, is skipped. A spooled run (above) ends when its spool holds its exit code, or else
  when it is gone by the rule below for a leader whose output was not a pipe. A run of an older
  agent ends as a normal run of that agent would: it read
  a run's stdout and stderr pipes to EOF, so the run lasts while any process carrying its
  markers holds one of the pipes its leader's stdout and stderr were on when found. A background
  child whose output is redirected (`cmd >log 2>&1 &`) does not keep it alive; it is left
  running. If the leader's output was not a pipe (a spooled run whose leader was killed), the
  run lasts while its leader lives, then at most 60 seconds longer while its other processes
  live.
- **An adopted run whose spool holds its exit code is reported with its real result**: the
  output and stderr from its spool, its exit code, and `completed` or `failed` as a normal run
  of the same kind (a combined spool reports `completed` with `exit status N`, as the HTTP path
  does). The final goes to the result channel (`SendFinal`, recorded in the outbox like any
  final) when there is one and the attempt has an ID, otherwise, or when `SendFinal` fails, over
  HTTP with its `execution_attempt_id`. The final carries no `interrupt_reason`, and the server
  finalizes it as it would a normal final. No live output chunks are sent for the part of the
  run after the restart; the final carries the whole output.
- **Otherwise** (a run of an older agent, or a spooled run whose leader was killed before it
  wrote its exit code) the attempt is finalized as interrupted, with the error
  `AdoptedRunError` and `interrupt_reason: adopted_run_output_lost`. The final goes over the
  WebSocket when the result channel delivers it, otherwise over HTTP (`failed`, exit code -1,
  with its `execution_attempt_id`, so the server treats it as stale if it issued a newer
  attempt): results off, no record, or no attempt ID. The server fails the task; it does not run
  it again. Either way the spool is deleted. On shutdown the record stays `running`, and its
  spool is kept, for the next process to adopt.
- **A `running` record whose run ended while no agent ran** (the restart took a while, for
  example `RestartSec=90` after a crash) and whose spool holds an exit code is adopted too, and
  its spooled result is reported at once as above instead of an interrupted final. This holds
  even when `/proc` cannot be listed. A `received` record with an exit code (an older agent
  launched it before it recorded the start) becomes `running` and is reported the same way.
- With local delivery on and WebSocket results off, `SendFinal` refuses before it records the
  final, so an adopted run's real result goes over HTTP and its local record stays `running`
  until the next start ends it, as for a normal run in that mode. A hello that names it changes
  nothing: the server has already finalized the task.
- **Every unmarked run is left running** and logged once. No report can name it, so while one
  lives (by the same pipe rule, among the unmarked processes in task scopes) the hello claims no
  complete snapshot and heartbeats carry no `running_tasks` (the server renews every lease the
  agent holds, as before #7740), and no `running` record is ended: any of them may be its
  record. Those records are adopted until the unmarked runs have exited, then finalized as
  interrupted. If the running records cannot be read at startup, every running record but the
  adopted runs still alive is ended once the unmarked runs have exited.
- Otherwise the remaining `running` records are ended as interrupted, as before, and their
  spools deleted. No record whose run is alive is ended.

The hello does not claim a complete snapshot (`TaskSnapshotGate`, reason `leftover_task_alive`)
while an unmarked run lives or a run adopted without a matching record lives, nor if `/proc`
could not be listed (`leftover_scan_failed`). In that last case heartbeats also carry no
`running_tasks`, and the running records are ended as interrupted, as before; the server fails
those rather than requeues them. A scan failure holds for the whole agent process: both gates
stay closed until the agent restarts (safe, but the lease report and the release are off until
then). Off Linux there is no `/proc` to read and nothing is recovered. The liveness checks of
all leftover runs share one `/proc` scan per half second, read only fds 0-2 of the processes
that may belong to a run, keep their last answer when `/proc` cannot be listed, and stop
scanning for a run once it has ended.

What this means for a rollout: on the first upgrade from an agent older than the markers
(0.8.66 or older), tasks in flight keep running to their end; until they exit, that box's
hello is not a complete snapshot and its heartbeats renew every lease. With local delivery off,
every restart adopts the runs in flight by their markers and reports them over HTTP when they
end.

A `received` record (acked, not started) is queued on its first redelivery to the new
process; see `task-start-and-redelivery.md` (#7814).

## Results the agent synthesizes

When the agent itself ends an attempt as interrupted, the final carries the existing error text
and a structured `interrupt_reason`, on the WebSocket final and on the HTTP report alike:

| `interrupt_reason` | When | Error text |
|---|---|---|
| `agent_panic` | the task runner recovered a panic in the run | `AbandonedRunError` |
| `adopted_run_output_lost` | an adopted run of a previous agent process ended | `AdoptedRunError` |

The server (selfhost #7760) prefers `interrupt_reason` and falls back to matching the error
text, which is unchanged for older servers. A panic's final goes over HTTP when the WebSocket
will not deliver it: results off, no record (local delivery off), or a finalizer failure; not
when the run's final was already recorded. HTTP interrupted reports carry the attempt's
`execution_attempt_id`. The interrupted finals queued at startup for records with no live run
carry no `interrupt_reason`, as before.

## Older servers

Both fields are additive. A server without #7625 ignores `running_tasks` and
`complete_task_snapshot`.

An idle heartbeat now posts a body, `{"running_tasks":[]}`, where it used to post none. Older
servers ignore the unknown parameter, as they already did for `slow_requests`, and ignore
`interrupt_reason` likewise.
