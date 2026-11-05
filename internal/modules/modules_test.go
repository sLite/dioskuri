package modules

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"dioskuri/internal/config"
	"dioskuri/internal/execx"
	"dioskuri/internal/mounts"
)

func testEnv(t *testing.T, r execx.Runner) (*Env, *[]string) {
	t.Helper()
	var warnings []string
	dir := t.TempDir()
	return &Env{
		LocalHost: "server",
		Runner:    r,
		RunID:     7,
		SourceDir: filepath.Join(dir, "src"),
		StageDir:  filepath.Join(dir, "stage"),
		Logf:      func(string, ...any) {},
		Warn:      func(m string) { warnings = append(warnings, m) },
	}, &warnings
}

// setMounted makes mounts.IsMounted report the given paths as mounted.
func setMounted(t *testing.T, points ...string) {
	t.Helper()
	f := filepath.Join(t.TempDir(), "mountinfo")
	var b strings.Builder
	for i, p := range points {
		fmt.Fprintf(&b, "%d 1 0:1 / %s rw - fuse x rw\n", i+10, p)
	}
	os.WriteFile(f, []byte(b.String()), 0o600)
	old := mounts.MountInfo
	mounts.MountInfo = f
	t.Cleanup(func() { mounts.MountInfo = old })
}

func TestParseBlockList(t *testing.T) {
	out := ` Type   Device   Target   Source
-----------------------------------------------------------------
 file   disk     vda      /var/lib/libvirt/images/coolify.qcow2
 file   cdrom    sda      -
 file   disk     vdb      /images/with space.qcow2`
	got := parseBlockList(out)
	want := []blockDevice{
		{"file", "disk", "vda", "/var/lib/libvirt/images/coolify.qcow2"},
		{"file", "cdrom", "sda", ""},
		{"file", "disk", "vdb", "/images/with space.qcow2"},
	}
	if !slices.Equal(got, want) {
		t.Errorf("got %+v", got)
	}
}

// fakeLibvirt simulates virsh for one local domain.
type fakeLibvirt struct {
	t           *testing.T
	image       string
	nvram       string
	state       string
	active      string // current disk source
	commitFails bool
	afterBackup func()
	tpm         bool
}

func (f *fakeLibvirt) handle(c execx.Cmd) (execx.Result, error) {
	if c.Path != "/usr/bin/virsh" {
		return execx.Result{}, nil
	}
	args := c.Args[2:] // skip --connect qemu:///system
	out := ""
	switch args[0] {
	case "domstate":
		out = f.state
	case "domblklist":
		out = " Type Device Target Source\n---\n file disk vda " + f.active + "\n file cdrom sda -\n"
	case "dumpxml":
		devices := ""
		if f.tpm {
			devices = "<devices><tpm model='tpm-crb'><backend type='emulator' version='2.0'/></tpm></devices>"
		}
		out = "<domain><name>vm</name><uuid>d5ed00ee-6f59-49be-94fb-3b212b49c70a</uuid><os><nvram format='qcow2'>" + f.nvram + "</nvram></os>" + devices + "</domain>"
	case "snapshot-create-as":
		var overlay string
		for _, a := range args {
			if strings.HasPrefix(a, "vda,snapshot=external,file=") {
				overlay = strings.TrimPrefix(a, "vda,snapshot=external,file=")
			}
		}
		if !slices.Contains(args, "sda,snapshot=no") {
			f.t.Errorf("cdrom not excluded from snapshot: %v", args)
		}
		os.WriteFile(overlay, []byte("overlay"), 0o600)
		f.active = overlay
	case "blockcommit":
		if f.commitFails {
			return execx.Result{ExitCode: 1}, &execx.ExitError{Cmd: "virsh", Code: 1, Stderr: "error: block copy still active"}
		}
		f.active = f.image
	case "start":
		f.state = "running"
	}
	return execx.Result{Stdout: []byte(out)}, nil
}

func newFakeLibvirt(t *testing.T, state string) *fakeLibvirt {
	dir := t.TempDir()
	f := &fakeLibvirt{t: t, image: filepath.Join(dir, "vm.qcow2"), nvram: filepath.Join(dir, "vm_VARS.qcow2"), state: state}
	f.active = f.image
	os.WriteFile(f.image, []byte("disk"), 0o600)
	os.WriteFile(f.nvram, []byte("nvram"), 0o600)
	return f
}

