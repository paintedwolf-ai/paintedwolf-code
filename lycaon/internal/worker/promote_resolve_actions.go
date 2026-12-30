package worker

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"syscall"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/workspacebaseline"
	"github.com/lycaon/lycaon/pkg/api"
)

type promoteMutation struct {
	path             string
	rootID           string
	original         []byte
	originalSize     int64
	originalSHA256   string
	originalExists   bool
	originalMode     os.FileMode
	target           []byte
	targetSourcePath string
	targetSHA256     string
	targetSize       int64
	targetExists     bool
	// notFile means that a side is a folder or a link, which only a checkpoint can land.
	notFile bool
	// noop records an observed live path that neither writes nor deletes in the project.
	noop bool
	live *liveLanding
	// authored records that the target bytes came from caller-supplied content or hunks.
	authored bool
}

var (
	errHunkConflictReopen  = errors.New("section resolution left conflict open or project changed")
	errCheckpointStoreRead = errors.New("open checkpoint store")
)

func preparePromoteResolutions(ctx context.Context, work promoteWork, paths []string, byPath map[string]api.WorkerPromoteResolution) ([]promoteMutation, error) {
	if len(paths) == 0 {
		return nil, nil
	}
	task := work.task
	promote := PromoteRootsForTask(task, work.roots)
	var store *checkpoint.Store
	var entries map[string]checkpoint.ManifestEntry
	if work.checkpointID != "" {
		var manifest checkpoint.Manifest
		if work.bound != nil && work.bound.store != nil {
			store = work.bound.store
			manifest = work.bound.effectiveManifest()
		} else {
			s, m, _, err := session.OpenTaskCheckpointStore(ctx, task, work.checkpointID)
			if err != nil {
				return nil, fmt.Errorf("%w: %w", errCheckpointStoreRead, err)
			}
			store = s
			manifest = m
		}
		entries = make(map[string]checkpoint.ManifestEntry, len(manifest.Entries))
		for _, entry := range manifest.Entries {
			entries[session.QualifyCheckpointPath(entry.Path, work.roots)] = entry
		}
	}
	plans := make([]promoteMutation, 0, len(paths))
	for _, path := range paths {
		res, ok := byPath[path]
		if !ok {
			return nil, fmt.Errorf("promote resolution missing for %q", path)
		}
		plan, mutates, err := preparePromoteResolution(ctx, promote, task, res, store, entries[path], work.shownFiles)
		if err != nil {
			return nil, err
		}
		if mutates {
			plans = append(plans, plan)
		}
	}
	return plans, nil
}

func verifyReviewedLivePath(shownFiles map[string]reviewedFileObservations, path string, project promotePrimarySnapshot, live *liveLanding) error {
	if shown, hasShown := shownFiles[path]; hasShown && !shown.matches(project, live) {
		return errHunkConflictReopen
	}
	return nil
}

