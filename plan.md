# Dioskuri backup plan

Status: design agreed on 2026-11-02; version 0.1.0 implemented and packaged as
an RPM, not yet deployed. Usage and operations are in [README.md](README.md);
changes made during implementation are listed at the end.

Dioskuri is named after the twins Castor and Pollux, who share one immortality
by alternating between Olympus and the underworld. The two backup disks,
`castor` and `pollux`, alternate the same way: one at home, one away.

## Goal

A small, always-on backup service on the server that:

- mails a reminder when a backup is due and names the disk to plug in;
- lets the user enter the repository password and start the run from a web UI;
- backs up the server, the Coolify VM, other Linux and Windows machines, the
  workstation VMs, UniFi, and Home Assistant;
- mails a report when the run finishes;
- records every run and which disk it used, so the two disks rotate.

New backup targets must be addable as modules without touching the core.

## Decisions

| Topic           | Decision                                                                                | Reason                                                                                                                                             |
| --------------- | --------------------------------------------------------------------------------------- | -------------------------------------------------------------------------------------------------------------------------------------------------- |
| Language        | Go, one static binary (`CGO_ENABLED=0`)                                                 | Small memory use, no runtime on the server, deploy by copying one file                                                                             |
| UI              | Server-rendered HTML templates and a small script for SSE live progress, embedded in the binary | No JavaScript build step or third-party assets                                                                                              |
| History         | SQLite through a pure-Go driver (`modernc.org/sqlite`)                                  | Single file, no cgo                                                                                                                                |
| Backup engine   | restic 0.17.1 from the Leap repositories                                                | Deduplication, compression, authenticated encryption, `check`, `forget --prune`, `restore --sparse`                                                |
| Disk encryption | None; restic encryption only                                                            | restic authenticates and encrypts data and metadata. Only repository size, pack counts, and snapshot times are visible. Restore needs only restic. |
| Disks           | Two disks, `castor` and `pollux`, each a plain ext4 filesystem with its own independent restic repository      | A damaged repository cannot spread to the other disk                                                                                               |
| Password        | Typed in the UI for each run, held in memory only, never stored or logged               | Same restic password on both repositories; it must also be in the password manager                                                                 |
| Transport       | Server: local paths. Linux: read-only sshfs. Windows: read-only SMB. No rsync staging.  | One read path for restic, no staging space on the server                                                                                           |
| Mail            | `/usr/sbin/sendmail` through the existing Postfix relay                                 | Already configured                                                                                                                                 |
| Auth and TLS    | None for now; plain HTTP                                                                | User decision. Firewalld limits the port to the LAN. Add login and TLS later as a separate layer.                                                  |

Accepted risk: until login and TLS exist, anyone on the LAN can open the UI,
start or cancel runs, and read the password the user sends.

## Architecture

One binary, two systemd services:

- `dioskuri-web` runs as the unprivileged `dioskuri` user. It serves the UI, reads
  nothing on disk except the config, and forwards every action and query to the agent.
- `dioskuri-agent` runs as root. It listens only on
  `/run/dioskuri/agent.sock`, checks the peer with `SO_PEERCRED`, and accepts only
  the `dioskuri` user. It exposes a fixed set of actions: `status`, `mount`,
  `run`, `cancel`, `eject`. It never runs commands passed to it.
- `dioskuri-remind.timer` runs `dioskuri remind` daily.

Disk enrollment (formatting and `restic init`) is a root CLI command over SSH,
not a UI action, because it destroys data:
`dioskuri enroll --name castor --device /dev/sdX`. The two USB drives report
all-zero serials, so enrollment shows model and size and asks to type the
device name.

### Paths on the server

| Path | Purpose |
| --- | --- |
| `/usr/bin/dioskuri` | Binary (`agent`, `web`, `remind`, `enroll`, `status`), installed by the RPM |
| `/etc/dioskuri/config.toml` | Disks, modules, retention, mail recipient, listen address |
| `/etc/dioskuri/creds/` | SMB credential files and SSH key, root only, mode 0600 |
| `/var/lib/dioskuri/history.db` | Run history; root only, the web UI reads it through the agent |
| `/var/lib/dioskuri/stage` | Files modules write before backup (VM XML and NVRAM) |
| `/var/cache/dioskuri/restic` | restic cache |
| `/mnt/dioskuri` | Mount point of the active backup disk |
| `/run/dioskuri/` | Agent socket and temporary mounts of sources |

