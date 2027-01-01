package worker

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"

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
	path           string
	rootID         string
	original       checkpoint.Content
	originalExists bool
	originalMode   os.FileMode
	target         checkpoint.Content
	targetExists   bool
	// authored records that the target bytes came from caller-supplied content or hunks.
	authored bool
	// notFile means that a side is a folder or a link, which only a checkpoint can land.
	notFile bool
	// noop records an observed live path that neither writes nor deletes in the project.
	noop bool
	live *liveLanding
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
	plan := promoteMutation{
		path: path, rootID: identity.RootID, notFile: special, original: original, originalExists: originalExists, originalMode: originalMode, targetExists: true,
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
				// A choice settles only what the sides disagree about: text that joins keeps both edits.
				file, found, err := baseline.Lookup(ctx, path)
				if err != nil {
					return promoteMutation{}, false, err
				}
				present := found && !file.Deleted
				if snapshotMatchesBaseline(file, present, plan.target, 0, false) {
					plan.target = project.content
				} else if base := recordedVersion(ctx, baseline, path, file, present); base.read && !project.content.Large && !plan.target.Large {
					if joined, _, cause := checkpoint.MergeVersions(base.body, project.content.Body, plan.target.Body); cause == "" {
						plan.target = checkpoint.HeldContent(joined)
					}
				}
			}
		} else if entry.Deleted || entry.Kind == layeredfs.EntryAbsent {
			plan.targetExists = false
		}
	case "", api.WorkerPromoteResolutionActionKeepBoth:
		var body []byte
		if len(res.Hunks) > 0 {
			body, err = resolveHunkBytes(ctx, project, path, res.Hunks, shownFiles, store, entry, baseline, plan.live)
		} else {
			body, err = resolvedPrimaryBytes(original, originalExists, path, res)
		}
		plan.authored = true
		plan.target = checkpoint.HeldContent(body)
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
			choice = checkpoint.ConflictResolution{Choice: checkpoint.ResolutionManualBytes, ManualBytes: plan.target.Body}
			if api.WorkerPromoteResolutionAction(strings.TrimSpace(string(byPath[path].Action))) == api.WorkerPromoteResolutionActionKeepTheirs {
				choice = checkpoint.ConflictResolution{Choice: checkpoint.ResolutionApplyWorker}
			}
		}
		choices[path] = choice
	}
	return choices
}

func resolvedPrimaryBytes(project checkpoint.Content, originalExists bool, path string, res api.WorkerPromoteResolution) ([]byte, error) {
	if strings.TrimSpace(res.Content) == "" {
		return nil, fmt.Errorf("keep_both for %q needs merged content or hunks; choose keep_theirs, keep_ours, or drop for an overlapping edit", path)
	}
	encoding := textfile.UTF8
	if originalExists {
		var err error
		if encoding, err = contentEncoding(project); err != nil {
			return nil, err
		}
	}
	return textfile.EncodeBounded(res.Content, encoding, resolvedTextLimits)
}

// contentEncoding judges a large file by how it starts.
func contentEncoding(content checkpoint.Content) (string, error) {
	body := content.Body
	if content.Large {
		var start fileStart
		if err := content.Source(&start); err != nil {
			return "", err
		}
		body = textfile.TrimIncompleteTail(start.body)
	}
	doc, _, err := textfile.Open(body, resolvedTextLimits)
	return doc.Encoding(), err
}

// fileStart keeps the start of what is written to it.
type fileStart struct{ body []byte }

func (s *fileStart) Write(raw []byte) (int, error) {
	s.body = append(s.body, raw[:min(len(raw), promoteConflictMaxFileBytes-len(s.body))]...)
	return len(raw), nil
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
	originalExists := project.exists
	shown, hasShown := shownFiles[path]
	if store != nil && hasShown && !shown.matches(project, live) {
		return nil, errHunkConflictReopen
	}
	// A file this large was never shown in sections.
	if !originalExists || project.content.Large {
		return nil, errHunkConflictReopen
	}
	original := project.content.Body
	doc, _, err := textfile.Open(original, resolvedTextLimits)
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
		if live == nil || !live.worker.exists || live.worker.content.Large {
			return nil, errHunkConflictReopen
		}
		if baseline == nil {
			return nil, fmt.Errorf("hunk resolution for %q requires a workspace baseline", path)
		}
		wRaw := live.worker.content.Body
		wDoc, _, err := textfile.Open(wRaw, resolvedTextLimits)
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
		wRaw, err := store.ReadBlobLimited(entry.Final.SHA256, checkpoint.MaxMergeBytes)
		if errors.Is(err, textfile.ErrRawTooLarge) {
			return nil, errHunkConflictReopen
		}
		if err != nil {
			return nil, err
		}
		wDoc, _, err := textfile.Open(wRaw, resolvedTextLimits)
		if err != nil || (len(original) > 0 && wDoc.Encoding() != doc.Encoding()) {
			return nil, errHunkConflictReopen
		}
		workerText = wDoc.Text()
		switch {
		case entry.Base.Kind == layeredfs.EntryAbsent:
			baseText = ""
		case entry.Base.Kind == layeredfs.EntryRegular && entry.Base.SHA256 != "":
			bRaw, err := store.ReadBlobLimited(entry.Base.SHA256, checkpoint.MaxMergeBytes)
			if errors.Is(err, textfile.ErrRawTooLarge) {
				return nil, errHunkConflictReopen
			}
			if err != nil {
				return nil, err
			}
			bDoc, _, err := textfile.Open(bRaw, resolvedTextLimits)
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
	return textfile.EncodeBounded(string(merged), doc.Encoding(), resolvedTextLimits)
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

// resolvedTextLimits leaves room for the largest version that is held to join edits, and for what a
// resolution adds to it. A replacement for a larger file has the same room.
var resolvedTextLimits = textfile.LimitsForRaw(checkpoint.MaxMergeBytes + promoteConflictMaxFileBytes)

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
	return promote.writePrimaryBytes(task, plan.path, plan.original.Body, &plan.originalMode, verify)
}
