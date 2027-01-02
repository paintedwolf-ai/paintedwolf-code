package worker

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/recordcommits"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/session/resultdecisions"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/workerops"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/pkg/literaljson"
)

// ResultDecisionRows applies inserts into landings, rejections and shelvings.
// A commit records what is asked. The act runs once the command has ended, so a
// landing never changes project files under a running command, and its row says
// what became of it. An act that was interrupted is never repeated.
type ResultDecisionRows struct {
	Store   *resultdecisions.Store
	Merge   *MergeService
	Results *workerops.Service
}

var (
	_ recordcommits.Service  = (*ResultDecisionRows)(nil)
	_ recordcommits.Preparer = (*ResultDecisionRows)(nil)
)

// decisionOperation is what the relation's rows do to a result.
func decisionOperation(relation recordrelations.Name) workerstate.Operation {
	switch relation {
	case recordrelations.Landings:
		return workerstate.OpPromote
	case recordrelations.Rejections:
		return workerstate.OpReject
	default:
		return workerstate.OpShelve
	}
}

// Prepare reads each decision and checks that the result takes it now.
func (d *ResultDecisionRows) Prepare(ctx context.Context, c recordcommits.Commit, requests []recordrelations.WriteRequest) ([]json.RawMessage, error) {
	out := make([]json.RawMessage, len(requests))
	for i, r := range requests {
		request, err := decisionRequest(r)
		if err != nil {
			return nil, rowRefusal(r, err)
		}
		ref, unlock, err := d.Results.Result(ctx, sessionCoordinator(c.SessionID), request.ResultID, decisionOperation(r.Relation))
		if err != nil {
			return nil, rowRefusal(r, ToolRejectFromError(ctx, string(r.Relation), "", "", err, request.ResultID))
		}
		request.Files, err = d.authoredFiles(ctx, c.SessionID, ref.JobID, r.Relation, request)
		unlock()
		if err != nil {
			return nil, err
		}
		if out[i], err = literaljson.Marshal(request); err != nil {
			return nil, fmt.Errorf("encode the decision on a result: %w", err)
		}
	}
	return out, nil
}

// authoredFiles are the files whose landing text the coordinator wrote. A
// landing that cannot be planned yet names none and says why when it is tried.
func (d *ResultDecisionRows) authoredFiles(ctx context.Context, sessionID, jobID string, relation recordrelations.Name, request resultdecisions.Request) ([]recordcommits.ActFile, error) {
	if relation != recordrelations.Landings {
		return nil, nil
	}
	resolutions, err := landingResolutions(request)
	if err != nil || len(resolutions) == 0 {
		return nil, err
	}
	authored, err := d.Merge.AuthoredResolutions(ctx, sessionID, jobID, api.PromoteOverlayInput{Detail: PromoteDetailHunks, Resolutions: resolutions})
	if err != nil {
		slog.InfoContext(ctx, "the text of a landing is not stated before it is tried", "job_id", jobID, "error", err)
		return nil, ctx.Err()
	}
	return actFiles(authored), nil
}

func actFiles(authored []AuthoredResolution) []recordcommits.ActFile {
	var out []recordcommits.ActFile
	for _, file := range authored {
		change := &recordcommits.ContentChange{Before: file.Before.Bytes, Exists: file.Before.Exists, After: file.After}
		if file.Before.Size > int64(len(file.Before.Bytes)) {
			change.Size, change.SHA256 = file.Before.Size, file.Before.SHA256
		}
		out = append(out, recordcommits.ActFile{Path: file.Path, Write: true, Change: change})
	}
	return out
}

// sameFiles reports whether the files are still the ones that the row stated.
func sameFiles(stated, now []recordcommits.ActFile) bool {
	return slices.EqualFunc(stated, now, func(a, b recordcommits.ActFile) bool {
		return a.Path == b.Path && a.Change != nil && a.Change.Exists == b.Change.Exists &&
			a.Change.Size == b.Change.Size && a.Change.SHA256 == b.Change.SHA256 &&
			bytes.Equal(a.Change.Before, b.Change.Before) && bytes.Equal(a.Change.After, b.Change.After)
	})
}

