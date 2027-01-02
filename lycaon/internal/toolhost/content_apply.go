package toolhost

import (
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/pathrule"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/pkg/api"
)

// WorkflowReviewSource returns the review a session's workflow has in force and
// the name of that workflow, or nil when no workflow states one.
type WorkflowReviewSource interface {
	ContentReview(ctx context.Context, sessionID string) (string, *workflowdef.PhaseContentReview, error)
}

// ContentReviewSkipSource lists the files a person left out of the review settings.
type ContentReviewSkipSource interface {
	List(ctx context.Context, projectID string, now time.Time) ([]hitl.ContentReviewSkip, error)
}

// ContentApplyService gates filesystem writes behind content_apply checkpoints.
type ContentApplyService struct {
	Mgr      hitl.CheckpointManager
	Review   *settings.ReviewStore
	Workflow WorkflowReviewSource
	Skips    ContentReviewSkipSource
}

// ReviewNeed reports whether a person reviews a change. Workflow names the
// workflow that asks, when one does.
type ReviewNeed struct {
	Required bool
	Workflow string
}

// RequiresReview reports whether this change pauses for a person: because the
// workflow in force asks, or because a review rule of the project or device
// does and nobody left this file out of them. A workflow's review that cannot
// be read refuses the change, because a person cannot answer for it.
func (s *ContentApplyService) RequiresReview(ctx context.Context, tool string, resolved projectpaths.Resolved, tctx tools.ToolContext) (ReviewNeed, error) {
	if s == nil || s.Mgr == nil || s.Review == nil {
		return ReviewNeed{}, nil
	}
	root, path := resolvedRootAndPath(resolved, tctx)
	workflow, required, err := s.need(ctx, reviewScope{
		tool: tool, writes: true, session: tctx.Identity.SessionID, project: tctx.Identity.ProjectID, dir: root,
		folders: pathrule.FoldersIn(tctx.RuleFolders(), root), shown: resolved.DisplayPath,
	}, []projectroot.FilePlaces{{Own: tools.NewFilePlacer(tctx).Of(absoluteIn(root, cmp.Or(resolved.Abs, path)))}})
	return ReviewNeed{Required: required, Workflow: workflow}, err
}

// ReviewNeedForChanges reports whether any prepared file change requires a
// person's review under the active workflow or project/device review rules.
func (s *ContentApplyService) ReviewNeedForChanges(ctx context.Context, tool string, action hitl.ProposedAction, changes []tools.FileChange) (string, bool, error) {
	if s == nil || (s.Workflow == nil && s.Review == nil) {
		return "", false, nil
	}
	var fileChanges []tools.FileChange
	for _, change := range changes {
		if change.ChangesFiles() {
			fileChanges = append(fileChanges, change)
		}
	}
	if len(fileChanges) == 0 {
		return "", false, nil
	}
	return s.need(ctx, reviewScope{
		tool: tool, entryTool: action.Invocation.EntryTool, writes: slices.ContainsFunc(fileChanges, writesContent), session: action.Scope.SessionID, project: action.Scope.ProjectID, dir: action.Scope.ProjectDir,
		folders: pathrule.FoldersIn(action.Scope.Folders, action.Scope.ProjectDir), shown: cmp.Or(fileChanges[0].Preview.Path, fileChanges[0].Path),
	}, action.Invocation.Places)
}

// reviewScope is the call whose changed files are held against the review rules.
type reviewScope struct {
	tool, entryTool string
	// writes is set when a file gets new content, which a rule about write holds
	// whichever tool does it.
	writes                bool
	session, project, dir string
	folders               []pathrule.Folder
	// shown is the file that a refusal names.
	shown string
}

// writesContent reports a change that leaves a file with content it did not have.
func writesContent(change tools.FileChange) bool {
	return change.Preview.Operation == string(api.SourceChangeOpWrite) || change.Preview.Operation == string(api.SourceChangeOpCreate)
}

// need reports whether the workflow in force or a review rule wants a person to
// see a change of one of the files, each known by all of its places.
func (s *ContentApplyService) need(ctx context.Context, in reviewScope, files []projectroot.FilePlaces) (string, bool, error) {
	if s.Workflow != nil {
		name, review, err := s.Workflow.ContentReview(ctx, in.session)
		if err != nil {
			slog.WarnContext(ctx, "change refused: workflow review could not be read", "session_id", in.session, "error", err)
			return "", false, (&toolrejection.ToolReject{
				Code: policycode.WorkflowReviewUnread, FailureClass: api.FailureClassOwnerError, Retryable: true,
				Data: map[string]any{"path": in.shown, "tool": in.tool},
			}).WithCause(err)
		}
		if workflowReviewCoversPlaces(review, in, files) {
			return name, true, nil
		}
	}
	if s.Review != nil {
		skips := s.exceptions(ctx, in.project)
		configs := make(map[string]settings.ReviewConfig)
		for _, places := range files {
			_, covered := places.FindFile(func(aliases []projectroot.Place) bool {
				var required bool
				for _, place := range aliases {
					target := hitl.ContentReviewTarget{RootID: place.Root.ID, Path: place.Rel}
					if target.Path == "" {
						target.Path = place.Abs
					}
					// Leaving a file out holds for it under each of its names, but
					// not for what a link there leads to.
					if place.Link == "" && skips.contains(target, place.FoldsCase) {
						return false
					}
					root := place.Root.Path
					if root == "" {
						root = in.dir
					}
					cfg, loaded := configs[root]
					if !loaded {
						cfg = s.Review.Get(llm.SettingsScopeProject, root)
						configs[root] = cfg
					}
					required = required || cfg.MatchesReviewPath(in.tool, root, target.Path) || in.writes && cfg.MatchesReviewPath(toolcontract.ToolWrite, root, target.Path)
				}
				return required
			})
			if covered {
				return "", true, nil
			}
		}
	}
	return "", false, nil
}

