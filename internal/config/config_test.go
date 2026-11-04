package config

import (
	"strings"
	"testing"
	"time"
)

const valid = `
[server]
host = "server"

[web]
listen = "192.168.1.12:8460"
base_url = "http://server.local.slite.org:8460"

[[files]]
name = "server"
paths = ["/etc", "/root"]

[[host]]
name = "laptop"
ssh = "dioskuri@laptop.local"
sftp_server = "/usr/bin/sudo -n /usr/libexec/ssh/sftp-server -R"
virsh = "/usr/bin/sudo -n /usr/bin/virsh"
rm = "/usr/bin/sudo -n /usr/bin/rm"

[[host]]
name = "ha"
ssh = "root@192.168.1.11"
ssh_key = "/etc/dioskuri/creds/homeassistant_id_rsa"

[[files]]
name = "laptop"
host = "laptop"
paths = ["/home/daniel"]
excludes = ["/home/daniel/.cache", "*.tmp"]

[[files]]
name = "gaming-pc"
smb = "//gaming-pc.local/Users"
creds = "/etc/dioskuri/creds/gaming-pc"
paths = ["daniel/Documents"]
wake_mac = "aa:bb:cc:dd:ee:ff"

[[homeassistant]]
name = "homeassistant"
host = "ha"

[[unifi]]
name = "unifi"
url = "https://unifi.local.slite.org"
creds = "/etc/dioskuri/creds/unifi"
public_key_sha256 = "90:a0:b2:6d:e3:dd:5e:90:2c:aa:5b:67:55:d2:a8:7c:4d:e6:b5:dd:2a:88:e8:a3:61:b9:58:3a:f1:74:f5:c5"

[[libvirt_vm]]
name = "coolify"

[[libvirt_vm]]
name = "win11"
host = "laptop"
fallback = "shutdown"
shutdown_timeout = "10m"

[[gdrive]]
name = "takeout-daniel"
remote = "gdrive-daniel"
folder = "Takeout"
takeout_folder = true

[[reminder]]
name = "google-takeout"
month = 11
day = 1
subject = "Recreate the Google Takeout schedule"
`

func TestParseValid(t *testing.T) {
	c, err := Parse(valid)
	if err != nil {
		t.Fatal(err)
	}
	if c.Server.Host != "server" {
		t.Errorf("server host = %q", c.Server.Host)
	}
	if got := c.Files[0].Transport(); got != Local {
		t.Errorf("server transport = %s", got)
	}
	if got := c.Files[1].Transport(); got != OverSSH {
		t.Errorf("laptop transport = %s", got)
	}
	if got := c.Files[2].Transport(); got != OverSMB {
		t.Errorf("gaming-pc transport = %s", got)
	}
	if c.LibvirtVMs[0].Domain != "coolify" || c.LibvirtVMs[0].Fallback != FallbackNone {
		t.Errorf("coolify defaults: %+v", c.LibvirtVMs[0])
	}
	if c.LibvirtVMs[1].ShutdownTimeout.Duration != 10*time.Minute {
		t.Errorf("shutdown_timeout = %v", c.LibvirtVMs[1].ShutdownTimeout)
	}
	if c.Schedule.DueDay != 15 || c.Retention.KeepMonthly != 12 || c.Check.ReadDataSubset != "5%" {
		t.Errorf("defaults not applied: %+v %+v %+v", c.Schedule, c.Retention, c.Check)
	}
	ha, ok := c.HostByName("ha")
	if !ok || ha.SSHPort != 22 || ha.Virsh != "/usr/bin/virsh" || ha.Rm != "/usr/bin/rm" || ha.SFTPServer != "" {
		t.Errorf("host defaults: %+v", ha)
	}
	if laptop, _ := c.HostByName("laptop"); laptop.Virsh != "/usr/bin/sudo -n /usr/bin/virsh" {
		t.Errorf("explicit virsh lost: %+v", laptop)
	}
	if c.UniFi[0].Site != "default" || c.UniFi[0].Pin() != "90a0b26de3dd5e902caa5b6755d2a87c4de6b5dd2a88e8a361b9583af174f5c5" {
		t.Errorf("unifi: %+v pin %s", c.UniFi[0], c.UniFi[0].Pin())
	}
	if len(c.Modules()) != 8 {
		t.Errorf("modules = %v", c.Modules())
	}
}

