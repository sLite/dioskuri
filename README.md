# Dioskuri

Rotating two-disk backups for the server, its VMs, and other machines, with
restic and a small web UI. Named after Castor and Pollux, who alternate like the
two disks `castor` and `pollux`. Design background is in [plan.md](plan.md).

## How it works

- `dioskuri-agent.service` (root) mounts the backup disk, runs the modules and
  restic, records history in `/var/lib/dioskuri/history.db`, and sends mail. It
  listens only on `/run/dioskuri/agent.sock` and accepts root and the
  `dioskuri` user (checked with `SO_PEERCRED`).
- `dioskuri-web.service` (user `dioskuri`, sandboxed) serves the UI on port 8460
  and forwards actions to the agent.
- `dioskuri-remind.timer` asks the agent daily at 18:00 whether a backup is due
  and mails a reminder naming the disk to plug in. A backup is due on
  `[schedule] due_day` (default the 15th) of the month after the last
  successful run, so a late backup does not shift later reminders. The same
  check mails the `[[reminder]]` entries from the config, yearly or monthly
  messages unrelated to backups (for example renewing a Google Takeout
  schedule); each is sent once per occurrence, or within 7 days if the server
  was off that day.

A run: unlock the disk in the UI with the repository password, select modules,
start. Each module prepares its sources (mounts, VM snapshots), restic backs
them up, and cleanup always runs. Then `restic forget --prune`, `restic check
--read-data-subset`, the report is stored in the repository (snapshot tag
`report`), the disk is unmounted, and the report is mailed. The password is
kept in memory only for the mount and run and passed to restic through a pipe.

`GET /health` answers `ok` while the agent responds (503 otherwise) and
reveals no backup data, so monitors can use it and a forward-auth proxy can
leave it open.

The UI is plain HTTP without login. Anyone who can reach port 8460 can start or
cancel runs, and the password crosses the network unencrypted. Restrict the port
with firewalld. The UI rejects cross-site form posts and unknown `Host`
headers; that is not authentication.

## Modules

| Type | Source | Consistency |
| --- | --- | --- |
| `files`, local | Paths on the server | Live files |
| `files`, `ssh` | Read-only sshfs mount of the remote `/` | Live files |
| `files`, `smb` | Read-only, encrypted CIFS mount | Locked files are skipped and reported |
| `homeassistant` | A fresh full backup created with `ha backups new` over the HA OS SSH add-on, streamed into restic as `homeassistant.tar` | Home Assistant's own backup |
| `unifi` | UniFi Network app backup (`.unf`, all network settings) via the console's HTTPS API, as `unifi.unf` | The app's own backup |
| `gdrive` | A Google Drive folder through a read-only `rclone mount`. With `takeout_folder`, its `.zip`/`.tgz` archives are unpacked to the stage directory, their contents backed up, and the archives deleted permanently | Files as read during the backup; Takeout archives as listed at the start |
| `libvirt_vm` | Disk images, `virsh dumpxml --inactive`, NVRAM, and emulated TPM state (`/var/lib/libvirt/swtpm/<uuid>`); local or over SSH | Running: quiesced external snapshot, then `blockcommit`. Shut off: direct, and fails if the VM started meanwhile. |

### Snapshots

All modules write into one restic repository per disk, each into its own
snapshot series, deduplicated against each other. A snapshot is identified by:

- **host**: the machine the data comes from. For local modules and the run
  record, `[server] host`, or without it the server's short host name at the
  start of the run; the `[[host]]` name for remote ones, the share's server for
  SMB, and the first label of the console's host name for UniFi. Set
  `[server] host`: without a static host name, the system name can be
  `localhost` early after boot, which would start a separate series for every
  local module. A run is refused while the host name is `localhost`.
- **tags**: `module=<type>` and `name=<module name>`, for example
  `module=libvirt_vm`, `name=win11`. The run record (report and history database) uses
  `module=dioskuri`, `name=dioskuri`.

A series is host plus tags (`--group-by host,tags`) for both the parent snapshot
and retention, so changing a module's paths keeps its parent and its history;
renaming a module starts a new series. Several modules of the same type on one
host stay apart through their names. Each VM is one snapshot with its disk
images (under their path on the server or the sshfs mount
`/run/dioskuri/src/<module>/…`) and its staged XML, NVRAM, and TPM state
(`/var/lib/dioskuri/stage/<module>/`). The run report lists every snapshot ID
with its host. Network sources use `--ignore-inode`. SSH
compression is off for `files` (it limited a Synology DS220j to 9 MB/s instead
of 112 MB/s) and on for remote VMs, whose images contain long runs of zeros; set
`compression` per module to change it. sshfs mounts use `no_contain_symlinks`:
since sshfs 3.7.6 symlinks with absolute or `..` targets are otherwise refused
(EPERM) and restic reports them as unreadable; restic stores symlinks without
following them, and the mounts are read-only and root-only.