func absoluteIn(root, path string) string {
	if filepath.IsAbs(path) {
		return path
	}
	return filepath.Join(root, path)
}

func resolvedRootAndPath(resolved projectpaths.Resolved, tctx tools.ToolContext) (string, string) {
	root := resolved.Root.Path
	if root == "" {
		root = tctx.ActiveRootPath()
	}
	path := resolved.ScopeRel
	if path == "" {
		path = resolved.Abs
	}
	if path == "" {
		path = resolved.DisplayPath
	}
	return root, path
}

type reviewExceptions []hitl.ContentReviewSkip

func (s *ContentApplyService) exceptions(ctx context.Context, projectID string) reviewExceptions {
	if s.Skips == nil {
		return nil
	}
	skips, err := s.Skips.List(ctx, projectID, time.Now())
	if err != nil {
		// A partial list cannot exempt any file from review.
		slog.WarnContext(ctx, "review exceptions unavailable", "project_id", projectID, "error", err)
		return nil
	}
	return skips
}

func (skips reviewExceptions) contains(target hitl.ContentReviewTarget, folds bool) bool {
	return slices.ContainsFunc(skips, func(skip hitl.ContentReviewSkip) bool { return skip.Same(target, folds) })
}

// reviewTarget names the file an edit lands in, after links, by its place in
// the caller's copy of an attached folder.
func reviewTarget(tctx tools.ToolContext, resolved projectpaths.Resolved) hitl.ContentReviewTarget {
	abs := fspath.CanonicalPath(resolved.Abs)
	if abs == "" {
		return hitl.ContentReviewTarget{}
	}
	target := hitl.ContentReviewTarget{Path: filepath.ToSlash(abs)}
	deepest := ""
	for _, root := range tctx.Source.Roots {
		dir, err := tools.CallerRootDir(tctx, root)
		if err != nil {
			continue
		}
		dir = fspath.CanonicalPath(dir)
		rel, err := filepath.Rel(dir, abs)
		if err != nil || !filepath.IsLocal(rel) || len(dir) < len(deepest) {
			continue
		}
		deepest = dir
		target = hitl.ContentReviewTarget{RootID: root.ID, Path: filepath.ToSlash(rel)}
	}
	return target
}

