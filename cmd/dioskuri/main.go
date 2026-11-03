// Command dioskuri is the backup service: "agent" (root), "web" (UI),
// "remind" (timer), "enroll" (prepare a disk), and "status".
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"os/user"
	"strconv"
	"syscall"
	"time"

	"dioskuri/internal/agent"
	"dioskuri/internal/config"
	"dioskuri/internal/execx"
	"dioskuri/internal/history"
	"dioskuri/internal/paths"
	"dioskuri/internal/web"
)

var version = "dev"

const usage = `usage: dioskuri <command> [flags]

commands:
  agent    run the root backup agent (systemd: dioskuri-agent.service)
  web      run the web UI (systemd: dioskuri-web.service)
  remind   mail a reminder if a backup is due (systemd: dioskuri-remind.timer)
  enroll   format a USB disk and create its restic repository (destroys data)
  status   print the agent status as JSON
  check-config [file]  validate a configuration file (default /etc/dioskuri/config.toml)
  version  print the version
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	var err error
	switch cmd, args := os.Args[1], os.Args[2:]; cmd {
	case "agent":
		err = runAgent(ctx, args)
	case "web":
		err = runWeb(ctx, args)
	case "remind":
		err = runRemind(ctx)
	case "enroll":
		err = runEnroll(ctx, args)
	case "status":
		err = runStatus(ctx)
	case "check-config":
		err = runCheckConfig(args)
	case "version":
		fmt.Println(version)
	default:
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "dioskuri:", err)
		os.Exit(1)
	}
}

func newLogger(debug bool) *slog.Logger {
	level := slog.LevelInfo
	if debug || os.Getenv("DIOSKURI_DEBUG") == "1" {
		level = slog.LevelDebug
	}
	return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))
}

func runAgent(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("agent", flag.ExitOnError)
	cfgPath := fs.String("config", paths.ConfigFile, "configuration file")
	debug := fs.Bool("debug", false, "debug logging")
	fs.Parse(args)
	log := newLogger(*debug)
	slog.SetDefault(log)

	if os.Geteuid() != 0 {
		return errors.New("agent must run as root")
	}
	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}
	for _, p := range paths.Required {
		if _, err := os.Stat(p); err != nil {
			log.Warn("required executable missing", "path", p)
		}
	}
	for _, d := range []string{paths.StateDir, paths.RuntimeDir} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			return err
		}
	}
	store, err := history.Open(paths.HistoryDB)
	if err != nil {
		return err
	}
	defer store.Close()

	webUID, webGID := -1, -1
	if u, err := user.Lookup(paths.WebUser); err == nil {
		webUID, _ = strconv.Atoi(u.Uid)
		webGID, _ = strconv.Atoi(u.Gid)
		// Let the web user reach the socket, but nothing else in the directory.
		if err := os.Chown(paths.RuntimeDir, 0, webGID); err != nil {
			return err
		}
		if err := os.Chmod(paths.RuntimeDir, 0o750); err != nil {
			return err
		}
	} else {
		log.Warn("web user not found; only root may use the agent", "user", paths.WebUser)
	}

	a := agent.New(cfg, store, execx.OS{Log: log}, log, agent.DefaultDirs)
	if err := a.Recover(ctx); err != nil {
		log.Error("recovery after restart incomplete", "err", err)
	}
	log.Info("dioskuri agent starting", "version", version, "modules", len(cfg.Modules()))
	err = agent.NewServer(a, log, webUID).Serve(ctx, paths.Socket, webGID)
	// systemd allows TimeoutStopSec for this; see dioskuri-agent.service.
	shutdown, cancel := context.WithTimeout(context.Background(), 14*time.Minute)
	defer cancel()
	a.Shutdown(shutdown)
	return err
}

func runWeb(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("web", flag.ExitOnError)
	cfgPath := fs.String("config", paths.ConfigFile, "configuration file")
	debug := fs.Bool("debug", false, "debug logging")
	fs.Parse(args)
	log := newLogger(*debug)
	slog.SetDefault(log)

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}
	ui, err := web.NewServer(web.NewClient(paths.Socket), log, cfg.Web.AllowedHosts)
	if err != nil {
		return err
	}
	srv := &http.Server{
		Addr:              cfg.Web.Listen,
		Handler:           ui.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		srv.Shutdown(shutdown)
	}()
	log.Info("dioskuri web listening", "addr", cfg.Web.Listen, "version", version)
	if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func runRemind(ctx context.Context) error {
	sent, err := web.NewClient(paths.Socket).Remind(ctx)
	if err != nil {
		return err
	}
	if sent {
		fmt.Println("reminder sent")
	} else {
		fmt.Println("no reminder needed")
	}
	return nil
}

// runCheckConfig validates a configuration file without starting anything, so
// a new config can be checked before it replaces the active one.
func runCheckConfig(args []string) error {
	path := paths.ConfigFile
	if len(args) > 0 {
		path = args[0]
	}
	cfg, err := config.Load(path)
	if err != nil {
		return err
	}
	fmt.Printf("%s: ok, %d hosts, %d modules\n", path, len(cfg.Hosts), len(cfg.Modules()))
	for _, h := range cfg.Hosts {
		fmt.Printf("  host %s: %s\n", h.Name, h.SSH)
	}
	for _, m := range cfg.Modules() {
		fmt.Printf("  %s %s\n", m.Type, m.Name)
	}
	return nil
}

func runStatus(ctx context.Context) error {
	st, err := web.NewClient(paths.Socket).Status(ctx)
	if err != nil {
		return err
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(st)
}