func TestParseErrors(t *testing.T) {
	cases := map[string]string{
		"duplicate module name": `
[[files]]
name = "a"
paths = ["/etc"]
[[libvirt_vm]]
name = "a"`,
		"set host or smb": `
[[host]]
name = "h"
ssh = "u@h"
[[files]]
name = "a"
host = "h"
smb = "//h/s"
creds = "/c"
paths = ["/etc"]`,
		"server: host \"localhost\"": `
[server]
host = "localhost"`,
		"server: host \"Server.local\"": `
[server]
host = "Server.local"`,
		"unknown host": `
[[files]]
name = "a"
host = "nope"
paths = ["/etc"]`,
		"host is required": `
[[homeassistant]]
name = "ha"`,
		"host: duplicate name": `
[[host]]
name = "h"
ssh = "u@h"
[[host]]
name = "h"
ssh = "u@h2"`,
		"rm \"rm\" must start with an absolute path": `
[[host]]
name = "h"
ssh = "u@h"
rm = "rm"`,
		"without commas, quotes, or shell characters": `
[[host]]
name = "h"
ssh = "u@h"
virsh = "/usr/bin/sudo -n /usr/bin/virsh; reboot"`,
		"must be absolute": `
[[files]]
name = "a"
paths = ["etc"]`,
		"unknown keys": `
[[files]]
name = "a"
paths = ["/etc"]
typo = 1`,
		"must not contain ..": `
[[files]]
name = "a"
paths = ["/etc/../root"]`,
		"fallback must be": `
[[libvirt_vm]]
name = "a"
fallback = "destroy"`,
		"ssh_key must be an absolute path": `
[[host]]
name = "ha"
ssh = "root@ha"
ssh_key = "key"`,
		"sftp_server \"sudo sftp-server\" must start with an absolute path": `
[[host]]
name = "h"
ssh = "u@h"
sftp_server = "sudo sftp-server"`,
		"must be plain words": `
[[host]]
name = "h"
ssh = "u@h"
sftp_server = "/usr/bin/sudo -n /x,y"`,
		"public_key_sha256 must be 64 hex digits": `
[[unifi]]
name = "u"
url = "https://unifi"
creds = "/p"
public_key_sha256 = "abc"`,
		"url must be https://host": `
[[unifi]]
name = "u"
url = "http://unifi/x"
creds = "/p"
public_key_sha256 = "90a0b26de3dd5e902caa5b6755d2a87c4de6b5dd2a88e8a361b9583af174f5c5"`,
		"name": `
[[files]]
name = "Bad Name"
paths = ["/etc"]`,
		"reminder takeout: day 29 does not exist every year in month 2": `
[[reminder]]
name = "takeout"
month = 2
day = 29
subject = "x"`,
		"reminder r: day must be between 1 and 28 for a monthly reminder": `
[[reminder]]
name = "r"
day = 31
subject = "x"`,
		"reminder r: month must be between 1 and 12": `
[[reminder]]
name = "r"
month = 13
day = 1
subject = "x"`,
		"reminder r: subject is required": `
[[reminder]]
name = "r"
day = 1`,
		"reminder: duplicate name": `
[[reminder]]
name = "r"
day = 1
subject = "x"
[[reminder]]
name = "r"
day = 2
subject = "y"`,
		"gdrive g: remote \"my drive\" must be an rclone remote name": `
[[gdrive]]
name = "g"
remote = "my drive"`,
		"gdrive g: folder \"../x\" must be a relative path": `
[[gdrive]]
name = "g"
remote = "r"
folder = "../x"`,
		"gdrive g: folder \"other:x\" must be a relative path": `
[[gdrive]]
name = "g"
remote = "r"
folder = "other:x"`,
		"gdrive g: takeout_folder needs a folder": `
[[gdrive]]
name = "g"
remote = "r"
takeout_folder = true`,
		"due_day must be between 1 and 28": `
[schedule]
due_day = 31`,
	}
	for want, input := range cases {
		_, err := Parse(input)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: got %v", want, err)
		}
	}
}
