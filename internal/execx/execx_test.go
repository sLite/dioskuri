package execx

import (
	"context"
	"slices"
	"testing"
)

func TestOSRunnerStreamsStderrLines(t *testing.T) {
	var lines []string
	res, err := OS{}.Run(context.Background(), Cmd{
		Path:         "/usr/bin/sh",
		Args:         []string{"-c", "printf 'a\\nb\\npartial' >&2; echo out"},
		OnStderrLine: func(l string) { lines = append(lines, l) },
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(lines, []string{"a", "b", "partial"}) {
		t.Errorf("lines = %q", lines)
	}
	if string(res.Stderr) != "a\nb\npartial" || string(res.Stdout) != "out\n" {
		t.Errorf("result = %q / %q", res.Stderr, res.Stdout)
	}
}
