// Package hosts builds commands that run on the server or, through SSH, on a
// remote host. Commands are taken as configured; nothing adds privileges.
package hosts

import (
	"strconv"
	"strings"

	"dioskuri/internal/execx"
	"dioskuri/internal/paths"
)

// Identity is the SSH key and known_hosts file used for all remote hosts.
type Identity struct {
	Key        string
	KnownHosts string
}

// Host runs commands on one machine. cmd is the configured command split into
// words, for example ["/usr/bin/sudo", "-n", "/usr/bin/virsh"]; args are
// appended.
type Host interface {
	// Remote reports whether commands go through SSH.
	Remote() bool
	Command(cmd []string, args ...string) execx.Cmd
}

// Words splits a configured command into its words.
func Words(cmd string) []string { return strings.Fields(cmd) }

// Local runs commands directly as the agent, which is root.
type Local struct{}

func (Local) Remote() bool { return false }

func (Local) Command(cmd []string, args ...string) execx.Cmd {
	return execx.Cmd{Path: cmd[0], Args: append(append([]string{}, cmd[1:]...), args...)}
}

// SSH runs commands on Dest ("user@host") as the SSH user.
type SSH struct {
	Dest     string
	Port     int
	Identity Identity
}

func (SSH) Remote() bool { return true }

// Options are the ssh -o options shared by ssh and sshfs.
func (s SSH) Options() []string {
	return []string{
		"IdentityFile=" + s.Identity.Key,
		"IdentitiesOnly=yes",
		"UserKnownHostsFile=" + s.Identity.KnownHosts,
		"StrictHostKeyChecking=yes",
		"BatchMode=yes",
		"ConnectTimeout=15",
		"ServerAliveInterval=15",
		"ServerAliveCountMax=4",
	}
}

func (s SSH) Command(cmd []string, args ...string) execx.Cmd {
	sshArgs := []string{"-p", strconv.Itoa(s.Port)}
	for _, o := range s.Options() {
		sshArgs = append(sshArgs, "-o", o)
	}
	remote := append(append([]string{}, cmd...), args...)
	quoted := make([]string, len(remote))
	for i, a := range remote {
		quoted[i] = ShellQuote(a)
	}
	sshArgs = append(sshArgs, s.Dest, "--", strings.Join(quoted, " "))
	return execx.Cmd{Path: paths.SSH, Args: sshArgs}
}

// Shell runs script with the remote user's shell. Callers must quote any
// variable parts with ShellQuote.
func (s SSH) Shell(script string) execx.Cmd {
	args := []string{"-p", strconv.Itoa(s.Port)}
	for _, o := range s.Options() {
		args = append(args, "-o", o)
	}
	args = append(args, s.Dest, "--", script)
	return execx.Cmd{Path: paths.SSH, Args: args}
}

// ShellQuote quotes s for a POSIX shell, as ssh passes the remote command to
// the remote user's shell.
func ShellQuote(s string) string {
	if s != "" && strings.Trim(s, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-_./=:,@%+") == "" {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