func preparePromoteResolution(ctx context.Context, promote PromoteRoots, task *api.WorkerTask, res api.WorkerPromoteResolution, store *checkpoint.Store, entry checkpoint.ManifestEntry, shownFiles map[string]reviewedFileObservations) (promoteMutation, bool, error) {
	path := res.Path
	if path == "" {
		return promoteMutation{}, false, nil
	}
	action := api.WorkerPromoteResolutionAction(strings.TrimSpace(string(res.Action)))
	if action == api.WorkerPromoteResolutionActionDrop || action == api.WorkerPromoteResolutionActionKeepOurs {
		if store != nil || strings.TrimSpace(task.WorkspaceOverlayPath) != "" {
			return promoteMutation{}, false, nil
		}
		identity, err := promote.locateIdentity(task, path)
		if err != nil {
			return promoteMutation{}, false, err
		}
		live, err := observeLiveEntry(promote, task, identity)
		if err != nil {
			return promoteMutation{}, false, err
		}
		return promoteMutation{path: path, rootID: identity.RootID, noop: true, live: live}, true, nil
	}
	identity, err := promote.locateIdentity(task, path)
	if err != nil {
		return promoteMutation{}, false, err
	}
	project, err := promote.observeProject(task, identity)
	// Only the checkpoint can decide whether a non-file or a parent
	// replaced by a directory can receive this choice. No text comes
	// from behind a link, including for a manual replacement.
	special := store != nil && errors.Is(err, errNotRegular)
	if special {
		err = nil
	}
	if err != nil {
		return promoteMutation{}, false, err
	}
	if store != nil && action == api.WorkerPromoteResolutionActionKeepTheirs {
		if entry.Path.RootID == "" {
			return promoteMutation{}, false, fmt.Errorf("no checkpoint entry for %q", path)
		}
		if special || !entry.Deleted && entry.Kind != layeredfs.EntryAbsent && entry.Kind != layeredfs.EntryRegular {
			return promoteMutation{path: path, rootID: identity.RootID, notFile: true}, true, nil
		}
	}
	original, originalExists, originalMode := project.content, project.exists, project.mode
	originalSize, originalSHA := project.size, project.sha256
	if originalExists && originalSize == 0 && len(original) > 0 {
		originalSize = int64(len(original))
	}
	if originalExists && originalSHA == "" {
		originalSHA = contentSHA256(original)
	}
	plan := promoteMutation{
		path: path, rootID: identity.RootID, notFile: special,
		original: original, originalSize: originalSize, originalSHA256: originalSHA,
		originalExists: originalExists, originalMode: originalMode, targetExists: true,
	}
	var baseline *workspacebaseline.Reader
	if store == nil {
		if task.WorkspaceBaselinePath != "" {
			baseline, err = workspacebaseline.Open(ctx, task.WorkspaceBaselinePath, workspacebaseline.ContentStore(task.WorkspaceBaselinePath))
			if err != nil {
				return promoteMutation{}, false, err
			}
			defer func() { _ = baseline.Close() }()
		}
		choice := checkpoint.ResolutionManualBytes
		if action == api.WorkerPromoteResolutionActionKeepTheirs {
			choice = checkpoint.ResolutionApplyWorker
		}
		plan.live, err = observeLiveLanding(ctx, promote, identity, project, baseline, path, choice)
		if err != nil {
			return promoteMutation{}, false, err
		}
		if err := verifyReviewedLivePath(shownFiles, path, project, plan.live); err != nil {
			return promoteMutation{}, false, err
		}
	}
	switch action {
	case api.WorkerPromoteResolutionActionKeepTheirs:
		if store == nil {
			plan.target, plan.targetExists = plan.live.worker.content, plan.live.worker.exists
			if baseline != nil && plan.targetExists && project.exists {
				v := assessFileContent(ctx, path, baseline, project, plan.live, plan.target, true)
				if v.unread {
					return promoteMutation{}, false, fmt.Errorf("cannot read merge inputs for %q", path)
				}
				if !v.isConflict && !v.noop {
					plan.target, err = textfile.EncodeBounded(v.merged, v.encoding, textfile.LimitsForRaw(promoteConflictMaxFileBytes))
				}
			}
		} else if entry.Deleted || entry.Kind == layeredfs.EntryAbsent {
			plan.targetExists = false
		}
	case "", api.WorkerPromoteResolutionActionKeepBoth:
		if len(res.Hunks) > 0 {
			plan.target, err = resolveHunkBytes(ctx, project, path, res.Hunks, shownFiles, store, entry, baseline, plan.live)
		} else {
			plan.target, err = resolvedPrimaryBytes(original, originalExists, path, res)
		}
		plan.authored = true
	default:
		err = fmt.Errorf("unknown promote resolution action %q for %q", action, path)
	}
	if err != nil {
		return promoteMutation{}, false, err
	}
	return plan, true, nil
}

// checkpointChoices states resolutions as choices for the checkpoint's own changes.
func checkpointChoices(paths []string, byPath map[string]api.WorkerPromoteResolution, plans []promoteMutation) map[string]checkpoint.ConflictResolution {
	written := make(map[string]promoteMutation, len(plans))
	for _, plan := range plans {
		if plan.noop {
			continue
		}
		written[plan.path] = plan
	}
	choices := make(map[string]checkpoint.ConflictResolution, len(paths))
	for _, path := range paths {
		choice := checkpoint.ConflictResolution{Choice: checkpoint.ResolutionKeepTarget}
		if plan, writes := written[path]; writes {
			choice = checkpoint.ConflictResolution{Choice: checkpoint.ResolutionManualBytes, ManualBytes: plan.target}
			if api.WorkerPromoteResolutionAction(strings.TrimSpace(string(byPath[path].Action))) == api.WorkerPromoteResolutionActionKeepTheirs {
				choice = checkpoint.ConflictResolution{Choice: checkpoint.ResolutionApplyWorker}
			}
		}
		choices[path] = choice
	}
	return choices
}

