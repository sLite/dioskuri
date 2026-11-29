Name:           dioskuri
Version:        0.5.5
Release:        1
Summary:        Rotating two-disk backups with restic and a web UI
License:        LicenseRef-Private
URL:            https://server.local.slite.org
Source0:        %{name}-%{version}.tar.gz
BuildRequires:  golang(API) >= 1.26
BuildRequires:  systemd-rpm-macros
Requires:       cifs-utils
Requires:       e2fsprogs
Requires:       openssh-clients
Requires:       restic >= 0.17
# no_contain_symlinks was added in sshfs 3.7.6.
Requires:       sshfs >= 3.7.6
Requires:       util-linux
Requires:       /usr/sbin/sendmail
Requires(pre):  /usr/bin/systemd-sysusers
Recommends:     libvirt-client
# gdrive modules.
Recommends:     rclone
# The %pre scriptlet creates the user; declare it like sysuser-tools does.
Provides:       user(dioskuri)
Provides:       group(dioskuri)
%{?systemd_requires}

# Static Go binary without cgo; no separate debuginfo.
%global debug_package %{nil}

%description
Dioskuri backs up the server, its VMs, and other machines with restic to one
of two rotating USB disks. A root agent does the work; an unprivileged web UI
unlocks the disk, starts runs, and shows history. A timer mails reminders.

%prep
%autosetup

%build
export CGO_ENABLED=0 GOFLAGS="-mod=vendor -trimpath" GOTOOLCHAIN=local
export GOCACHE=%{_builddir}/go-cache
go build -ldflags "-X main.version=%{version}-%{release}" -o dioskuri ./cmd/dioskuri

%check
export CGO_ENABLED=0 GOFLAGS="-mod=vendor" GOTOOLCHAIN=local
export GOCACHE=%{_builddir}/go-cache
go test ./...

%install
install -D -m 0755 dioskuri %{buildroot}%{_bindir}/dioskuri
for unit in dioskuri-agent.service dioskuri-web.service dioskuri-remind.service dioskuri-remind.timer; do
  install -D -m 0644 systemd/$unit %{buildroot}%{_unitdir}/$unit
done
install -D -m 0644 packaging/dioskuri.sysusers %{buildroot}%{_sysusersdir}/dioskuri.conf
install -D -m 0640 config/config.example.toml %{buildroot}%{_sysconfdir}/dioskuri/config.toml
install -d -m 0700 %{buildroot}%{_sysconfdir}/dioskuri/creds
install -D -m 0644 packaging/dioskuri.firewalld.xml %{buildroot}%{_prefix}/lib/firewalld/services/dioskuri.xml

%pre
/usr/bin/systemd-sysusers --replace=%{_sysusersdir}/dioskuri.conf - <<'EOF' || :
u dioskuri - "Dioskuri backup web UI" /var/empty /usr/sbin/nologin
EOF
%service_add_pre dioskuri-agent.service dioskuri-web.service dioskuri-remind.service dioskuri-remind.timer

%post
%service_add_post dioskuri-agent.service dioskuri-web.service dioskuri-remind.service dioskuri-remind.timer

%preun
%service_del_preun dioskuri-agent.service dioskuri-web.service dioskuri-remind.service dioskuri-remind.timer

%postun
# Restarting the agent would cancel a running backup; restart it manually.
%service_del_postun_without_restart dioskuri-agent.service
%service_del_postun dioskuri-web.service dioskuri-remind.service dioskuri-remind.timer

%files
%doc README.md config/config.example.toml
%{_bindir}/dioskuri
%{_unitdir}/dioskuri-agent.service
%{_unitdir}/dioskuri-web.service
%{_unitdir}/dioskuri-remind.service
%{_unitdir}/dioskuri-remind.timer
%{_sysusersdir}/dioskuri.conf
%dir %attr(0750,root,dioskuri) %{_sysconfdir}/dioskuri
%config(noreplace) %attr(0640,root,dioskuri) %{_sysconfdir}/dioskuri/config.toml
%dir %attr(0700,root,root) %{_sysconfdir}/dioskuri/creds
%dir %{_prefix}/lib/firewalld
%dir %{_prefix}/lib/firewalld/services
%{_prefix}/lib/firewalld/services/dioskuri.xml

%changelog
* Sun Nov 29 2026 Daniel Selinger <d.selinger@sourcy.io> - 0.5.5-1
- web: GET /health answers "ok" while the agent responds, for monitors and
  forward-auth proxies that leave it open

* Sun Nov 29 2026 Daniel Selinger <d.selinger@sourcy.io> - 0.5.4-1
- unifi: verify the console's certificate against the system's trusted CAs
  and the host name instead of pinning its public key; remove
  public_key_sha256 from the config (now rejected as an unknown key)

* Sun Nov 29 2026 Daniel Selinger <d.selinger@sourcy.io> - 0.5.3-1
- Selecting modules for a run no longer adds every module of a type after
  the last selected one
- make publish uploads the RPM to the Gitea RPM registry

