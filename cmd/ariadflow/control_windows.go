package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"path/filepath"
	"time"

	"github.com/coco-papiyon/ariadflow/internal/config"
	"github.com/coco-papiyon/ariadflow/internal/poller"
	"github.com/coco-papiyon/ariadflow/internal/store"
)

func controlCommand(parent context.Context, args []string, output, diagnostics io.Writer) (result error) {
	flags := flag.NewFlagSet(args[0], flag.ContinueOnError)
	flags.SetOutput(diagnostics)
	filename := flags.String("config", "poller.yaml", "path to the configuration file")
	recovery := flags.String("recovery-data-dir", "", "explicit existing data directory for queue control")
	var id, repo, kind, workflow, requestID string
	var number int
	operation := args[0]
	if operation != "enqueue" && operation != "approve" {
		flags.StringVar(&id, "id", "", "request or run ID")
	}
	switch args[0] {
	case "approve":
		flags.StringVar(&repo, "repo", "", "repository ID")
		flags.IntVar(&number, "number", 0, "Issue number")
		flags.StringVar(&requestID, "request-id", "", "optional retry-safe approval ID")
	case "enqueue":
		flags.StringVar(&repo, "repo", "", "repository ID")
		flags.StringVar(&kind, "kind", "issue", "issue or pull_request")
		flags.StringVar(&workflow, "workflow", "", "registered workflow ID")
		flags.IntVar(&number, "number", 0, "Issue or PR number")
		fallthrough
	case "rerun":
		flags.StringVar(&requestID, "request-id", "", "optional retry-safe ID for the manual request")
	}
	if err := flags.Parse(args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if flags.NArg() != 0 || (id == "" && operation != "queue" && operation != "enqueue" && operation != "approve" && operation != "effects" && operation != "codex-usage") {
		return errors.New("supply the request or run ID with -id")
	}
	if requestID != "" && !poller.ValidRequestID(requestID) {
		return errors.New("invalid request ID")
	}
	if args[0] == "enqueue" && (repo == "" || workflow == "" || number <= 0 ||
		(kind != config.Issue && kind != config.PullRequest)) {
		return errors.New("enqueue requires -repo, -workflow, -number and a valid -kind")
	}
	if operation == "approve" && (repo == "" || number <= 0) {
		return errors.New("approve requires -repo and -number")
	}
	ctx, cancel := context.WithTimeout(parent, 2*time.Minute)
	defer cancel()
	path, err := filepath.Abs(*filename)
	if err != nil {
		return err
	}
	candidate, err := config.Load(path)
	dataDir := *recovery
	if dataDir == "" && candidate != nil {
		dataDir = candidate.Config.DataDir
	} else if dataDir == "" {
		return fmt.Errorf("load configuration or supply -recovery-data-dir: %w", err)
	}
	dataDir, err = filepath.Abs(dataDir)
	if err != nil {
		return err
	}
	db, err := store.OpenControl(ctx, dataDir)
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, db.Close()) }()
	snapshot, err := db.Active(ctx, path)
	if err != nil {
		return err
	}
	operator := poller.NewOperator(db)
	switch args[0] {
	case "resolve-codex":
		return db.CodexWaitTransition(ctx, id, "dismissed", "operator released the Codex wait")
	case "codex-usage":
		profiles, err := db.CodexSchedules(ctx)
		if err != nil {
			return err
		}
		usage, err := db.CodexUsage(ctx)
		if err != nil {
			return err
		}
		waits, err := db.CodexWaits(ctx)
		if err != nil {
			return err
		}
		for i := range waits {
			waits[i].Limit.Account = ""
		}
		encoder := json.NewEncoder(output)
		encoder.SetIndent("", "  ")
		return encoder.Encode(map[string]any{"profiles": profiles, "usage": usage, "waits": waits})
	case "approve":
		return printOperation(output, func() (string, error) { return operator.Approve(ctx, snapshot, repo, number, requestID, "") })
	case "effects":
		batches, err := db.Effects(ctx, id)
		if err != nil {
			return err
		}
		if id != "" && len(batches) == 0 {
			return errors.New("no effect with this batch or run ID")
		}
		encoder := json.NewEncoder(output)
		encoder.SetIndent("", "  ")
		return encoder.Encode(batches)
	case "retry-effects", "resolve-effects":
		return db.RetryEffects(ctx, id, operation == "resolve-effects")
	case "queue":
		entries, err := db.QueueEntries(ctx, id)
		if err != nil {
			return err
		}
		if id != "" && len(entries) == 0 {
			return errors.New("no request or run with this ID")
		}
		encoder := json.NewEncoder(output)
		encoder.SetIndent("", "  ")
		return encoder.Encode(entries)
	case "cancel":
		return db.CancelRequest(ctx, store.Request{ID: id}, "cancelled by operator")
	case "stop", "resolve":
		return db.ChangeRun(ctx, id, args[0])
	case "rerun":
		return printOperation(output, func() (string, error) { return operator.Rerun(ctx, snapshot, id, requestID) })
	default:
		return printOperation(output, func() (string, error) {
			return operator.Enqueue(ctx, snapshot, repo, kind, number, workflow, requestID, "")
		})
	}
}

func printOperation(output io.Writer, operation func() (string, error)) error {
	id, err := operation()
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(output, id)
	return err
}
