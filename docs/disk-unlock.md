# Disk unlock at boot

An app server whose data is encrypted (selfhost-dev/selfhost#8143, #8144) keeps its Docker data and
Coolify's data in a LUKS2 container file. The key is never on the server's disk, so it is in no
backup. At every boot `hostlink disk-unlock` asks the control plane for the key, opens the
container and mounts it, and only then do containerd and Docker start.

## Pieces on the server

| File | Installed at | Does |
|---|---|---|
| `scripts/linux/selfhost-unlock.service` | `/etc/systemd/system/selfhost-unlock.service` | oneshot, `Before=docker.service containerd.service`, after `network-online.target` and `time-sync.target` (signed requests need a correct clock), reads `/etc/hostlink/hostlink.env`, `Restart=on-failure` every 30 s, `LimitCORE=0`, `ExecStop=hostlink disk-lock` |
| `scripts/linux/docker-after-unlock.conf` | `/etc/systemd/system/docker.service.d/10-selfhost-unlock.conf` | `Requires=` and `After=selfhost-unlock.service`, `RequiresMountsFor=/srv/selfhost-data` |
| `scripts/linux/containerd-after-unlock.conf` | `/etc/systemd/system/containerd.service.d/10-selfhost-unlock.conf` | the same for containerd, which holds Docker's image store |

The control plane's provisioning installs all three (selfhost-dev/selfhost#8152) and should make the
empty mount directory immutable (`chattr +i`) so nothing can write there while it is unmounted.
Defaults: container `/srv/selfhost-vault.img`, mapper `selfhost-data`, mount point
`/srv/selfhost-data` (flags `--container`, `--mapper`, `--mount`; `disk-unlock --timeout` gives up
after a duration, `0` keeps trying).

**Minimum agent version.** The unit calls `hostlink disk-unlock` and `disk-lock`. A server with an
encrypted disk must never run an agent older than the first release that has them, or Docker stays
down: the control plane's agent pin for such servers must be at least that release.

## What `hostlink disk-unlock` does

1. Waits until the agent is registered (it has an agent ID).
2. If the mount point is mounted (read from `/proc/self/mountinfo`), reports `unlocked` /
   `already_mounted` and exits 0.
3. If the container file is missing, reports `failed` / `no_container` and exits 1.
4. If the mount point is not empty, reports `failed` / `mount_point_not_empty` and exits 1: data
   written there before the unlock would sit unencrypted on the server's disk and be hidden by the
   mount.
5. If `/dev/mapper/selfhost-data` is not open yet: asks for the key (below), attaches the container
   as a loop device with direct I/O (`losetup --find --show --direct-io=on`, or the device it is
   already attached to), and runs `cryptsetup open --type luks2 --disable-keyring --key-file=-` with the key **on
   stdin only**. The decoded key bytes are zeroed right after. `--disable-keyring` keeps the volume
   key out of the kernel keyring: cryptsetup 2.7 puts a LUKS2 volume key there by default, and then
   `cryptsetup resize` asks for the key, so the control plane's keyless vault grow after an upscale
   would fail. The volume key is in the device-mapper table instead, readable by root, who can
   already read the mounted data. The control plane's first open at provisioning uses the same flag.
6. Mounts it and reports `unlocked` / `opened`.

Each step that fails (control plane unreachable or refusing, `sealed_key_unreadable`,
`attach_failed`, `open_failed`, `mount_failed`) is tried again after 2 s, doubling up to 1 minute.
A disk that is already open is only mounted again; the key is not asked for twice. A repeated
failure is logged and reported at most once every 10 minutes. If the run is stopped, it reports
`failed` / `timeout`.

The key never reaches a file, a command-line argument, the log or a report; tests check all four.
Go strings cannot be wiped, so copies can stay in the process's memory until it exits (right
after the open); `LimitCORE=0` keeps them out of core dumps.

`hostlink disk-lock` (the unit's `ExecStop`) unmounts the filesystem, closes the mapper and
detaches the loop device, skipping what is already done.

## Wire contract (the control plane implements it: selfhost-dev/selfhost#8151)

Both requests are signed like every agent request (`X-Agent-ID`, `X-Timestamp`, `X-Nonce`,
`X-Signature`, `X-Agent-Signature-Version: 2`). Rate-limit them to about one per minute per agent.

Both go **over IPv4 only** (`apiserver.NewDiskUnlockClient`, a dialer that always dials `tcp4`). A
Hetzner server also has IPv6 and Go prefers it, so a normal request would reach the control plane
from the server's IPv6 address; the control plane checks the source against the server's public
IPv4, so the unlock would be refused for good.

### `POST /api/v1/agents/{agent_id}/disk_key`

Request: `{"nonce": "<64 hex chars, new for every request>"}`

Answer 200: `{"sealed": "<sealed env envelope>"}`. The envelope is the one `Tasks::SealedEnv`
makes (`internal/crypto/sealedenv.go`, `{"v":1,"alg":"RSA-OAEP-256+A256GCM","ek","iv","ct"}`),
sealed to **the public key the agent registered with** (the same key `Tasks::SealedEnv` uses), with
the associated data **`disk-unlock:<nonce>`** (the nonce from this request), holding
`{"DISK_KEY": "<base64 of the raw LUKS key>"}`. Binding to the nonce means a recorded answer cannot
be replayed to a later request.

**Who gets the key.** The request names no server. The control plane looks up the server from the
signed agent ID, and gives the key only if that agent belongs to an encrypted, not deleted project
whose current server it is, and the request's source IP is that server's public IP. It records
every answer and refusal.

**Restore and revive.** A server rebuilt from a backup or snapshot boots with the agent ID and key
of the moment the image was taken. When it restores or revives, the control plane must record the
rebuilt server as the project's current one (provider server id, public IP, the agent in the
image) before the server boots, or every unlock is refused (selfhost-dev/selfhost#8153).

Status codes: any 4xx (including 429) is a refusal; the agent logs the message (cut to 512 bytes)
and asks again later. 5xx and network errors are an outage, retried the same way. The agent never
falls back to anything else.

### `POST /api/v1/agents/{agent_id}/disk_unlock`

Request: `{"status": "unlocked" | "failed", "reason": "<code>"}`. Reasons:

| reason | status | meaning |
|---|---|---|
| `already_mounted` | unlocked | the disk was mounted when the unit ran |
| `opened` | unlocked | opened with the key and mounted |
| `no_container` | failed | the container file is missing |
| `mount_point_not_empty` | failed | something wrote to the mount point on the unencrypted disk |
| `sealed_key_unreadable` | failed | the answer did not open with this agent's key and this request's nonce: most likely the control plane holds a stale public key for the agent. The control plane should alert and re-read the agent's registered key |
| `attach_failed` | failed | `losetup` could not attach the container |
| `open_failed` | failed | `cryptsetup` refused the key (a wrong key for this container) |
| `mount_failed` | failed | the opened disk did not mount |
| `timeout` | failed | the run was stopped before the disk was mounted |

Best effort: a report that cannot be sent is logged. The control plane uses these, and their
absence, for the "server did not unlock" alert.

## Limits

- The agent's own key (`/var/lib/hostlink/agent.key`) stays on the unencrypted disk; it is needed
  to ask for the data key. The control plane's server check keeps a copied disk booted elsewhere
  from getting the key.
- Booting depends on the control plane: while it cannot be reached, containerd and Docker do not
  start, and `multi-user.target` does not finish.
- `systemctl restart selfhost-unlock` stops Docker and every app on the server, because Docker
  requires the unit.
