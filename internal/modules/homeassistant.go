package modules

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"dioskuri/internal/config"
	"dioskuri/internal/hosts"
)

// haBackupPrefix names the backups this module creates on Home Assistant, so
// it only ever deletes its own.
const haBackupPrefix = "Dioskuri run "

var (
	haSlugRe = regexp.MustCompile(`^[0-9a-f]{8}$`)
	haFileRe = regexp.MustCompile(`^/backup/[A-Za-z0-9._-]+\.tar$`)
)

// HomeAssistant creates a full backup through the Home Assistant OS SSH
// add-on and streams the backup file into restic.
type HomeAssistant struct {
	cfg    config.HomeAssistant
	remote config.Host
	ssh    hosts.SSH
	// created is the slug of the backup this run made on Home Assistant.
	created string
}

func (h *HomeAssistant) Name() string { return h.cfg.Name }
func (h *HomeAssistant) Type() string { return "homeassistant" }

type haBackup struct {
	Slug      string `json:"slug"`
	Name      string `json:"name"`
	SizeBytes int64  `json:"size_bytes"`
}

// ha runs the Home Assistant CLI. /etc/profile provides the Supervisor token;
// it also prints a banner, so the JSON is taken from the last JSON line.
func (h *HomeAssistant) ha(ctx context.Context, env *Env, args ...string) (json.RawMessage, error) {
	quoted := make([]string, len(args))
	for i, a := range args {
		quoted[i] = hosts.ShellQuote(a)
	}
	script := "source /etc/profile >/dev/null 2>&1; ha " + strings.Join(quoted, " ") + " --raw-json --no-progress"
	res, err := env.Runner.Run(ctx, h.ssh.Shell(script))
	if err != nil {
		return nil, err
	}
	return parseHAResponse(string(res.Stdout))
}

func parseHAResponse(out string) (json.RawMessage, error) {
	lines := strings.Split(strings.TrimSpace(out), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if !strings.HasPrefix(strings.TrimSpace(lines[i]), "{") {
			continue
		}
		var resp struct {
			Result  string          `json:"result"`
			Message string          `json:"message"`
			Data    json.RawMessage `json:"data"`
		}
		// The JSON may span lines; a nested line starting with "{" fails to
		// parse on its own, so keep looking upwards.
		if json.Unmarshal([]byte(strings.Join(lines[i:], "\n")), &resp) != nil {
			continue
		}
		if resp.Result != "ok" {
			return nil, fmt.Errorf("ha: %s", resp.Message)
		}
		return resp.Data, nil
	}
	return nil, errors.New("ha: no JSON in output")
}

func (h *HomeAssistant) Prepare(ctx context.Context, env *Env) ([]Source, error) {
	h.ssh = sshHost(h.remote, env.Identity)

	env.Logf("%s: creating a full backup on Home Assistant", h.cfg.Name)
	data, err := h.ha(ctx, env, "backups", "new", "--name", haBackupPrefix+strconv.FormatInt(env.RunID, 10))
	if err != nil {
		return nil, fmt.Errorf("create backup: %w", err)
	}
	var created haBackup
	if err := json.Unmarshal(data, &created); err != nil || !haSlugRe.MatchString(created.Slug) {
		return nil, fmt.Errorf("create backup: unexpected response %s", data)
	}
	h.created = created.Slug
	backups, err := h.list(ctx, env)
	if err != nil {
		return nil, err
	}
	var size int64
	for _, b := range backups {
		if b.Slug == created.Slug {
			size = b.SizeBytes
		}
	}
	file, err := h.findFile(ctx, env, created.Slug, size)
	if err != nil {
		return nil, err
	}
	env.Logf("%s: backup %s is %s", h.cfg.Name, created.Slug, file)

	cat := h.ssh.Shell("cat " + file)
	return []Source{{
		Host:          h.remote.Name,
		Tags:          Tags(h),
		StdinCommand:  append([]string{cat.Path}, cat.Args...),
		StdinFilename: "homeassistant.tar",
	}}, nil
}

func (h *HomeAssistant) list(ctx context.Context, env *Env) ([]haBackup, error) {
	data, err := h.ha(ctx, env, "backups", "list")
	if err != nil {
		return nil, fmt.Errorf("list backups: %w", err)
	}
	var list struct {
		Backups []haBackup `json:"backups"`
	}
	if err := json.Unmarshal(data, &list); err != nil {
		return nil, fmt.Errorf("list backups: %w", err)
	}
	return list.Backups, nil
}

// findFile locates the backup's tar. Manual backups are usually <slug>.tar,
// but Home Assistant also names files after the backup name, so fall back to
// the only file whose size matches.
func (h *HomeAssistant) findFile(ctx context.Context, env *Env, slug string, size int64) (string, error) {
	res, err := env.Runner.Run(ctx, h.ssh.Shell("stat -c '%s %n' /backup/*.tar"))
	if err != nil {
		return "", fmt.Errorf("list /backup: %w", err)
	}
	files := map[string]int64{}
	for _, line := range strings.Split(strings.TrimSpace(string(res.Stdout)), "\n") {
		sizeStr, name, ok := strings.Cut(strings.TrimSpace(line), " ")
		n, err := strconv.ParseInt(sizeStr, 10, 64)
		if ok && err == nil && haFileRe.MatchString(name) {
			files[name] = n
		}
	}
	if _, ok := files["/backup/"+slug+".tar"]; ok {
		return "/backup/" + slug + ".tar", nil
	}
	var matches []string
	for name, n := range files {
		if size > 0 && n == size {
			matches = append(matches, name)
		}
	}
	if len(matches) != 1 {
		return "", fmt.Errorf("cannot identify the file of backup %s (size %d): %d candidates", slug, size, len(matches))
	}
	return matches[0], nil
}

// Cleanup deletes every backup this module created on Home Assistant once the
// new one is in the repository, so no unencrypted copy stays there. After a
// failed backup it keeps them, so a recent backup still exists. Only backups
// named with haBackupPrefix are touched; failures are warnings.
func (h *HomeAssistant) Cleanup(ctx context.Context, env *Env, backedUp bool) error {
	if h.created == "" {
		return nil
	}
	if !backedUp {
		env.Logf("%s: keeping backup %s on Home Assistant because it was not stored completely", h.cfg.Name, h.created)
		return nil
	}
	backups, err := h.list(ctx, env)
	if err != nil {
		env.Warn(fmt.Sprintf("could not list backups to remove them: %v", err))
		return nil
	}
	for _, b := range backups {
		if !strings.HasPrefix(b.Name, haBackupPrefix) || !haSlugRe.MatchString(b.Slug) {
			continue
		}
		env.Logf("%s: removing backup %s (%s) from Home Assistant", h.cfg.Name, b.Slug, b.Name)
		if _, err := h.ha(ctx, env, "backups", "remove", b.Slug); err != nil {
			env.Warn(fmt.Sprintf("could not remove backup %s (%s) from Home Assistant: %v", b.Slug, b.Name, err))
		}
	}
	return nil
}