## Disk lifecycle

1. **Enroll** once per disk: create ext4 with label `castor` or `pollux`,
   mount, `restic init`, and record the filesystem UUID and restic repository ID.
2. **Detect**: the dashboard lists block devices by filesystem UUID and shows
   which enrolled disk is present. If both are present, it suggests the disk used
   least recently.
3. **Mount and verify**: the user enters the password; the agent mounts the disk
   and runs `restic cat config` to check the password and repository ID.
4. **Run**: see below.
5. **Eject**: unmount, `sync`, power down the drive if supported, show "safe to
   unplug".

Retention per disk, configurable: `--keep-monthly 12 --keep-yearly 5`.

## Run flow

1. Create a run record (disk, start time, selected modules).
2. For each module in order: `Prepare`, back up each source with
   `restic backup --tag module=<m> --host <target>`, then always `Cleanup`.
   One failing module does not stop the others.
3. `restic forget --prune` with the retention policy.
4. `restic check` (metadata). Read a sample of data each run with
   `--read-data-subset 5%`.
5. Store the report in the history and as a restic snapshot tagged `report`.
   Nothing outside the repository is written to the disk.
6. Mail the report and unmount.

Password handling: the agent passes the password to restic through an
inherited pipe (`--password-file /dev/fd/3`), never in argv or the environment.
The run continues if the browser disconnects; the UI reattaches to progress.

### Module interface

```go
type Module interface {
	Name() string
	// Prepare makes sources consistent and mounted; Cleanup must undo it even
	// after a failed Prepare or backup.
	Prepare(ctx context.Context, run *Run) ([]Source, error)
	Cleanup(ctx context.Context, run *Run) error
}

type Source struct {
	Target   string   // restic --host
	Paths    []string // local paths after Prepare
	Excludes []string
}
```

Each module type has a config section in `config.toml`; adding a target of an
existing type needs only config.

## Modules

### `files`

One module for files from any host.

```toml
[[files]]
name  = "server"
host  = "local"
paths = ["/etc", "/root", "/usr/local", "/home"]

[[host]]
name = "laptop"
ssh  = "dioskuri@laptop.local"

[[files]]
name  = "laptop"
host  = "laptop"
paths = ["/home/daniel"]

[[files]]
name  = "gaming-pc"
smb   = "//gaming-pc.local/Users"
creds = "/etc/dioskuri/creds/gaming-pc"
paths = ["daniel/Documents", "daniel/Pictures"]
```

- Local: restic reads the paths directly. If `/` is Btrfs, consider backing up a
  read-only snapshot for consistency (to be verified).
- SSH: `sshfs -o ro,compression=yes` under `/run/dioskuri/src/<name>`. Remote
  user `dioskuri`, key from `/etc/dioskuri/creds/`. Where root-owned files are
  needed, the remote `sudoers` allows only the SFTP server; the host's
  `sftp_server` holds the full remote command including sudo (since 0.2.0).
- SMB: `mount.cifs -o ro,vers=3.1.1,seal,credentials=<file>`. A dedicated local
  Windows user with read-only share access. Locked files are skipped and
  reported as warnings. Optional Wake-on-LAN in `Prepare`.
- All network sources use `restic backup --ignore-inode`, because inode numbers
  are not stable across mounts.

### `libvirt_vm`

Backs up disk images, the domain XML (`virsh dumpxml`), and UEFI NVRAM.
Works locally (Coolify VM) and over SSH (workstation VMs, images read through
sshfs with compression).

- **Running VM**: `virsh snapshot-create-as --disk-only --atomic --quiesce
  --no-metadata` (qemu-guest-agent freezes the guest filesystems), back up the
  now read-only base image, then `virsh blockcommit --active --pivot` and remove
  the overlay. If the guest agent is missing, fall back to shutdown, back up,
  start, if the config allows it per VM.
