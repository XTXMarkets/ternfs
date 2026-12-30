<!--
Copyright 2026 XTX Markets Technologies Limited

SPDX-License-Identifier: GPL-2.0-or-later
-->

# nfsd

`nfsd` serves TernFS over NFSv4.1. It supports directory traversal, reads,
file creation, writes, removal and rename. It adapts mutable NFS files to
TernFS by staging writes on the nfsd host and publishing an immutable
replacement on the last write CLOSE or downgrade to read access.

**Successful fsync does not publish or replicate staged data.** Unpublished
data depends on the staging disk. Recovery with that disk is conditional,
and the implementation has known recovery defects. One nfsd serves each
tree. Failover moves its address to another host, preferably with a copy
of its staging directory; see [Replace a host](RECOVERY.md#replace-a-host).

The staging directory is the server. It holds the server identity, the
client records and the session files as well as the staged writes, and
nfsd keeps nothing in TernFS except the data. A restart on the directory,
or on a copy of it, is the same server; an empty directory is a new server,
and every client registers again. Upgrading from a release that kept
client records in TernFS starts on an empty directory; see
[Upgrade the server](RECOVERY.md#upgrade-the-server).

## Documents

| Document | Contents |
| --- | --- |
| [Deployment](DEPLOYMENT.md) | Deployment modes and what each guarantees and loses, known defects, operating requirements and metrics. |
| [Recovery](RECOVERY.md) | Crash and lease recovery, staging inspection, quarantine and replacement procedures. |
| [Design](DESIGN.md) | How the packages fit together: state ownership, writes and publication, the writer lifecycle, namespace changes, clients and leases, sessions across restarts and lock order. |
| [Server](internal/server/README.md) | Request handling, sessions and slots, persistent sessions and the restart replay decision, client registration and confirmation, the lease gate, opens, the alias log, the staging lifecycle and the backchannel. |
| [Open state](internal/openstate/README.md) | Stateids, opens, downgrades, reader visibility and client views. |
| [Staging](internal/staging/README.md) | The staging directory's layout and server identity, staged data files and sidecars, checkpoints, startup recovery and quarantine. |
| [Client records](internal/clientrecords/records.go) | The client record format and its transitions, in the package documentation. |
| [Diagnostics API](inspect/README.md) | The read-only JSON API: resources, client records, typed ids and snapshot consistency. |
| [Testing](test/README.md) | Test suites, prerequisites, commands and coverage limits. |

## Run

From `go/nfsd`, build a server and start it with a config file, here
`nfsd.json`, that uses the TernFS registry's bincode endpoint:

```json
{
  "registry": "registry.example:55556",
  "addr": ":2049",
  "staging": "/var/lib/nfsd",
  "exports": [{"path": "/"}]
}
```

```sh
go build -o nfsd .
./nfsd -config nfsd.json
```

Mount from Linux with NFSv4.1 explicitly:

```sh
sudo mount -t nfs -o vers=4.1,proto=tcp,hard nfs.example:/ /mnt/ternfs
```

The mountpoint must already exist. Keep the mount directed at one nfsd.
Mounts that Samba or another client reopens without a path walk also need
`lookupcache=none`; see [client mounts](DEPLOYMENT.md#one-writable-server).
Read [Deployment](DEPLOYMENT.md) before choosing the staging disk or a
server replacement procedure.

`-config FILE` is the only command-line option. The file is a JSON object
of settings, with durations as Go duration strings, and a key it leaves out
has its default. A missing `-config`, any other argument, an unreadable
file, invalid JSON, an unknown key or a bad value stops the server at
startup.

- `staging` is required; it is the server, so keep it on a persistent disk.
- `read_only` refuses every change to the filesystem; see
  [read-only server](DEPLOYMENT.md#read-only-server).
- `root` selects a local test backend instead of `registry`; exactly one is
  required. The local backend keeps its transient and replaced files in
  `<root>.nfsd`, next to the exported tree and on its filesystem, so `root`
  cannot be a mount point.
- `exports` is required. It lists the directories clients may reach, each
  `{"path": "/absolute/path"}` in TernFS; `[{"path": "/"}]` exports the whole
  filesystem. A client mounts an export by its path, such as
  `nfs.example:/projects/alpha`. Each export must be a directory reached
  without symlinks, and none may be inside another. The directories above an
  export list only the way down to it and are read-only.
- An entry of `exports` with `"type": "exclude"` is a directory inside an
  export that clients may not reach, such as
  `{"path": "/projects/alpha/private", "type": "exclude"}`. It is left out
  of its parent's listing, and a client that names it gets `EACCES`. It must
  exist, be a directory reached without symlinks, and be inside an export
  and no other exclude. The order of the entries does not matter. What an
  exclude does not cover is in
  [excluded directories](DEPLOYMENT.md#excluded-directories).
- `handle_secret` signs the filehandles, so that a client cannot reach a
  file by guessing its inode id. Without it the exports limit only clients
  that follow the protocol. It names where the secret is, in one of two
  ways:
  - `{"value": "<hex digits>"}` is the secret itself. Keep the config file
    private.
  - `{"file": "/path"}` is a file holding the secret.

  The secret is at least 32 hex digits, such as `openssl rand -hex 32`
  prints, and is read once, at startup. See
  [filehandle secrets](DEPLOYMENT.md#filehandle-secrets) before setting or
  changing it.
- `verbose` enables request logging.
- `status_addr` serves a read-only JSON [diagnostics API](inspect/README.md).
- `influx_db_origin`, `influx_db_org`, `influx_db_bucket` and `filesystem`
  push [metrics](DEPLOYMENT.md#metrics).

| Key | Default | Setting |
| --- | --- | --- |
| `staging` | required | Staging directory: writes, sessions and client records. |
| `exports` | required | Directories clients may reach, each `{"path": "/absolute/path"}`, and directories inside them that they may not, each with `"type": "exclude"`. |
| `registry`, `root` | one required | TernFS registry address, or a local directory to export for testing. |
| `handle_secret` | off | Where the secret that signs filehandles is: `{"value": "<hex>"}` or `{"file": "/path"}`. |
| `addr` | `:2049` | NFS listen address. |
| `read_only` | `false` | Refuse every change to the filesystem. |
| `owner`, `owner_group` | `nobody`, `nogroup` | Owner and group every file reports: `user@domain` or `group@domain` with the clients' idmap domain, or a numeric id. |
| `dmask`, `fmask` | `"022"`, `"133"` | Permission bits every directory and every file leaves out of mode 0777, as strings of octal digits. The defaults report directories as 0755 and files as 0644. |
| `allow_minor_version_2` | `false` | Accept NFSv4.2 compounds; see [NFS profile](#nfs-profile). |
| `reply_work_budget_mib` | `8192` | Memory reserved for replies in flight, in MiB. |
| `max_in_flight_per_connection` | `64` | Requests admitted per TCP connection. |
| `verbose` | `false` | Log NFS requests and responses. |
| `status_addr` | off | Diagnostics API address. |
| `influx_db_origin`, `influx_db_org`, `influx_db_bucket` | off | InfluxDB line-protocol store for metrics. |
| `filesystem` | | Filesystem tag on every metric; required with `influx_db_origin`. |
| `instance` | short hostname and NFS port | Instance tag on every metric, and the xmon app instance. |
| `metrics_interval` | `10s` | How often metrics are pushed. |
| `xmon` | off | Xmon address. |
| `xmon_app_type` | `restech_eggsfs.daytime` | Xmon app type, which picks the rota and schedule: `restech_eggsfs.never`, `restech_eggsfs.daytime` or `restech_eggsfs.critical`. |

## NFS profile

The server implements a restricted NFSv4.1 profile. NFSv4.0 requests receive
`NFS4ERR_MINOR_VERS_MISMATCH`. The compatibility setting
`allow_minor_version_2` accepts NFSv4.2 compounds with 4.1 behaviour and
rejects 4.2-only operations with `NFS4ERR_NOTSUPP`. It exists for libnfs 8;
Linux mounts should still request `vers=4.1`.

Sessions and their reply caches can survive a restart of the daemon on the
same staging disk. Restoration is conditional and is not promised after a
host crash; see [session restoration](internal/server/README.md#session-restoration).
Byte-range locking, share-deny
enforcement, delegations, pNFS, hard links, named attributes and
special files are unsupported. There is no protocol reclaim grace period.
Ownership and permissions are synthetic; chmod and chown succeed and
change nothing. This is not a general-purpose
POSIX filesystem; the [deployment guarantees](DEPLOYMENT.md#data-guarantees)
describe the observable file semantics.
