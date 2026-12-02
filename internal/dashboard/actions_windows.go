package dashboard

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/coco-papiyon/ariadflow/internal/config"
	"github.com/coco-papiyon/ariadflow/internal/poller"
	"github.com/coco-papiyon/ariadflow/internal/store"
)

func (d *dashboard) action(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	r = r.WithContext(ctx)
	form := r.PostForm
	op, id, request := form.Get("action"), form.Get("id"), form.Get("request")
	snapshot := d.session.Current()
	if op == "enqueue" || op == "approve" || op == "rerun" {
		if !poller.ValidRequestID(request) {
			d.fail(w, r, 400, errors.New("操作 ID を取得できません。ページを再読み込みしてください"))
			return
		}
		if form.Get("revision") != snapshot.Revision {
			d.fail(w, r, 409, poller.ErrConfigConflict)
			return
		}
	}
	var next string
	var err error
	switch op {
	case "enqueue", "approve":
		var repo config.Repository
		var target store.TargetSnapshot
		repo, target, err = d.findTarget(r, form.Get("repo"), form.Get("node"))
		if err != nil {
			d.lookupError(w, r, err)
			return
		}
		if target.Availability != "available" || (op == "approve" && (target.Kind != config.Issue || target.State != "open")) {
			d.fail(w, r, 409, errors.New("この対象の現在の状態では操作できません"))
			return
		}
		if op == "approve" {
			_, err = d.operator.Approve(ctx, snapshot, repo.ID, target.Number, request, target.ID)
			next = withNotice(targetURL(repo.ID, target.ID), "approved")
		} else {
			id, err = d.operator.Enqueue(ctx, snapshot, repo.ID, target.Kind, target.Number, form.Get("workflow"), request, target.ID)
			next = withNotice(runURL(id), "enqueued")
		}
	case "retry-effects", "resolve-effects":
		if id == "" {
			d.lookupError(w, r, errNotFound)
			return
		}
		batches, e := d.db.Effects(ctx, id)
		if e != nil {
			d.lookupError(w, r, e)
			return
		}
		var batch store.EffectBatch
		for _, candidate := range batches {
			if candidate.ID == id {
				batch = candidate
				break
			}
		}
		repo, registered := repository(snapshot, batch.Repository)
		if batch.ID == "" || !registered || repo.GitHub != batch.GitHub {
			d.lookupError(w, r, errNotFound)
			return
		}
		err = d.db.RetryEffects(ctx, id, op == "resolve-effects")
		if batch.RunID != "" {
			next = withNotice(runURL(batch.RunID), "saved")
		} else {
			next = targetURL(batch.Repository, batch.Target)
		}
	case "cancel", "stop", "resolve", "rerun", "resolve-codex":
		run, e := d.findRun(r, id)
		if e != nil {
			d.lookupError(w, r, e)
			return
		}
		if _, ok := repository(snapshot, run.Repository); !ok {
			d.lookupError(w, r, errNotFound)
			return
		}
		next = withNotice(runURL(run.RequestID), "saved")
		switch op {
		case "cancel":
			err = d.db.CancelRequest(ctx, store.Request{ID: run.RequestID}, "cancelled by operator")
		case "stop", "resolve":
			err = d.db.ChangeRun(ctx, run.RunID, op)
		case "rerun":
			id, err = d.operator.Rerun(ctx, snapshot, run.RequestID, request)
			next = withNotice(runURL(id), "enqueued")
		case "resolve-codex":
			err = d.db.CodexWaitTransition(ctx, run.RunID, "dismissed", "operator released the Codex wait")
		}
	default:
		d.fail(w, r, 400, errors.New("操作が指定されていません"))
		return
	}
	if err != nil {
		d.fail(w, r, 409, err)
		return
	}
	http.Redirect(w, r, next, http.StatusSeeOther)
}