- **Shut-off VM**: back up the image directly. Before and after, check the
  domain state and the image's size and mtime; if the VM started meanwhile, mark
  the module failed. libvirt offers no simple way to block a start, so this
  detects instead of prevents.
- **Failed blockcommit**: never delete the overlay; mark the run failed and put
  the exact recovery command in the report.

Known images (2026-11-02):

| VM | Host | Virtual | Allocated | Notes |
| --- | --- | --- | --- | --- |
| `coolify` | server | 1 TiB | 1.3 GiB | Thin qcow2, `discard=unmap`, guest agent installed |
| `exodus` | workstation | 50 GiB | 49.1 GiB | Almost fully allocated |
| `tcn-devel` | workstation | 200 GiB | 155 GiB | 1 MiB clusters, ~20 GiB holes |
| `win11` | workstation | 100 GiB | 38.7 GiB | Metadata preallocated, ~61 GiB holes |

Workstation images are in `/home/daniel/VMs`, mode 0600, owned by `qemu` or
`root`, and need the sudo SFTP setup above. restic reads holes as zeros; they
deduplicate to almost nothing. Restore with `restic restore --sparse`.

### `unifi`

Download the controller's autobackup `.unf` files into `/run/dioskuri/src/unifi`,
then back up that directory. Exact method depends on the controller type.

### `homeassistant`

Home Assistant OS 18.4 at `homeassistant.local.slite.org` (192.168.1.11), reached as `root` through the SSH
add-on (no sudo). Each run creates a full backup named `Dioskuri run <n>` with
`ha backups new`, finds its tar in `/backup` (`<slug>.tar`, else by size), and
streams it with `cat` into restic as `homeassistant.tar`. The backup is not
password-protected by Home Assistant (user decision, as in the old script);
restic encrypts it. After it is stored, every `Dioskuri run` backup is deleted
from Home Assistant; after a failure they are kept until the next success. Home
Assistant's own automatic backups (daily, partial, encrypted) and other manual
backups are left alone.

## History

SQLite tables:

- `disks`: name, filesystem UUID, repository ID, enrolled at, last seen, last
  known free and used bytes.
- `runs`: ID, disk, started, finished, status (`running`, `ok`, `warning`,
  `failed`, `cancelled`), bytes added, check result.
- `module_results`: run, module, target, status, duration, files and bytes
  added, snapshot ID, warnings, error.

## Reminder

`dioskuri-remind.timer` (daily) mails once the due day (default the 15th) of the
month after the newest successful run has arrived, and repeats every 3 days
until a run succeeds. The mail names the disk used least recently and links to the UI.

The same check mails configured `[[reminder]]` entries (yearly on a date, or
monthly on a day) once per occurrence, catching up for 7 days if missed.

## Web UI

- Dashboard: disk due, last runs per disk, free space per disk (last known for
  the absent one), present disks.
- Mount: password field for the detected disk; warns if it is not the disk due.
- Run: module checkboxes, start, live progress and log per module, cancel.
- History: runs with details and per-module results.
- Eject.

## Packages and server changes (each needs approval)

- Install `restic` and `sshfs` (`cifs-utils` is already installed).
- Create user `dioskuri`, directories, config, systemd units.
- Firewalld rule for the UI port, LAN or workstation IP only.
- Reformat both disks as ext4 (destroys their current LUKS1 contents).
- Workstation and other Linux hosts: `dioskuri` user, SSH key, sudo rule for SFTP.
- Windows hosts: `dioskuri` user and read-only shares.

## Repository layout

```
backup/
  plan.md, README.md, Makefile, go.mod
  cmd/dioskuri/        CLI entry point and enroll
  internal/agent/      state machine, run orchestration, socket API, event hub
  internal/web/        UI handlers, templates, static files, agent client
  internal/restic/     restic wrapper and JSON progress parsing
  internal/modules/    files, libvirt_vm
  internal/history/    SQLite schema and queries
  internal/config/ disks/ hosts/ mounts/ mail/ report/ schedule/ execx/ paths/ api/
  systemd/             dioskuri-agent, dioskuri-web, dioskuri-remind service and timer
  packaging/           RPM spec, sysusers, firewalld service
  config/config.example.toml
```

