package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"time"

	"github.com/coco-papiyon/ariadflow/internal/initializer"
)

func initCommand(ctx context.Context, args []string, output, diagnostics io.Writer) error {
	flags := flag.NewFlagSet("init", flag.ContinueOnError)
	flags.SetOutput(diagnostics)
	var opt initializer.Options
	flags.StringVar(&opt.Checkout, "checkout", ".", "local registered checkout to inspect")
	flags.StringVar(&opt.Repository, "repo", "", "expected GitHub owner/name; inferred from origin when omitted")
	flags.StringVar(&opt.ID, "id", "", "Poller repository ID; defaults to the repository name")
	flags.StringVar(&opt.AuthProfile, "auth-profile", "default", "GitHub CLI profile to use for read-only checks")
	flags.StringVar(&opt.CodexProfile, "codex-profile", "default", "Codex execution profile to propose for standard workflows")
	flags.BoolVar(&opt.AutoResume, "codex-auto-resume", false, "propose Codex automatic resume for standard workflows")
	flags.BoolVar(&opt.Offline, "offline", false, "skip Codex and GitHub access; generate and validate the standard proposal locally")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if flags.NArg() != 0 {
		return errors.New("unexpected positional arguments")
	}
	ctx, cancel := context.WithTimeout(ctx, 7*time.Minute)
	defer cancel()
	dir, err := initializer.Run(ctx, opt, output)
	if dir != "" {
		fmt.Fprintln(output, "初期化の出力先", dir)
	}
	return err
}