func decisionRequest(r recordrelations.WriteRequest) (resultdecisions.Request, error) {
	out := resultdecisions.Request{}
	for column, to := range map[string]func(string){
		"overlay_id":    func(v string) { out.ResultID = strings.TrimSpace(v) },
		"reason":        func(v string) { out.Reason = strings.TrimSpace(v) },
		"resolutions":   func(v string) { out.Resolutions = json.RawMessage(v) },
		"dropped_paths": func(v string) { out.DroppedPaths = json.RawMessage(v) },
	} {
		if r.Values[column] == nil {
			continue
		}
		text, err := workerRowText(r, column)
		if err != nil {
			return out, err
		}
		to(text)
	}
	if out.ResultID == "" {
		return out, workerrecords.ErrResultNotFound
	}
	if r.Relation == recordrelations.Shelvings && out.Reason == "" {
		return out, columnRefused("reason", "required")
	}
	if _, err := landingResolutions(out); err != nil {
		return out, err
	}
	return out, nil
}

// landingResolutions are the choices for single paths. A dropped folder applies
// to every changed file below it.
func landingResolutions(request resultdecisions.Request) ([]api.WorkerPromoteResolution, error) {
	var resolutions []api.WorkerPromoteResolution
	if err := decisionJSON("resolutions", request.Resolutions, &resolutions); err != nil {
		return nil, err
	}
	var dropped []string
	if err := decisionJSON("dropped_paths", request.DroppedPaths, &dropped); err != nil {
		return nil, err
	}
	for _, path := range dropped {
		resolutions = append(resolutions, api.WorkerPromoteResolution{Path: path, Action: api.WorkerPromoteResolutionActionDrop})
	}
	for _, r := range resolutions {
		if r.Path == "" {
			return nil, columnRefused("resolutions", "path_required")
		}
	}
	return resolutions, nil
}