func resolvedPrimaryBytes(original []byte, originalExists bool, path string, res api.WorkerPromoteResolution) ([]byte, error) {
	if strings.TrimSpace(res.Content) == "" {
		return nil, fmt.Errorf("keep_both for %q needs merged content or hunks; choose keep_theirs, keep_ours, or drop for an overlapping edit", path)
	}
	limits := textfile.LimitsForRaw(promoteConflictMaxFileBytes)
	encoding := textfile.UTF8
	if originalExists {
		doc, _, err := textfile.Open(original, limits)
		if err != nil {
			return nil, err
		}
		encoding = doc.Encoding()
	}
	return textfile.EncodeBounded(res.Content, encoding, resolvedTextLimits(original))
}

func resolveHunkBytes(
	ctx context.Context,
	project promotePrimarySnapshot,
	path string,
	hunks []api.WorkerPromoteHunkResolution,
	shownFiles map[string]reviewedFileObservations,
	store *checkpoint.Store,
	entry checkpoint.ManifestEntry,
	baseline *workspacebaseline.Reader,
	live *liveLanding,
) ([]byte, error) {
	original, originalExists := project.content, project.exists
	shown, hasShown := shownFiles[path]
	if store != nil && hasShown && !shown.matches(project, live) {
		return nil, errHunkConflictReopen
	}
	if !originalExists {
		return nil, errHunkConflictReopen
	}
	doc, _, err := textfile.Open(original, resolvedTextLimits(original))
	if err != nil {
		if hasShown {
			return nil, errHunkConflictReopen
		}
		return nil, err
	}
	ranges, err := validateHunkRanges(splitLinesPreserveTerm(doc.Text()), path, hunks)
	if err != nil {
		return nil, err
	}
	if !hasShown {
		return nil, errHunkConflictReopen
	}
	var baseText, workerText string
	if store == nil {
		if live == nil || !live.worker.exists {
			return nil, errHunkConflictReopen
		}
		if baseline == nil {
			return nil, fmt.Errorf("hunk resolution for %q requires a workspace baseline", path)
		}
		wDoc, _, err := textfile.Open(live.worker.content, resolvedTextLimits(live.worker.content))
		if err != nil || (len(original) > 0 && wDoc.Encoding() != doc.Encoding()) {
			return nil, errHunkConflictReopen
		}
		baseText, _, err = baseline.Content(ctx, path)
		if err != nil {
			return nil, err
		}
		workerText = wDoc.Text()
	} else {
		if entry.Deleted || entry.DirectoryReplaced || entry.Kind != layeredfs.EntryRegular || entry.Final.SHA256 == "" || len(entry.CandidateBases) != 0 {
			return nil, errHunkConflictReopen
		}
		wRaw, err := store.ReadBlob(entry.Final.SHA256)
		if err != nil {
			return nil, err
		}
		wDoc, _, err := textfile.Open(wRaw, resolvedTextLimits(wRaw))
		if err != nil || (len(original) > 0 && wDoc.Encoding() != doc.Encoding()) {
			return nil, errHunkConflictReopen
		}
		workerText = wDoc.Text()
		switch {
		case entry.Base.Kind == layeredfs.EntryAbsent:
			baseText = ""
		case entry.Base.Kind == layeredfs.EntryRegular && entry.Base.SHA256 != "":
			bRaw, err := store.ReadBlob(entry.Base.SHA256)
			if err != nil {
				return nil, err
			}
			bDoc, _, err := textfile.Open(bRaw, resolvedTextLimits(bRaw))
			if err != nil {
				return nil, errHunkConflictReopen
			}
			baseText = bDoc.Text()
		default:
			return nil, errHunkConflictReopen
		}
	}
	merged, _, clean, err := checkpoint.ResolveLineRanges([]byte(baseText), []byte(doc.Text()), []byte(workerText), ranges)
	if err != nil {
		return nil, err
	}
	if !clean {
		return nil, errHunkConflictReopen
	}
	return textfile.EncodeBounded(string(merged), doc.Encoding(), resolvedTextLimits(original))
}

