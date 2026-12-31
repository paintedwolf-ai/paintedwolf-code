package worker

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/hostmarker"
	"github.com/lycaon/lycaon/internal/session/projectcontrol"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/workerops"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// OverlayToolDeps provides overlay merge operations.
type OverlayToolDeps struct {
	Merge *MergeService
	// Results resolves the result handles the tools are addressed by.
	Results *workerops.Service
}

// overlayJob resolves a result handle to the job holding its changes while
// keeping the worker's lifecycle lock held for the caller.
func overlayJob(ctx context.Context, deps OverlayToolDeps, tool string, tctx tools.ToolContext, handle string, op workerstate.Operation) (jobID, resultHandle string, unlock func(), err error) {
	ref, unlock, err := deps.Results.Result(ctx, coordinatorActor(tctx), handle, op)
	if err != nil {
		return "", "", nil, ToolRejectFromError(tool, "", "", err, handle)
	}
	return ref.JobID, handle, unlock, nil
}

type stoppedWorkerReader interface {
	WorkerStoppedWithWorkLeft(ctx context.Context, actor workerrecords.Actor, resultID string) (string, bool, error)
}

// resultWorkerState reads the state a reply adds once its action on a result is recorded, so a failed
// read is stated and does not turn the recorded action into an error.
func resultWorkerState(ctx context.Context, reader stoppedWorkerReader, actor workerrecords.Actor, resultID string) api.ResultWorkerState {
	name, stopped, err := reader.WorkerStoppedWithWorkLeft(ctx, actor, resultID)
	if err != nil {
		workerWorkspaceLog.Warn("worker state of an accounted result is unavailable", "result_id", resultID, "error", err)
		return api.ResultWorkerState{WorkerStateUnavailable: true}
	}
	if !stopped {
		return api.ResultWorkerState{}
	}
	return api.ResultWorkerState{Worker: name, WorkerStoppedWithWorkLeft: true}
}

