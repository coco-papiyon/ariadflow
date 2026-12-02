package runner

import (
	"context"
	"crypto/rand"
	"errors"
	"path/filepath"
)

func PrivateScratch(parent, prefix string) (string, error) {
	path := filepath.Join(parent, prefix+rand.Text())
	return path, privateDirectory(path)
}

type ToolResult struct {
	Code   int
	Output []byte
}

// Tool uses the same Windows job and bounded output as workflow execution.
func Tool(ctx context.Context, exe, dir, input string, args []string, extra ...string) (ToolResult, error) {
	p, err := processInput(ctx, exe, dir, args, environment(extra...), 4<<20, input)
	if err != nil {
		return ToolResult{}, err
	}
	if p.exitCode == nil || p.truncated {
		return ToolResult{}, errors.New("tool returned incomplete output")
	}
	return ToolResult{Code: *p.exitCode, Output: p.stdout}, nil
}
