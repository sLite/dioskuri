package modules

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"dioskuri/internal/config"
	"dioskuri/internal/mounts"
)

// Files backs up paths from the server, a host over sshfs, or an SMB share.
type Files struct {
	cfg config.Files
	// remote is the host for sshfs targets, nil otherwise.
	remote     *config.Host
	mountpoint string
}

func (f *Files) Name() string { return f.cfg.Name }
func (f *Files) Type() string { return "files" }

func (f *Files) Prepare(ctx context.Context, env *Env) ([]Source, error) {
	src := Source{Host: snapshotHost(f.remote, env), Tags: Tags(f)}
	if f.cfg.Transport() == config.OverSMB {
		src.Host = smbHost(f.cfg.SMB)
	}
	t := f.cfg.Transport()
	if t == config.Local {
		src.Paths = f.cfg.Paths
		src.Excludes = f.cfg.Excludes
		return []Source{src}, nil
	}

	if f.cfg.WakeMAC != "" {
		if err := f.wake(ctx, env, t); err != nil {
			return nil, err
		}
	}
	mp := filepath.Join(env.SourceDir, f.cfg.Name)
	f.mountpoint = mp
	switch t {
	case config.OverSSH:
		h := sshHost(*f.remote, env.Identity)
		env.Logf("%s: mounting host %s (%s) over sshfs", f.cfg.Name, f.remote.Name, f.remote.SSH)
		if err := mounts.SSHFS(ctx, env.Runner, h, f.remote.SFTPServer, mp, f.cfg.UseCompression()); err != nil {
			return nil, fmt.Errorf("sshfs %s: %w", f.remote.SSH, err)
		}
		src.Paths = relative(f.cfg.Paths)
	case config.OverSMB:
		env.Logf("%s: mounting %s", f.cfg.Name, f.cfg.SMB)
		o := mounts.CIFSOptions{Share: f.cfg.SMB, Credentials: f.cfg.Creds, Version: f.cfg.SMBVers}
		if err := mounts.CIFS(ctx, env.Runner, o, mp); err != nil {
			return nil, fmt.Errorf("mount %s: %w", f.cfg.SMB, err)
		}
		src.Paths = relative(f.cfg.Paths)
	}
	src.Dir = mp
	src.Excludes = anchorExcludes(mp, f.cfg.Excludes)
	src.IgnoreInode = true
	if err := checkPaths(mp, src.Paths); err != nil {
		return nil, err
	}
	return []Source{src}, nil
}

// checkPaths fails early with a clear message instead of a restic error.
func checkPaths(dir string, rel []string) error {
	var missing []string
	for _, p := range rel {
		if _, err := os.Stat(filepath.Join(dir, p)); err != nil {
			missing = append(missing, p)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("paths not found: %s", strings.Join(missing, ", "))
	}
	return nil
}

func (f *Files) Cleanup(ctx context.Context, env *Env, _ bool) error {
	if f.mountpoint == "" {
		return nil
	}
	if err := mounts.Unmount(ctx, env.Runner, f.mountpoint); err != nil {
		return fmt.Errorf("unmount %s: %w", f.mountpoint, err)
	}
	if err := os.Remove(f.mountpoint); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	f.mountpoint = ""
	return nil
}

// smbHost is the first label of a share's server, "//pc.local/Users" -> "pc".
func smbHost(share string) string {
	server := strings.SplitN(strings.TrimPrefix(share, "//"), "/", 2)[0]
	return strings.SplitN(server, ".", 2)[0]
}

func (f *Files) wake(ctx context.Context, env *Env, t config.Transport) error {
	var host string
	var port int
	if t == config.OverSSH {
		host, port = f.remote.SSH, f.remote.SSHPort
	} else {
		host, port = strings.SplitN(strings.TrimPrefix(f.cfg.SMB, "//"), "/", 2)[0], 445
	}
	if i := strings.LastIndex(host, "@"); i >= 0 {
		host = host[i+1:]
	}
	addr := net.JoinHostPort(host, strconv.Itoa(port))
	if reachable(ctx, addr) {
		return nil
	}
	env.Logf("%s: sending Wake-on-LAN to %s", f.cfg.Name, f.cfg.WakeMAC)
	if err := sendMagicPacket(f.cfg.WakeMAC); err != nil {
		return fmt.Errorf("wake-on-lan: %w", err)
	}
	deadline := time.Now().Add(f.cfg.WakeWait.Duration)
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(5 * time.Second):
		}
		if reachable(ctx, addr) {
			return nil
		}
	}
	return fmt.Errorf("%s did not become reachable within %s after Wake-on-LAN", addr, f.cfg.WakeWait.Duration)
}

func reachable(ctx context.Context, addr string) bool {
	d := net.Dialer{Timeout: 3 * time.Second}
	c, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return false
	}
	c.Close()
	return true
}

func sendMagicPacket(mac string) error {
	hw, err := net.ParseMAC(mac)
	if err != nil {
		return err
	}
	packet := make([]byte, 0, 102)
	for range 6 {
		packet = append(packet, 0xff)
	}
	for range 16 {
		packet = append(packet, hw...)
	}
	lc := net.ListenConfig{Control: func(_, _ string, c syscall.RawConn) error {
		var serr error
		err := c.Control(func(fd uintptr) {
			serr = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_BROADCAST, 1)
		})
		return errors.Join(err, serr)
	}}
	conn, err := lc.ListenPacket(context.Background(), "udp4", ":0")
	if err != nil {
		return err
	}
	defer conn.Close()
	_, err = conn.WriteTo(packet, &net.UDPAddr{IP: net.IPv4bcast, Port: 9})
	return err
}
