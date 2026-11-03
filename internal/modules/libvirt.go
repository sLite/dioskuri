package modules

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"dioskuri/internal/config"
	"dioskuri/internal/hosts"
	"dioskuri/internal/mounts"
	"dioskuri/internal/paths"
)

// overlayMarker is part of every overlay file name this module creates.
const overlayMarker = ".dioskuri-"

// LibvirtVM backs up one libvirt domain's disk images, XML, and NVRAM.
type LibvirtVM struct {
	cfg config.LibvirtVM
	// remote is the host for VMs not on the server, nil otherwise.
	remote *config.Host
	// virshCmd and rmCmd are the configured commands; rm is only used remotely.
	virshCmd, rmCmd []string

	host       hosts.Host
	mountpoint string
	stage      string
	// overlays maps disk target to overlay path while a snapshot is active.
	overlays map[string]string
	images   map[string]string
	// shutDown is true if this module stopped the VM and must start it again.
	shutDown bool
	// offStat records image state of a shut-off VM to detect a start.
	offStat map[string]fileStamp
}

type fileStamp struct {
	size  int64
	mtime time.Time
}

type blockDevice struct {
	Type, Device, Target, Source string
}

func (v *LibvirtVM) Name() string { return v.cfg.Name }
func (v *LibvirtVM) Type() string { return "libvirt_vm" }

func (v *LibvirtVM) virsh(ctx context.Context, env *Env, args ...string) (string, error) {
	cmd := v.host.Command(v.virshCmd, append([]string{"--connect", "qemu:///system"}, args...)...)
	res, err := env.Runner.Run(ctx, cmd)
	return strings.TrimSpace(string(res.Stdout)), err
}

// localPath maps a path on the VM host to a path readable by the agent.
func (v *LibvirtVM) localPath(p string) string {
	if v.mountpoint == "" {
		return p
	}
	return filepath.Join(v.mountpoint, p)
}

func (v *LibvirtVM) Prepare(ctx context.Context, env *Env) ([]Source, error) {
	v.host, v.virshCmd = hosts.Local{}, []string{paths.Virsh}
	if v.remote != nil {
		ssh := sshHost(*v.remote, env.Identity)
		v.host = ssh
		v.virshCmd, v.rmCmd = hosts.Words(v.remote.Virsh), hosts.Words(v.remote.Rm)
		v.mountpoint = filepath.Join(env.SourceDir, v.cfg.Name)
		env.Logf("%s: mounting host %s (%s) over sshfs", v.cfg.Name, v.remote.Name, v.remote.SSH)
		if err := mounts.SSHFS(ctx, env.Runner, ssh, v.remote.SFTPServer, v.mountpoint, v.cfg.UseCompression()); err != nil {
			return nil, fmt.Errorf("sshfs %s: %w", v.remote.SSH, err)
		}
	}

	state, err := v.virsh(ctx, env, "domstate", v.cfg.Domain)
	if err != nil {
		return nil, err
	}
	devices, err := v.blockDevices(ctx, env)
	if err != nil {
		return nil, err
	}
	v.images = map[string]string{}
	for _, d := range devices {
		if d.Device != "disk" || d.Source == "" {
			continue
		}
		if d.Type != "file" {
			return nil, fmt.Errorf("disk %s is of type %s; only file disks are supported", d.Target, d.Type)
		}
		if strings.Contains(d.Source, overlayMarker) {
			return nil, fmt.Errorf("disk %s still uses overlay %s from an earlier run; commit it first: virsh blockcommit %s %s --active --pivot, then delete the overlay", d.Target, d.Source, v.cfg.Domain, d.Target)
		}
		v.images[d.Target] = d.Source
	}
	if len(v.images) == 0 {
		return nil, errors.New("domain has no file-backed disks")
	}

	if err := v.stageMetadata(ctx, env); err != nil {
		return nil, err
	}

	switch state {
	case "shut off":
		env.Logf("%s: domain is shut off; backing up images directly", v.cfg.Name)
		if err := v.recordOffState(); err != nil {
			return nil, err
		}
	case "running":
		if err := v.makeConsistent(ctx, env, devices); err != nil {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("domain state %q; expected running or shut off", state)
	}
	return v.sources(env), nil
}

func (v *LibvirtVM) blockDevices(ctx context.Context, env *Env) ([]blockDevice, error) {
	out, err := v.virsh(ctx, env, "domblklist", v.cfg.Domain, "--details")
	if err != nil {
		return nil, err
	}
	return parseBlockList(out), nil
}

// parseBlockList parses "virsh domblklist --details" output.
func parseBlockList(out string) []blockDevice {
	var devs []blockDevice
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		if len(f) < 4 || f[0] == "Type" || strings.HasPrefix(f[0], "---") {
			continue
		}
		src := strings.Join(f[3:], " ")
		if src == "-" {
			src = ""
		}
		devs = append(devs, blockDevice{Type: f[0], Device: f[1], Target: f[2], Source: src})
	}
	return devs
}

