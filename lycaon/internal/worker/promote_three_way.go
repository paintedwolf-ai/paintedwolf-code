package worker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"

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
	encoding   string
	// noop keeps unchanged paths visible in the merge result.
	noop bool
	// isDelete distinguishes tombstones from absent create intents.
	isDelete bool
	primary  promotePrimarySnapshot
	worker   *workerVersion
}

// A missing file and an empty one are distinct. The version comes from
// the bytes used for the plan, never from another read after planning.
type workerVersion struct {
	exists bool
	mode   os.FileMode
	digest string
}

func readPromotionInput(promote PromoteRoots, id promoteIdentity) ([]byte, workerVersion, error) {
	dir, err := branchAbsFor(promote, id.RootID, ".")
	if err != nil {
		return nil, workerVersion{}, err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return nil, workerVersion{}, err
	}
	if !info.IsDir() {
		return nil, workerVersion{}, fmt.Errorf("worker folder unavailable: %s", dir)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, workerVersion{}, err
	}
	defer func() { _ = root.Close() }()
	current, err := root.Stat(".")
	if err != nil {
		return nil, workerVersion{}, err
	}
	if !os.SameFile(info, current) {
		return nil, workerVersion{}, fmt.Errorf("worker folder changed: %s", dir)
	}
	name := filepath.FromSlash(id.ScopeRel)
	entry, err := root.Lstat(name)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return nil, workerVersion{}, nil
	}
	if err != nil {
		return nil, workerVersion{}, err
	}
	version := workerVersion{exists: true, mode: entry.Mode()}
	if entry.Mode()&os.ModeSymlink != 0 {
		target, err := root.Readlink(name)
		version.digest = contentSHA256([]byte(target))
		return nil, version, err
	}
	if entry.IsDir() {
		return nil, version, nil
	}
	if !entry.Mode().IsRegular() {
		return nil, workerVersion{}, fmt.Errorf("unsupported worker path %q", name)
	}
	f, err := root.Open(name)
	if err != nil {
		return nil, workerVersion{}, err
	}
	defer func() { _ = f.Close() }()
	opened, err := f.Stat()
	if err != nil {
		return nil, workerVersion{}, err
	}
	if !os.SameFile(entry, opened) {
		return nil, workerVersion{}, fmt.Errorf("worker file changed: %s", name)
	}
	body, err := io.ReadAll(f)
	if err != nil {
		return nil, workerVersion{}, err
	}
	version.mode = opened.Mode()
	version.digest = contentSHA256(body)
	return body, version, nil
}

// A live directory can create its own entry or use an identical one.
// Replacing a project file or changing an existing folder needs reconciliation.
func assessLiveFolder(identity promoteIdentity, path string, mode os.FileMode) promotePathVerdict {
	current, err := promoteEntry(identity.Primary)
	if err != nil {
		return promotePathVerdict{isConflict: true, conflict: PromoteConflict{Path: path, Reason: promoteReasonUnreadable}}
	}
	if current == nil {
		return promotePathVerdict{}
	}
	if !current.IsDir() || current.Mode().Perm() != mode.Perm() {
		return promotePathVerdict{isConflict: true, conflict: artifactConflict(path)}
	}
	return promotePathVerdict{noop: true, primary: promotePrimarySnapshot{exists: true, mode: current.Mode()}}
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
	defer func() { out.worker = &version }()
	if version.mode.IsDir() {
		return assessLiveFolder(identity, rel, version.mode)
	}
	if version.exists && !version.mode.IsRegular() {
		return promotePathVerdict{isConflict: true, conflict: artifactConflict(rel)}
	}
	branchPresent := version.exists
	primaryBytes, primaryExists, primaryMode, err := readOptionalPromoteFile(identity.Primary)
	if err != nil {
		return promotePathVerdict{isConflict: true, conflict: PromoteConflict{Path: rel, Reason: promoteReasonUnreadable}}
	}
	defer func() {
		out.primary = promotePrimarySnapshot{content: primaryBytes, exists: primaryExists, mode: primaryMode}
	}()
	primaryText, primaryTextOK := openPromoteText(primaryBytes)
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
		if len(primaryBytes) > 0 && primaryText.encoding != branchText.encoding {
			return promotePathVerdict{
				isConflict: true,
				conflict:   encodingConflict(rel, primaryText, branchText),
			}
		}
	}
	verdict := assessPromotePathWithContent(ctx,
		primaryText.content, branchText.content, rel, baseline,
		branchPresent,
	)
	if verdict.isConflict || verdict.noop || verdict.isDelete || !branchPresent {
		return verdict
	}
	if _, err := textfile.EncodeBounded(verdict.merged, branchText.encoding,
		textfile.LimitsForRaw(promoteConflictMaxFileBytes)); err != nil {
		return promotePathVerdict{isConflict: true, conflict: artifactConflict(rel)}
	}
	verdict.encoding = branchText.encoding
	return verdict
}

func assessPromotePathWithContent(ctx context.Context, primary, branch, rel string, baseline *workspacebaseline.Reader, branchPresent bool) promotePathVerdict {
	rel = filepath.ToSlash(strings.TrimSpace(rel))
	if rel == "" {
		return promotePathVerdict{}
	}
	base, existed, err := baseline.Content(ctx, rel)
	if err != nil {
		return promotePathVerdict{isConflict: true, conflict: PromoteConflict{Path: rel, Reason: "unreadable workspace baseline"}}
	}
	if !branchPresent {
		if primary == base {
			if existed {
				return promotePathVerdict{isDelete: true}
			}
			return promotePathVerdict{noop: true}
		}
		return promotePathVerdict{
			isConflict: true,
			conflict: PromoteConflict{
				Path:    rel,
				Reason:  api.WorkerPromoteReasonBranchMissing,
				Base:    base,
				Primary: primary,
				Branch:  branch,
			},
		}
	}
	if primary == branch {
		return promotePathVerdict{noop: true}
	}
	merged, hunks, clean := ThreeWayMerge(base, primary, branch)
	if clean {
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
	out := PromoteAssessment{worker: make(map[string]workerVersion, len(mergePaths))}
	seenClean := map[string]struct{}{}
	for _, rel := range mergePaths {
		verdict := assessPromotePath3Way(ctx, promote, task, rel, baseline)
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
	if err := enrichAssessmentPromoteOrders(ctx, svc, sessionID, task, promote, &out, baseline); err != nil {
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