After each run the agent also stores a consistent copy of its history database
(`VACUUM INTO`) together with the run report, as one snapshot of
`/var/lib/dioskuri/stage/dioskuri/` with `dioskuri-report.txt` and
`dioskuri-history.db`.

Files restic cannot read (deleted or locked during the backup, no permission)
are all recorded as module warnings with path and reason in the history
database (table `module_warnings`). The run page links each module's detail
page (`/runs/<id>/modules/<module>`), which counts warnings by cause, shows the
first 2000, and links the full list (`/runs/<id>/warnings/<module>`, plain
text); the mail report shows the first 10, and the journal the first 100 per
module.

The `unifi` module logs in as a local UniFi user (Network app *Full
Management*, local access only; the full UniFi OS system backup would need a
Super Admin and is not used), creates the backup with
`POST /proxy/network/api/s/<site>/cmd/backup`, downloads it, and logs out. The
console's certificate is verified like any HTTPS certificate: it must chain to
a CA the system trusts and match the host name in `url`. The console uses a
Let's Encrypt certificate that UniFi OS renews itself; a self-signed
certificate is rejected before the credentials are sent.

The `homeassistant` module connects to its host as the add-on's user and runs
`ha` and `cat` there. Its
backup is created without a Home Assistant password: restic encrypts it in the
repository, and a restore needs no extra key. Once it is stored, the module
deletes every backup named `Dioskuri run <n>` from Home Assistant, so no
unencrypted copy stays there; after a failed backup it keeps them until the
next successful run. Home Assistant's own backups are never touched.

If a VM's `blockcommit` fails, the overlay (`<image>.dioskuri-<run>`) is kept
and the report contains the recovery command. The next run of that VM refuses to
start until the overlay is committed.

Configuration reference: [config/config.example.toml](config/config.example.toml),
installed as `/etc/dioskuri/config.toml`. Restart both services after changes.

## Build

Requires Go ≥ 1.26 and `rpmbuild`. All caches and build trees stay in `build/`.

```sh
make check   # go vet and go test -race
make rpm     # build/rpmbuild/RPMS/x86_64/dioskuri-<version>.x86_64.rpm
make publish # build, then upload to the Gitea RPM registry of the infra organization
```

`make publish` needs `GITEA_PACKAGES_TOKEN`, a Gitea token with
*package: write*, from the environment (for example a CI secret) or from a
git-ignored `.env` file (`install -m 600 .env.example .env`, then fill it in).
`.env` is never packaged. The registry rejects an existing version, so raise
`Version` or `Release` in the spec first.

The RPM depends on `restic`, `sshfs`, `cifs-utils`, `openssh-clients`,
`e2fsprogs`, `util-linux`, and `/usr/sbin/sendmail`. It creates the `dioskuri`
user and installs, without enabling, the services, the timer, and a firewalld
service `dioskuri` (TCP 8460). Upgrades restart the web UI but not the agent, so
a running backup is not cancelled.

## Install and enroll