* Wed Nov 04 2026 Daniel Selinger <d.selinger@sourcy.io> - 0.5.2-1
- gdrive: all archives of one Takeout export are extracted into one
  directory, including product groups named -<group>-<part>, which were
  split into one directory per group

* Wed Nov 04 2026 Daniel Selinger <d.selinger@sourcy.io> - 0.5.1-1
- New [server] host: snapshot host for local modules and the run record.
  Without it, the host name is read at the start of each run instead of at
  agent start, and a run is refused while it is "localhost" (as early after
  boot without a static host name), which started separate snapshot series

* Wed Nov 04 2026 Daniel Selinger <d.selinger@sourcy.io> - 0.5.0-1
- Schedule: backups are due on [schedule] due_day (default the 15th) of the
  month after the last successful run, so a late backup no longer shifts
  later reminders. Replaces interval_days; incompatible with 0.4 configs.
- New [[reminder]] entries, yearly or monthly, mailed by the daily remind
  timer once per occurrence with a 7-day catch-up
- New gdrive module: a Google Drive folder through a read-only rclone mount;
  with takeout_folder, Google Takeout archives are extracted, backed up, and
  deleted permanently from Drive after a complete snapshot
- restic exit 3 (unreadable items) counts as an incomplete snapshot, so module
  cleanup never deletes source data after one
- Recommends rclone

* Tue Nov 03 2026 Daniel Selinger <d.selinger@sourcy.io> - 0.4.2-1
- Run page: the restic calls table drops the output column; the call page
  links the raw summary, stdout, and stderr

* Tue Nov 03 2026 Daniel Selinger <d.selinger@sourcy.io> - 0.4.1-1
- Speed metrics: live progress shows the current read speed (last 10 s) and
  the average; history stores bytes read and restic's backup time per module,
  shown as read speed on the run page and in the mail report
- Page per restic call in the UI style with JSON shown as a collapsible tree;
  the raw views return exactly the stored output
- Run timeline: every step (modules, maintenance, unmount) shows pending,
  running, or its result, updated live
- Module detail page per run with the error, warnings counted by cause, and
  the warning log; the run page links it from the status instead of listing
  warnings inline. Wider layout; table cells for dates and sizes no longer wrap
- sshfs mounts use no_contain_symlinks: sshfs 3.7.6 refuses absolute and ".."
  symlink targets by default, so restic could not record symlinks

* Tue Nov 03 2026 Daniel Selinger <d.selinger@sourcy.io> - 0.4.0-1
- Snapshot host is the origin machine; tags module=<type> and name=<module>;
  series and retention by host and tags, so path changes keep the parent
- One snapshot per VM with images, XML, NVRAM, and TPM state
- Run report lists every snapshot ID with its host; report and history
  database are stored together as one snapshot
- Record files restic could not read: restic reports them on stderr, which
  was ignored, so incomplete snapshots showed "0 items" without details
- Log unreadable files to the journal (first 100 per module); the history
  database keeps all of them in a new module_warnings table, and the run page
  links the full list
- History records every restic call (command, exit code, duration, summary,
  full stdout and stderr) and each disk's repository state (snapshots and
  stats) at mount and after each run; runs store repository size and space
  freed by prune. New disk page and restic call list in the UI
- Command output is kept in full up to 64 MiB instead of a 64 KiB tail
- Web UI reworked to a plain, functional layout

* Tue Nov 03 2026 Daniel Selinger <d.selinger@sourcy.io> - 0.3.0-1
- New unifi module: UniFi Network app backup via the console API, with the
  console's public key pinned

* Tue Nov 03 2026 Daniel Selinger <d.selinger@sourcy.io> - 0.2.0-1
- Config: remote machines are [[host]] sections with explicit commands
  (sftp_server, virsh, rm); modules reference them with host. Sudo is never
  added implicitly. Incompatible with 0.1.0 configs.
- New dioskuri check-config command

* Tue Nov 03 2026 Daniel Selinger <d.selinger@sourcy.io> - 0.1.0-5
- SSH compression per module; off by default for files, on for remote VMs
- libvirt_vm: back up emulated TPM state
- Store a consistent copy of the history database after each run

* Mon Nov 02 2026 Daniel Selinger <d.selinger@sourcy.io> - 0.1.0-4
- New homeassistant module: full backup through the HA OS SSH add-on, deleted
  from Home Assistant once stored
- Module cleanup learns whether the backup succeeded
- restic sources can stream a command's output (--stdin-from-command)

* Mon Nov 02 2026 Daniel Selinger <d.selinger@sourcy.io> - 0.1.0-3
- Web UI redesign: night-sky theme, disk cards, module tiles, live progress bar
- Web UI: clear the live log when the event stream reconnects

* Mon Nov 02 2026 Daniel Selinger <d.selinger@sourcy.io> - 0.1.0-2
- Web UI: send Referrer-Policy same-origin so form posts carry a real Origin

* Mon Nov 02 2026 Daniel Selinger <d.selinger@sourcy.io> - 0.1.0-1
- Initial package