// RegisterOverlayTools registers coordinator overlay tools.
func RegisterOverlayTools(reg *tools.DefaultRegistry, deps OverlayToolDeps) error {
	if reg == nil || deps.Merge == nil || deps.Results == nil {
		return fmt.Errorf("registry, overlay merge service and worker results required")
	}
	if err := reg.Register("promote_overlay", func(ctx context.Context, args map[string]any, tctx tools.ToolContext) (string, error) {
		var overrideErr error
		ctx, overrideErr = tools.WithSyntaxOverride(ctx, args)
		if overrideErr != nil {
			return "", overrideErr
		}
		handle := strings.TrimSpace(stringArg(args["overlay_id"]))
		if handle == "" {
			return "", fmt.Errorf("overlay_id is required")
		}
		overlayID, resultHandle, unlock, err := overlayJob(ctx, deps, "promote_overlay", tctx, handle, workerstate.OpPromote)
		if err != nil {
			return "", err
		}
		defer unlock()
		captureWorkerSubject(tctx, deps.Merge.Queue, overlayID)
		resolutions := parsePromoteResolutions(args["resolutions"])
		// A folder drop applies to every changed file below it.
		for _, p := range parseStringListArg(args["drop"]) {
			resolutions = append(resolutions, api.WorkerPromoteResolution{
				Path:   p,
				Action: api.WorkerPromoteResolutionActionDrop,
			})
		}
		in := api.PromoteOverlayInput{
			Detail:      parsePromoteDetailArg(args["detail"]),
			Resolutions: resolutions,
			ToolCallID:  tctx.Identity.ToolCallID,
			UserTurn:    tctx.Identity.UserTurn,
		}
		if !toolreach.FromContext(ctx).Known() && (len(tctx.Turn.TurnOfferedToolNames) > 0 || len(tctx.Turn.TurnOfferedToolSchemas) > 0) {
			ctx = toolreach.WithRequest(ctx, tools.TurnReach(tctx))
		}
		out, err := deps.Merge.PromoteReviewedOverlay(ctx, tctx.Identity.SessionID, overlayID, in, func(ctx context.Context, authored []AuthoredResolution) error {
			changes := make([]tools.FileChange, 0, len(authored))
			for _, file := range authored {
				changes = append(changes, authoredResolutionChange(tctx, file))
			}
			return tctx.ReviewFileChanges(ctx, changes...)
		})
		out.ResultHandle = resultHandle
		var state api.ResultWorkerState
		if err == nil {
			tools.ReportSyntaxOverride(ctx, tctx, out.Applied...)
			state = resultWorkerState(ctx, deps.Results, coordinatorActor(tctx), handle)
		}
		if tctx.Effects.Out != nil {
			tctx.Effects.Out.OwnerRef = strings.TrimSpace(out.JobID)
			tctx.Effects.Out.Completion = overlayCompletion("overlay_promotion", out, "promoted")
			tctx.Effects.Out.OverlayPromotion = out.OverlayPromotion
		}
		return formatOverlayPromoteHostContent(ctx, handle, out, state, err)
	}); err != nil {
		return err
	}
	if err := reg.Register("reject_overlay", func(ctx context.Context, args map[string]any, tctx tools.ToolContext) (string, error) {
		handle := strings.TrimSpace(stringArg(args["overlay_id"]))
		if handle == "" {
			return "", fmt.Errorf("overlay_id is required")
		}
		overlayID, _, unlock, err := overlayJob(ctx, deps, "reject_overlay", tctx, handle, workerstate.OpReject)
		if err != nil {
			return "", err
		}
		defer unlock()
		captureWorkerSubject(tctx, deps.Merge.Queue, overlayID)
		reason := strings.TrimSpace(stringArg(args["reason"]))
		out, err := deps.Merge.RejectOverlay(ctx, tctx.Identity.SessionID, overlayID, reason)
		if tctx.Effects.Out != nil {
			tctx.Effects.Out.OwnerRef = strings.TrimSpace(out.OverlayID)
			tctx.Effects.Out.Completion = &api.ToolCompletion{
				Operation: "overlay_rejection", State: "rejected", ResourceKind: "overlay", ResourceID: strings.TrimSpace(out.OverlayID),
			}
		}
		// The coordinator addresses results by handle, never by job.
		if strings.TrimSpace(out.OverlayID) != "" {
			out.OverlayID = handle
		}
		out.Later = overlayHandles(ctx, deps.Merge.Names, out.Later)
		out.Orphaned = overlayHandles(ctx, deps.Merge.Names, out.Orphaned)
		if err == nil {
			out.ResultWorkerState = resultWorkerState(ctx, deps.Results, coordinatorActor(tctx), handle)
		}
		return formatOverlayRejectHostContent(ctx, handle, out, err)
	}); err != nil {
		return err
	}
	if err := reg.Register("preview_overlay", func(ctx context.Context, args map[string]any, tctx tools.ToolContext) (string, error) {
		handle := strings.TrimSpace(stringArg(args["overlay_id"]))
		if handle == "" {
			return "", fmt.Errorf("overlay_id is required")
		}
		overlayID, resultHandle, unlock, err := overlayJob(ctx, deps, "preview_overlay", tctx, handle, workerstate.OpPreview)
		if err != nil {
			return "", err
		}
		unlock()
		captureWorkerSubject(tctx, deps.Merge.Queue, overlayID)
		detail := parsePromoteDetailArg(args["detail"])
		paths := parseOverlayPathFilter(args["path"])
		out, err := deps.Merge.PreviewForSession(ctx, tctx.Identity.SessionID, overlayID, detail, paths)
		if err != nil {
			return "", err
		}
		out.ResultHandle = resultHandle
		if tctx.Effects.Out != nil {
			tctx.Effects.Out.OwnerRef = strings.TrimSpace(out.JobID)
			tctx.Effects.Out.Completion = overlayCompletion("overlay_preview", out, "previewed")
		}
		projected, projErr := ProjectOverlayToolResult(out)
		if projErr != nil {
			return "", projErr
		}
		raw, err := json.Marshal(projected)
		if err != nil {
			return "", err
		}
		return string(raw), nil
	}); err != nil {
		return err
	}
	return nil
}

func overlayCompletion(operation string, result api.WorkerMergeResult, fallbackState string) *api.ToolCompletion {
	state := strings.TrimSpace(string(result.Status))
	if state == "" {
		state = fallbackState
	}
	return &api.ToolCompletion{
		Operation: operation, State: state, ResourceKind: "overlay", ResourceID: strings.TrimSpace(result.JobID),
	}
}

func stringArg(raw any) string {
	s, _ := raw.(string)
	return s
}

func parseOverlayPathFilter(raw any) []string {
	path, ok := raw.(string)
	if !ok {
		return nil
	}
	if path == "" {
		return nil
	}
	return []string{path}
}