func TestLibvirtRunningSnapshotAndCommit(t *testing.T) {
	setMounted(t)
	fl := newFakeLibvirt(t, "running")
	r := &execx.Fake{Handler: fl.handle}
	env, _ := testEnv(t, r)
	m := &LibvirtVM{cfg: config.LibvirtVM{Name: "vm", Domain: "vm", Fallback: config.FallbackNone}}

	sources, err := m.Prepare(context.Background(), env)
	if err != nil {
		t.Fatal(err)
	}
	stage := filepath.Join(env.StageDir, "vm")
	if len(sources) != 1 || !slices.Equal(sources[0].Paths, []string{fl.image, stage}) || sources[0].Dir != "" {
		t.Fatalf("one snapshot with image and metadata expected: %+v", sources)
	}
	if sources[0].Host != "server" || !slices.Equal(sources[0].Tags, []string{"module=libvirt_vm", "name=vm"}) {
		t.Errorf("identity = %s %v", sources[0].Host, sources[0].Tags)
	}
	staged, _ := os.ReadFile(filepath.Join(stage, "vm_VARS.qcow2"))
	if string(staged) != "nvram" {
		t.Errorf("nvram not staged: %q", staged)
	}
	if _, err := os.Stat(filepath.Join(stage, "vm.xml")); err != nil {
		t.Errorf("xml not staged: %v", err)
	}
	overlay := fl.image + ".dioskuri-7"
	if fl.active != overlay {
		t.Fatalf("active = %s", fl.active)
	}
	if !strings.Contains(strings.Join(r.Commands(), "\n"), "--quiesce") {
		t.Error("snapshot not quiesced")
	}
	if err := m.Cleanup(context.Background(), env, true); err != nil {
		t.Fatal(err)
	}
	if fl.active != fl.image {
		t.Errorf("not committed: %s", fl.active)
	}
	if _, err := os.Stat(overlay); !errors.Is(err, os.ErrNotExist) {
		t.Error("overlay not removed")
	}
	if _, err := os.Stat(stage); !errors.Is(err, os.ErrNotExist) {
		t.Error("stage dir not removed")
	}
}

func TestLibvirtFailedCommitKeepsOverlay(t *testing.T) {
	setMounted(t)
	fl := newFakeLibvirt(t, "running")
	fl.commitFails = true
	env, _ := testEnv(t, &execx.Fake{Handler: fl.handle})
	m := &LibvirtVM{cfg: config.LibvirtVM{Name: "vm", Domain: "vm"}}
	if _, err := m.Prepare(context.Background(), env); err != nil {
		t.Fatal(err)
	}
	err := m.Cleanup(context.Background(), env, true)
	if err == nil || !strings.Contains(err.Error(), "Recover with: virsh blockcommit vm vda --active --pivot") {
		t.Fatalf("err = %v", err)
	}
	if _, err := os.Stat(fl.image + ".dioskuri-7"); err != nil {
		t.Errorf("overlay deleted after failed commit: %v", err)
	}
}

func TestLibvirtRefusesLeftoverOverlay(t *testing.T) {
	fl := newFakeLibvirt(t, "running")
	fl.active = fl.image + ".dioskuri-3"
	env, _ := testEnv(t, &execx.Fake{Handler: fl.handle})
	m := &LibvirtVM{cfg: config.LibvirtVM{Name: "vm", Domain: "vm"}}
	_, err := m.Prepare(context.Background(), env)
	if err == nil || !strings.Contains(err.Error(), "earlier run") {
		t.Fatalf("err = %v", err)
	}
}

func TestLibvirtShutOffDetectsStart(t *testing.T) {
	setMounted(t)
	fl := newFakeLibvirt(t, "shut off")
	env, _ := testEnv(t, &execx.Fake{Handler: fl.handle})
	m := &LibvirtVM{cfg: config.LibvirtVM{Name: "vm", Domain: "vm"}}
	if _, err := m.Prepare(context.Background(), env); err != nil {
		t.Fatal(err)
	}
	// The VM starts and writes to its image during the backup.
	fl.state = "running"
	os.WriteFile(fl.image, []byte("changed!"), 0o600)
	err := m.Cleanup(context.Background(), env, true)
	if err == nil || !strings.Contains(err.Error(), "started during the backup") {
		t.Fatalf("err = %v", err)
	}
}