func splitLinesPreserveTerm(s string) []string {
	lines := strings.SplitAfter(s, "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return lines
}

func validateHunkRanges(lines []string, path string, hunks []api.WorkerPromoteHunkResolution) ([]checkpoint.LineRangeReplacement, error) {
	normalized := append([]api.WorkerPromoteHunkResolution(nil), hunks...)
	sort.SliceStable(normalized, func(i, j int) bool {
		return normalized[i].StartLine < normalized[j].StartLine
	})
	ranges := make([]checkpoint.LineRangeReplacement, len(normalized))
	for i, h := range normalized {
		if h.StartLine < 1 || h.EndLine < h.StartLine || h.StartLine > len(lines) || h.EndLine > len(lines) {
			return nil, fmt.Errorf("hunk range %d-%d for %q is outside the %d-line primary snapshot", h.StartLine, h.EndLine, path, len(lines))
		}
		if i > 0 && h.StartLine <= normalized[i-1].EndLine {
			return nil, fmt.Errorf("hunk range %d-%d for %q overlaps %d-%d", h.StartLine, h.EndLine, path, normalized[i-1].StartLine, normalized[i-1].EndLine)
		}
		ranges[i] = checkpoint.LineRangeReplacement{
			StartLine: h.StartLine,
			EndLine:   h.EndLine,
			Content:   h.Content,
		}
	}
	return ranges, nil
}

// inspectPromoteFile reads a file's metadata and SHA-256 without buffering files larger than maxInline.
// When maxInline < 0, the file is always streamed and content is left nil.
func inspectPromoteFile(path string, maxInline int64) (promotePrimarySnapshot, error) {
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) || errors.Is(err, syscall.ENOTDIR) {
			return promotePrimarySnapshot{}, nil
		}
		return promotePrimarySnapshot{}, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return promotePrimarySnapshot{}, err
	}
	if info.IsDir() {
		return promotePrimarySnapshot{}, os.ErrNotExist
	}
	snap := promotePrimarySnapshot{
		exists: true,
		mode:   info.Mode().Perm(),
		size:   info.Size(),
	}
	if maxInline >= 0 && info.Size() <= maxInline {
		raw, readErr := io.ReadAll(io.LimitReader(f, maxInline+1))
		if readErr != nil {
			return promotePrimarySnapshot{}, readErr
		}
		if int64(len(raw)) <= maxInline {
			snap.content = raw
			snap.size = int64(len(raw))
			snap.sha256 = contentSHA256(raw)
			return snap, nil
		}
		h := sha256.New()
		_, _ = h.Write(raw)
		rest, copyErr := io.Copy(h, f)
		if copyErr != nil {
			return promotePrimarySnapshot{}, copyErr
		}
		snap.size = int64(len(raw)) + rest
		snap.sha256 = hex.EncodeToString(h.Sum(nil))
		return snap, nil
	}
	h := sha256.New()
	n, copyErr := io.Copy(h, f)
	if copyErr != nil {
		return promotePrimarySnapshot{}, copyErr
	}
	snap.size = n
	snap.sha256 = hex.EncodeToString(h.Sum(nil))
	return snap, nil
}

// resolvedTextLimits leaves room for the project's file, whatever its size, and
// for what a resolution adds to it.
func resolvedTextLimits(original []byte) textfile.Limits {
	return textfile.LimitsForRaw(int64(len(original)) + promoteConflictMaxFileBytes)
}

func promoteMutationPaths(plans []promoteMutation) []string {
	paths := make([]string, 0, len(plans))
	for _, plan := range plans {
		if plan.noop {
			continue
		}
		paths = append(paths, plan.path)
	}
	return paths
}

func promoteMutationIdentities(plans []promoteMutation) []tools.PrimaryMutation {
	identities := make([]tools.PrimaryMutation, 0, len(plans))
	for _, plan := range plans {
		if plan.noop {
			continue
		}
		identities = append(identities, tools.PrimaryMutation{RootID: plan.rootID, RelPath: plan.path})
	}
	return identities
}

func applyOriginalPromoteMutation(promote PromoteRoots, task *api.WorkerTask, plan promoteMutation, verify func(fseffect.Target) error) error {
	if !plan.originalExists {
		return promote.dropPrimary(task, plan.path, verify)
	}
	return promote.writePrimaryBytes(task, plan.path, plan.original, &plan.originalMode, verify)
}
