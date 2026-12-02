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
	"github.com/coco-papiyon/ariadflow/internal/dashboard"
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
	if len(args) > 0 {
		switch args[0] {
		case "init":
			return initCommand(ctx, args[1:], output, diagnostics)
		case "codex-turn":
			return codexTurn(ctx, args[1:], output, diagnostics)
		case "queue", "enqueue", "rerun", "cancel", "stop", "resolve", "approve", "effects", "retry-effects", "resolve-effects", "codex-usage", "resolve-codex":
			return controlCommand(ctx, args, output, diagnostics)
		}
	}
	if len(args) == 0 || (args[0] != "check-config" && args[0] != "run") {
		return errors.New("usage: ariadflow init|check-config|run|queue|enqueue|rerun|cancel|stop|resolve|approve|effects|retry-effects|resolve-effects|codex-usage|resolve-codex (use <command> -h for options)")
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
	web, err := dashboard.Start(session)
	if err != nil {
		return fmt.Errorf("start dashboard: %w", err)
	}
	defer web.Close()
	fmt.Fprintln(output, "dashboard", web.Address)

	monitor := session.StartMonitor(ctx)
	defer monitor.Close()
	dispatch, err := session.StartDispatcher(ctx)
	if err != nil {
		return err
	}
	defer dispatch.Close()
	effects := session.StartEffects(ctx)
	defer effects.Close()
	quota := session.StartQuota(ctx)
	defer quota.Close()
	step := func() {
		if wakeups, err := session.PollWakeups(ctx); err != nil {
			fmt.Fprintf(diagnostics, "poll wakeup: %v\n", err)
		} else {
			for _, repo := range wakeups {
				monitor.Request(repo)
			}
		}
		monitor.Step(session.Current(), time.Now())
		if err := dispatch.Step(session.Current()); err != nil {
			fmt.Fprintf(diagnostics, "queue: %v\n", err)
		}
		if err := effects.Step(); err != nil {
			fmt.Fprintf(diagnostics, "effects: %v\n", err)
		}
		if err := quota.Step(session.Current(), time.Now()); err != nil {
			fmt.Fprintf(diagnostics, "Codex usage: %v\n", err)
		}
	}
	step()
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case err := <-web.Errors:
			return fmt.Errorf("dashboard: %w", err)
		case probe := <-quota.Results():
			count, err := quota.Finish(session.Current(), probe)
			if err != nil {
				fmt.Fprintf(diagnostics, "Codex profile %s: %v\n", probe.Profile, err)
			}
			if count > 0 {
				fmt.Fprintf(output, "Codex profile %s: %d resumes queued\n", probe.Profile, count)
			}
			step()
		case effectErr := <-effects.Results():
			effects.Finish(effectErr)
			if effectErr != nil {
				fmt.Fprintf(diagnostics, "effects: %v\n", effectErr)
			}
			step()
		case execution := <-dispatch.Results():
			dispatch.Finish(execution)
			if execution.Err != nil {
				fmt.Fprintf(diagnostics, "request %s: %v\n", execution.RequestID, execution.Err)
			} else if execution.RunID != "" {
				fmt.Fprintf(output, "recorded run %s for request %s\n", execution.RunID, execution.RequestID)
			}
			step()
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
			step()
		case <-ticker.C:
			changed, err := session.Reload(ctx)
			if err != nil {
				if err.Error() != lastError {
					lastError = err.Error()
					fmt.Fprintln(diagnostics, "keeping current configuration:", lastError)
				}
				step()
				continue
			}
			if changed || lastError != "" {
				report(output, diagnostics, session.Current())
			}
			lastError = ""
			step()
		}
	}
}

func report(output, diagnostics io.Writer, snapshot *config.Snapshot) {
	fmt.Fprintf(output, "configuration %s, %d repositories\n", snapshot.Revision, len(snapshot.Config.Repositories))
	for _, warning := range snapshot.Warnings {
		fmt.Fprintln(diagnostics, "warning:", warning)
	}
}
