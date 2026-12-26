package worker

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/runeclamp"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/internal/workspacebaseline"
	"github.com/lycaon/lycaon/pkg/api"
)

type promotePathVerdict struct {
	conflict   PromoteConflict
	isConflict bool
	merged     string
	branchText string
	encoding   string
	// noop keeps unchanged paths visible in the merge result.
	noop bool
	// isDelete distinguishes tombstones from absent create intents.
	isDelete bool
	primary  promotePrimarySnapshot
	worker   *promotionVersion
}

// A live directory can create its own entry or use an identical one.
// Replacing a project file or changing an existing folder needs reconciliation.
func assessLiveFolder(current promotePrimarySnapshot, path string, mode os.FileMode) promotePathVerdict {
	if !current.exists {
		return promotePathVerdict{}
	}
	if !current.mode.IsDir() || current.mode.Perm() != mode.Perm() {
		return promotePathVerdict{isConflict: true, conflict: artifactConflict(path)}
	}
	return promotePathVerdict{noop: true}
}

func assessPromotePath3Way(ctx context.Context, promote PromoteRoots, task *api.WorkerTask, rel string, baseline *workspacebaseline.Reader) (out promotePathVerdict) {
	rel = filepath.ToSlash(strings.TrimSpace(rel))
	if rel == "" {
		return promotePathVerdict{}
	}
	identity, err := promote.locateIdentity(task, rel)
	if err != nil {
		return promotePathVerdict{isConflict: true, conflict: PromoteConflict{Path: rel, Reason: promoteReasonUnreadable}}
	}
	rel = projectroot.BaselineDisplayPath(promote.Roots, identity.RootID, identity.ScopeRel)
	branchBytes, version, err := readPromotionInput(promote, identity)
	if err != nil {
		reason := promoteReasonUnreadable
		if errors.Is(err, os.ErrNotExist) {
			reason = api.WorkerPromoteReasonBranchMissing
		}
		return promotePathVerdict{isConflict: true, conflict: PromoteConflict{Path: rel, Reason: reason}}
	}
	primary := readPromotePrimary(promote, task, rel)
	defer func() { out.worker = &version; out.primary = primary }()
	if primary.unread {
		return promotePathVerdict{isConflict: true, conflict: PromoteConflict{Path: rel, Reason: promoteReasonUnreadable}}
	}
	if version.mode.IsDir() {
		return assessLiveFolder(primary, rel, version.mode)
	}
	if version.exists && !version.mode.IsRegular() || primary.exists && !primary.mode.IsRegular() {
		return promotePathVerdict{isConflict: true, conflict: artifactConflict(rel)}
	}
	branchPresent := version.exists
	primaryText, primaryTextOK := openPromoteText(primary.content)
	if !primaryTextOK {
		return promotePathVerdict{
			isConflict: true,
			conflict:   artifactConflict(rel),
		}
	}
	branchText := promoteText{encoding: textfile.UTF8}
	if branchPresent {
		var branchTextOK bool
		branchText, branchTextOK = openPromoteText(branchBytes)
		if !branchTextOK {
			return promotePathVerdict{isConflict: true, conflict: artifactConflict(rel)}
		}
		if len(primary.content) > 0 && primaryText.encoding != branchText.encoding {
			return promotePathVerdict{
				isConflict: true,
				conflict:   encodingConflict(rel, primaryText, branchText),
			}
		}
	}
	return assessPromoteText(ctx, mergeEntry{primaryText.content, primary.exists}, branchText, branchPresent, rel, baseline)
}

func assessPromoteText(ctx context.Context, project mergeEntry, branchText promoteText, branchPresent bool, rel string, baseline *workspacebaseline.Reader) promotePathVerdict {
	verdict := assessPromotePathWithContent(ctx, project, mergeEntry{branchText.content, branchPresent}, rel, baseline)
	if verdict.noop {
		verdict.merged = project.content
	}
	if branchPresent {
		verdict.branchText = branchText.content
		verdict.encoding = branchText.encoding
	}
	if verdict.isConflict || verdict.noop || verdict.isDelete || !branchPresent {
		return verdict
	}
	if _, err := textfile.EncodeBounded(verdict.merged, branchText.encoding,
		textfile.LimitsForRaw(promoteConflictMaxFileBytes)); err != nil {
		return promotePathVerdict{isConflict: true, conflict: artifactConflict(rel)}
	}
	return verdict
}

type mergeEntry struct {
	content string
	exists  bool
}

