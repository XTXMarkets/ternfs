<!--
Copyright 2026 XTX Markets Technologies Limited

SPDX-License-Identifier: GPL-2.0-or-later
-->

# Deploying nfsd

One nfsd serves each tree. Its staging directory is the server: the server
identity, the client records, the session files and the staged writes are
all there, so a copy of the whole directory is the same server and an
empty one is a new server. nfsd keeps nothing in TernFS except the data. A
second daemon on the same tree is not supported.

Below are the deployment modes with what each guarantees and loses, the
known defects, and what an operator has to provide and watch.
[Recovery](RECOVERY.md) has the operator procedures, and
[Design](DESIGN.md) explains the mechanisms.

## Data guarantees

| Event | What it establishes |
| --- | --- |
| Successful create OPEN | The pathname contains an empty published file. Initial size and later writes can still be private. |
| Unstable WRITE | The server accepted bytes into local staging. The client must retain them until made stable. |
| Stable WRITE or COMMIT | Checkpoints staging data and metadata on the local disk. It does not publish to TernFS. |
| Last write CLOSE or downgrade to READ | Publishes a changed, linked staging version synchronously, or answers `NFS4ERR_DELAY` while the backend does not answer, and the client retries. Once it answers OK, neither a restart nor a power loss brings that writer back. |
| Fresh lookup after publication | Finds the replacement inode. Already held handles and client caches need not select that version. |

Writers on one client share staging for the same file. Other clients have
independent versions. Concurrent writers do not merge edits: the last
successful publication wins the pathname. Do not use this as a distributed
append or locking service.

Published contents have TernFS's configured durability and retention.
Unpublished contents depend on the staging disk. Even after fsync, a new
file can still appear empty to another client and an edited file can still
show its previous published contents.

## Deployment modes