## Testing

- Unit tests with fake command runners for restic, virsh, mount, sshfs, and
  sendmail, including failure paths: wrong password, module failure with
  cleanup, failed blockcommit, VM started during backup, cancelled run, disk
  removed mid-run.
- Integration test against a temporary restic repository and local directories.
- Manual end-to-end on the server with one disk before enrolling the second.
- Restore test: restore a VM image with `--sparse` and boot it; restore files
  from each host type.

Checks: `make check` (`go vet` and `go test -race`) in `backup/`.

## Milestones

1. Core: config, history, restic wrapper, agent socket, `files` module (local),
   CLI run.
2. Web UI: dashboard, mount, run with progress, history, eject.
3. Mail: report and reminder timer.
4. `libvirt_vm` for the Coolify VM.
5. Remote `files` (sshfs, SMB) and remote `libvirt_vm` for the workstation.
6. `unifi` and `homeassistant`.
7. Enroll both disks, first full runs, restore test, README and RESTORE.md.

## Open items

- List of other Linux and Windows machines and their paths.
- UniFi: self-hosted controller or UniFi OS console, and its address.
- Home Assistant: installation type (HA OS or container) and address.
- Server paths to include beyond `/etc`, `/root`, `/usr/local`, `/home`; whether
  `/` is Btrfs for snapshots.
- UI port and whether to limit it to the workstation IP.
- Mail recipient (default `root`, aliased to `admin@slite.org`).
- Whether any VM may be shut down as a fallback when the guest agent is missing.

## Implementation notes (0.1.0)

- Packaged as an RPM (`make rpm`, spec in `packaging/`). Builds keep all Go and
  RPM state in `build/`.
- The run unmounts the disk itself after storing the report, so the mail
  arrives when the disk is safe to unplug. "Eject" is only for a mounted disk
  without a run.
- Reports are stored in each repository as snapshot `/dioskuri-report.txt`,
  host `dioskuri`, tag `report`.
- The web UI has no login (user decision) but rejects cross-site posts and
  unknown `Host` headers, and sets a strict CSP.
- `homeassistant` (0.1.0-4) creates a fresh full backup through the HA OS SSH
  add-on (`ha backups new`) and streams it with `restic backup
  --stdin-from-command` under the fixed name `homeassistant.tar`, so retention
  groups work. `unifi` followed in 0.3.0.
- Remote sudo rules: read-only `sftp-server -R` for file hosts; VM hosts also
  need `virsh` and `rm` of overlays, which is root-equivalent.
- Stopping the agent cancels a running backup and waits up to 15 minutes for
  module cleanup. RPM upgrades do not restart the agent.
- 0.1.0-5: per-module SSH `compression` (default off for `files`, on for
  remote VMs) after measuring 9 MB/s with and 112 MB/s without it from the
  NAS; emulated TPM state is backed up with its VM; the history database is
  stored as snapshot `dioskuri-history.db` (tag `history`) after each run.
- 0.2.0: remote machines are `[[host]]` sections with explicit commands
  (`sftp_server`, `virsh`, `rm`, each including `sudo` where needed); modules
  reference them with `host`. Nothing adds sudo implicitly any more (0.1.0
  prefixed every remote command with `sudo -n`). New `dioskuri check-config`.
- 0.3.0: `unifi` module. The UniFi Dream Router 7 (UniFi OS, Network
  10.6.109) replaced the old ASUS router. A local user with Network *Full
  Management* may create and download the Network app backup (`.unf`);
  `GET /api/backup/download` (UniFi OS system backup) returns 403 without
  Super Admin, which was not granted. TLS is pinned by public key because the
  certificate is self-signed and expires 2026-11-28.
- 0.3.1: restic 0.17 writes per-file errors to stderr (JSON with `--json`);
  they are now parsed and stored as module warnings, all of them, in their own
  table `module_warnings` (migration moves older warnings there). The first full run (2026-11-03) reported the
  `daniel-nb` snapshot as incomplete without file names because of this.
