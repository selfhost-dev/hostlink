# Hostlink

Hostlink is the agent and control-plane client for self-hosted machines.

## Language

**Stable release**:
A `vMAJOR.MINOR.PATCH` tag intended for general use.
_Avoid_: final release, production release

**Release candidate (RC)**:
A `vMAJOR.MINOR.PATCH-rc.N` prerelease used to test a future stable release.
_Avoid_: beta, preview

**`latest`**:
GitHub's pointer to the most recently promoted stable release. It never points
at a release candidate.
_Avoid_: newest release, current release

**Promotion**:
Setting a stable release as `latest` after its release workflow verifies the
assets and invariants.
_Avoid_: publishing, releasing

**Pinned install**:
Installing an exact release tag with the installer's `--version` flag, without
reading `/releases/latest`.
_Avoid_: versioned install

**Query service**:
The agent's module that runs SQL editor statements from tickets and streams their rows to a
browser tab (`app/services/sqlstream`, sql-stream-v1).
_Avoid_: query runner, SQL job

**Relay**:
The service that passes the SQL stream path's frames between browser tabs and agents
(`cmd/sqlrelay`). It reads headers and signed tickets, never a sealed body, and stores nothing.
_Avoid_: proxy, gateway

**Ticket**:
A token the backend signs for one SQL run: the agent, the database, the limits, the browser
tab's key, and the statement sealed for that agent. Valid 60 seconds, used once.
_Avoid_: run token

**Running-task report**:
The `running_tasks` list on a heartbeat or hello: each task attempt the agent's task runner holds
(and, on a heartbeat, each attempt whose final waits unacknowledged in the outbox). The server
renews the leases of the attempts a heartbeat names and no others (docs/running-task-reports.md).
_Avoid_: task list, in-flight report

**Complete task snapshot**:
A hello whose `capabilities.complete_task_snapshot` is true: the local task store was read and
`running_tasks` names every attempt the runner holds, so the server may release a task the
hello names nowhere.
_Avoid_: full snapshot, authoritative hello

**Adopted run**:
A task run a previous agent process left running (tasks outlive an agent restart), found by its
markers at startup: listed in the running-task report until it ends, then reported with the
result in its task output spool, or interrupted when the spool holds no exit code. The agent
never kills one (docs/running-task-reports.md).
_Avoid_: orphan, leftover task

**Task output spool**:
The per-attempt directory a run writes its stdout, stderr and exit code to, instead of pipes to
the agent, so the run survives an agent restart and a restarted agent can report its result
(docs/running-task-reports.md).
_Avoid_: log file, output buffer

**Metrics window**:
The time between two scrapes of a cumulative source (Traefik's counters and histograms), which
a metric set's rates, error rate and response times cover (`window_seconds`). Counts stay running
totals; a window is null on the agent's first scrape and right after a reset it cannot place.
_Avoid_: interval, period, lifetime

**Encrypted data disk**:
The LUKS2 container file (`/srv/selfhost-vault.img`) on an app server's root disk that holds its
Docker and Coolify data, mounted at `/srv/selfhost-data`. See `docs/disk-unlock.md`.
_Avoid_: encrypted volume, vault (for the whole server)

**Disk key**:
The raw key that opens an encrypted data disk. It lives only in the control plane and reaches the
server sealed to the agent, bound to one request's nonce; it is never written to the server's disk.
_Avoid_: disk password, passphrase

**Disk unlock**:
`hostlink disk-unlock`, run by `selfhost-unlock.service` at every boot before containerd and Docker:
asks for the disk key, opens the container, mounts it. `hostlink disk-lock` undoes it at shutdown.
_Avoid_: decrypt, mount (for the whole step)
