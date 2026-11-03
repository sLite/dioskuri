package execx

import (
	"context"
	"io"
	"strings"
	"sync"
)

// Fake records commands and answers them with Handler. It is used in tests.
type Fake struct {
	mu      sync.Mutex
	Calls   []Cmd
	Stdins  []string
	Handler func(c Cmd) (Result, error)
}

func (f *Fake) Run(ctx context.Context, c Cmd) (Result, error) {
	stdin := ""
	if c.Stdin != nil {
		b, _ := io.ReadAll(c.Stdin)
		stdin = string(b)
	}
	f.mu.Lock()
	f.Calls = append(f.Calls, c)
	f.Stdins = append(f.Stdins, stdin)
	h := f.Handler
	f.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return Result{ExitCode: -1}, err
	}
	if h == nil {
		return Result{}, nil
	}
	res, err := h(c)
	if c.OnStderrLine != nil {
		for _, line := range strings.Split(strings.TrimRight(string(res.Stderr), "\n"), "\n") {
			if line != "" {
				c.OnStderrLine(line)
			}
		}
	}
	if c.OnStdoutLine != nil {
		for _, line := range strings.Split(strings.TrimRight(string(res.Stdout), "\n"), "\n") {
			if line != "" {
				c.OnStdoutLine(line)
			}
		}
		res.Stdout = nil
	}
	return res, err
}

// Commands returns each recorded call as "path arg1 arg2 ...".
func (f *Fake) Commands() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, len(f.Calls))
	for i, c := range f.Calls {
		out[i] = c.String()
	}
	return out
}