| Mode | Intended use | Main limit |
| --- | --- | --- |
| [One writable server](#one-writable-server) | Each tree served by one daemon and its staging disk. | Staged data has no second copy in TernFS. |
| [Failover with the staging directory](#failover-with-the-staging-directory) | Move a tree's daemon to another host, copying the stopped daemon's staging. The preferred failover. | The copy time is outage time. |
| [Failover with an empty staging directory](#failover-with-an-empty-staging-directory) | Move a tree's daemon when the old staging cannot be read. | Unpublished writes of files open for writing are lost, mostly silently. |
| [Read-only server](#read-only-server) | Serve published data to clients that only read. | Nothing can be changed through it, not even timestamps. |

Several daemons serving one tree, or one mount spread across daemons, are
not supported. Sessions, stateids, staged writers and namespace bookkeeping
are local to one daemon.

### One writable server

Direct each mount, including all its TCP connections, to one nfsd. Give
that daemon a persistent staging directory. Emptying it makes a new server,
which costs every client a reboot recovery and every file open for writing
its unpublished writes.

Mount with `vers=4.1,proto=tcp,hard`. A client that reopens files without
walking their path must also mount with `lookupcache=none`. Samba is one:
it reopens a file for writing through `/proc/self/fd`. Without the option
such a reopen can be refused with `NFS4ERR_STALE`, and Samba reports access
denied. The option costs one LOOKUP per open. The reason is in
[Filehandles and client views](DESIGN.md#filehandles-and-client-views).

A restart on the same disk restores sessions, their cached replies and
checkpointed writers, so clients continue on their sessions. Session files
are not synced, so a host crash can lose them. A client that lost its
session registers again and keeps its writers. Losing the disk makes a new
server: unpublished contents, sessions and client records are gone.
[What survives a failure](RECOVERY.md#what-survives-a-failure) lists each
case.

There are no enforced share reservations or byte-range locks, and the
[known defects](#known-defects) apply.

### Failover with the staging directory

Fence the old daemon, copy its stopped staging directory to the new host,
move the tree's address and start nfsd there with the same binary and
config file. The procedure is in [Replace a host](RECOVERY.md#replace-a-host).

The new daemon is the same server, and recovers what a restart in place
recovers. Measured with a Linux 6.1 client in a sandbox, the client kept
its session and every descriptor open for writing kept its data, including
a 1 GiB CLOSE in flight when the old daemon was killed.

Clients stall on their hard mounts from the moment the old daemon stops
until the new one answers, so the copy time is outage time.

Two mistakes lose data without an error:

1. A copy taken while the old daemon still served loses whatever that
   daemon acknowledged after the copy. In the sandbox an fsync-acknowledged
   write left a hole of zeros.
2. A copy without the session files loses a CLOSE in flight at the
   failover. The application's `close` returns 0 and the data stays
   unpublished on the new host's staging disk.

Never run two daemons against the same staging directory or tree. Staging
left behind by a lost CLOSE or a bad copy is carried into every later copy,
so resolve it after each failover.

### Failover with an empty staging directory

Use this when the old staging directory cannot be read. The new daemon is a
new server with no client records. Keep the old disk untouched if it may
come back: it holds the only copy of what is lost. An upgrade from a
release that kept client records in TernFS is the same case; see
[Upgrades](#upgrades).

Published data remains accessible and clients stay mounted. They register
again as new clients and reopen their files. Measured with a Linux 6.1
client, new work succeeded 0.6 to 3 s after the new daemon listened. Files
closed before the failover, and read-only opens, were unaffected.

Files open for writing at the failover lose their unpublished writes,
mostly without an error:

1. The application gets `EBADF` on its next write, while `fsync` and
   `close` return 0.
2. Data an earlier fsync acknowledged is lost too. The server holds the
   previous version of an existing file, or an empty file for a new one.
3. A CLOSE in flight returns 0 and its data is lost.
4. Reads of files saved just before the failover returned the previous
   version for 10 to 20 s.

NFS has no way to tell a client that a write it acknowledged as stable was
lost, so the procedure cannot avoid this. Tell the users of files that were
open for writing.

### Read-only server

Start nfsd with `read_only` set in its config file and mount with `ro`, for
example `-o vers=4.1,proto=tcp,hard,ro`. The daemon still needs a staging
directory for its sessions and client records, which stays small. A
directory that holds staged writers is refused at startup, because a
read-only daemon could never publish them. Start nfsd writable once first,
so that it publishes them.

Every operation that would change the filesystem gets `NFS4ERR_ROFS`,
whatever the client's mount options. An OPEN with create of an existing
file opens it for reading, as `open(O_CREAT)` does on a read-only mount.

There are no unpublished writes to lose, so a replacement on another host
with an empty staging directory costs clients only a reboot recovery.

## Known defects

### A backend timeout fails writers at a REMOVE or RENAME

nfsd uses the Go client's default timeouts: 10 s overall on a shard
request, 60 s on a CDC request and 5 min on a block-service request. One
CLOSE makes many requests, so these do not bound how long a CLOSE takes.

A CLOSE the backend does not answer gets `NFS4ERR_DELAY`, and the Linux
client retries it, so `close(2)` blocks for about the outage. A client that
does not retry DELAY, such as libnfs, gets an error from its close. A
LOOKUP, READ or READDIR the backend does not answer gets `NFS4ERR_IO`.

A REMOVE or RENAME that times out has an unknown outcome. If writers are
staged at the names, they are failed and quarantined, and the operation
gets `NFS4ERR_IO` even if it applied. See
[Unknown backend outcomes](DESIGN.md#unknown-backend-outcomes).

### A rejected publication is not reported to the application

When the backend rejects a publication, or its upload fails with an error
that is neither a timeout nor a missing file, CLOSE returns an error. The
staging is discarded, or quarantined if other opens still read it. A block
service that refuses writes after the Go client's retries takes this path.

The Linux client discards a CLOSE's status, so `close(2)` returns 0 and the
application believes its save was published, while the name holds the
previous version or the empty placeholder. The mechanics are in
[Publication](internal/server/README.md#publication).

### A CLOSE retried after an hour can publish again

A retried CLOSE decides that its earlier link did not apply when `ScrapFile`
of the candidate succeeds. A candidate that did link, was then replaced at
the name by another save, and was collected by snapshot GC after terngc's
`-collect-directories-min-edge-age` (one hour by default) is a transient
again. A CLOSE still retrying that late publishes its bytes again, over the
newer save.

### Old handles name their original version

A client reads what it just saved through the handle it still holds, while
the handle is open and for one lease after publication. After that, after a
long outage, or after a failover with an empty staging directory, the
handle names its original inode again, so a read through a very old handle
can return older bytes. A fresh pathname lookup always finds the
replacement.

A writable OPEN by handle can get `NFS4ERR_STALE`. Linux then looks the
name up again. A client that reopens without a path walk cannot, which is
why such clients mount with `lookupcache=none`.

### Lease expiry leaves retired staging

A writer whose client's lease expires is retired with its data in place,
including one that acknowledged nothing, and is kept until recovered or
removed by an administrator. An `EXCLUSIVE4` create retried by the same
client boot after its lease expired gets `NFS4ERR_EXIST` instead of
adopting its retired staging.

### DESTROY_CLIENTID after a restart

Wire clientids belong to one process, and a restart restores sessions but
not the wire records behind them. A client that destroys its clientid on a
restored session, as Linux does at unmount, gets `NFS4ERR_STALE_CLIENTID`.
Its record stays until its lease expires, 90 s later, and is then removed
as for any expired client.

### A failed fsync of the client records stops record updates

If fsync of `clients/` fails, nfsd stops changing client records until it
restarts. New and rebooted clients cannot create sessions, and no client
expires. nfsd keeps serving everything else and reports the failure only
in its log, as `not durable`. Restart it. See
[Startup and quarantine](RECOVERY.md#startup-and-quarantine).

## Operating requirements

### Staging disk

Use a persistent staging disk and size it for complete replacement files.
Small edits can require reading the entire immutable base and uploading a
whole replacement on CLOSE. Monitor free space, retired and quarantined
staging, hydration traffic, CLOSE latency and backend errors. Linked retired
staging has no automatic age-based deletion.

### Request limits

`max_in_flight_per_connection`, 64 by default, bounds the requests in
flight on one connection. It does not bound bytes, connections or the
server's RSS, so monitor RSS.

`reply_work_budget_mib`, 8 GiB by default, bounds reply memory across the
process. A 1 MiB READ reserves about 8.5 MiB. A request that does not fit
waits for replies to drain, which a dashboard shows as
`admission_work_waits`. See
[reply work](internal/server/README.md#reply-work).

### Network access

Ownership and modes are synthetic, and nfsd does not authenticate clients:
any client that can connect can mount any export. Choose network access
accordingly. The diagnostics API has no authentication either; see
[Diagnostics](#diagnostics).

### Ownership and modes

Every file reports the same owner and group, `owner` and `owner_group`.
Every directory reports one mode and every file another: 0777 without the
bits of `dmask` and of `fmask`. They apply to the whole server, not to one
export.

The modes do not decide what a client may do. nfsd grants every client
read, write and delete, whoever its user is. They matter in two cases:

1. The Linux client refuses to execute a file whose mode has no execute
   bit. To run programs from the mount, clear the execute bits in `fmask`,
   for example `"fmask": "022"`.
2. Programs that read the mode themselves, such as Samba, act on what it
   says.

A change of `dmask` or `fmask` takes a restart, and clients show the old
modes until their attribute caches expire.

### Filehandle secrets

Without a `handle_secret` a filehandle is a bare inode ID, which is easy to
guess. A client that makes up filehandles then reaches every file in
TernFS, exported or not. Set a secret wherever the exports are meant to
keep clients out.

1. The secret is at least 16 random bytes, written as hex digits;
   `openssl rand -hex 32` makes one. Give it to nfsd by value or by file,
   as the [README](README.md#run) shows.
2. Servers that clients move between in a
   [failover](#failover-with-the-staging-directory) need the same secret.
   Keep it where a replacement server can read it.
3. nfsd reads the secret once, at startup, and exits without serving if it
   cannot.
4. Setting, changing or removing the secret invalidates every filehandle
   given out before, the mounts' roots included. Expect to remount every
   client. This has not been measured with a Linux client.
5. Changing the exports leaves every filehandle as it was. A client keeps
   its handles when an export moves up or down the tree.
6. Alert on PUTFH answered `NFS4ERR_BADHANDLE` in `eggsfs_nfsd_ops_count`.
   Outside a change of secret it means a client is making up handles.
   `NFS4ERR_STALE` on PUTFH is the handle of a directory that is now
   excluded.

A secret does not cover these:

1. A filehandle the server gave out stays valid until the secret changes.
   It still works after its file is moved out of the exports, after its
   export is removed, and after a directory above it is excluded. To
   revoke filehandles, change the secret.
2. From a directory moved out of the interior of an export, the client
   can also walk up through its new parents. At an export root or a
   directory above one, LOOKUPP follows the export path recorded at
   startup.
3. A client with direct network access to TernFS needs no filehandle.

### Excluded directories

An entry of `exports` with `"type": "exclude"` keeps clients out of one
directory inside an export. Clients do not see it in its parent's listing
and get `EACCES` when they name it.

The directory must exist before nfsd starts. nfsd resolves the excludes
once, at startup, and exits without serving if one is missing or is not a
directory. Adding or removing an exclude takes a restart.

An exclude has these limits:

1. Without a `handle_secret`, a client that makes up filehandles still
   reaches everything inside the directory.
2. Filehandles the server gave out for files inside the directory, before
   it was excluded, stay valid. Exclude the directory before clients have
   been in it, or change the secret afterwards.
3. An export cannot be inside an excluded directory.

### Samba

A Samba share over nfsd is its own share on a kernel NFSv4.1 mount, with
its own limitations. [smb.conf.in](test/samba/smb.conf.in) is the tested
reference, and the [Samba suite](test/README.md#samba-over-the-kernel-client)
runs it.

Mount with `vers=4.1,proto=tcp,hard,actimeo=1,lookupcache=none`. The share
needs:

- `admin users` naming the share's `valid users`. Every file is owned by
  `nobody` with mode 0644, and every directory 0755, so Samba refuses an
  ordinary user's writes otherwise. `valid users` is then the only access
  control.
- `dfree command` pointing at a script that runs `df`. Without it Samba asks
  rquotad on the NFS server, which nfsd does not run, and each free-space
  query waits 60 s.
- `veto files = /.nfs*/`, which hides the Linux NFS client's silly renames
  of open, unlinked files. Leave `delete veto files` off: Samba 4.17 and
  4.19 panic the user's smbd when deleting such a file fails as a folder is
  removed.
- `oplocks = no` and `kernel oplocks = no`. Samba cannot break an oplock
  when an NFS client changes the file.
- `posix locking = no`, since nfsd does not support NFS locks.
- `store dos attributes = no` and `ea support = no`, since nfsd has no
  extended attributes.

Users of the share see these limitations:

- Byte-range locks hold between users of one smbd, not against NFS clients.
- Hidden, system, archive and read-only flags do not stick.
- Changes on the Security tab are accepted and change nothing.
- "Date created" is made up from the other times and moves with them.
- A file's ID changes every time it is saved.
- A file open for writing cannot be moved to another folder; it can be
  renamed within its own. An open file cannot be deleted or replaced, and a
  folder holding a deleted file that is still open cannot be removed until
  the file is closed.
- Times before 1970 are stored as 1970, and times after April 2262 as 2262.
- Free space shows nfsd's fixed figures, and quota information is not
  available.

### Upgrades

Drain and close writers, then account for remaining active, retired and
quarantined staging. Deleting staging to get past a format incompatibility
discards unpublished data. Follow
[Upgrade the server](RECOVERY.md#upgrade-the-server).

The upgrade from a release that kept client records in TernFS under
`/.nfs` is a wipe: every client goes through one reboot recovery. The steps
are in
[From a release with client records in TernFS](RECOVERY.md#from-a-release-with-client-records-in-ternfs).

### Client records

The client records are small files in `clients/` under the staging
directory, one per client. They need no maintenance. Do not edit them while
nfsd runs. Removing one while nfsd is stopped makes that client new, and
its staged writers are treated as an expired client's.

## Metrics

With `influx_db_origin`, `influx_db_org` and `influx_db_bucket` set, nfsd
pushes its metrics every `metrics_interval`, 10 s by default, as the other
TernFS Go services do. `filesystem` is required and becomes the
`filesystem` label on every series. `instance` is the short host name and
NFS port unless the `instance` key sets it, so several nfsd processes on
one host stay apart. The `Eggs NFS` dashboard reads these series.

Counters are cumulative from process start. Latency histograms have a
`le` label with the bound in seconds and a final `+Inf`, for
`histogram_quantile`.

| Series | Labels | Meaning |
|---|---|---|
| `eggsfs_nfsd_ops_count` | `op`, `status` | Operation results by NFS operation and status, including SEQUENCE and operations refused before they ran. A replayed reply counts only its SEQUENCE. |
| `eggsfs_nfsd_op_latency_bucket_count` | `op`, `le` | Operation service time inside nfsd, bounds 0.5 ms to 60 s. |
| `eggsfs_nfsd_op_latency_count`, `_sum_nanos` | `op` | For mean latency. |
| `eggsfs_nfsd_io_ops`, `_bytes` | `direction` | READ and WRITE operations and payload bytes. |
| `eggsfs_nfsd_compounds_count` | | RPC compounds handled. |
| `eggsfs_nfsd_connections_open` | | Tracked connection handlers, including connections draining requests (gauge). |
| `eggsfs_nfsd_connections_accepted`, `_closed_by_client`, `_closed_by_server`, `_idle_timeouts`, `_read_errors`, `_parse_errors` | | How connections began and ended. Each ended connection is counted once, by the first cause seen. A client close is EOF or a reset. A server close is a reply write failure, a panic, a request refused or dropped without a reply, or a conflicting XID. |
| `eggsfs_nfsd_admission_in_flight`, `_max_in_flight` | | Requests admitted and not yet answered, and the sum of per-connection limits (gauges). |
| `eggsfs_nfsd_admission_work_bytes`, `_work_limit`, `_work_replies`, `_work_waiters` | | Reply-work reservations against `reply_work_budget_mib`, and requests waiting for it (gauges). |
| `eggsfs_nfsd_admission_work_waits`, `_work_wait_nanos` | | Waits for reply work begun, and time spent waiting. |
| `eggsfs_nfsd_admission_cache_bytes`, `_cache_limit`, `_sessions`, `_records`, `_groups`, `_active_requests` | | Reply cache and session store figures (gauges). |
| `eggsfs_nfsd_state_opens`, `_aliases` | | Live open stateids and publication aliases (gauges). |
| `eggsfs_nfsd_state_publishes` | | Files published by CLOSE or OPEN_DOWNGRADE. |
| `eggsfs_nfsd_state_publish_delays` | | CLOSEs and OPEN_DOWNGRADEs answered `NFS4ERR_DELAY`, mostly because the backend did not answer a step of the publication. The client retries them. |
| `eggsfs_nfsd_state_publish_failures` | | CLOSEs whose publication failed. The client gets an error and its writes are not published. |
| `eggsfs_nfsd_state_unknown_outcomes` | | REMOVEs and RENAMEs whose backend outcome could not be established. Each fails the open writers of the files it touched, which get `NFS4ERR_IO`. |
| `eggsfs_nfsd_unmapped_errors_count` | `reason` | Errors no NFS status describes, answered `NFS4ERR_IO`. `reason` is the TernFS error name, such as `TIMEOUT` or `INTERNAL_ERROR`, the errno of a local system call, such as `EIO`, `deadline`, or `other`. |
| `eggsfs_nfsd_staging_files`, `_bytes`, `_retired`, `_unlinked`, `_busy`, `_hydrations_in_flight` | | The staging store (gauges). A file busy with disk I/O counts in `files` and `busy` only, so `bytes`, `retired` and `unlinked` are lower bounds while `busy` is above zero. `bytes` includes UNSTABLE writes not yet committed. |
| `eggsfs_nfsd_staging_failed` | | Failed stagings kept as tombstones until restart (gauge). Their writers and readers get `NFS4ERR_IO`. |
| `eggsfs_nfsd_staging_quarantined` | | Stagings failed and moved into quarantine. |
| `eggsfs_nfsd_staging_errors_count` | `kind` | Failed disk operations on the staging directory: `open`, `write`, `read`, `sync`, `metadata` (sidecar saves) and `quarantine`. Any of them is a disk or filesystem problem on the staging host. |
| `eggsfs_nfsd_replay_records`, `_write_failures`, `_record_bytes`, `_intents` | | The persistent reply cache: slot and intent records written, record writes and session file creations that failed, reply bytes recorded, intents. |
| `eggsfs_nfsd_replay_session_files` | | Sessions with a file on the staging disk (gauge). |
| `eggsfs_nfsd_replay_sessions_restored`, `_served`, `_decided_applied`, `_undecidable` | | Sessions restored at startup; retransmissions after a restart answered from a restored reply, run again with their intent found applied, and undecidable (`NFS4ERR_DEADSESSION`). |
| `eggsfs_nfsd_backend_count`, `_attempts` | `service`, `kind` | Requests to shards and the CDC by kind, and attempts including resends. |
| `eggsfs_nfsd_backend_latency_bucket_count` | `service`, `kind`, `le` | Backend round-trip time, bounds 0.1 ms to 10 s. |
| `eggsfs_nfsd_process_heap_alloc_bytes`, `_sys_bytes`, `_goroutines`, `_gc_pause_nanos`, `_gc_count`, `_uptime_seconds` | | Go runtime figures. |

Two signals have mattered so far:

1. A `status` other than `NFS4_OK` on SEQUENCE or WRITE. A Linux client
   sleeps 15 s on a session-level DELAY.
2. `closed_by_server`. Every server-side close costs a client a reconnect
   and a backoff.

`OP_CREATE_SESSION` while no client is mounting means a session was
retired.

## Alerts

With `xmon` set, nfsd raises an alert when a client's writes fail: a
failed staging disk operation, a failed publication, and a namespace change
with an unknown outcome. Each kind raises at most one alert a minute; the
next one says how many were suppressed. Without `xmon` they are logged.

## Diagnostics

`status_addr` serves a read-only JSON API about the process's own state. It
is off by default. The [diagnostics API reference](inspect/README.md) shows
how to enable it and describes its resources.

The API has no authentication. Bind it to a loopback or management address.
During a stall, take `/debug/pprof/goroutine?debug=2` first.
