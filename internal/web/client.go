package web

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"time"

	"dioskuri/internal/api"
	"dioskuri/internal/history"
)

// Client talks to the agent over its Unix socket.
type Client struct {
	http *http.Client
}

// NewClient connects to the agent socket at path.
func NewClient(path string) *Client {
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", path)
		},
	}
	return &Client{http: &http.Client{Transport: tr}}
}

// AgentError is an error message returned by the agent.
type AgentError struct {
	Status int
	Msg    string
}

func (e *AgentError) Error() string { return e.Msg }

func (c *Client) do(ctx context.Context, method, path string, body, out any) error {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://agent"+path, rd)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("agent unreachable: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		var e api.Error
		json.NewDecoder(resp.Body).Decode(&e)
		if e.Error == "" {
			e.Error = resp.Status
		}
		return &AgentError{Status: resp.StatusCode, Msg: e.Error}
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

func (c *Client) Status(ctx context.Context) (api.Status, error) {
	var st api.Status
	err := c.do(ctx, http.MethodGet, "/status", nil, &st)
	return st, err
}

func (c *Client) Mount(ctx context.Context, disk, password string) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	return c.do(ctx, http.MethodPost, "/mount", api.MountRequest{Disk: disk, Password: password}, nil)
}

func (c *Client) StartRun(ctx context.Context, modules []string) (int64, error) {
	var out api.RunStarted
	err := c.do(ctx, http.MethodPost, "/run", api.RunRequest{Modules: modules}, &out)
	return out.ID, err
}

func (c *Client) Cancel(ctx context.Context) error {
	return c.do(ctx, http.MethodPost, "/cancel", nil, nil)
}

func (c *Client) Eject(ctx context.Context) error {
	return c.do(ctx, http.MethodPost, "/eject", nil, nil)
}

func (c *Client) Remind(ctx context.Context) (bool, error) {
	var out map[string]bool
	err := c.do(ctx, http.MethodPost, "/remind", nil, &out)
	return out["sent"], err
}

func (c *Client) Runs(ctx context.Context, limit int) ([]history.Run, error) {
	var runs []history.Run
	err := c.do(ctx, http.MethodGet, fmt.Sprintf("/runs?limit=%d", limit), nil, &runs)
	return runs, err
}

func (c *Client) Run(ctx context.Context, id int64) (history.Run, error) {
	var run history.Run
	err := c.do(ctx, http.MethodGet, fmt.Sprintf("/runs/%d", id), nil, &run)
	return run, err
}

func (c *Client) ResticCalls(ctx context.Context, runID int64) ([]history.ResticCall, error) {
	var calls []history.ResticCall
	err := c.do(ctx, http.MethodGet, fmt.Sprintf("/runs/%d/calls", runID), nil, &calls)
	return calls, err
}

func (c *Client) ResticCall(ctx context.Context, id int64) (history.ResticCall, error) {
	var call history.ResticCall
	err := c.do(ctx, http.MethodGet, fmt.Sprintf("/calls/%d", id), nil, &call)
	return call, err
}

func (c *Client) DiskState(ctx context.Context, disk string) (history.RepoState, error) {
	var st history.RepoState
	err := c.do(ctx, http.MethodGet, "/disks/"+url.PathEscape(disk)+"/state", nil, &st)
	return st, err
}

// Events opens the agent's event stream.
func (c *Client) Events(ctx context.Context) (io.ReadCloser, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://agent/events", nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, errors.New(resp.Status)
	}
	return resp.Body, nil
}
