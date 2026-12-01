package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"time"

	"github.com/coco-papiyon/ariadflow/internal/config"
	"github.com/coco-papiyon/ariadflow/internal/poller"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := command(ctx, os.Args[1:], os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func command(ctx context.Context, args []string, output, diagnostics io.Writer) (result error) {
	if len(args) == 0 || (args[0] != "check-config" && args[0] != "run") {
		return errors.New("usage: ariadflow check-config|run [-config poller.yaml]")
	}
	flags := flag.NewFlagSet(args[0], flag.ContinueOnError)
	flags.SetOutput(diagnostics)
	filename := flags.String("config", "poller.yaml", "path to the configuration file")
	var once *bool
	var recoveryDir *string
	if args[0] == "run" {
		once = flags.Bool("once", false, "open and verify the state database, then exit")
		recoveryDir = flags.String("recovery-data-dir", "", "existing data directory to use if the YAML file is invalid")
	}
	if err := flags.Parse(args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if flags.NArg() != 0 {
		return errors.New("unexpected positional arguments")
	}
	if args[0] == "check-config" {
		snapshot, err := config.Load(*filename)
		if err != nil {
			return err
		}
		report(output, diagnostics, snapshot)
		return nil
	}
	session, err := poller.Open(ctx, *filename, *recoveryDir)
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, session.Close()) }()
	var lastError string
	if session.StartupWarning != nil {
		lastError = session.StartupWarning.Error()
		fmt.Fprintln(diagnostics, "using saved configuration:", lastError)
	}
	report(output, diagnostics, session.Current())
	if *once {
		return nil
	}

	monitor := session.StartMonitor(ctx)
	defer monitor.Close()
	monitor.Step(session.Current(), time.Now())
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case observation := <-monitor.Results():
			if monitor.Finish(observation) {
				if observation.Err != nil {
					fmt.Fprintf(diagnostics, "poll %s: %v\n", observation.Repository, observation.Err)
				} else {
					fmt.Fprintf(output, "poll %s: %d targets, %d queued\n", observation.Repository, observation.Targets, observation.Queued)
					for _, warning := range observation.Warnings {
						fmt.Fprintf(diagnostics, "poll %s: %s\n", observation.Repository, warning)
					}
				}
			}
			monitor.Step(session.Current(), time.Now())
		case <-ticker.C:
			changed, err := session.Reload(ctx)
			if err != nil {
				if err.Error() != lastError {
					lastError = err.Error()
					fmt.Fprintln(diagnostics, "keeping current configuration:", lastError)
				}
				monitor.Step(session.Current(), time.Now())
				continue
			}
			if changed || lastError != "" {
				report(output, diagnostics, session.Current())
			}
			lastError = ""
			monitor.Step(session.Current(), time.Now())
		}
	}
}

func report(output, diagnostics io.Writer, snapshot *config.Snapshot) {
	fmt.Fprintf(output, "configuration %s, %d repositories\n", snapshot.Revision, len(snapshot.Config.Repositories))
	for _, warning := range snapshot.Warnings {
		fmt.Fprintln(diagnostics, "warning:", warning)
	}
}