// decisionJSON reads a JSON column. A field that says nothing is refused, so a
// misspelled choice never lands something else.
func decisionJSON(column string, raw json.RawMessage, into any) error {
	if len(raw) == 0 {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(into); err != nil {
		return columnRefused(column, "unexpected_shape")
	}
	return nil
}

func columnRefused(column, reason string) error {
	return &toolrejection.ToolReject{Code: policycode.ToolArgsInvalid, Data: map[string]any{"field": column, "reason": reason}}
}

// Act is the decision as the person's rules judge it. The worker's own changes
// were judged when it made them, so a landing names only the files for which the
// coordinator wrote the text.
func (d *ResultDecisionRows) Act(r recordrelations.WriteRequest) (recordcommits.Act, error) {
	request, err := preparedDecision(r)
	if err != nil {
		return recordcommits.Act{}, err
	}
	args := map[string]any{"overlay_id": request.ResultID}
	if request.Reason != "" {
		args["reason"] = request.Reason
	}
	for name, raw := range map[string]json.RawMessage{"resolutions": request.Resolutions, "drop": request.DroppedPaths} {
		if len(raw) == 0 {
			continue
		}
		var value any
		if err := json.Unmarshal(raw, &value); err != nil {
			return recordcommits.Act{}, rowRefusal(r, columnRefused(name, "expected_json"))
		}
		args[name] = value
	}
	return recordcommits.Act{Args: args, Files: request.Files}, nil
}

// Validate finds nothing to refuse: the act itself checks what it changes.
func (d *ResultDecisionRows) Validate(_ context.Context, _ *sql.Tx, _ recordcommits.Commit, _ recordcommits.Owed, requests []recordrelations.WriteRequest) error {
	for _, r := range requests {
		if _, err := preparedDecision(r); err != nil {
			return err
		}
	}
	return nil
}

// Apply records the decisions as requested.
func (d *ResultDecisionRows) Apply(ctx context.Context, tx *sql.Tx, c recordcommits.Commit, requests []recordrelations.WriteRequest) ([]recordcommits.RowResult, error) {
	out := make([]recordcommits.RowResult, len(requests))
	for i, r := range requests {
		request, err := preparedDecision(r)
		if err != nil {
			return nil, err
		}
		id, _ := r.ID.(string)
		if err := d.Store.Add(ctx, tx, resultdecisions.Decision{
			ID: id, SessionID: c.SessionID, Relation: resultdecisions.Relation(r.Relation), Request: request, ToolCallID: c.ToolCallID,
		}); err != nil {
			return nil, err
		}
		out[i] = recordcommits.RowResult{RowID: id, Changed: true, Outcome: string(resultdecisions.Requested)}
	}
	return out, nil
}

func preparedDecision(r recordrelations.WriteRequest) (resultdecisions.Request, error) {
	var request resultdecisions.Request
	if err := json.Unmarshal(r.Prepared, &request); err != nil {
		return request, fmt.Errorf("%w: decision %d: %w", recordcommits.ErrPreparedUnreadable, r.Position, err)
	}
	return request, nil
}

// Settled carries out what the ended command's records asked for, in order, and
// returns the first refusal. Each decision is tried on its own.
func (d *ResultDecisionRows) Settled(ctx context.Context, tc tools.ToolContext, records []recordcommits.Record) error {
	var first error
	for _, record := range records {
		if record.EndOutcome == nil || record.EndOutcome.Status != recordcommits.StatusApplied {
			continue
		}
		for i, row := range record.EndOutcome.Rows {
			switch row.Relation {
			case recordrelations.Landings, recordrelations.Rejections, recordrelations.Shelvings:
			default:
				continue
			}
			err := d.settle(ctx, tc, row.RowID)
			if err != nil && i < len(record.EndRequests) {
				err = rowRefusal(record.EndRequests[i], err)
			}
			if first == nil {
				first = err
			}
		}
	}
	return first
}

// settle carries out one decision and records what became of it.
func (d *ResultDecisionRows) settle(ctx context.Context, tc tools.ToolContext, id string) error {
	decision, err := d.Store.Get(ctx, id)
	if err != nil {
		return err
	}
	to, err := d.act(ctx, tc, decision)
	// What happened is recorded although the person stopped the call.
	keep := context.WithoutCancel(ctx)
	code, _ := policyRefusal(err)
	switch {
	case err == nil:
	case !code.IsZero():
		to.Code, to.Outcome = code.String(), resultdecisions.Refused
		if len(to.Conflicting) > 0 {
			to.Outcome = resultdecisions.Conflicts
		}
	default:
		return errors.Join(err, d.Store.SettleByResult(keep, id))
	}
	if settleErr := d.Store.Settle(keep, id, to); settleErr != nil {
		return errors.Join(err, settleErr)
	}
	if tc.Effects.Out != nil {
		tc.Effects.Out.WithLock(func(out *tools.ToolInvocationOut) {
			out.Facts = out.Facts.WithRecordOutcomeNotices(guidance.RecordOutcomeNotice{Relation: recordrelations.Name(decision.Relation), RowID: id, Outcome: string(to.Outcome)})
		})
	}
	return err
}

func (d *ResultDecisionRows) act(ctx context.Context, tc tools.ToolContext, decision resultdecisions.Decision) (resultdecisions.Settlement, error) {
	if err := ctx.Err(); err != nil {
		return resultdecisions.Settlement{}, err
	}
	actor, handle := sessionCoordinator(decision.SessionID), decision.Request.ResultID
	relation := string(decision.Relation)
	if decision.Relation == resultdecisions.Shelvings {
		op := workerrecords.Op{ID: relation + ":" + decision.ID}
		shelved, err := d.Results.Shelve(ctx, actor, op, handle, decision.Request.Reason)
		if err != nil {
			return resultdecisions.Settlement{}, ToolRejectFromError(ctx, relation, "", "", err, handle)
		}
		return settlement(resultdecisions.Shelved, struct {
			Accounted bool `json:"accounted"`
			api.ResultWorkerState
		}{shelved.AccountedAt != "", d.noteResultWorker(ctx, tc, decision)})
	}
	ref, unlock, err := d.Results.Result(ctx, actor, handle, decisionOperation(recordrelations.Name(decision.Relation)))
	if err != nil {
		return resultdecisions.Settlement{}, ToolRejectFromError(ctx, relation, "", "", err, handle)
	}
	defer unlock()
	captureWorkerSubject(tc, d.Merge.Queue, ref.JobID)
	if decision.Relation == resultdecisions.Rejections {
		return d.reject(ctx, tc, decision, ref.JobID)
	}
	return d.land(ctx, tc, decision, ref.JobID)
}

func (d *ResultDecisionRows) reject(ctx context.Context, tc tools.ToolContext, decision resultdecisions.Decision, jobID string) (resultdecisions.Settlement, error) {
	handle := decision.Request.ResultID
	out, err := d.Merge.RejectOverlay(ctx, decision.SessionID, jobID, decision.Request.Reason)
	if err != nil {
		return resultdecisions.Settlement{}, err
	}
	out.OverlayID = handle
	out.Later = overlayHandles(ctx, d.Merge.Names, out.Later)
	out.Orphaned = overlayHandles(ctx, d.Merge.Names, out.Orphaned)
	out.ResultWorkerState = d.noteResultWorker(ctx, tc, decision)
	banners, err := guidance.RenderOverlayParentRejectedBanners(ctx, handle, out.Orphaned)
	if err != nil {
		slog.WarnContext(ctx, "the consequences of a rejected result are not stated", "overlay_id", handle, "error", err)
	}
	noteDecision(tc, banners)
	return settlement(resultdecisions.Rejected, out)
}

// land brings the worker's changes into the project by the service that the
// person's own landing runs on.
func (d *ResultDecisionRows) land(ctx context.Context, tc tools.ToolContext, decision resultdecisions.Decision, jobID string) (resultdecisions.Settlement, error) {
	handle := decision.Request.ResultID
	resolutions, err := landingResolutions(decision.Request)
	if err != nil {
		return resultdecisions.Settlement{}, err
	}
	if !toolreach.FromContext(ctx).Known() && (len(tc.Turn.TurnOfferedToolNames) > 0 || len(tc.Turn.TurnOfferedToolSchemas) > 0) {
		ctx = toolreach.WithRequest(ctx, tools.TurnReach(tc))
	}
	out, landErr := d.Merge.PromoteReviewedOverlay(ctx, decision.SessionID, jobID, api.PromoteOverlayInput{
		Detail: PromoteDetailHunks, Resolutions: resolutions, ToolCallID: decision.ToolCallID, UserTurn: tc.Identity.UserTurn,
	}, func(ctx context.Context, authored []AuthoredResolution) error {
		// The rules have judged this text with the row.
		if sameFiles(decision.Request.Files, actFiles(authored)) {
			return nil
		}
		changes := make([]tools.FileChange, 0, len(authored))
		for _, file := range authored {
			changes = append(changes, tools.ContentChange(tc, file.Path, file.Before, file.After))
		}
		return tc.ReviewFileChanges(ctx, changes...)
	})
	out.ResultHandle = handle
	var state api.ResultWorkerState
	if landErr == nil {
		reportLandedTexts(ctx, tc, out.LandedTexts)
		state = d.noteResultWorker(ctx, tc, decision)
	}
	d.noteLanding(ctx, tc, out)
	projected, err := ProjectOverlayToolResult(out)
	if err != nil {
		return resultdecisions.Settlement{}, errors.Join(landErr, err)
	}
	projected.ResultWorkerState = state
	to, err := settlement(resultdecisions.Landed, projected)
	for _, conflict := range out.Conflicts {
		to.Conflicting = append(to.Conflicting, conflict.Path)
	}
	return to, errors.Join(landErr, err)
}

// noteResultWorker reads the state of the worker whose result was decided and
// gives it to the call.
func (d *ResultDecisionRows) noteResultWorker(ctx context.Context, tc tools.ToolContext, decision resultdecisions.Decision) api.ResultWorkerState {
	state := resultWorkerState(ctx, d.Results, sessionCoordinator(decision.SessionID), decision.Request.ResultID)
	tc.Effects.Out.WithLock(func(out *tools.ToolInvocationOut) { out.Facts = out.Facts.WithResultWorkers(state) })
	return state
}

// noteLanding gives the call what the landing changed and what it means for
// other results.
func (d *ResultDecisionRows) noteLanding(ctx context.Context, tc tools.ToolContext, out api.WorkerMergeResult) {
	if tc.Effects.Out == nil {
		return
	}
	tc.Effects.Out.AddOverlayPromotion(out.OverlayPromotion)
	for _, path := range out.LandedPaths {
		tc.RecordChangedFile(ctx, path)
	}
	if readPaths := tc.Effects.Out.ReadsAfterPendingLanding(); len(readPaths) > 0 && len(out.LandedPaths) > 0 {
		rootAbs := tc.ActiveRootPath()
		if rootAbs == "" && len(tc.Source.Roots) > 0 {
			rootAbs = tc.Source.Roots[0].Path
		}
		var overlapped []string
		for _, landed := range out.LandedPaths {
			cleanLanded := relativeLandedPath(rootAbs, landed)
			if cleanLanded == "" {
				continue
			}
			for _, read := range readPaths {
				if read == "." || projectroot.PathsOverlap(read, cleanLanded) {
					if !slices.Contains(overlapped, cleanLanded) {
						overlapped = append(overlapped, cleanLanded)
					}
					break
				}
			}
		}
		if len(overlapped) > 0 {
			tc.Effects.Out.WithLock(func(o *tools.ToolInvocationOut) {
				o.Facts = o.Facts.WithReadBeforeLanding(overlapped...)
			})
		}
	}
	reach := toolreach.FromContext(ctx)
	if !reach.Known() {
		reach = toolreach.Offered(nil)
	}
	banners, err := guidance.RenderOverlayRebaseConflictBanners(ctx, reach, out.ResultHandle, out.Rebased)
	if err != nil {
		slog.WarnContext(ctx, "the consequences of a landed result are not stated", "overlay_id", out.ResultHandle, "error", err)
	}
	noteDecision(tc, banners, out.Repositories)
}

func noteDecision(tc tools.ToolContext, notes ...string) {
	if tc.Effects.Out == nil {
		return
	}
	for _, note := range notes {
		if note = strings.TrimSpace(note); note != "" {
			tc.Effects.Out.WithLock(func(out *tools.ToolInvocationOut) { out.Facts.HostNote += "\n\n" + note })
		}
	}
}

func relativeLandedPath(rootAbs, landed string) string {
	p := strings.TrimSpace(landed)
	if p == "" {
		return ""
	}
	p = filepath.Clean(p)
	if !filepath.IsAbs(p) {
		return filepath.ToSlash(p)
	}
	if rootAbs == "" {
		return filepath.ToSlash(p)
	}
	cleanRoot := filepath.Clean(rootAbs)
	rel, err := filepath.Rel(cleanRoot, p)
	if err != nil || !filepath.IsLocal(rel) {
		if evalRoot, err1 := filepath.EvalSymlinks(cleanRoot); err1 == nil {
			if evalTarget, err2 := filepath.EvalSymlinks(p); err2 == nil {
				if r2, err3 := filepath.Rel(evalRoot, evalTarget); err3 == nil && filepath.IsLocal(r2) {
					rel = r2
					err = nil
				}
			}
		}
	}
	if err == nil && (rel == "." || filepath.IsLocal(rel)) {
		return filepath.ToSlash(rel)
	}
	return filepath.ToSlash(p)
}

func settlement(outcome resultdecisions.Outcome, report any) (resultdecisions.Settlement, error) {
	raw, err := literaljson.Marshal(report)
	if err != nil {
		return resultdecisions.Settlement{}, fmt.Errorf("encode what became of the decision: %w", err)
	}
	return resultdecisions.Settlement{Outcome: outcome, Report: raw}, nil
}

// PreviewResult computes what landing a result would do now. What it returns is
// what a later landing holds to.
func PreviewResult(ctx context.Context, merge *MergeService, results *workerops.Service, sessionID, handle string) (api.WorkerMergeResult, error) {
	ref, unlock, err := results.Result(ctx, sessionCoordinator(sessionID), handle, workerstate.OpPreview)
	if err != nil {
		return api.WorkerMergeResult{}, ToolRejectFromError(ctx, string(recordrelations.ResultChanges), "", "", err, handle)
	}
	unlock()
	return merge.PreviewForSession(ctx, sessionID, ref.JobID, PromoteDetailFull, nil)
}
