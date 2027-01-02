package toolexecution

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"sync"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/platform"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/pkg/api"
)

// callAction is the action of the running call without its files, which each
// question about it adds.
func callAction(tool string, args map[string]any, tc tools.ToolContext, confReq confine.Request) hitl.ProposedAction {
	return hitl.ProposedAction{
		Invocation: hitl.ActionInvocation{
			NativeInputs: tc.Invocation.NativeInputs,
			// Command and entry-tool rules judge the stage that made these changes.
			BoundStages:        toolcontract.CloneExecutionStages(tc.Invocation.NativeStages),
			Tool:               tool,
			ActionEntry:        tc.Invocation.ActionEntry,
			Args:               args,
			ApprovedFileAccess: append([]pathgrant.Path(nil), tc.Files.ApprovedFileAccess...),
			ActionID:           tc.EffectActionID(),
		},
		Scope:   tc.ApprovalScope(confReq.GrantedWriteRoots...),
		Sockets: callSockets(tc),
		Egress:  callEgress(tc),
		Execution: hitl.ActionExecution{
			Contained:                       hitl.ContainedForRequest(confReq),
			AuthorizedExecutionCapabilities: tc.AuthorizedExecutionCapabilities(args, confReq),
		},
	}
}

// reviewedAs lets the receipt of the call's own approval answer for action, a
// part of that call.
func reviewedAs(action *hitl.ProposedAction, args map[string]any, tc tools.ToolContext, confReq confine.Request) {
	if review := tc.CurrentActionReview(args, confReq); review != nil {
		review.ActionKey = hitl.ActionKeyForCurrentReview(*action)
		action.Invocation.CurrentActionReview = review
	}
}

// changedPaths returns the files and folders the call's operation declares it
// changes.
func changedPaths(tool string, args map[string]any, tc tools.ToolContext) []string {
	var changes []string
	for _, target := range nativePathTargetsFromArgs(tool, args, tc.Invocation.NativeOperation) {
		if !target.Write {
			continue
		}
		if path, err := tools.ApprovalFilePath(tc, target.Path); err == nil {
			changes = append(changes, path)
		}
	}
	return changes
}

// leftOutFiles returns what the call's walks pass over. What lies in a place the
// call changes stays in: its question covers the place with its contents.
func (e *Boundary) leftOutFiles(ctx context.Context, tool string, args map[string]any, tc tools.ToolContext) sandbox.LeftOutFiles {
	if e.Approvals.approvalGate == nil {
		return nil
	}
	var changes, reads []string
	for _, target := range nativePathTargetsFromArgs(tool, args, tc.Invocation.NativeOperation) {
		path, err := tools.ApprovalFilePath(tc, target.Path)
		if err != nil {
			continue
		}
		if target.Write {
			changes = append(changes, path)
		} else {
			reads = append(reads, path)
		}
	}
	changes = slices.DeleteFunc(changes, func(changed string) bool {
		return slices.ContainsFunc(reads, func(read string) bool {
			return read != changed && confine.PathAtOrUnder(read, changed)
		})
	})
	// Stored listings outlive the call that asked for them.
	ctx = context.WithoutCancel(ctx)
	return projectpaths.NewLeftOutFiles(tc, changes, func() *hitl.ReadHolds {
		confReq := e.actionConfineRequest(ctx, tc)
		action := callAction(tool, args, tc, confReq)
		reviewedAs(&action, args, tc, confReq)
		return e.Approvals.approvalGate.ReadHolds(ctx, action)
	})
}

