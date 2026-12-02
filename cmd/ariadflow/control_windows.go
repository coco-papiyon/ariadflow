package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"path/filepath"
	"regexp"
	"time"

	"github.com/coco-papiyon/ariadflow/internal/config"
	"github.com/coco-papiyon/ariadflow/internal/github"
	"github.com/coco-papiyon/ariadflow/internal/poller"
	"github.com/coco-papiyon/ariadflow/internal/store"
)

var requestIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,99}$`)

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
	if requestID != "" && !requestIDPattern.MatchString(requestID) {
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
		return approve(ctx, db, snapshot, repo, number, requestID, output)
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
		entries, err := db.QueueEntries(ctx, id)
		if err != nil {
			return err
		}
		if len(entries) != 1 || entries[0].TargetNumber == 0 {
			return errors.New("saved request or target number is unavailable")
		}
		e := entries[0]
		if e.RunState == "running" || e.NeedsConfirmation || e.RequestState == "queued" {
			return errors.New("finish or resolve the previous request before rerunning it")
		}
		repo, kind, number, workflow = e.Repository, e.TargetKind, e.TargetNumber, e.Workflow
		return enqueue(ctx, db, snapshot, repo, kind, number, workflow, requestID, e.Target, output)
	default:
		return enqueue(ctx, db, snapshot, repo, kind, number, workflow, requestID, "", output)
	}
}

func approve(ctx context.Context, db *store.Store, snapshot *config.Snapshot, repoID string, number int, requestID string, output io.Writer) error {
	for _, repo := range snapshot.Config.Repositories {
		if repo.ID != repoID {
			continue
		}
		if repo.DesignApproval == nil {
			return errors.New("design_approval is not configured for this repository")
		}
		if p := repo.DesignApproval.AuthProfile; p != "" {
			repo.AuthProfile = p
		}
		target, _, err := github.New().Lookup(ctx, repo, config.Issue, number, nil)
		if err != nil {
			return err
		}
		if target.State != "open" {
			return errors.New("the Issue is closed")
		}
		if requestID == "" {
			requestID = rand.Text()
		}
		plan := store.EffectPlan{ID: "approval-" + requestID, GitHub: repo.GitHub, Profile: repo.AuthProfile,
			Specs: poller.EffectSteps(target.ID, config.Issue, repo.DesignApproval.Changes)}
		if err := db.SaveApproval(ctx, plan, repo.ID, target.ID, snapshot.Revision); err != nil {
			return err
		}
		_, err = fmt.Fprintln(output, plan.ID)
		return err
	}
	return errors.New("repository is not registered")
}

func enqueue(ctx context.Context, db *store.Store, snapshot *config.Snapshot, repoID, kind string, number int,
	workflow, requestID, expectedTarget string, output io.Writer) error {
	for _, repo := range snapshot.Config.Repositories {
		if repo.ID != repoID {
			continue
		}
		if _, ok := repo.Workflows[workflow]; !ok {
			return errors.New("workflow is not registered for this repository")
		}
		target, _, err := github.New().Lookup(ctx, repo, kind, number, nil)
		if err != nil {
			return err
		}
		if expectedTarget != "" && target.ID != expectedTarget {
			return errors.New("the saved GitHub target identity changed")
		}
		id, err := db.Enqueue(ctx, requestID, repoID, workflow, snapshot.Revision, target)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(output, id)
		return err
	}
	return errors.New("repository is not registered")
}
