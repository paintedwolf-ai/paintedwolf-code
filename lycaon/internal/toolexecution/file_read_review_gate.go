package toolexecution

import (
	"context"
	"errors"
	"slices"
	"sync"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/tools"
)

// fileReadReview builds the question about path rules that a call asks at each
// file it opens. What a sensitive place asks came before the opening. A file
// the call's own card already named is answered by that card.
func (e *Boundary) fileReadReview(ctx context.Context, tool string, args map[string]any, tc tools.ToolContext) tools.FileReadReviewer {
	if e.Approvals.approvalGate == nil {
		return nil
	}
	ctx = context.WithoutCancel(ctx)
	// Most calls open files under no rule, so the rules are read once and the
	// folders are placed only when a rule can hold a file.
	rules := sync.OnceValue(func() *hitl.ReadHolds {
		confReq := e.actionConfineRequest(ctx, tc)
		action := callAction(tool, args, tc, confReq)
		reviewedAs(&action, args, tc, confReq)
		return e.Approvals.approvalGate.ReadHolds(ctx, action)
	})
	placer := sync.OnceValue(func() tools.FilePlacer { return tools.NewFilePlacer(tc) })
	// Steps of one call wait for each other's answers, so a file is asked once.
	var asking sync.Mutex
	return func(ctx context.Context, approved []pathgrant.Path, paths []string) error {
		holds := rules()
		if holds == nil || !holds.Ruled {
			return nil
		}
		var files []string
		var places []projectroot.FilePlaces
		for _, path := range paths {
			own := placesOfRead(path, placer().Of)
			file := hitl.FoundFile{Path: fspath.CanonicalPath(path), Named: path, Places: own}
			if held, _ := holds.Of(file); held.Rule != "" && !slices.Contains(files, path) {
				files, places = append(files, path), append(places, own)
			}
		}
		if len(files) == 0 {
			return nil
		}
		asking.Lock()
		defer asking.Unlock()
		confReq := e.actionConfineRequest(ctx, tc)
		action := callAction(tool, args, tc, confReq)
		action.Invocation.ApprovedFileAccess = slices.Clone(approved)
		action.Invocation.Files, action.Invocation.Places = files, places
		for _, path := range files {
			action.Invocation.ResolvedFiles = append(action.Invocation.ResolvedFiles, fspath.CanonicalPath(path))
			action.Invocation.NativePathTargets = append(action.Invocation.NativePathTargets, hitl.NativePathTarget{Path: path})
		}
		reviewedAs(&action, args, tc, confReq)
		result, err := e.evaluateFileRead(ctx, tc, action)
		if err != nil || result == nil || !result.Required() {
			return err
		}
		if e.Approvals.checkpointMgr == nil {
			return errors.New("file read approval checkpoints not configured")
		}
		if _, err := e.Approvals.awaitActionApproval(ctx, action, args, tc, result); err != nil {
			return err
		}
		tc.RecordCurrentActionReview(args, confReq, action, result)
		return nil
	}
}