- 0.4.0: snapshot identity is host = origin machine (`server`, the
  `[[host]]` name, SMB server, UniFi console) plus tags `module=<type>`,
  `name=<module>`; series and retention use `--group-by host,tags`, so path
  changes keep the parent. A VM is one snapshot (images plus XML, NVRAM, TPM).
  Unstable tags (`part=`, `ha-slug=`) are gone; the run report lists snapshot
  IDs per module instead of tagging snapshots with the run. Report and history
  database are one snapshot (`module=dioskuri`, `name=dioskuri`).
- 0.4.0 also records postmortem data: every restic call (`restic_calls`, full
  stdout/stderr, summary JSON, exit code, duration) and a repository state per
  disk (`repo_states`: snapshot list and raw-data stats) at mount and after
  each run; runs store repository size and space freed by prune. The UI has a
  disk page and lists each run's restic calls. Command output is kept in full
  up to 64 MiB per stream (previously a 64 KiB tail, and errors showed only the
  last 5 lines).
- 0.4.0 UI: plain and functional (user request): system font plus monospace
  for data, neutral colors, status colors only, tables; no decoration.
- 0.4.1: speed metrics. Live progress shows the current speed (10 s window)
  and the average; module results store bytes read and restic's backup time.
- 0.4.1: the first 0.4.0 run reported 14,488 unreadable items on daniel-nb;
  all were symlinks. sshfs 3.7.6 (CVE-2026-47187 fix) refuses absolute and
  `..` targets by default; mounts now use `no_contain_symlinks`.
- 0.4.1/0.4.2 UI: warnings moved from the run page to a module detail page
  (counted by cause, full log); restic call output is reached through the call
  page only.
- `gdrive` module (user request, 2026-11-04): Google Drive folders through
  rclone (read-only mount, own OAuth client per README), one remote per Google
  account; first use is the Google Takeout export of two users (~15 GB each).
  `takeout_folder` (user decision: the only mode that extracts or deletes)
  unpacks Takeout archives with Go's archive/zip and archive/tar so restic can
  deduplicate between monthly full exports, then deletes only unchanged, listed
  archives permanently (not trashed: a Drive Takeout includes the trash and
  would contain the previous export), only after a complete snapshot; other folders are
  backed up as they are; `backedUp` in module cleanup is now false for incomplete snapshots.
- 0.5.1 (2026-11-04): `[server] host` sets the snapshot host for local
  modules and the run record. The agent read `os.Hostname()` once at start;
  the server has no static host name, so an agent started at boot got
  `localhost` before NetworkManager set the name, and run 4 on `pollux` wrote
  `server`, `coolify`, and `dioskuri` as new `localhost` series. Without the
  setting the host name is now read at each run start and `localhost` refuses
  the run.
- 0.5.2 (2026-11-04): the first real exports split into product groups
  (`takeout-<time>-1-001.tgz` calendar, contacts, Keep; `-2-` Drive; `-3-`
  mail; `-001.tgz` the archive index), which `exportDir` put in four
  directories. All trailing number groups are now stripped, so one export is
  one tree.
- 0.5.3 (2026-11-29): a run with selected modules also ran every module of a
  type after the last selected one, because the emptied selection counted as
  "all"; "all" is now decided up front. `make publish` uploads the RPM to the
  Gitea RPM registry.
- 0.5.4 (2026-11-29): the UniFi console now has a Let's Encrypt certificate,
  so the `unifi` module verifies it normally (trusted chain and host name)
  instead of pinning its public key; `public_key_sha256` is removed and
  rejected as an unknown key. The pin had broken when the console renewed its
  self-signed certificate with a new key.
- 0.5.5 (2026-11-29): `GET /health` answers `ok` (503 when the agent does not
  respond) without backup data, so a forward-auth proxy in front of the UI can
  leave it open for monitors.
- Not yet verified on the server: rclone from the Leap repositories
  (version, `mount --daemon` with fuse3), reading zip archives over the
  uncached mount, restic's handling of relative paths under
  mount points, sshfs with `sudo sftp-server`, and the quiesced snapshot of the
  Coolify VM. Check these during onboarding.
