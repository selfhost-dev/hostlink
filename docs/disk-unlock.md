# Disk unlock at boot

An app server whose data is encrypted (selfhost-dev/selfhost#8143, #8144) keeps its Docker data and
Coolify's data in a LUKS2 container file. The key is never on the server's disk, so it is in no
backup. At every boot `hostlink disk-unlock` asks the control plane for the key, opens the
container and mounts it, and only then does Docker start.

## Pieces on the server

| File | Installed at | Does |
|---|---|---|
| `scripts/linux/selfhost-unlock.service` | `/etc/systemd/system/selfhost-unlock.service` | oneshot, `Before=docker.service containerd.service`, `TimeoutStartSec=infinity`, reads `/etc/hostlink/hostlink.env` |
| `scripts/linux/docker-after-unlock.conf` | `/etc/systemd/system/docker.service.d/10-selfhost-unlock.conf` | `Requires=` and `After=selfhost-unlock.service`: Docker never starts on an empty, unmounted data directory |

The control plane's provisioning installs both (selfhost-dev/selfhost#8152). Defaults:
container `/srv/selfhost-vault.img`, mapper `selfhost-data`, mount point `/srv/selfhost-data`
(flags `--container`, `--mapper`, `--mount`; `--timeout` gives up after a duration, `0` keeps
trying).

## What `hostlink disk-unlock` does

1. If the mount point is already mounted, report `unlocked` / `already_mounted` and exit 0.
2. If the container file is missing, exit 1 (`no encrypted container`).
3. If `/dev/mapper/selfhost-data` is already open, only mount it.
4. Otherwise ask for the key (below) until it gets one, waiting 2 s, then doubling up to 1 minute
   between attempts, while the control plane is unreachable or refuses.
5. Attach the container as a loop device with direct I/O (`losetup --find --show --direct-io=on`,
   or the device it is already attached to), run `cryptsetup open --type luks2 --key-file=-` with
   the key **on stdin only**, wipe the key from memory, mount, and report `unlocked` / `opened`.

The key is never written to a file, never passed as an argument and never logged; tests check
the log, the reports and cryptsetup's arguments.

## Wire contract (the control plane implements it: selfhost-dev/selfhost#8151)

Both requests are signed like every agent request (`X-Agent-ID`, `X-Timestamp`, `X-Nonce`,
`X-Signature`, `X-Agent-Signature-Version: 2`).

### `POST /api/v1/agents/{agent_id}/disk_key`

Request: `{"nonce": "<64 hex chars, new for every request>"}`

Answer 200: `{"sealed": "<sealed env envelope>"}`. The envelope is the one `Tasks::SealedEnv`
makes (`internal/crypto/sealedenv.go`, `{"v":1,"alg":"RSA-OAEP-256+A256GCM","ek","iv","ct"}`),
sealed to this agent's public key with the associated data **`disk-unlock:<nonce>`** (the nonce
from this request), holding `{"DISK_KEY": "<base64 of the raw LUKS key>"}`. Binding to the nonce
means a recorded answer cannot be replayed to a later request.

Any 4xx is a refusal (for example the requesting server is not the project's current one, or
the project is not encrypted). The agent logs the message and asks again later; it never falls
back to anything else.

### `POST /api/v1/agents/{agent_id}/disk_unlock`

Request: `{"status": "unlocked" | "failed", "reason": "<code>"}`. Reasons: `already_mounted`,
`opened`, `sealed_key_unreadable` (the answer did not open with this agent's key and this
request's nonce), `open_failed` (cryptsetup refused the key), `mount_failed`. Best effort: a
report that cannot be sent is logged. The control plane uses these, and their absence, for the
"server did not unlock" alert.

## Limits

- The agent's own key (`/var/lib/hostlink/agent.key`) stays on the unencrypted disk; it is needed
  to ask for the data key. The control plane's server check (provider server id and public IP)
  keeps a copied disk booted elsewhere from getting the key.
- Booting depends on the control plane: while it cannot be reached, Docker does not start.