func TestLibvirtShutOffUnchanged(t *testing.T) {
	setMounted(t)
	fl := newFakeLibvirt(t, "shut off")
	r := &execx.Fake{Handler: fl.handle}
	env, _ := testEnv(t, r)
	m := &LibvirtVM{cfg: config.LibvirtVM{Name: "vm", Domain: "vm"}}
	if _, err := m.Prepare(context.Background(), env); err != nil {
		t.Fatal(err)
	}
	if err := m.Cleanup(context.Background(), env, true); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.Join(r.Commands(), "\n"), "snapshot-create-as") {
		t.Error("snapshot created for shut-off VM")
	}
}

func TestLibvirtShutdownFallback(t *testing.T) {
	setMounted(t)
	fl := newFakeLibvirt(t, "running")
	base := fl.handle
	r := &execx.Fake{Handler: func(c execx.Cmd) (execx.Result, error) {
		if len(c.Args) > 2 && c.Args[2] == "snapshot-create-as" {
			return execx.Result{ExitCode: 1}, &execx.ExitError{Cmd: "virsh", Code: 1, Stderr: "error: QEMU guest agent is not connected"}
		}
		if len(c.Args) > 2 && c.Args[2] == "shutdown" {
			fl.state = "shut off"
		}
		return base(c)
	}}
	env, warnings := testEnv(t, r)
	m := &LibvirtVM{cfg: config.LibvirtVM{Name: "vm", Domain: "vm", Fallback: config.FallbackShutdown, ShutdownTimeout: config.Duration{Duration: time.Minute}}}
	if _, err := m.Prepare(context.Background(), env); err != nil {
		t.Fatal(err)
	}
	if len(*warnings) != 1 {
		t.Errorf("warnings = %v", *warnings)
	}
	if err := m.Cleanup(context.Background(), env, true); err != nil {
		t.Fatal(err)
	}
	if fl.state != "running" {
		t.Errorf("VM not started again: %s", fl.state)
	}
}

func TestLibvirtNoFallbackFails(t *testing.T) {
	fl := newFakeLibvirt(t, "running")
	base := fl.handle
	r := &execx.Fake{Handler: func(c execx.Cmd) (execx.Result, error) {
		if len(c.Args) > 2 && c.Args[2] == "snapshot-create-as" {
			return execx.Result{ExitCode: 1}, &execx.ExitError{Cmd: "virsh", Code: 1}
		}
		return base(c)
	}}
	env, _ := testEnv(t, r)
	m := &LibvirtVM{cfg: config.LibvirtVM{Name: "vm", Domain: "vm", Fallback: config.FallbackNone}}
	if _, err := m.Prepare(context.Background(), env); err == nil {
		t.Fatal("expected error")
	}
	setMounted(t)
	if err := m.Cleanup(context.Background(), env, true); err != nil {
		t.Errorf("cleanup after failed prepare: %v", err)
	}
}

func TestFilesSSH(t *testing.T) {
	var mp string
	r := &execx.Fake{Handler: func(c execx.Cmd) (execx.Result, error) {
		if c.Path == "/usr/bin/sshfs" {
			mp = c.Args[len(c.Args)-1]
			os.MkdirAll(filepath.Join(mp, "home/daniel"), 0o700)
			if c.Args[len(c.Args)-2] != "dioskuri@laptop:/" {
				t.Errorf("sshfs source = %s", c.Args[len(c.Args)-2])
			}
			if !strings.Contains(c.Args[1], "ro,") || !strings.Contains(c.Args[1], ",no_contain_symlinks,") || !strings.Contains(c.Args[1], "sftp_server=/usr/bin/sudo -n /usr/libexec/ssh/sftp-server") {
				t.Errorf("sshfs options = %s", c.Args[1])
			}
		}
		return execx.Result{}, nil
	}}
	env, _ := testEnv(t, r)
	f := &Files{cfg: config.Files{
		Name: "laptop", Host: "laptop",
		Paths: []string{"/home/daniel"}, Excludes: []string{"/home/daniel/.cache", "*.tmp"},
	}, remote: &config.Host{Name: "laptop", SSH: "dioskuri@laptop", SSHPort: 22, SFTPServer: "/usr/bin/sudo -n /usr/libexec/ssh/sftp-server"}}
	sources, err := f.Prepare(context.Background(), env)
	if err != nil {
		t.Fatal(err)
	}
	s := sources[0]
	if s.Dir != mp || !slices.Equal(s.Paths, []string{"home/daniel"}) || !s.IgnoreInode {
		t.Errorf("source = %+v", s)
	}
	if !slices.Equal(s.Excludes, []string{filepath.Join(mp, "home/daniel/.cache"), "*.tmp"}) {
		t.Errorf("excludes = %v", s.Excludes)
	}
	setMounted(t, mp)
	os.RemoveAll(filepath.Join(mp, "home")) // what the real unmount hides
	if err := f.Cleanup(context.Background(), env, true); err != nil {
		t.Fatal(err)
	}
	if last := r.Commands()[len(r.Calls)-1]; last != "/usr/bin/umount "+mp {
		t.Errorf("last command = %s", last)
	}
}

