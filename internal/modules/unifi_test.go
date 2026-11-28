package modules

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"dioskuri/internal/config"
	"dioskuri/internal/execx"
)

// fakeConsole imitates the UniFi OS login and Network backup API.
type fakeConsole struct {
	mu         sync.Mutex
	backupURL  string
	backupCode int
	loggedOut  bool
	passwords  []string
}

func (f *fakeConsole) handler(t *testing.T) http.Handler {
	authed := func(r *http.Request) bool {
		c, err := r.Cookie("TOKEN")
		return err == nil && c.Value == "tok" && r.Header.Get("X-CSRF-Token") == "csrf"
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/auth/login", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		f.mu.Lock()
		f.passwords = append(f.passwords, body["password"].(string))
		f.mu.Unlock()
		if body["username"] != "dioskuri" || body["password"] != "s3cret" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		http.SetCookie(w, &http.Cookie{Name: "TOKEN", Value: "tok"})
		w.Header().Set("X-CSRF-Token", "csrf")
		w.Write([]byte(`{"username":"dioskuri"}`))
	})
	mux.HandleFunc("POST /proxy/network/api/s/default/cmd/backup", func(w http.ResponseWriter, r *http.Request) {
		if !authed(r) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if f.backupCode != 0 {
			w.WriteHeader(f.backupCode)
			w.Write([]byte(`{"meta":{"rc":"error","msg":"api.err.NoPermission"},"data":[]}`))
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"meta": map[string]string{"rc": "ok"}, "data": []map[string]string{{"url": f.backupURL}}})
	})
	mux.HandleFunc("GET /proxy/network/dl/backup/10.6.109.unf", func(w http.ResponseWriter, r *http.Request) {
		if !authed(r) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Write([]byte("UNF-BACKUP"))
	})
	mux.HandleFunc("POST /api/auth/logout", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.loggedOut = authed(r)
		f.mu.Unlock()
	})
	return mux
}

func newUniFi(t *testing.T, fc *fakeConsole) (*UniFi, *Env) {
	t.Helper()
	srv := httptest.NewTLSServer(fc.handler(t))
	t.Cleanup(srv.Close)
	// The test server's self-signed certificate stands in for a trusted CA.
	roots := x509.NewCertPool()
	roots.AddCert(srv.Certificate())
	creds := filepath.Join(t.TempDir(), "unifi")
	os.WriteFile(creds, []byte("# UniFi\nusername=dioskuri\npassword=s3cret\n"), 0o600)
	env, _ := testEnv(t, &execx.Fake{})
	u := &UniFi{cfg: config.UniFi{Name: "unifi", URL: srv.URL, Creds: creds, Site: "default"}, rootCAs: roots}
	return u, env
}

func TestUniFiDownloadsBackup(t *testing.T) {
	fc := &fakeConsole{backupURL: "/dl/backup/10.6.109.unf"}
	u, env := newUniFi(t, fc)
	sources, err := u.Prepare(context.Background(), env)
	if err != nil {
		t.Fatal(err)
	}
	if len(sources) != 1 || sources[0].Paths[0] != "unifi.unf" || sources[0].Host != "127.0.0.1" {
		t.Fatalf("sources = %+v", sources)
	}
	if b, _ := os.ReadFile(filepath.Join(sources[0].Dir, "unifi.unf")); string(b) != "UNF-BACKUP" {
		t.Errorf("file = %q", b)
	}
	if fc.passwords[0] != "s3cret" {
		t.Errorf("password not trimmed: %q", fc.passwords[0])
	}
	if err := u.Cleanup(context.Background(), env, true); err != nil {
		t.Fatal(err)
	}
	if !fc.loggedOut {
		t.Error("not logged out")
	}
	if _, err := os.Stat(sources[0].Dir); !os.IsNotExist(err) {
		t.Error("stage not removed")
	}
}

func TestUniFiRejectsUntrustedCertificate(t *testing.T) {
	fc := &fakeConsole{backupURL: "/dl/backup/10.6.109.unf"}
	u, env := newUniFi(t, fc)
	u.rootCAs = x509.NewCertPool() // trusts nothing, like a self-signed console
	_, err := u.Prepare(context.Background(), env)
	if err == nil || !strings.Contains(err.Error(), "certificate") {
		t.Fatalf("err = %v", err)
	}
	if len(fc.passwords) != 0 {
		t.Error("credentials sent to an untrusted console")
	}
}

func TestUniFiRejectsWrongHostName(t *testing.T) {
	fc := &fakeConsole{backupURL: "/dl/backup/10.6.109.unf"}
	u, env := newUniFi(t, fc)
	// The test certificate covers 127.0.0.1 and example.com, not localhost.
	u.cfg.URL = strings.Replace(u.cfg.URL, "127.0.0.1", "localhost", 1)
	_, err := u.Prepare(context.Background(), env)
	if err == nil || !strings.Contains(err.Error(), "certificate") {
		t.Fatalf("err = %v", err)
	}
	if len(fc.passwords) != 0 {
		t.Error("credentials sent to a console with a mismatched certificate")
	}
}

func TestUniFiPermissionError(t *testing.T) {
	u, env := newUniFi(t, &fakeConsole{backupCode: http.StatusForbidden})
	_, err := u.Prepare(context.Background(), env)
	if err == nil || !strings.Contains(err.Error(), "HTTP 403") || !strings.Contains(err.Error(), "NoPermission") {
		t.Fatalf("err = %v", err)
	}
	if err := u.Cleanup(context.Background(), env, false); err != nil {
		t.Errorf("cleanup: %v", err)
	}
}

func TestUniFiRejectsUnexpectedDownloadPath(t *testing.T) {
	u, env := newUniFi(t, &fakeConsole{backupURL: "/../../api/system"})
	if _, err := u.Prepare(context.Background(), env); err == nil || !strings.Contains(err.Error(), "unexpected response") {
		t.Fatalf("err = %v", err)
	}
}

func TestUniFiWrongPassword(t *testing.T) {
	u, env := newUniFi(t, &fakeConsole{})
	os.WriteFile(u.cfg.Creds, []byte("username=dioskuri\npassword=wrong\n"), 0o600)
	_, err := u.Prepare(context.Background(), env)
	if err == nil || !strings.Contains(err.Error(), "login: HTTP 401") {
		t.Fatalf("err = %v", err)
	}
	if strings.Contains(err.Error(), "wrong") {
		t.Error("password in error message")
	}
}

func TestReadCredentials(t *testing.T) {
	dir := t.TempDir()
	write := func(content string) string {
		p := filepath.Join(dir, "c")
		os.WriteFile(p, []byte(content), 0o600)
		return p
	}
	c, err := readCredentials(write("username=dioskuri\r\npassword=a=b c\r\n"))
	if err != nil || c.Username != "dioskuri" || c.Password != "a=b c" {
		t.Errorf("crlf and = in value: %+v, %v", c, err)
	}
	_, err = readCredentials(write("onlythepassword\n"))
	if err == nil || strings.Contains(err.Error(), "onlythepassword") {
		t.Errorf("old format: %v", err)
	}
}