func assessPromotePathWithContent(ctx context.Context, project, worker mergeEntry, rel string, baseline *workspacebaseline.Reader) promotePathVerdict {
	if project == worker {
		return promotePathVerdict{noop: true}
	}
	base, existed, err := baseline.Content(ctx, rel)
	if err != nil {
		return promotePathVerdict{isConflict: true, conflict: PromoteConflict{Path: rel, Reason: "unreadable workspace baseline"}}
	}
	primary, branch := project.content, worker.content
	if !worker.exists {
		if existed && primary == base {
			return promotePathVerdict{isDelete: true}
		}
		return promotePathVerdict{isConflict: true, conflict: PromoteConflict{Path: rel, Reason: api.WorkerPromoteReasonBranchMissing, Base: base, Primary: primary, Branch: branch}}
	}
	merged, hunks, clean := ThreeWayMerge(base, primary, branch)
	// An empty string cannot stand for a concurrent deletion or creation.
	if clean && project.exists == existed {
		return promotePathVerdict{merged: merged}
	}
	conflict := PromoteConflict{
		Path:    rel,
		Reason:  api.WorkerPromoteReasonThreeWayUnresolved,
		Base:    base,
		Primary: primary,
		Branch:  branch,
		Hunks:   hunks,
	}
	conflict.Summary = buildConflictSummary(conflict)
	return promotePathVerdict{isConflict: true, conflict: conflict}
}

func truncateMergeText(s string) string {
	const max = 8000
	if len(s) <= max {
		return s
	}
	return runeclamp.CutBytes(s, max) + "\n" + runeclamp.Marker
}

func AssessPromotePaths3Way(ctx context.Context, svc *MergeService, sessionID string, task *api.WorkerTask, roots []projectroot.RootRef, mergePaths []string) (PromoteAssessment, error) {
	if task == nil {
		return PromoteAssessment{}, nil
	}

	promote := PromoteRootsForTask(task, roots)
	baseline, err := workspacebaseline.Open(ctx, task.WorkspaceBaselinePath, workspacebaseline.ContentStore(task.WorkspaceBaselinePath))
	if err != nil {
		return PromoteAssessment{}, fmt.Errorf("worker %s has no valid workspace baseline: %w", task.ID, err)
	}
	defer func() { _ = baseline.Close() }()
	out := PromoteAssessment{worker: make(map[string]promotionVersion, len(mergePaths))}
	verdicts := make(map[string]promotePathVerdict, len(mergePaths))
	seenClean := map[string]struct{}{}
	for _, rel := range mergePaths {
		verdict := assessPromotePath3Way(ctx, promote, task, rel, baseline)
		verdicts[rel] = verdict
		if out.primary == nil {
			out.primary = make(map[string]promotePrimarySnapshot, len(mergePaths))
		}
		out.primary[rel] = verdict.primary
		if verdict.worker != nil {
			out.worker[rel] = *verdict.worker
		}
		if verdict.isConflict {
			out.Conflicts = append(out.Conflicts, verdict.conflict)
			continue
		}
		if _, ok := seenClean[rel]; ok {
			continue
		}
		seenClean[rel] = struct{}{}
		out.CleanPaths = append(out.CleanPaths, rel)
		switch {
		case verdict.isDelete:
			out.DeletedPaths = append(out.DeletedPaths, rel)
		case verdict.noop, out.worker[rel].mode.IsDir():
		// These paths have no merged text.
		default:
			out.MergeResults = append(out.MergeResults, PromoteMergeResult{Path: rel, Content: verdict.merged, Encoding: verdict.encoding})
		}
	}
	if err := out.refuseSharedTargets(promote, task); err != nil {
		return PromoteAssessment{}, err
	}
	if err := enrichAssessmentPromoteOrders(ctx, svc, sessionID, task, promote, &out, baseline, verdicts); err != nil {
		return PromoteAssessment{}, err
	}
	return out, nil
}

type promoteText struct {
	content  string
	encoding string
}

func openPromoteText(raw []byte) (promoteText, bool) {
	doc, _, err := textfile.Open(raw, textfile.LimitsForRaw(promoteConflictMaxFileBytes))
	if err != nil {
		return promoteText{}, false
	}
	return promoteText{content: doc.Text(), encoding: doc.Encoding()}, true
}

func artifactConflict(rel string) PromoteConflict {
	return PromoteConflict{
		Path:    rel,
		Reason:  api.WorkerPromoteReasonArtifact,
		Summary: []string{"binary or opaque content — host proposes keep_ours, keep_theirs, or drop"},
	}
}

func encodingConflict(rel string, primary, branch promoteText) PromoteConflict {
	return PromoteConflict{
		Path: rel, Reason: api.WorkerPromoteReasonEncodingChanged,
		Primary: primary.content, Branch: branch.content,
		Summary: []string{
			"on-disk encoding changed from " + primary.encoding + " to " + branch.encoding +
				" — choose the representation explicitly",
		},
	}
}