func TestFilesMissingPathFailsAndUnmounts(t *testing.T) {
	r := &execx.Fake{}
	env, _ := testEnv(t, r)
	f := &Files{cfg: config.Files{Name: "pc", SMB: "//pc/Users", Creds: "/c", SMBVers: "3.1.1", Paths: []string{"daniel/Documents"}}}
	_, err := f.Prepare(context.Background(), env)
	if err == nil || !strings.Contains(err.Error(), "daniel/Documents") {
		t.Fatalf("err = %v", err)
	}
	mp := filepath.Join(env.SourceDir, "pc")
	setMounted(t, mp)
	if err := f.Cleanup(context.Background(), env, true); err != nil {
		t.Fatal(err)
	}
	cmds := r.Commands()
	if !strings.HasPrefix(cmds[0], "/usr/bin/mount -t cifs -o ro,seal,vers=3.1.1,credentials=/c") || cmds[len(cmds)-1] != "/usr/bin/umount "+mp {
		t.Errorf("commands = %v", cmds)
	}
}

func TestFilesLocal(t *testing.T) {
	env, _ := testEnv(t, &execx.Fake{})
	f := &Files{cfg: config.Files{Name: "server", Paths: []string{"/etc"}}}
	sources, err := f.Prepare(context.Background(), env)
	if err != nil || sources[0].Dir != "" || sources[0].Paths[0] != "/etc" || sources[0].IgnoreInode {
		t.Fatalf("sources = %+v, %v", sources, err)
	}
}

func TestBuildSelection(t *testing.T) {
	cfg := &config.Config{Files: []config.Files{{Name: "a"}, {Name: "b"}}, LibvirtVMs: []config.LibvirtVM{{Name: "c"}}}
	mods, err := Build(cfg, []string{"c", "a"})
	if err != nil || len(mods) != 2 || mods[0].Name() != "a" || mods[1].Name() != "c" {
		t.Fatalf("mods = %v, %v", mods, err)
	}
	if _, err := Build(cfg, []string{"zzz"}); err == nil {
		t.Error("unknown module accepted")
	}
	// Modules of types after the last selected one must stay excluded.
	mods, err = Build(cfg, []string{"a"})
	if err != nil || len(mods) != 1 || mods[0].Name() != "a" {
		t.Fatalf("mods = %v, %v", mods, err)
	}
	all, _ := Build(cfg, nil)
	if len(all) != 3 {
		t.Errorf("all = %d", len(all))
	}
}

func TestLibvirtStagesTPMState(t *testing.T) {
	setMounted(t)
	old := swtpmStateDir
	swtpmStateDir = t.TempDir()
	t.Cleanup(func() { swtpmStateDir = old })
	state := filepath.Join(swtpmStateDir, "d5ed00ee-6f59-49be-94fb-3b212b49c70a", "tpm2")
	os.MkdirAll(state, 0o700)
	os.WriteFile(filepath.Join(state, "tpm2-00.permall"), []byte("tpm"), 0o600)
	os.WriteFile(filepath.Join(state, ".lock"), nil, 0o600)

	fl := newFakeLibvirt(t, "shut off")
	fl.tpm = true
	env, _ := testEnv(t, &execx.Fake{Handler: fl.handle})
	m := &LibvirtVM{cfg: config.LibvirtVM{Name: "vm", Domain: "vm"}}
	sources, err := m.Prepare(context.Background(), env)
	if err != nil {
		t.Fatal(err)
	}
	staged := filepath.Join(sources[0].Paths[len(sources[0].Paths)-1], "swtpm", "d5ed00ee-6f59-49be-94fb-3b212b49c70a", "tpm2")
	if b, err := os.ReadFile(filepath.Join(staged, "tpm2-00.permall")); err != nil || string(b) != "tpm" {
		t.Errorf("tpm state not staged: %q, %v", b, err)
	}
	if _, err := os.Stat(filepath.Join(staged, ".lock")); err == nil {
		t.Error("lock file staged")
	}
	m.Cleanup(context.Background(), env, true)
}