// swtpmStateDir holds the state of emulated TPMs, one directory per domain
// UUID. A variable so tests can point it elsewhere.
var swtpmStateDir = "/var/lib/libvirt/swtpm"

type domainXML struct {
	UUID string `xml:"uuid"`
	OS   struct {
		NVRAM string `xml:"nvram"`
	} `xml:"os"`
	TPMs []struct {
		Backend struct {
			Type string `xml:"type,attr"`
		} `xml:"backend"`
	} `xml:"devices>tpm"`
}

func (d domainXML) emulatedTPM() bool {
	for _, t := range d.TPMs {
		if t.Backend.Type == "emulator" {
			return true
		}
	}
	return false
}

// stageMetadata saves the persistent domain XML, the NVRAM file, and the
// state of an emulated TPM, which lives outside the disk images.
func (v *LibvirtVM) stageMetadata(ctx context.Context, env *Env) error {
	v.stage = filepath.Join(env.StageDir, v.cfg.Name)
	if err := os.RemoveAll(v.stage); err != nil {
		return err
	}
	if err := os.MkdirAll(v.stage, 0o700); err != nil {
		return err
	}
	xmlText, err := v.virsh(ctx, env, "dumpxml", "--inactive", v.cfg.Domain)
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(v.stage, v.cfg.Domain+".xml"), []byte(xmlText+"\n"), 0o600); err != nil {
		return err
	}
	var dom domainXML
	if err := xml.Unmarshal([]byte(xmlText), &dom); err != nil {
		return fmt.Errorf("parse domain xml: %w", err)
	}
	if nvram := strings.TrimSpace(dom.OS.NVRAM); nvram != "" {
		if err := copyFile(v.localPath(nvram), filepath.Join(v.stage, filepath.Base(nvram))); err != nil {
			return fmt.Errorf("nvram: %w", err)
		}
	}
	if dom.emulatedTPM() {
		uuid := strings.TrimSpace(dom.UUID)
		if uuid == "" || strings.ContainsAny(uuid, "/.") {
			return fmt.Errorf("domain has an emulated TPM but no usable UUID %q", uuid)
		}
		src := v.localPath(filepath.Join(swtpmStateDir, uuid))
		if err := copyTree(src, filepath.Join(v.stage, "swtpm", uuid)); err != nil {
			return fmt.Errorf("tpm state: %w", err)
		}
	}
	return nil
}

// copyTree copies regular files below from, skipping swtpm lock files.
func copyTree(from, to string) error {
	return filepath.WalkDir(from, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(from, path)
		if err != nil {
			return err
		}
		target := filepath.Join(to, rel)
		switch {
		case d.IsDir():
			return os.MkdirAll(target, 0o700)
		case d.Type().IsRegular() && !strings.HasSuffix(d.Name(), ".lock"):
			return copyFile(path, target)
		}
		return nil
	})
}

