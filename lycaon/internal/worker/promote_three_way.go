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
	return readPromotionEntry(dir, id.ScopeRel)
}

var errPromotionParentLink = errors.New("link above promotion path")

// Each ancestor must be a real directory. A link is an entry in its own
// right, never the contents of its destination.
func readPromotionEntry(dir, rel string) ([]byte, workerVersion, error) {
	info, err := os.Lstat(dir)
	if err != nil {
		return nil, workerVersion{}, err
	}
	if !info.IsDir() {
		return nil, workerVersion{}, fmt.Errorf("promotion root unavailable: %s", dir)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, workerVersion{}, err
	}
	defer func(r *os.Root) { _ = r.Close() }(root)
	current, err := root.Stat(".")
	if err != nil {
		return nil, workerVersion{}, err
	}
	if !os.SameFile(info, current) {
		return nil, workerVersion{}, fmt.Errorf("promotion root changed: %s", dir)
	}
	if !filepath.IsLocal(rel) {
		return nil, workerVersion{}, fmt.Errorf("invalid promotion path %q", rel)
	}
	name := filepath.FromSlash(filepath.Clean(rel))
	for {
		part, rest, found := strings.Cut(name, string(filepath.Separator))
		if !found {
			break
		}
		info, err := root.Lstat(part)
		if errors.Is(err, os.ErrNotExist) {
			return nil, workerVersion{}, nil
		}
		if err != nil {
			return nil, workerVersion{}, err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return nil, workerVersion{}, fmt.Errorf("%w %q", errPromotionParentLink, rel)
		}
		if !info.IsDir() {
			return nil, workerVersion{}, nil
		}
		child, err := root.OpenRoot(part)
		if err != nil {
			return nil, workerVersion{}, err
		}
		defer func() { _ = child.Close() }()
		held, err := child.Stat(".")
		if err != nil {
			return nil, workerVersion{}, err
		}
		if !os.SameFile(held, info) {
			return nil, workerVersion{}, fmt.Errorf("parent changed for %q", rel)
		}
		root = child
		name = rest
	}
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
		return []byte(target), version, err
	}
	if entry.IsDir() {
		return nil, version, nil
	}
	if !entry.Mode().IsRegular() {
		return nil, workerVersion{}, fmt.Errorf("unsupported promotion path %q", name)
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
		return nil, workerVersion{}, fmt.Errorf("promotion file changed: %s", name)
	}
	body, err := io.ReadAll(f)
	if err != nil {
		return nil, workerVersion{}, err
	}
	after, err := f.Stat()
	if err != nil {
		return nil, workerVersion{}, err
	}
	if after.Size() != int64(len(body)) || opened.Size() != after.Size() || !after.ModTime().Equal(opened.ModTime()) || after.Mode() != opened.Mode() {
		return nil, workerVersion{}, fmt.Errorf("promotion file changed: %s", name)
	}
	version.mode = opened.Mode()
	version.digest = contentSHA256(body)
	return body, version, nil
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
	verdict := assessPromotePathWithContent(ctx,
		mergeEntry{primaryText.content, primary.exists}, mergeEntry{branchText.content, branchPresent}, rel, baseline,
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
