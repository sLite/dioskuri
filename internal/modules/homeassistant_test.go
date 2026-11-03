package modules

import (
	"context"
	"slices"
	"strings"
	"testing"

	"dioskuri/internal/config"
	"dioskuri/internal/execx"
)

const haBanner = "\n ▄██▄ Welcome to the Home Assistant command line interface.\n"

// fakeHA answers ssh commands like the Home Assistant SSH add-on.
func fakeHA(t *testing.T, stat string, removed *[]string) *execx.Fake {
	return &execx.Fake{Handler: func(c execx.Cmd) (execx.Result, error) {
		script := c.Args[len(c.Args)-1]
		out := ""
		switch {
		case strings.Contains(script, "ha backups new --name 'Dioskuri run 7'"):
			out = haBanner + `{"result":"ok","data":{"slug":"aaaa1111"}}`
		case strings.Contains(script, "ha backups list"):
			out = haBanner + `{"result":"ok","data":{"backups":[
				{"slug":"aaaa1111","name":"Dioskuri run 7","size_bytes":300},
				{"slug":"bbbb2222","name":"Dioskuri run 3","size_bytes":200},
				{"slug":"cccc3333","name":"Automatic backup 2026.10.4","size_bytes":100}]}}`
		case strings.Contains(script, "ha backups remove"):
			*removed = append(*removed, script)
			out = `{"result":"ok","data":{}}`
		case strings.HasPrefix(script, "stat "):
			out = stat
		default:
			t.Errorf("unexpected command: %s", script)
		}
		return execx.Result{Stdout: []byte(out)}, nil
	}}
}

func newHA() *HomeAssistant {
	return &HomeAssistant{cfg: config.HomeAssistant{Name: "homeassistant", Host: "ha"},
		remote: config.Host{Name: "ha", SSH: "root@192.168.1.11", SSHPort: 22, SSHKey: "/etc/dioskuri/creds/ha_key"}}
}

func TestHomeAssistantSlugFile(t *testing.T) {
	var removed []string
	r := fakeHA(t, "300 /backup/aaaa1111.tar\n100 /backup/automatic_backup.tar\n", &removed)
	env, _ := testEnv(t, r)
	env.Identity.KnownHosts = "/kh"
	sources, err := newHA().Prepare(context.Background(), env)
	if err != nil {
		t.Fatal(err)
	}
	s := sources[0]
	if s.StdinFilename != "homeassistant.tar" || s.Host != "ha" || !slices.Equal(s.Tags, []string{"module=homeassistant", "name=homeassistant"}) {
		t.Errorf("source = %+v", s)
	}
	cmd := strings.Join(s.StdinCommand, " ")
	if !strings.HasPrefix(cmd, "/usr/bin/ssh ") || !strings.HasSuffix(cmd, "root@192.168.1.11 -- cat /backup/aaaa1111.tar") || !strings.Contains(cmd, "IdentityFile=/etc/dioskuri/creds/ha_key") {
		t.Errorf("stdin command = %s", cmd)
	}
	if strings.Contains(cmd, "sudo") {
		t.Error("sudo used on Home Assistant")
	}
	if len(removed) != 0 {
		t.Errorf("removed before the backup was stored: %v", removed)
	}
}

func TestHomeAssistantCleanupWipesOwnBackupsAfterSuccess(t *testing.T) {
	var removed []string
	r := fakeHA(t, "300 /backup/aaaa1111.tar\n", &removed)
	env, warnings := testEnv(t, r)
	ha := newHA()
	if _, err := ha.Prepare(context.Background(), env); err != nil {
		t.Fatal(err)
	}
	if err := ha.Cleanup(context.Background(), env, true); err != nil {
		t.Fatal(err)
	}
	got := strings.Join(removed, "\n")
	if len(removed) != 2 || !strings.Contains(got, "remove aaaa1111") || !strings.Contains(got, "remove bbbb2222") {
		t.Errorf("removed = %v; want both Dioskuri backups", removed)
	}
	if strings.Contains(got, "cccc3333") {
		t.Error("removed Home Assistant's own automatic backup")
	}
	if len(*warnings) != 0 {
		t.Errorf("warnings = %v", *warnings)
	}
}

func TestHomeAssistantCleanupKeepsBackupAfterFailure(t *testing.T) {
	var removed []string
	r := fakeHA(t, "300 /backup/aaaa1111.tar\n", &removed)
	env, _ := testEnv(t, r)
	ha := newHA()
	if _, err := ha.Prepare(context.Background(), env); err != nil {
		t.Fatal(err)
	}
	if err := ha.Cleanup(context.Background(), env, false); err != nil {
		t.Fatal(err)
	}
	if len(removed) != 0 {
		t.Errorf("removed after a failed backup: %v", removed)
	}
}

func TestHomeAssistantCleanupWithoutPrepare(t *testing.T) {
	env, _ := testEnv(t, &execx.Fake{})
	if err := newHA().Cleanup(context.Background(), env, true); err != nil {
		t.Errorf("cleanup after failed prepare: %v", err)
	}
}

func TestHomeAssistantSizeMatchedFile(t *testing.T) {
	var removed []string
	r := fakeHA(t, "300 /backup/Dioskuri_run_7.tar\n100 /backup/other.tar\n", &removed)
	env, _ := testEnv(t, r)
	sources, err := newHA().Prepare(context.Background(), env)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(strings.Join(sources[0].StdinCommand, " "), "cat /backup/Dioskuri_run_7.tar") {
		t.Errorf("command = %v", sources[0].StdinCommand)
	}
}

func TestHomeAssistantAmbiguousFile(t *testing.T) {
	var removed []string
	r := fakeHA(t, "300 /backup/a.tar\n300 /backup/b.tar\n", &removed)
	env, _ := testEnv(t, r)
	if _, err := newHA().Prepare(context.Background(), env); err == nil || !strings.Contains(err.Error(), "cannot identify") {
		t.Fatalf("err = %v", err)
	}
}

func TestParseHAResponseError(t *testing.T) {
	if _, err := parseHAResponse(haBanner + `{"result":"error","message":"Backup already in progress"}`); err == nil || !strings.Contains(err.Error(), "already in progress") {
		t.Errorf("err = %v", err)
	}
	if _, err := parseHAResponse(haBanner); err == nil {
		t.Error("banner only accepted")
	}
}
