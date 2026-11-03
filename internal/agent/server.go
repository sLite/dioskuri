package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strconv"
	"syscall"
	"time"

	"dioskuri/internal/api"
	"dioskuri/internal/history"
)

type credKey struct{}

// Server exposes the agent on a Unix socket. Only root and the web user may
// connect; reminders are root-only.
type Server struct {
	agent  *Agent
	log    *slog.Logger
	webUID int
	hasWeb bool
}

// NewServer creates the socket server. webUID < 0 allows only root.
func NewServer(a *Agent, log *slog.Logger, webUID int) *Server {
	return &Server{agent: a, log: log, webUID: webUID, hasWeb: webUID >= 0}
}

// Handler returns the HTTP routes.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /status", s.status)
	mux.HandleFunc("POST /mount", s.mount)
	mux.HandleFunc("POST /run", s.startRun)
	mux.HandleFunc("POST /cancel", s.cancel)
	mux.HandleFunc("POST /eject", s.eject)
	mux.HandleFunc("GET /runs", s.runs)
	mux.HandleFunc("GET /runs/{id}", s.run)
	mux.HandleFunc("GET /runs/{id}/calls", s.calls)
	mux.HandleFunc("GET /calls/{id}", s.call)
	mux.HandleFunc("GET /disks/{name}/state", s.diskState)
	mux.HandleFunc("GET /events", s.events)
	mux.Handle("POST /remind", s.rootOnly(http.HandlerFunc(s.remind)))
	return s.authorize(mux)
}

