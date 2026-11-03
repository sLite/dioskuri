// Package execx runs external commands behind an interface so callers can be
// tested with a fake runner.
package execx

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"
)

// Cmd describes one command invocation.
type Cmd struct {
	Path  string
	Args  []string
	Dir   string
	Env   []string
	Stdin io.Reader
	// ExtraFiles become fd 3, 4, ... in the child.
	ExtraFiles []*os.File
	// OnStdoutLine, if set, receives each stdout line; Result.Stdout stays empty.
	OnStdoutLine func(string)
	// OnStderrLine, if set, also receives each stderr line. It may run
	// concurrently with OnStdoutLine. Result.Stderr still holds the tail.
	OnStderrLine func(string)
}

// String renders the command for logs. Arguments never contain secrets.
func (c Cmd) String() string {
	return strings.TrimSpace(c.Path + " " + strings.Join(c.Args, " "))
}

// Result holds the captured output of a finished command.
type Result struct {
	Stdout   []byte
	Stderr   []byte
	ExitCode int
}

// ExitError reports a command that ran but exited non-zero.
type ExitError struct {
	Cmd    string
	Code   int
	Stderr string
}

func (e *ExitError) Error() string {
	msg := lastLines(e.Stderr, 5)
	if msg == "" {
		return fmt.Sprintf("%s: exit status %d", e.Cmd, e.Code)
	}
	return fmt.Sprintf("%s: exit status %d: %s", e.Cmd, e.Code, msg)
}

// ExitCode returns the exit code of err if it is an ExitError, else -1.
func ExitCode(err error) int {
	var ee *ExitError
	if errors.As(err, &ee) {
		return ee.Code
	}
	return -1
}

// Runner executes commands.
type Runner interface {
	Run(ctx context.Context, c Cmd) (Result, error)
}

// OS runs commands on the local system.
type OS struct {
	Log *slog.Logger
	// BaseEnv replaces the inherited environment.
	BaseEnv []string
}

// DefaultEnv is a minimal environment for commands run by the agent.
var DefaultEnv = []string{
	"PATH=/usr/sbin:/usr/bin:/sbin:/bin",
	"LANG=C.UTF-8",
	"HOME=/var/lib/dioskuri",
}

// maxOutput caps how much of each stream is kept, as a safety limit; normal
// commands stay far below it.
const maxOutput = 64 << 20

func (o OS) Run(ctx context.Context, c Cmd) (Result, error) {
	log := o.Log
	if log == nil {
		log = slog.Default()
	}
	cmd := exec.CommandContext(ctx, c.Path, c.Args...)
	cmd.Dir = c.Dir
	env := o.BaseEnv
	if env == nil {
		env = DefaultEnv
	}
	cmd.Env = append(append([]string{}, env...), c.Env...)
	cmd.Stdin = c.Stdin
	cmd.ExtraFiles = c.ExtraFiles
	// Interrupt first so restic can release its lock, then kill.
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGINT) }
	cmd.WaitDelay = 30 * time.Second

	stderr := &capBuffer{max: maxOutput}
	cmd.Stderr = stderr
	var lines *lineWriter
	if c.OnStderrLine != nil {
		lines = &lineWriter{fn: c.OnStderrLine}
		cmd.Stderr = io.MultiWriter(stderr, lines)
	}
	stdout := &capBuffer{max: maxOutput}
	var pipe io.ReadCloser
	if c.OnStdoutLine != nil {
		p, err := cmd.StdoutPipe()
		if err != nil {
			return Result{}, err
		}
		pipe = p
	} else {
		cmd.Stdout = stdout
	}

	log.Debug("exec", "cmd", c.String(), "dir", c.Dir)
	start := time.Now()
	if err := cmd.Start(); err != nil {
		return Result{ExitCode: -1}, fmt.Errorf("%s: %w", c.Path, err)
	}
	if pipe != nil {
		r := bufio.NewReaderSize(pipe, 1<<20)
		for {
			line, err := r.ReadString('\n')
			if line != "" {
				c.OnStdoutLine(strings.TrimRight(line, "\r\n"))
			}
			if err != nil {
				break
			}
		}
	}
	err := cmd.Wait()
	if lines != nil {
		lines.flush()
	}
	res := Result{Stdout: stdout.Bytes(), Stderr: stderr.Bytes(), ExitCode: cmd.ProcessState.ExitCode()}
	log.Debug("exec done", "cmd", c.Path, "exit", res.ExitCode, "duration", time.Since(start).Round(time.Millisecond))
	if err != nil {
		if ctx.Err() != nil {
			return res, fmt.Errorf("%s: %w", c.Path, ctx.Err())
		}
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return res, &ExitError{Cmd: c.Path, Code: res.ExitCode, Stderr: string(res.Stderr)}
		}
		return res, fmt.Errorf("%s: %w", c.Path, err)
	}
	return res, nil
}

// lineWriter calls fn for every complete line written to it.
type lineWriter struct {
	fn  func(string)
	buf []byte
}

func (l *lineWriter) Write(p []byte) (int, error) {
	l.buf = append(l.buf, p...)
	for {
		i := bytes.IndexByte(l.buf, '\n')
		if i < 0 {
			break
		}
		l.fn(strings.TrimRight(string(l.buf[:i]), "\r"))
		l.buf = l.buf[i+1:]
	}
	return len(p), nil
}

func (l *lineWriter) flush() {
	if len(l.buf) > 0 {
		l.fn(string(l.buf))
		l.buf = nil
	}
}

// capBuffer keeps everything written up to max bytes and then notes how much
// was dropped.
type capBuffer struct {
	buf     []byte
	max     int
	dropped int
}

func (c *capBuffer) Write(p []byte) (int, error) {
	room := c.max - len(c.buf)
	if room >= len(p) {
		c.buf = append(c.buf, p...)
	} else {
		c.buf = append(c.buf, p[:max(room, 0)]...)
		c.dropped += len(p) - max(room, 0)
	}
	return len(p), nil
}

func (c *capBuffer) Bytes() []byte {
	if c.dropped == 0 {
		return c.buf
	}
	return append(append([]byte{}, c.buf...), fmt.Sprintf("\n[dioskuri: output truncated, %d more bytes dropped]\n", c.dropped)...)
}

func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.TrimSpace(strings.Join(lines, " | "))
}