// fileChangeReviews builds the review of prepared changes for one call, and the
// question whether a change needs a person at all, which is nil without an
// approval gate.
func (e *Boundary) fileChangeReviews(tool string, args map[string]any, tc tools.ToolContext) (tools.FileChangeReviewer, tools.FileChangeAsks) {
	var classifyOnce sync.Once
	var classifyPolicy func(string) (hitl.AgentPolicyTarget, bool)
	policyTarget := func(path string) (hitl.AgentPolicyTarget, bool) {
		classifyOnce.Do(func() {
			classifyPolicy = hitl.AgentPolicyTargetClassifier(tools.ProjectWriteRoot(tc), tools.ConfineRootsForAction(tc)...)
		})
		return classifyPolicy(path)
	}
	// Answered changes join the call's record, so each is asked once whether it
	// was shown alone or with others.
	var recording sync.Mutex
	current := func() tools.ToolContext {
		recording.Lock()
		defer recording.Unlock()
		return tc
	}
	callFiles := sync.OnceValue(func() []hitl.ActionFile {
		return hitl.ActionInvocation{
			Files:             filesFromArgs(tool, args, tc.Invocation.PathArguments, tc.Invocation.NativeOperation),
			ResolvedFiles:     ResolvedApprovalFiles(tool, args, tc),
			NativePathTargets: nativePathTargetsFromArgs(tool, args, tc.Invocation.NativeOperation),
		}.ActionFiles()
	})
	evaluate := func(ctx context.Context, changes []tools.FileChange) (hitl.ProposedAction, *hitl.ApprovalResult, error) {
		if e.Approvals.approvalGate == nil {
			return hitl.ProposedAction{}, nil, refuseUngatedChanges(ctx, changes, policyTarget)
		}
		tc := tc
		e.readPathGrants(&tc)
		confReq := e.actionConfineRequest(ctx, tc)
		action := callAction(tool, args, tc, confReq)
		action.Invocation.CallFiles = callFiles()
		files, policies := map[string]int{}, map[string]bool{}
		placer := tools.NewFilePlacer(tc)
		for _, change := range changes {
			action.Mutations.RecoveryLoss = action.Mutations.RecoveryLoss || change.RecoveryLoss
			action.Mutations.Repositories += change.Repositories
			// A copy only reads the file it comes from.
			copies := change.Preview.Operation == string(api.SourceChangeOpCreate)
			// The file that exists comes first, so a refusal names it when a rule
			// covers both places.
			for _, path := range []string{change.FromPath, change.Path} {
				if path == "" {
					continue
				}
				target := change.Target(path)
				if copies && path != change.Path {
					target = hitl.NativePathTarget{Path: path}
				}
				if at, seen := files[path]; seen {
					action.Invocation.NativePathTargets[at] = action.Invocation.NativePathTargets[at].And(target)
				} else {
					files[path] = len(action.Invocation.Files)
					action.Invocation.Files = append(action.Invocation.Files, path)
					action.Invocation.NativePathTargets = append(action.Invocation.NativePathTargets, target)
					action.Invocation.EntryFiles = append(action.Invocation.EntryFiles, fspath.EntryPath(path))
					action.Invocation.ResolvedFiles = append(action.Invocation.ResolvedFiles, fspath.CanonicalPath(path))
					action.Invocation.Places = append(action.Invocation.Places, placer.OfChange(ctx, change, path))
				}
				if change.Preview.Target == tools.FileChangeTargetIndex || policies[path] {
					continue
				}
				if target, policy := policyTarget(path); policy {
					policies[path] = true
					action.Mutations.AgentPolicy = append(action.Mutations.AgentPolicy, target)
				}
			}
			action.Mutations.FileChanges = append(action.Mutations.FileChanges, change.Preview)
		}
		// The tool call's receipt already matches this invocation, its arguments
		// and its boundary. The changes are part of that action, so its approval
		// holds for them as far as it named their files and reasons.
		reviewedAs(&action, args, current(), confReq)
		if op := tc.Invocation.NativeOperation; op != nil {
			action.Invocation.NativeCommand = op.Command()
		}
		if e.Approvals.contentReview != nil {
			workflow, required, reviewErr := e.Approvals.contentReview.ReviewNeedForChanges(ctx, tool, action, changes)
			if reviewErr != nil {
				return action, nil, reviewErr
			}
			if required {
				action.Mutations.ContentReview = true
				action.Mutations.WorkflowReview = workflow
			}
		}
		result, err := e.Approvals.approvalGate.Evaluate(ctx, action)
		if err == nil && result != nil && result.Denied {
			err = &toolrejection.ToolReject{Code: result.DenyCode, Data: denyRejectData(platform.PolicyContext{ToolName: tool, ProfileID: tc.Identity.Agent}, result)}
		}
		return action, result, err
	}
	review := func(ctx context.Context, changes []tools.FileChange) error {
		action, result, err := evaluate(ctx, changes)
		if err != nil || !result.Required() || tc.ConsumeContentApproval(changes) {
			return err
		}
		if e.Approvals.checkpointMgr == nil {
			return fmt.Errorf("file change approval checkpoints not configured")
		}
		if _, err = e.Approvals.awaitActionApproval(ctx, action, args, tc, result); err != nil {
			return err
		}
		recording.Lock()
		defer recording.Unlock()
		tc.RecordCurrentActionReview(args, e.actionConfineRequest(ctx, tc), action, result)
		return nil
	}
	if e.Approvals.approvalGate == nil {
		return review, nil
	}
	asks := func(ctx context.Context, change tools.FileChange) (bool, error) {
		_, result, err := evaluate(ctx, []tools.FileChange{change})
		return err == nil && result.Required(), err
	}
	return review, asks
}