Hosts with the zypper repository `infra` (Gitea's RPM registry, see `make
publish` above) install and update with `zypper install --from infra dioskuri`
instead of a local RPM file.

```sh
zypper install ./dioskuri-<version>.x86_64.rpm
systemctl enable --now dioskuri-agent.service dioskuri-web.service dioskuri-remind.timer
dioskuri enroll --name castor --device /dev/sdX
```

`enroll` refuses non-USB, mounted, or in-use disks, asks you to type the device
name, then wipes it, creates one GPT partition with ext4 labeled with the disk
name, and creates the restic repository with the password you enter. Use the
same password for both disks and store it in the password manager.

## Remote hosts

On each Linux host, create a user `dioskuri` with the agent's public key
(`/etc/dioskuri/creds/id_ed25519.pub`) and add the host key to
`/etc/dioskuri/creds/known_hosts` on the server. Describe the machine
once as a `[[host]]` and point modules at it with `host = "<name>"`:

```toml
[[host]]
name = "laptop"
ssh = "dioskuri@laptop.local"
sftp_server = "/usr/bin/sudo -n /usr/libexec/ssh/sftp-server -R"
virsh = "/usr/bin/sudo -n /usr/bin/virsh"
rm = "/usr/bin/sudo -n /usr/bin/rm"
```

Dioskuri runs these commands exactly as written and only appends arguments
(`virsh --connect qemu:///system …`, `rm -f -- <overlay>`); it never adds sudo
by itself. Without `sftp_server`, sshfs uses the SFTP subsystem as the SSH
user; without `virsh` and `rm`, the plain programs run as the SSH user. Modules
without `host` run on the server as root. Commands must start with an absolute
path and contain no commas, quotes, or shell characters.

The sudo rule on the host (`/etc/sudoers.d/dioskuri`, mode 0440) must allow
exactly those commands:

```sudoers
# Read files as root (read-only with -R).
dioskuri ALL=(root) NOPASSWD: /usr/libexec/ssh/sftp-server -R
# VM hosts additionally (root-equivalent: virsh controls every VM):
dioskuri ALL=(root) NOPASSWD: /usr/bin/virsh, /usr/bin/rm -f -- *.dioskuri-*
```

Verify the paths on each host. Check a new config before activating it:
`dioskuri check-config /path/to/config.toml`.

## Google Drive

`gdrive` modules read Drive through rclone (`zypper install rclone`; the
mount uses FUSE like sshfs). Each Google account is one rclone remote in
`/etc/dioskuri/creds/rclone.conf`, with its own login.

1. Once, in the [Google Cloud Console](https://console.cloud.google.com/):
   create a project, enable the *Google Drive API*, configure the OAuth consent
   screen (user type external), and create an OAuth client of
   type *Desktop app*. Then set the consent screen's publishing status to
   **In production**: in *Testing*, Google expires the login after 7 days.
   One client serves all accounts; Google warns that the app is not verified,
   which is fine for your own accounts.
2. Per account, on the server as root:
   `rclone config --config /etc/dioskuri/creds/rclone.conf`, new remote
   (for example `gdrive-daniel`), storage `drive`, the client ID and secret
   from step 1, scope `drive` (full access; `drive.readonly` cannot delete),
   and answer the browser question with *n*: run the shown
   `rclone authorize` command on a machine with a browser and paste the result.
   Then `chmod 600 /etc/dioskuri/creds/rclone.conf`.
3. Configure the module:

```toml
[[gdrive]]
name = "takeout-daniel"
remote = "gdrive-daniel"
folder = "Takeout"
takeout_folder = true
```

rclone refreshes the access token on every run and writes it back to the
config file. The login stays valid as long as it is used at least every six
months and not revoked in the Google account; if it expires, the module fails
with an rclone error and `rclone config reconnect gdrive-daniel: --config
/etc/dioskuri/creds/rclone.conf` renews it.

Without `takeout_folder`, the folder is backed up as it is, including
subfolders; nothing is extracted or deleted. Google Docs, Sheets, and Slides
are stored as rclone exports them (`.docx`, `.xlsx`, …).

With `takeout_folder = true`, each archive is unpacked into
`/var/lib/dioskuri/stage/<module>/<export>/`, where `<export>` is the file name
without the group and part numbers (`takeout-20261101T120000Z-001.zip` and
`takeout-20261101T120000Z-3-002.zip` → `takeout-20261101T120000Z`; Google
splits an export into product groups such as mail and Drive), so all archives
of one export form one tree. Files are never overwritten: a path in two
archives fails the module. Every
Takeout is a full export; extracted, restic stores only what changed since the
last one. The stage needs the uncompressed size of one module's export and is
emptied after the module. Extraction verifies the archives' checksums; a
damaged archive fails the module. Other files in the folder are skipped with a
warning.

After the backup, the archives are deleted permanently, only if the snapshot
is complete, and only archives that were listed before the backup and are
unchanged (same ID, size, and time). They are not moved to the trash because
a Drive export includes the trash, so the next Takeout would contain this one.
Afterwards the extracted contents in the repository are the only copy; the
original archives are not kept. A folder with nothing to back up gives a warning and no
snapshot. Drive allows several files with the same name; the mount shows only
one of them, and in a Takeout folder they are skipped and never deleted
(`rclone dedupe` can rename them).

For Windows, create a local user with read access to the shares and put its
credentials in a root-only file referenced by `creds`.

## History and postmortems

The agent's history database (`/var/lib/dioskuri/history.db`, SQLite) keeps
everything needed to reconstruct a run:

| Table | Content |
| --- | --- |
| `runs` | Disk, start, end, status, data added, check result, repository size after the run, space freed by `forget --prune` |
| `module_results` | Per module: status, duration, files, data read and added, restic backup time (read speed), snapshot host and IDs, error |
| `module_warnings` | Every warning, including every file restic could not read |
| `restic_calls` | Every restic call, also outside runs (password check, state refresh): run, disk, step, command (never the password), start, duration, exit code, backup summary JSON, full stdout (without backup progress lines) and full stderr, each capped at 64 MiB with a marker |
| `repo_states` | Per disk, when mounted and after every run: `restic snapshots --json` and `restic stats --mode raw-data --json` |
| `disks`, `meta` | Enrolled disks, last backup reminder, last send of each `[[reminder]]` (`reminder:<name>`) |

The UI shows the newest state of each disk at `/disks/<name>` (linked from the
disk cards), so you can see what an unplugged disk holds; each run's page lists
its restic calls; each call has a page (`/calls/<id>`) with its summary and
output, JSON shown as a collapsible tree, and raw views with exactly the stored
text (`/calls/<id>/stdout`, `stderr`, `summary`). A copy of the database is stored in every run's
`name=dioskuri` snapshot. For ad-hoc queries on the server:
`sqlite3 -readonly /var/lib/dioskuri/history.db` (needs `sqlite3`), or copy the
file and open it elsewhere.

## Credentials

Secrets live in `/etc/dioskuri/creds/` on the server (root only, mode 0600) and
never in Git. The `server` files module backs up `/etc`, so they are also in
every repository, protected by the restic password.

| File | Purpose |
| --- | --- |
| `id_ed25519` | Default SSH identity for remote hosts (`[ssh] key`) |
| `known_hosts` | Pinned host keys of all remote hosts |
| `unifi` | Login of the local UniFi user: `username=` and `password=` lines, like SMB credentials |
| `<host>` (SMB) | `username=`/`password=` file for a Windows share |
| `rclone.conf` | rclone remotes for `gdrive` modules with their OAuth client and tokens |

The restic repository password is not stored anywhere on the server; keep it
in the password manager.

## Operations

```sh
dioskuri status                          # agent state as JSON
journalctl -u dioskuri-agent -u dioskuri-web
systemctl list-timers dioskuri-remind.timer
```

Stopping the agent during a run cancels it and waits up to 15 minutes for module
cleanup. On start the agent marks interrupted runs as failed and unmounts
leftover mounts.

## Restore

Any Linux machine with restic 0.17 or newer can restore; Dioskuri is not
needed.

```sh
mount -o ro /dev/disk/by-label/castor /mnt/restore
restic -r /mnt/restore/restic snapshots
restic -r /mnt/restore/restic snapshots --group-by host,tags
restic -r /mnt/restore/restic snapshots --host daniel-nb --tag name=win11
restic -r /mnt/restore/restic restore <snapshot> --target /srv/restore --sparse
restic -r /mnt/restore/restic mount /mnt/browse   # browse snapshots read-only
```

Each run's report and history database are in the `name=dioskuri` snapshot:

```sh
restic -r /mnt/restore/restic dump latest --tag name=dioskuri /var/lib/dioskuri/stage/dioskuri/dioskuri-report.txt
restic -r /mnt/restore/restic dump latest --tag name=dioskuri /var/lib/dioskuri/stage/dioskuri/dioskuri-history.db > history.db
```

To restore Home Assistant, restore its latest snapshot and upload
`homeassistant.tar` in Home Assistant under Settings > System > Backups. It is
not password-protected by Home Assistant.

```sh
restic -r /mnt/restore/restic restore latest --host homeassistant --tag name=homeassistant --target /srv/restore
```

To restore UniFi, restore the latest `unifi` snapshot and upload `unifi.unf` in
the Network app under Settings > System > Backups (or during the console's
setup).

To restore a VM, restore its latest snapshot
(`restore latest --host <host> --tag name=<vm> --target /srv/restore --sparse`).
It contains the disk images under the server or mount path and, under
`var/lib/dioskuri/stage/<vm>/`, the domain XML, the NVRAM file, and the TPM
state (`swtpm/<uuid>/`). Copy the image to its original path, the NVRAM file to
the path in the XML, and the TPM directory to `/var/lib/libvirt/swtpm/<uuid>/`,
then `virsh define <domain>.xml`. `--sparse` keeps thin images thin.