func stringOrEmpty(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func workflowReviewMatchesTool(review *workflowdef.PhaseContentReview, in reviewScope) bool {
	if review == nil || review.None {
		return false
	}
	if len(review.Tools) == 0 {
		return true
	}
	return slices.ContainsFunc(review.Tools, func(name string) bool {
		return toolcontract.ReviewNameCovers(name, in.tool) || in.entryTool != "" && toolcontract.ReviewNameCovers(name, in.entryTool) ||
			in.writes && toolcontract.ReviewNameCovers(name, toolcontract.ToolWrite)
	})
}

func workflowReviewCoversPlaces(review *workflowdef.PhaseContentReview, in reviewScope, allPlaces []projectroot.FilePlaces) bool {
	if !workflowReviewMatchesTool(review, in) {
		return false
	}
	if len(review.Paths) == 0 {
		return true
	}
	for _, pattern := range review.Paths {
		bound := pathrule.Bind(pathrule.For(pattern, in.folders))
		for _, places := range allPlaces {
			if _, covered := places.Find(func(place projectroot.Place) bool {
				abs := filepath.FromSlash(place.Abs)
				return bound.Covers(abs) || place.Folder && bound.CoversFolder(abs)
			}); covered {
				return true
			}
		}
	}
	return false
}

// PrepareReview decides once whether a file change requires review before the
// caller chooses between text, removal, or binary handling. Where that cannot be
// read, the review refuses a change, but not text that stays as it is.
func (s *ContentApplyService) PrepareReview(ctx context.Context, tool string, resolved projectpaths.Resolved, tctx tools.ToolContext) (native.ContentReview, error) {
	need, err := s.RequiresReview(ctx, tool, resolved, tctx)
	if err == nil && !need.Required {
		return nil, nil
	}
	return &preparedContentReview{
		service:  s,
		tool:     tool,
		resolved: resolved,
		workflow: need.Workflow,
		unread:   err,
	}, nil
}

type preparedContentReview struct {
	service  *ContentApplyService
	tool     string
	resolved projectpaths.Resolved
	workflow string
	// unread is why nobody can be asked.
	unread error
}

// ApproveText blocks until the person decides the change, then returns the one
// host-composed text the tool may write. Text that stays as it is needs no
// decision.
func (r *preparedContentReview) ApproveText(ctx context.Context, before *string, after string, tctx tools.ToolContext) (string, error) {
	if before != nil && *before == after {
		return after, nil
	}
	// The invocation's content decisions key on the resolved destination.
	reviewedPath := r.resolved.Abs
	// The person reviews the change with managed values echoed as their
	// references; that same text keys the decision and the gate coverage.
	maskedAfter := tctx.Effects.Secrets.ReferenceEchoes(after)
	var maskedBefore *string
	if before != nil {
		mb := tctx.Effects.Secrets.ReferenceEchoes(*before)
		maskedBefore = &mb
	}
	if reviewedPath != "" {
		if final, ok := tctx.ContentDecision(reviewedPath, stringOrEmpty(maskedBefore), maskedAfter); ok {
			return tctx.Effects.Secrets.RestoreReviewed(final, stringOrEmpty(before), after)
		}
	}
	final, err := r.requestApproval(ctx, hitl.ContentApplyPayload{Before: maskedBefore, After: maskedAfter}, tctx)
	if err != nil {
		return "", err
	}
	if reviewedPath != "" {
		tctx.RecordContentApproval(reviewedPath, stringOrEmpty(maskedBefore), maskedAfter, final.FinalAfter)
	}
	return tctx.Effects.Secrets.RestoreReviewed(final.FinalAfter, stringOrEmpty(before), after)
}

// ApproveWhole blocks until the person decides a change whose content has no
// comparison. It returns nil only when these exact bytes may land. The same
// bytes are asked about once in an invocation.
func (r *preparedContentReview) ApproveWhole(ctx context.Context, change hitl.UncomparedContent, tctx tools.ToolContext) error {
	if change.BeforeSHA256 == change.AfterSHA256 || tctx.UncomparedDecision(r.resolved.Abs, change.BeforeSHA256, change.AfterSHA256) {
		return nil
	}
	if _, err := r.requestApproval(ctx, hitl.ContentApplyPayload{Uncompared: &change}, tctx); err != nil {
		return err
	}
	tctx.RecordUncomparedApproval(r.resolved.Abs, change.BeforeSHA256, change.AfterSHA256)
	return nil
}

// requestApproval asks about the content of payload, which the file, the tool
// and the workflow under review complete.
func (r *preparedContentReview) requestApproval(ctx context.Context, payload hitl.ContentApplyPayload, tctx tools.ToolContext) (*hitl.ContentApplyResolve, error) {
	if r.unread != nil {
		return nil, r.unread
	}
	path := r.resolved.DisplayPath
	payload.Tool, payload.ToolCallID, payload.Path = r.tool, tctx.Identity.ToolCallID, path
	payload.Target, payload.Workflow = reviewTarget(tctx, r.resolved), r.workflow
	resp, err := r.service.Mgr.RequestCheckpoint(ctx, hitl.CheckpointRequest{
		SessionID:    tctx.Identity.SessionID,
		Kind:         api.CheckpointKindContentApply,
		ProjectID:    tctx.Identity.ProjectID,
		ContentApply: &payload,
	})
	if err != nil {
		return nil, err
	}
	release := tools.HoldForApproval(tctx.Effects.Presence, resp.CheckpointID)
	final, err := hitl.WaitForCheckpoint(ctx, r.service.Mgr, resp.CheckpointID)
	release()
	if err != nil {
		return nil, err
	}
	if final.ContentResult == nil {
		switch final.Status {
		case api.CheckpointStatusExpired:
			return nil, fmt.Errorf("%s", hitl.ErrContentApplyExpired)
		case api.CheckpointStatusCanceled:
			return nil, context.Canceled
		default:
			return nil, fmt.Errorf("%s", hitl.ErrContentApplyUnresolved)
		}
	}
	switch final.ContentResult.Decision {
	case api.ContentApplyReject:
		reject := &toolrejection.ToolReject{
			Code: policycode.ContentApplyRejected,
			Data: map[string]any{"path": filepath.ToSlash(strings.TrimSpace(payload.Path))},
		}
		reject = toolrejection.WithUserGuidance(reject, final.ContentResult.Guidance)
		return nil, reject
	case api.ContentApplyApprove, api.ContentApplyApprovePartial:
		return final.ContentResult, nil
	default:
		return nil, fmt.Errorf("%s", hitl.ErrContentApplyUnresolved)
	}
}