// refuseUngatedChanges refuses what only a person can allow when no approval gate exists.
func refuseUngatedChanges(ctx context.Context, changes []tools.FileChange, policyTarget func(string) (hitl.AgentPolicyTarget, bool)) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	for _, change := range changes {
		if change.RecoveryLoss || change.Repositories > 0 {
			return &toolrejection.ToolReject{Code: policycode.SourceRecoveryApprovalUnavailable, Data: map[string]any{"path": change.Path}}
		}
		if change.Preview.Target == tools.FileChangeTargetIndex {
			continue
		}
		for _, path := range []string{change.Path, change.FromPath} {
			if path == "" {
				continue
			}
			if _, policy := policyTarget(path); policy {
				return &toolrejection.ToolReject{Code: policycode.FileChangeApprovalUnavailable, Data: map[string]any{"path": path}}
			}
		}
	}
	return nil
}

// openedFile is a file that the host opens by name.
func openedFile(path string) hitl.FoundFile {
	info, err := os.Stat(path)
	return hitl.FoundFile{Path: fspath.CanonicalPath(path), Named: path, Entry: fspath.EntryPath(path), Folder: err == nil && info.IsDir()}
}

// fileReadReview builds the question about path rules that a call asks at each
// file it opens, and whether naming a file would raise a question. What a
// sensitive place asks came before the opening, except for a program. A file
// the call's own card already named is answered by that card, but not the name
// of a link that leads to it.
func (e *Boundary) fileReadReview(ctx context.Context, tool string, args map[string]any, tc tools.ToolContext) (tools.FileReadReviewer, tools.FileAsks) {
	if e.Approvals.approvalGate == nil {
		return nil, nil
	}
	ctx = context.WithoutCancel(ctx)
	// Most calls open files under no rule, so the rules are read once.
	rules := sync.OnceValue(func() *hitl.ReadHolds {
		confReq := e.actionConfineRequest(ctx, tc)
		action := callAction(tool, args, tc, confReq)
		reviewedAs(&action, args, tc, confReq)
		return e.Approvals.approvalGate.ReadHolds(ctx, action)
	})
	// Steps of one call wait for each other's answers, so a file is asked once.
	var asking sync.Mutex
	asks := func(path string, write bool) bool {
		holds := rules()
		return holds != nil && holds.Asks != nil && holds.Asks(path, write)
	}
	// A call whose changes are asked when they are prepared names them already
	// where a rule asks about reading, so the person answers once.
	changes := sync.OnceValue(func() []string {
		if !tc.Invocation.Contract.ChangesFiles() {
			return nil
		}
		return changedPaths(tool, args, tc)
	})
	return func(ctx context.Context, approved []pathgrant.Path, reads tools.FileReads) error {
		program := reads.Program
		holds := rules()
		if holds == nil || !holds.Ruled && !program {
			return nil
		}
		var found []hitl.FoundFile
		closed := false
		for _, path := range reads.Paths {
			file := openedFile(path)
			judged := file
			if !gitrepo.IsStoredObject(path) && slices.ContainsFunc(approved, func(grant pathgrant.Path) bool {
				return grant.Access == pathgrant.AccessRead && grant.Path == file.Path
			}) {
				if pathgrant.NamedLink(path, file.Path) == "" {
					continue
				}
				judged.Path = file.Entry
			}
			if held, holding := holds.Of(judged); (held.Rule != "" || program && holding) && !slices.Contains(found, file) {
				found = append(found, file)
				closed = closed || held.Closed
			}
		}
		if len(found) == 0 {
			return nil
		}
		asking.Lock()
		defer asking.Unlock()
		confReq := e.actionConfineRequest(ctx, tc)
		action := callAction(tool, args, tc, confReq)
		action.Invocation.ApprovedFileAccess = slices.Clone(approved)
		action.Invocation.Files, action.Invocation.EntryFiles, action.Invocation.ResolvedFiles = nil, nil, nil
		add := func(file hitl.FoundFile, write bool) {
			action.Invocation.Files = append(action.Invocation.Files, file.Named)
			action.Invocation.EntryFiles = append(action.Invocation.EntryFiles, file.Entry)
			action.Invocation.ResolvedFiles = append(action.Invocation.ResolvedFiles, file.Path)
			action.Invocation.NativePathTargets = append(action.Invocation.NativePathTargets, hitl.NativePathTarget{Path: file.Named, Write: write})
		}
		for _, file := range found {
			add(file, false)
		}
		if !program {
			for _, path := range slices.Compact(slices.Sorted(slices.Values(slices.Concat(reads.Changes, changes())))) {
				file := openedFile(path)
				if held, _ := holds.Of(file); held.Rule != "" || asks(path, true) {
					add(file, true)
				}
			}
		}
		reviewedAs(&action, args, tc, confReq)
		result, err := e.evaluateFileRead(ctx, tc, action)
		if err != nil || result == nil || !result.Required() {
			if err == nil && closed {
				err = fs.ErrPermission
			}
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
	}, asks
}
