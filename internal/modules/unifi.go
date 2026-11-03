package modules

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"dioskuri/internal/config"
)

// unifiDownloadRe limits the backup URL the console returns to the expected
// form, so the module never follows an arbitrary path.
var unifiDownloadRe = regexp.MustCompile(`^/dl/backup/[A-Za-z0-9._-]+\.unf$`)

const unifiFile = "unifi.unf"

// UniFi downloads the UniFi Network app backup through the console's API.
type UniFi struct {
	cfg    config.UniFi
	client *http.Client
	token  string
	csrf   string
	stage  string
}

func (u *UniFi) Name() string { return u.cfg.Name }
func (u *UniFi) Type() string { return "unifi" }

// newClient pins the console's public key; its certificate is self-signed.
func (u *UniFi) newClient() *http.Client {
	pin := u.cfg.Pin()
	tlsCfg := &tls.Config{
		// Chain and host name are not checked; the pinned key replaces both.
		InsecureSkipVerify: true,
		VerifyConnection: func(cs tls.ConnectionState) error {
			if len(cs.PeerCertificates) == 0 {
				return errors.New("no certificate")
			}
			sum := sha256.Sum256(cs.PeerCertificates[0].RawSubjectPublicKeyInfo)
			if got := hex.EncodeToString(sum[:]); got != pin {
				return fmt.Errorf("certificate public key changed: got %s, pinned %s; check the console and update public_key_sha256", got, pin)
			}
			return nil
		},
	}
	return &http.Client{
		Timeout:   15 * time.Minute,
		Transport: &http.Transport{TLSClientConfig: tlsCfg},
		// The API answers directly; a redirect would mean a changed setup.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

func (u *UniFi) request(ctx context.Context, method, path string, body any) (*http.Response, error) {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, u.cfg.URL+path, rd)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if u.token != "" {
		req.AddCookie(&http.Cookie{Name: "TOKEN", Value: u.token})
		req.Header.Set("X-CSRF-Token", u.csrf)
	}
	return u.client.Do(req)
}

// apiError reads an error response without exposing more than its message.
func apiError(op string, resp *http.Response) error {
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	return fmt.Errorf("%s: HTTP %d: %s", op, resp.StatusCode, strings.TrimSpace(string(b)))
}

// credentials holds a login read from a creds file.
type credentials struct {
	Username, Password string
}

// readCredentials parses "username=" and "password=" lines; other lines,
// blank lines, and comments are ignored. Errors never contain the values.
func readCredentials(path string) (credentials, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return credentials{}, fmt.Errorf("creds: %w", err)
	}
	defer clear(b)
	var c credentials
	for _, line := range strings.Split(string(b), "\n") {
		key, value, ok := strings.Cut(strings.TrimRight(line, "\r"), "=")
		switch {
		case !ok:
		case strings.TrimSpace(key) == "username":
			c.Username = value
		case strings.TrimSpace(key) == "password":
			c.Password = value
		}
	}
	if c.Username == "" || c.Password == "" {
		return credentials{}, fmt.Errorf("creds %s: needs username= and password= lines", path)
	}
	return c, nil
}

func (u *UniFi) Prepare(ctx context.Context, env *Env) ([]Source, error) {
	u.client = u.newClient()
	creds, err := readCredentials(u.cfg.Creds)
	if err != nil {
		return nil, err
	}

	env.Logf("%s: logging in to %s as %s", u.cfg.Name, u.cfg.URL, creds.Username)
	resp, err := u.request(ctx, http.MethodPost, "/api/auth/login",
		map[string]any{"username": creds.Username, "password": creds.Password, "rememberMe": false})
	creds.Password = ""
	if err != nil {
		return nil, fmt.Errorf("login: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, apiError("login", resp)
	}
	for _, c := range resp.Cookies() {
		if c.Name == "TOKEN" {
			u.token = c.Value
		}
	}
	u.csrf = resp.Header.Get("X-CSRF-Token")
	if u.token == "" || u.csrf == "" {
		return nil, errors.New("login: no session token in response")
	}

	env.Logf("%s: creating Network app backup", u.cfg.Name)
	resp, err = u.request(ctx, http.MethodPost, "/proxy/network/api/s/"+u.cfg.Site+"/cmd/backup",
		map[string]any{"cmd": "backup", "days": 0})
	if err != nil {
		return nil, fmt.Errorf("create backup: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, apiError("create backup", resp)
	}
	var created struct {
		Data []struct {
			URL string `json:"url"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&created); err != nil || len(created.Data) != 1 || !unifiDownloadRe.MatchString(created.Data[0].URL) {
		return nil, fmt.Errorf("create backup: unexpected response (%v)", err)
	}

	u.stage = filepath.Join(env.StageDir, u.cfg.Name)
	if err := os.RemoveAll(u.stage); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(u.stage, 0o700); err != nil {
		return nil, err
	}
	n, err := u.download(ctx, "/proxy/network"+created.Data[0].URL, filepath.Join(u.stage, unifiFile))
	if err != nil {
		return nil, err
	}
	env.Logf("%s: downloaded %s (%d bytes)", u.cfg.Name, created.Data[0].URL, n)
	return []Source{{
		Host:  consoleHost(u.cfg.URL),
		Tags:  Tags(u),
		Dir:   u.stage,
		Paths: []string{unifiFile},
	}}, nil
}

// consoleHost is the first label of the console's host name,
// "https://unifi.local.slite.org" -> "unifi"; IP addresses stay whole.
func consoleHost(url string) string {
	host := strings.TrimPrefix(url, "https://")
	host = strings.SplitN(host, ":", 2)[0]
	if net.ParseIP(host) != nil {
		return host
	}
	return strings.SplitN(host, ".", 2)[0]
}

func (u *UniFi) download(ctx context.Context, path, to string) (int64, error) {
	resp, err := u.request(ctx, http.MethodGet, path, nil)
	if err != nil {
		return 0, fmt.Errorf("download: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, apiError("download", resp)
	}
	f, err := os.OpenFile(to, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return 0, err
	}
	n, err := io.Copy(f, resp.Body)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return n, fmt.Errorf("download: %w", err)
	}
	if n == 0 {
		return 0, errors.New("download: empty backup")
	}
	return n, nil
}

// Cleanup logs out and removes the downloaded file; it is in the repository
// by then, or the backup failed.
func (u *UniFi) Cleanup(ctx context.Context, env *Env, _ bool) error {
	if u.token != "" {
		if resp, err := u.request(ctx, http.MethodPost, "/api/auth/logout", nil); err != nil {
			env.Warn(fmt.Sprintf("logout failed: %v", err))
		} else {
			resp.Body.Close()
		}
		u.token, u.csrf = "", ""
	}
	if u.stage != "" {
		return os.RemoveAll(u.stage)
	}
	return nil
}
