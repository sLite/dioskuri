package hosts

import (
	"strings"
	"testing"
)

func TestShellQuote(t *testing.T) {
	cases := map[string]string{
		"/usr/bin/virsh": "/usr/bin/virsh",
		"vda,file=/a/b":  "vda,file=/a/b",
		"has space":      "'has space'",
		"it's":           `'it'\''s'`,
		"":               "''",
		"$(rm -rf /)":    "'$(rm -rf /)'",
	}
	for in, want := range cases {
		if got := ShellQuote(in); got != want {
			t.Errorf("ShellQuote(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestSSHCommand(t *testing.T) {
	h := SSH{Dest: "dioskuri@ws", Port: 22, Identity: Identity{Key: "/k", KnownHosts: "/kh"}}
	c := h.Command(Words("/usr/bin/sudo -n /usr/bin/virsh"), "domstate", "my vm")
	if c.Path != "/usr/bin/ssh" {
		t.Fatalf("path = %s", c.Path)
	}
	args := strings.Join(c.Args, " ")
	for _, want := range []string{"-p 22", "IdentityFile=/k", "UserKnownHostsFile=/kh", "StrictHostKeyChecking=yes", "BatchMode=yes"} {
		if !strings.Contains(args, want) {
			t.Errorf("missing %q in %s", want, args)
		}
	}
	remote := c.Args[len(c.Args)-1]
	if remote != "/usr/bin/sudo -n /usr/bin/virsh domstate 'my vm'" {
		t.Errorf("remote command = %q", remote)
	}
	if c.Args[len(c.Args)-2] != "--" || c.Args[len(c.Args)-3] != "dioskuri@ws" {
		t.Errorf("destination args: %v", c.Args)
	}
}

func TestCommandsAddNoPrivileges(t *testing.T) {
	h := SSH{Dest: "dioskuri@nas", Port: 22}
	c := h.Command(Words("/usr/bin/virsh"), "list")
	if remote := c.Args[len(c.Args)-1]; remote != "/usr/bin/virsh list" {
		t.Errorf("remote command = %q", remote)
	}
	l := Local{}.Command(Words("/usr/bin/virsh"), "--connect", "qemu:///system", "list")
	if l.Path != "/usr/bin/virsh" || strings.Join(l.Args, " ") != "--connect qemu:///system list" {
		t.Errorf("local = %+v", l)
	}
}
