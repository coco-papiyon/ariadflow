package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"os"
	"path/filepath"

	"github.com/coco-papiyon/ariadflow/internal/codex"
)

// The standard Conductor scripts invoke this subprocess inside the run's job.
func codexTurn(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	flags := flag.NewFlagSet("codex-turn", flag.ContinueOnError)
	flags.SetOutput(stderr)
	profile := flags.String("profile", "default", "Codex execution profile")
	cwd := flags.String("cwd", "", "working directory")
	sandbox := flags.String("sandbox", "read-only", "read-only or workspace-write")
	prompt := flags.String("prompt-file", "", "prompt file")
	schema := flags.String("schema", "", "decision JSON schema")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 || !filepath.IsAbs(*cwd) || *prompt == "" || *schema == "" ||
		(*sandbox != "read-only" && *sandbox != "workspace-write") {
		return errors.New("codex-turn requires an absolute working directory, prompt file, schema and supported sandbox")
	}
	input, err := os.ReadFile(*prompt)
	if err != nil {
		return err
	}
	contract, err := os.ReadFile(*schema)
	if err != nil {
		return err
	}
	if !json.Valid(contract) {
		return errors.New("invalid Codex decision schema")
	}
	result, err := (codex.Client{}).Turn(ctx, *profile, *cwd, *sandbox, string(input), json.RawMessage(contract))
	if err != nil {
		return err
	}
	return json.NewEncoder(stdout).Encode(result)
}