func parseStringListArg(raw any) []string {
	items, ok := raw.([]any)
	if !ok {
		return nil
	}
	var out []string
	for _, item := range items {
		s, _ := item.(string)
		if s != "" {
			out = append(out, s)
		}
	}
	return out
}

func parsePromoteDetailArg(raw any) string {
	s, _ := raw.(string)
	return normalizePromoteDetail(s)
}

func parsePromoteResolutions(raw any) []api.WorkerPromoteResolution {
	items, ok := raw.([]any)
	if !ok {
		return nil
	}
	var out []api.WorkerPromoteResolution
	for _, item := range items {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		path, _ := m["path"].(string)
		content, _ := m["content"].(string)
		if path == "" {
			continue
		}
		out = append(out, api.WorkerPromoteResolution{
			Path:    path,
			Action:  parsePromoteResolutionAction(m["action"]),
			Content: content,
			Hunks:   parsePromoteHunkResolutions(m["hunks"]),
		})
	}
	return out
}

func parsePromoteHunkResolutions(raw any) []api.WorkerPromoteHunkResolution {
	items, ok := raw.([]any)
	if !ok {
		return nil
	}
	var out []api.WorkerPromoteHunkResolution
	for _, item := range items {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		start := intArg(m["start_line"])
		end := intArg(m["end_line"])
		content, _ := m["content"].(string)
		if start < 1 {
			continue
		}
		out = append(out, api.WorkerPromoteHunkResolution{
			StartLine: start,
			EndLine:   end,
			Content:   content,
		})
	}
	return out
}

func parsePromoteResolutionAction(raw any) api.WorkerPromoteResolutionAction {
	s, _ := raw.(string)
	return api.WorkerPromoteResolutionAction(strings.TrimSpace(s))
}

func intArg(raw any) int {
	switch v := raw.(type) {
	case float64:
		return int(v)
	case int:
		return v
	case int64:
		return int(v)
	default:
		return 0
	}
}

func formatOverlayPromoteHostContent(ctx context.Context, overlayID string, out api.WorkerMergeResult, state api.ResultWorkerState, runErr error) (string, error) {
	reach := toolreach.FromContext(ctx)
	if !reach.Known() {
		reach = toolreach.Offered(nil)
	}
	banners, err := guidance.RenderOverlayRebaseConflictBanners(ctx, reach, overlayID, out.Rebased)
	if err != nil {
		return "", err
	}
	projected, projErr := ProjectOverlayToolResult(out)
	if projErr != nil {
		if runErr != nil {
			return "", runErr
		}
		return "", projErr
	}
	projected.ResultWorkerState = state
	content, err := projectcontrol.FormatOverlayHostToolContent(hostmarker.OverlayPromoteEventPrefix, projected, banners)
	if err != nil {
		return "", err
	}
	if runErr == nil {
		return content, nil
	}
	if !hasPromoteRejectPayload(out) {
		return "", runErr
	}
	return content, runErr
}

func formatOverlayRejectHostContent(ctx context.Context, overlayID string, out api.OverlayRejectOutcome, runErr error) (string, error) {
	banners, err := guidance.RenderOverlayParentRejectedBanners(ctx, overlayID, out.Orphaned)
	if err != nil {
		return "", err
	}
	content, err := projectcontrol.FormatOverlayHostToolContent(hostmarker.OverlayRejectEventPrefix, out, banners)
	if err != nil {
		return "", err
	}
	if runErr == nil {
		return content, nil
	}
	if strings.TrimSpace(out.OverlayID) == "" {
		return "", runErr
	}
	return content, runErr
}

func authoredResolutionChange(tctx tools.ToolContext, file AuthoredResolution) tools.FileChange {
	return tools.ContentChange(tctx, file.Path, tools.FileBefore{
		Exists: file.Exists,
		Bytes:  file.Before,
		Size:   file.BeforeSize,
		SHA256: file.BeforeSHA256,
	}, file.After)
}

func hasPromoteRejectPayload(out api.WorkerMergeResult) bool {
	if strings.TrimSpace(out.JobID) == "" {
		return false
	}
	return len(out.Conflicts) > 0 ||
		strings.TrimSpace(out.SpillPath) != "" ||
		len(out.CleanPaths) > 0 ||
		len(out.Paths) > 0 ||
		len(out.OverlapOverlayIDs) > 0 || out.UnknownOverlap != nil
}