func TestLibvirtMissingTPMStateFails(t *testing.T) {
	old := swtpmStateDir
	swtpmStateDir = t.TempDir()
	t.Cleanup(func() { swtpmStateDir = old })
	fl := newFakeLibvirt(t, "shut off")
	fl.tpm = true
	env, _ := testEnv(t, &execx.Fake{Handler: fl.handle})
	m := &LibvirtVM{cfg: config.LibvirtVM{Name: "vm", Domain: "vm"}}
	if _, err := m.Prepare(context.Background(), env); err == nil || !strings.Contains(err.Error(), "tpm state") {
		t.Fatalf("err = %v", err)
	}
}

func TestSSHFSCompressionDefaults(t *testing.T) {
	opts := func(m Module) string {
		r := &execx.Fake{Handler: func(c execx.Cmd) (execx.Result, error) {
			if c.Path == "/usr/bin/sshfs" {
				os.MkdirAll(filepath.Join(c.Args[len(c.Args)-1], "data"), 0o700)
			}
			return execx.Result{}, nil
		}}
		env, _ := testEnv(t, r)
		m.Prepare(context.Background(), env)
		for _, c := range r.Calls {
			if c.Path == "/usr/bin/sshfs" {
				return c.Args[1]
			}
		}
		return ""
	}
	on := true
	nas := &config.Host{Name: "nas", SSH: "dioskuri@nas", SSHPort: 22}
	files := &Files{cfg: config.Files{Name: "nas", Host: "nas", Paths: []string{"/data"}}, remote: nas}
	if o := opts(files); !strings.Contains(o, "compression=no") {
		t.Errorf("files default: %s", o)
	}
	files = &Files{cfg: config.Files{Name: "nas", Host: "nas", Paths: []string{"/data"}, Compression: &on}, remote: nas}
	if o := opts(files); strings.Contains(o, "sftp_server") {
		t.Errorf("sftp_server set without configuration: %s", o)
	}
	if o := opts(files); !strings.Contains(o, "compression=yes") {
		t.Errorf("files with compression: %s", o)
	}
	vm := &LibvirtVM{cfg: config.LibvirtVM{Name: "vm", Domain: "vm", Host: "ws"}, remote: &config.Host{Name: "ws", SSH: "dioskuri@ws", SSHPort: 22, Virsh: "/usr/bin/virsh", Rm: "/usr/bin/rm"}}
	if o := opts(vm); !strings.Contains(o, "compression=yes") {
		t.Errorf("libvirt default: %s", o)
	}
}

func TestLibvirtRemoteUsesConfiguredCommands(t *testing.T) {
	fl := newFakeLibvirt(t, "running")
	var remote []string
	r := &execx.Fake{Handler: func(c execx.Cmd) (execx.Result, error) {
		switch c.Path {
		case "/usr/bin/sshfs":
			mp := c.Args[len(c.Args)-1]
			// The image and NVRAM paths appear under the mount point.
			os.MkdirAll(filepath.Join(mp, filepath.Dir(fl.nvram)), 0o700)
			os.WriteFile(filepath.Join(mp, fl.nvram), []byte("nvram"), 0o600)
			return execx.Result{}, nil
		case "/usr/bin/ssh":
			script := c.Args[len(c.Args)-1]
			remote = append(remote, script)
			words := strings.Fields(script)
			// Replay as a local virsh call: drop "sudo -n virsh".
			for i, w := range words {
				if w == "/usr/bin/virsh" {
					return fl.handle(execx.Cmd{Path: "/usr/bin/virsh", Args: unquote(words[i+1:])})
				}
			}
			return execx.Result{}, nil
		}
		return execx.Result{}, nil
	}}
	env, _ := testEnv(t, r)
	host := &config.Host{Name: "ws", SSH: "dioskuri@ws", SSHPort: 22,
		SFTPServer: "/usr/bin/sudo -n /usr/libexec/ssh/sftp-server",
		Virsh:      "/usr/bin/sudo -n /usr/bin/virsh", Rm: "/usr/bin/sudo -n /usr/bin/rm"}
	m := &LibvirtVM{cfg: config.LibvirtVM{Name: "vm", Domain: "vm", Host: "ws"}, remote: host}
	setMounted(t, filepath.Join(env.SourceDir, "vm"))
	if _, err := m.Prepare(context.Background(), env); err != nil {
		t.Fatal(err)
	}
	m.Cleanup(context.Background(), env, true)
	joined := strings.Join(remote, "\n")
	if !strings.Contains(joined, "/usr/bin/sudo -n /usr/bin/virsh --connect qemu:///system domstate vm") {
		t.Errorf("virsh not run as configured:\n%s", joined)
	}
	if !strings.Contains(joined, "/usr/bin/sudo -n /usr/bin/rm -f -- "+fl.image+".dioskuri-7") {
		t.Errorf("rm not run as configured:\n%s", joined)
	}
}