func copyFile(from, to string) error {
	in, err := os.Open(from)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(to, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

func (v *LibvirtVM) recordOffState() error {
	v.offStat = map[string]fileStamp{}
	for target, img := range v.images {
		st, err := os.Stat(v.localPath(img))
		if err != nil {
			return err
		}
		v.offStat[target] = fileStamp{st.Size(), st.ModTime()}
	}
	return nil
}

// makeConsistent freezes a running VM into a snapshot, or applies the
// configured fallback when the guest agent cannot quiesce it.
func (v *LibvirtVM) makeConsistent(ctx context.Context, env *Env, devices []blockDevice) error {
	env.Logf("%s: creating quiesced snapshot", v.cfg.Name)
	err := v.snapshot(ctx, env, devices, true)
	if err == nil {
		return nil
	}
	switch v.cfg.Fallback {
	case config.FallbackCrashConsistent:
		env.Warn(fmt.Sprintf("quiesced snapshot failed (%v); backup is only crash-consistent", err))
		return v.snapshot(ctx, env, devices, false)
	case config.FallbackShutdown:
		env.Warn(fmt.Sprintf("quiesced snapshot failed (%v); shutting the VM down for the backup", err))
		return v.shutdown(ctx, env)
	default:
		return fmt.Errorf("quiesced snapshot failed and fallback is none: %w", err)
	}
}

func (v *LibvirtVM) snapshot(ctx context.Context, env *Env, devices []blockDevice, quiesce bool) error {
	name := fmt.Sprintf("dioskuri-%d", env.RunID)
	args := []string{"snapshot-create-as", v.cfg.Domain, name, "--disk-only", "--atomic", "--no-metadata"}
	if quiesce {
		args = append(args, "--quiesce")
	}
	overlays := map[string]string{}
	for _, d := range devices {
		img, ok := v.images[d.Target]
		if !ok {
			args = append(args, "--diskspec", d.Target+",snapshot=no")
			continue
		}
		overlay := img + overlayMarker + fmt.Sprint(env.RunID)
		overlays[d.Target] = overlay
		args = append(args, "--diskspec", d.Target+",snapshot=external,file="+overlay)
	}
	if _, err := v.virsh(ctx, env, args...); err != nil {
		return err
	}
	v.overlays = overlays
	return nil
}

func (v *LibvirtVM) shutdown(ctx context.Context, env *Env) error {
	if _, err := v.virsh(ctx, env, "shutdown", v.cfg.Domain); err != nil {
		return err
	}
	v.shutDown = true
	deadline := time.Now().Add(v.cfg.ShutdownTimeout.Duration)
	for {
		state, err := v.virsh(ctx, env, "domstate", v.cfg.Domain)
		if err == nil && state == "shut off" {
			env.Logf("%s: VM shut down", v.cfg.Name)
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("VM did not shut down within %s", v.cfg.ShutdownTimeout.Duration)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(5 * time.Second):
		}
	}
}

// sources is one snapshot with the disk images and the staged XML, NVRAM,
// and TPM state, so both parts always come from the same moment.
func (v *LibvirtVM) sources(env *Env) []Source {
	src := Source{Host: snapshotHost(v.remote, env), Tags: Tags(v), IgnoreInode: v.remote != nil}
	for _, img := range sortedValues(v.images) {
		src.Paths = append(src.Paths, v.localPath(img))
	}
	src.Paths = append(src.Paths, v.stage)
	return []Source{src}
}

func (v *LibvirtVM) Cleanup(ctx context.Context, env *Env, _ bool) error {
	var errs []error
	if len(v.overlays) > 0 {
		errs = append(errs, v.commit(ctx, env))
	}
	if v.shutDown {
		env.Logf("%s: starting VM again", v.cfg.Name)
		if _, err := v.virsh(ctx, env, "start", v.cfg.Domain); err != nil {
			errs = append(errs, fmt.Errorf("start VM: %w", err))
		} else {
			v.shutDown = false
		}
	}
	if v.offStat != nil {
		errs = append(errs, v.verifyStillOff(ctx, env))
	}
	if v.mountpoint != "" {
		if err := mounts.Unmount(ctx, env.Runner, v.mountpoint); err != nil {
			errs = append(errs, fmt.Errorf("unmount %s: %w", v.mountpoint, err))
		} else if err := os.Remove(v.mountpoint); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	if v.stage != "" {
		errs = append(errs, os.RemoveAll(v.stage))
	}
	return errors.Join(errs...)
}

// commit merges each overlay back and deletes it. An overlay is deleted only
// after libvirt reports the original image as the active disk again.
func (v *LibvirtVM) commit(ctx context.Context, env *Env) error {
	var errs []error
	for _, target := range sortedKeys(v.overlays) {
		overlay := v.overlays[target]
		env.Logf("%s: merging snapshot of %s back", v.cfg.Name, target)
		if _, err := v.virsh(ctx, env, "blockcommit", v.cfg.Domain, target, "--active", "--pivot", "--wait"); err != nil {
			errs = append(errs, fmt.Errorf("blockcommit %s failed; the VM still runs on overlay %s. Recover with: virsh blockcommit %s %s --active --pivot, then delete the overlay: %w", target, overlay, v.cfg.Domain, target, err))
			continue
		}
		devices, err := v.blockDevices(ctx, env)
		if err != nil {
			errs = append(errs, fmt.Errorf("verify %s after blockcommit: %w; overlay %s kept", target, err, overlay))
			continue
		}
		var active string
		for _, d := range devices {
			if d.Target == target {
				active = d.Source
			}
		}
		if active != v.images[target] {
			errs = append(errs, fmt.Errorf("disk %s uses %q after blockcommit, expected %q; overlay %s kept", target, active, v.images[target], overlay))
			continue
		}
		if err := v.remove(ctx, env, overlay); err != nil {
			errs = append(errs, fmt.Errorf("delete overlay %s: %w", overlay, err))
			continue
		}
		delete(v.overlays, target)
	}
	return errors.Join(errs...)
}

func (v *LibvirtVM) remove(ctx context.Context, env *Env, path string) error {
	if !strings.Contains(filepath.Base(path), overlayMarker) {
		return fmt.Errorf("refusing to delete %s: not an overlay", path)
	}
	if !v.host.Remote() {
		return os.Remove(path)
	}
	_, err := env.Runner.Run(ctx, v.host.Command(v.rmCmd, "-f", "--", path))
	return err
}

func (v *LibvirtVM) verifyStillOff(ctx context.Context, env *Env) error {
	state, err := v.virsh(ctx, env, "domstate", v.cfg.Domain)
	if err != nil {
		return err
	}
	if state != "shut off" {
		return fmt.Errorf("VM was started during the backup (state %q); the image backup may be inconsistent", state)
	}
	for target, before := range v.offStat {
		st, err := os.Stat(v.localPath(v.images[target]))
		if err != nil {
			return err
		}
		if st.Size() != before.size || !st.ModTime().Equal(before.mtime) {
			return fmt.Errorf("image of %s changed during the backup; it may be inconsistent", target)
		}
	}
	return nil
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

func sortedValues(m map[string]string) []string {
	var vals []string
	for _, k := range sortedKeys(m) {
		vals = append(vals, m[k])
	}
	return vals
}