// Serve listens on path until ctx ends. gid owns the socket so the web user
// can connect.
func (s *Server) Serve(ctx context.Context, path string, gid int) error {
	os.Remove(path)
	ln, err := net.Listen("unix", path)
	if err != nil {
		return err
	}
	if err := os.Chmod(path, 0o660); err != nil {
		return err
	}
	if gid >= 0 {
		if err := os.Chown(path, 0, gid); err != nil {
			return err
		}
	}
	srv := &http.Server{
		Handler:     s.Handler(),
		ConnContext: peerCredContext,
	}
	go func() {
		<-ctx.Done()
		srv.Close()
	}()
	s.log.Info("agent listening", "socket", path)
	err = srv.Serve(ln)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

func peerCredContext(ctx context.Context, c net.Conn) context.Context {
	uc, ok := c.(*net.UnixConn)
	if !ok {
		return ctx
	}
	raw, err := uc.SyscallConn()
	if err != nil {
		return ctx
	}
	var cred *syscall.Ucred
	raw.Control(func(fd uintptr) {
		cred, _ = syscall.GetsockoptUcred(int(fd), syscall.SOL_SOCKET, syscall.SO_PEERCRED)
	})
	if cred == nil {
		return ctx
	}
	return context.WithValue(ctx, credKey{}, int(cred.Uid))
}

func peerUID(r *http.Request) (int, bool) {
	uid, ok := r.Context().Value(credKey{}).(int)
	return uid, ok
}

func (s *Server) authorize(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		uid, ok := peerUID(r)
		if !ok || (uid != 0 && !(s.hasWeb && uid == s.webUID)) {
			s.log.Warn("rejected agent connection", "uid", uid, "known", ok)
			writeError(w, http.StatusForbidden, errors.New("forbidden"))
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) rootOnly(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if uid, _ := peerUID(r); uid != 0 {
			writeError(w, http.StatusForbidden, errors.New("root only"))
			return
		}
		next.ServeHTTP(w, r)
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, err error) {
	writeJSON(w, status, api.Error{Error: err.Error()})
}

// fail maps agent errors to responses; internal details go to the log only.
func (s *Server) fail(w http.ResponseWriter, op string, err error) {
	var ue *UserError
	switch {
	case errors.As(err, &ue):
		writeError(w, http.StatusConflict, ue)
	case errors.Is(err, history.ErrNotFound):
		writeError(w, http.StatusNotFound, err)
	default:
		s.log.Error(op+" failed", "err", err)
		writeError(w, http.StatusInternalServerError, fmt.Errorf("%s failed: %v", op, err))
	}
}

func decode(r *http.Request, v any) error {
	return json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(v)
}

func (s *Server) status(w http.ResponseWriter, r *http.Request) {
	st, err := s.agent.Status(r.Context())
	if err != nil {
		s.fail(w, "status", err)
		return
	}
	writeJSON(w, http.StatusOK, st)
}

func (s *Server) mount(w http.ResponseWriter, r *http.Request) {
	var req api.MountRequest
	if err := decode(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	pw := []byte(req.Password)
	req.Password = ""
	err := s.agent.Mount(r.Context(), req.Disk, pw)
	clear(pw)
	if err != nil {
		s.fail(w, "mount", err)
		return
	}
	writeJSON(w, http.StatusOK, struct{}{})
}

func (s *Server) startRun(w http.ResponseWriter, r *http.Request) {
	var req api.RunRequest
	if err := decode(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	id, err := s.agent.StartRun(r.Context(), req.Modules)
	if err != nil {
		s.fail(w, "run", err)
		return
	}
	writeJSON(w, http.StatusOK, api.RunStarted{ID: id})
}

func (s *Server) cancel(w http.ResponseWriter, r *http.Request) {
	if err := s.agent.Cancel(); err != nil {
		s.fail(w, "cancel", err)
		return
	}
	writeJSON(w, http.StatusOK, struct{}{})
}

func (s *Server) eject(w http.ResponseWriter, r *http.Request) {
	if err := s.agent.Eject(r.Context()); err != nil {
		s.fail(w, "eject", err)
		return
	}
	writeJSON(w, http.StatusOK, struct{}{})
}

func (s *Server) remind(w http.ResponseWriter, r *http.Request) {
	sent, err := s.agent.Remind(r.Context())
	if err != nil {
		s.fail(w, "remind", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"sent": sent})
}

func (s *Server) runs(w http.ResponseWriter, r *http.Request) {
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit <= 0 || limit > 1000 {
		limit = 50
	}
	runs, err := s.agent.Runs(r.Context(), limit)
	if err != nil {
		s.fail(w, "runs", err)
		return
	}
	writeJSON(w, http.StatusOK, runs)
}

func (s *Server) run(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	run, err := s.agent.Run(r.Context(), id)
	if err != nil {
		s.fail(w, "run", err)
		return
	}
	writeJSON(w, http.StatusOK, run)
}

func pathID(r *http.Request) (int64, error) {
	return strconv.ParseInt(r.PathValue("id"), 10, 64)
}

func (s *Server) calls(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	calls, err := s.agent.ResticCalls(r.Context(), id)
	if err != nil {
		s.fail(w, "calls", err)
		return
	}
	writeJSON(w, http.StatusOK, calls)
}

func (s *Server) call(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	c, err := s.agent.ResticCall(r.Context(), id)
	if err != nil {
		s.fail(w, "call", err)
		return
	}
	writeJSON(w, http.StatusOK, c)
}

func (s *Server) diskState(w http.ResponseWriter, r *http.Request) {
	st, err := s.agent.DiskState(r.Context(), r.PathValue("name"))
	if err != nil {
		s.fail(w, "disk state", err)
		return
	}
	writeJSON(w, http.StatusOK, st)
}

// events streams hub events as server-sent events.
func (s *Server) events(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	rc := http.NewResponseController(w)
	initial, ch := s.agent.Hub().Subscribe()
	defer s.agent.Hub().Unsubscribe(ch)
	for _, e := range initial {
		writeEvent(w, e)
	}
	if err := rc.Flush(); err != nil {
		return
	}
	// Pings let both proxies notice a closed browser connection.
	ping := time.NewTicker(25 * time.Second)
	defer ping.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-ping.C:
			fmt.Fprint(w, ": ping\n\n")
			if err := rc.Flush(); err != nil {
				return
			}
		case e := <-ch:
			writeEvent(w, e)
			if err := rc.Flush(); err != nil {
				return
			}
		}
	}
}

func writeEvent(w io.Writer, e Event) {
	data, _ := json.Marshal(e.Data)
	fmt.Fprintf(w, "event: %s\ndata: %s\n\n", e.Kind, data)
}