// unquote removes the single quotes ShellQuote adds, for the fake.
func unquote(words []string) []string {
	out := make([]string, len(words))
	for i, w := range words {
		out[i] = strings.Trim(w, "'")
	}
	return out
}

func TestSnapshotIdentity(t *testing.T) {
	env, _ := testEnv(t, &execx.Fake{})
	local := &Files{cfg: config.Files{Name: "server", Paths: []string{"/etc"}}}
	src, _ := local.Prepare(context.Background(), env)
	if src[0].Host != "server" || !slices.Equal(src[0].Tags, []string{"module=files", "name=server"}) {
		t.Errorf("local files: %s %v", src[0].Host, src[0].Tags)
	}
	if h := smbHost("//gaming-pc.local/Users"); h != "gaming-pc" {
		t.Errorf("smb host = %s", h)
	}
	if h := consoleHost("https://unifi.local.slite.org:8443"); h != "unifi" {
		t.Errorf("console host = %s", h)
	}
	if h := consoleHost("https://192.168.1.1"); h != "192.168.1.1" {
		t.Errorf("console ip = %s", h)
	}
}

func TestRemoteVMSnapshotUsesOriginHost(t *testing.T) {
	setMounted(t)
	fl := newFakeLibvirt(t, "shut off")
	r := &execx.Fake{Handler: func(c execx.Cmd) (execx.Result, error) {
		if c.Path == "/usr/bin/sshfs" {
			mp := c.Args[len(c.Args)-1]
			for _, p := range []string{fl.image, fl.nvram} {
				os.MkdirAll(filepath.Join(mp, filepath.Dir(p)), 0o700)
				os.WriteFile(filepath.Join(mp, p), []byte("x"), 0o600)
			}
			return execx.Result{}, nil
		}
		if c.Path == "/usr/bin/ssh" {
			words := strings.Fields(c.Args[len(c.Args)-1])
			for i, w := range words {
				if w == "/usr/bin/virsh" {
					return fl.handle(execx.Cmd{Path: "/usr/bin/virsh", Args: unquote(words[i+1:])})
				}
			}
		}
		return execx.Result{}, nil
	}}
	env, _ := testEnv(t, r)
	host := &config.Host{Name: "daniel-nb", SSH: "dioskuri@daniel-nb", SSHPort: 22, Virsh: "/usr/bin/virsh", Rm: "/usr/bin/rm"}
	m := &LibvirtVM{cfg: config.LibvirtVM{Name: "win11", Domain: "vm", Host: "daniel-nb"}, remote: host}
	sources, err := m.Prepare(context.Background(), env)
	if err != nil {
		t.Fatal(err)
	}
	s := sources[0]
	mp := filepath.Join(env.SourceDir, "win11")
	if s.Host != "daniel-nb" || !slices.Equal(s.Tags, []string{"module=libvirt_vm", "name=win11"}) || !s.IgnoreInode {
		t.Errorf("identity = %s %v", s.Host, s.Tags)
	}
	if !slices.Equal(s.Paths, []string{filepath.Join(mp, fl.image), filepath.Join(env.StageDir, "win11")}) {
		t.Errorf("paths = %v", s.Paths)
	}
	setMounted(t, mp)
	os.RemoveAll(filepath.Join(mp, strings.Split(strings.TrimPrefix(fl.image, "/"), "/")[0]))
	m.Cleanup(context.Background(), env, true)
}
