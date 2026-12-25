package resultlanding

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/resultlineage"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/workspacebaseline"
	"github.com/lycaon/lycaon/pkg/api"
)

// composedLimits bounds what the results tried together may change.
var composedLimits = checkpoint.CompositionLimits{Files: maxJudgedFiles, Bytes: 100 << 20}

// errDoesNotLand reports a result that what it was tried on does not take.
var errDoesNotLand = errors.New("the result does not land")

// resultChanges is what landing a result brings, however the host stores it.
type resultChanges struct {
	manifest checkpoint.Manifest
	contents checkpoint.Contents
	// carried are the other results that land with it.
	carried []string
	// obstacle is why the result cannot land with what it carries.
	obstacle *resultlineage.Obstacle
}

// storedChanges reads the changes of a result stored as a checkpoint, over those
// of the unlanded results it builds on.
func (r resultReader) storedChanges(ctx context.Context, chat ChatResults, task *api.WorkerTask, opened openedCheckpoint) (resultChanges, error) {
	out := resultChanges{manifest: opened.manifest, contents: opened.contents}
	if len(opened.manifest.ParentCheckpoints) == 0 {
		return out, nil
	}
	line, err := chat.Of(task.ID)
	if err != nil {
		return out, err
	}
	out.obstacle = line.Obstacle
	for _, r := range line.Unlanded {
		out.carried = append(out.carried, r.JobID)
	}
	key := opened.manifest.CheckpointID + " " + strings.Join(line.Checkpoints, " ")
	if chat.open != nil {
		if held, ok := chat.open.stacked[key]; ok {
			out.manifest = held
			return out, nil
		}
	}
	if r.stacks == nil {
		return out, fmt.Errorf("a stacked result requires the recovery coordinator")
	}
	stacks, err := r.stacks()
	if err != nil {
		return out, err
	}
	out.manifest, _, err = stacks.EffectiveManifest(ctx, opened.manifest.CheckpointID, line.Checkpoints)
	if err == nil && chat.open != nil {
		if chat.open.stacked == nil {
			chat.open.stacked = map[string]checkpoint.Manifest{}
		}
		chat.open.stacked[key] = out.manifest
	}
	return out, err
}

// heldContents are the contents of a result that no store holds.
type heldContents map[string][]byte

func (h heldContents) ReadBlob(sha string) ([]byte, error) {
	body, ok := h[sha]
	if !ok {
		return nil, fmt.Errorf("content %s is not part of the result", sha)
	}
	return body, nil
}

// workspaceChanges reads what files hold in a result still in its workspace.
func workspaceChanges(ctx context.Context, task *api.WorkerTask, roots []projectroot.RootRef, files []string) (resultChanges, error) {
	held := heldContents{}
	out := resultChanges{contents: held}
	if !session.OverlayWorkspaceAvailable(task) {
		return out, fmt.Errorf("the workspace of job %s is gone", task.ID)
	}
	promote := PromoteRootsForTask(task, roots)
	from, done, err := openWorkspaceFiles(ctx, promote, task)
	if err != nil {
		return out, err
	}
	defer done()
	var size int64
	hold := func(version checkpoint.FileVersion) (layeredfs.EntryKind, string, int64) {
		if !version.Exists {
			return layeredfs.EntryAbsent, "", 0
		}
		sha := contentSHA256(version.Body)
		if _, again := held[sha]; !again {
			held[sha], size = version.Body, size+int64(len(version.Body))
		}
		return layeredfs.EntryRegular, sha, int64(len(version.Body))
	}
	for i, rel := range files {
		identity, err := promote.locateIdentity(task, rel)
		if err != nil {
			return out, err
		}
		base, left, err := from.versions(ctx, rel)
		if err != nil {
			return out, err
		}
		if left.Equal(base) {
			continue
		}
		entry := checkpoint.ManifestEntry{Path: layeredfs.QualifiedPath{RootID: identity.RootID, Rel: filepath.FromSlash(identity.ScopeRel)}, Deleted: !left.Exists}
		if len(roots) == 0 {
			entry.Path.RootID = strings.TrimSpace(task.WorkspaceRootID)
		}
		entry.Base.Kind, entry.Base.SHA256, entry.Base.Size = hold(base)
		entry.Kind, entry.Final.SHA256, entry.Final.Size = hold(left)
		if size > composedLimits.Bytes {
			return out, &checkpoint.CompositionTooLargeError{Files: i + 1, Bytes: size, Limit: composedLimits}
		}
		out.manifest.Entries = append(out.manifest.Entries, entry)
	}
	return out, nil
}

// landings tries open results on the project as it was when first read. Nothing
// is written.
type landings struct {
	from    resultReader
	chat    ChatResults
	tasks   map[string]*api.WorkerTask
	project landedOn
	first   map[string]firstLanding
	// unstored holds the changes of results that no checkpoint stores.
	unstored map[string]resultChanges
	// ordering leaves out the files that only one result changes. How they merge
	// says nothing about an order, and most of what results change is such a file.
	ordering bool
}

// landedOn is the project once some results landed on it.
type landedOn struct {
	on *checkpoint.Composition
	// landed names the results in it, with those they carried.
	landed  []string
	changed []checkpoint.Manifest
	// near reports a path that what landed may touch.
	near func(layeredfs.QualifiedPath) bool
	// writes are the files that the last of them changes.
	writes map[string]bool
}

type firstLanding struct {
	on  landedOn
	err error
}

// trialResult is the result whose merge is looked at, with what is known of it.
type trialResult struct {
	task         *api.WorkerTask
	checkpointID string
	// files are the ones asked about, and conflicts those that keep it from landing now.
	files, conflicts []string
}

// orderLandings are the landings that order open results. One judgement uses
// them for every result.
func (r resultReader) orderLandings(ctx context.Context, chat ChatResults, task *api.WorkerTask) (*landings, error) {
	judging := chat.open != nil && chat.open.judging
	if judging && chat.open.landings != nil {
		return chat.open.landings, nil
	}
	l, err := r.landings(ctx, chat, task)
	if err != nil {
		return nil, err
	}
	l.ordering = true
	if judging {
		chat.open.landings = l
	}
	return l, nil
}

// landings opens the project that a result and its siblings land on.
func (r resultReader) landings(ctx context.Context, chat ChatResults, task *api.WorkerTask) (*landings, error) {
	open, err := r.openTasks(ctx, chat)
	if err != nil {
		return nil, err
	}
	l := &landings{from: r, chat: chat, tasks: map[string]*api.WorkerTask{task.ID: task}, first: map[string]firstLanding{}, unstored: map[string]resultChanges{}}
	for i := range open {
		l.tasks[open[i].ID] = &open[i]
	}
	dirs := map[string]string{}
	for _, task := range l.tasks {
		roots := r.taskRootRefs(ctx, task)
		if len(roots) == 0 {
			roots = []projectroot.RootRef{{ID: strings.TrimSpace(task.WorkspaceRootID), Path: strings.TrimSpace(task.WorkspacePath)}}
		}
		for _, root := range roots {
			if dir, known := dirs[root.ID]; known && dir != root.Path {
				return nil, fmt.Errorf("root %s is both %s and %s", root.ID, dir, root.Path)
			}
			dirs[root.ID] = root.Path
		}
	}
	l.project.on = checkpoint.NewComposition(dirs, composedLimits)
	return l, nil
}

// changes reads what landing a job's result would bring once landed are in the project.
func (l *landings) changes(ctx context.Context, task *api.WorkerTask, checkpointID string, landed []string) (resultChanges, error) {
	roots := l.from.taskRootRefs(ctx, task)
	opened, err := l.chat.openCheckpoint(task, roots, checkpointID)
	if err != nil {
		return resultChanges{}, err
	}
	var files []string
	if l.ordering || !opened.stored {
		if files, err = l.from.openFiles(ctx, l.chat, task); err != nil {
			return resultChanges{}, err
		}
	}
	if l.ordering {
		if files, err = l.from.sharedFiles(ctx, l.chat, files, []string{task.ID}); err != nil {
			return resultChanges{}, err
		}
	}
	if !opened.stored {
		out, held := l.unstored[task.ID]
		if !held {
			if out, err = workspaceChanges(ctx, task, roots, files); err == nil {
				l.unstored[task.ID] = out
			}
		}
		return out, err
	}
	chat := l.chat
	if len(landed) > 0 {
		chat.Lineage = chat.Landed(landed...)
	}
	out, err := l.from.storedChanges(ctx, chat, task, opened)
	if err == nil && l.ordering {
		out.manifest = out.manifest.Keeping(func(path layeredfs.QualifiedPath) bool {
			_, keep := slices.BinarySearch(files, session.QualifyCheckpointPath(path, roots))
			return keep
		})
	}
	return out, err
}

// alone is the project once a job's result landed on it as it is now.
func (l *landings) alone(ctx context.Context, jobID string) (landedOn, error) {
	held, tried := l.first[jobID]
	if !tried {
		held.on, held.err = l.land(ctx, l.project, jobID)
		l.first[jobID] = held
	}
	return held.on, held.err
}

// land is on with a job's result landed on it too, which leaves on as it was.
func (l *landings) land(ctx context.Context, on landedOn, jobID string) (landedOn, error) {
	task := l.tasks[jobID]
	if task == nil {
		return on, fmt.Errorf("job %s has no open result", jobID)
	}
	changes, err := l.changes(ctx, task, "", on.landed)
	if err != nil {
		return on, err
	}
	if changes.obstacle != nil {
		return on, fmt.Errorf("job %s carries %s: %w", jobID, changes.obstacle.Block, errDoesNotLand)
	}
	next, tried, err := l.add(ctx, on, task, changes)
	if err == nil && tried.verdict.needs != "" {
		err = errDoesNotLand
	}
	return next, err
}

// triedLanding is how landing a result on others would go.
type triedLanding struct {
	preview *checkpoint.PromotionPreview
	verdict landingVerdict
}

// verdict applies the rule for landings to a preview of a task's changes.
func (l *landings) verdict(ctx context.Context, task *api.WorkerTask, preview *checkpoint.PromotionPreview) landingVerdict {
	roots := l.from.taskRootRefs(ctx, task)
	var conflicts []string
	for _, conflict := range preview.Conflicts {
		conflicts = append(conflicts, session.QualifyCheckpointPath(conflict.Path, roots))
	}
	var writes []promoteMutation
	for _, change := range preview.PlannedChanges {
		if writesFile(change) {
			writes = append(writes, promoteMutation{
				path: session.QualifyCheckpointPath(change.Path, roots), rootID: change.Path.RootID, target: change.MergedBytes, targetExists: true,
			})
		}
	}
	return decideLanding(ctx, conflicts, writes, nil)
}

// writesFile reports whether a planned change puts a file's text in the project.
func writesFile(change checkpoint.PlannedChange) bool {
	return change.Action == checkpoint.ActionWriteRegular || change.Action == checkpoint.ActionReplaceDirWithRegular
}

// add tries to land changes on on. What it returns is on when they do not land.
func (l *landings) add(ctx context.Context, on landedOn, task *api.WorkerTask, changes resultChanges) (landedOn, triedLanding, error) {
	composed := on.on.Fork()
	preview, err := composed.Add(changes.manifest, changes.contents)
	if err != nil {
		return on, triedLanding{}, err
	}
	tried := triedLanding{preview: preview, verdict: l.verdict(ctx, task, preview)}
	if tried.verdict.needs != "" {
		return on, tried, nil
	}
	next := landedOn{
		on: composed, landed: slices.Concat(on.landed, []string{task.ID}, changes.carried),
		changed: append(slices.Clone(on.changed), changes.manifest), writes: map[string]bool{},
	}
	next.near = beside(next.changed)
	roots := l.from.taskRootRefs(ctx, task)
	for _, change := range preview.PlannedChanges {
		next.writes[session.QualifyCheckpointPath(change.Path, roots)] = true
	}
	return next, tried, nil
}

// conflicts lists the files that keep a result from landing on on. Only those near
// what landed there are merged again: the others end as they do on the project.
func (l *landings) conflicts(ctx context.Context, on landedOn, of trialResult) ([]string, error) {
	changes, err := l.changes(ctx, of.task, of.checkpointID, on.landed)
	if err != nil {
		return nil, err
	}
	roots := l.from.taskRootRefs(ctx, of.task)
	var out []string
	add := func(rel string) {
		if !slices.Contains(out, rel) {
			out = append(out, rel)
		}
	}
	for _, entry := range changes.manifest.Entries {
		if rel := session.QualifyCheckpointPath(entry.Path, roots); !on.near(entry.Path) && slices.Contains(of.conflicts, rel) {
			add(rel)
		}
	}
	preview, err := on.on.Preview(changes.manifest.Keeping(on.near), changes.contents)
	if err != nil {
		return nil, err
	}
	all, err := l.from.openFiles(ctx, l.chat, of.task)
	if err != nil {
		return nil, err
	}
	for _, rel := range l.verdict(ctx, of.task, preview).files {
		if _, listed := slices.BinarySearch(all, rel); listed && !slices.Contains(of.files, rel) {
			// Only some of the result's files are asked about.
			continue
		}
		add(rel)
	}
	return out, nil
}

// beside reports whether a path is one that the manifests change, holds one, or
// is held by one that is more than a folder.
func beside(manifests []checkpoint.Manifest) func(layeredfs.QualifiedPath) bool {
	at, above := map[layeredfs.QualifiedPath]bool{}, map[layeredfs.QualifiedPath]bool{}
	parents := func(path layeredfs.QualifiedPath, visit func(layeredfs.QualifiedPath) bool) bool {
		for rel := filepath.Dir(path.Rel); rel != "." && rel != string(filepath.Separator); rel = filepath.Dir(rel) {
			if visit(layeredfs.QualifiedPath{RootID: path.RootID, Rel: rel}) {
				return true
			}
		}
		return false
	}
	for _, m := range manifests {
		for _, entry := range m.Entries {
			folder := entry.Kind == layeredfs.EntryDirectory && !entry.Deleted && !entry.DirectoryReplaced
			at[entry.Path] = at[entry.Path] || !folder
			parents(entry.Path, func(parent layeredfs.QualifiedPath) bool { above[parent] = true; return false })
		}
	}
	return func(path layeredfs.QualifiedPath) bool {
		_, same := at[path]
		return same || above[path] || parents(path, func(parent layeredfs.QualifiedPath) bool { return at[parent] })
	}
}

var errNotAFile = errors.New("not a regular file")

// resultFiles reads the files a result changes, however the host stores it.
type resultFiles interface {
	// versions is a file as the result was given it and as the result leaves it.
	versions(ctx context.Context, rel string) (base, left checkpoint.FileVersion, err error)
}

// openResultFiles opens a job's result: its checkpoint, composed with the
// unlanded results it builds on, or its workspace against the stored baseline.
func (r resultReader) openResultFiles(ctx context.Context, chat ChatResults, task *api.WorkerTask, checkpointID string) (resultFiles, func(), error) {
	roots := r.taskRootRefs(ctx, task)
	opened, err := chat.openCheckpoint(task, roots, checkpointID)
	if err != nil {
		return nil, nil, err
	}
	if !opened.stored {
		files, done, err := openWorkspaceFiles(ctx, PromoteRootsForTask(task, roots), task)
		return files, done, err
	}
	changes, err := r.storedChanges(ctx, chat, task, opened)
	if err != nil {
		return nil, nil, err
	}
	files := storedFiles{store: opened.contents, entries: make(map[string]checkpoint.ManifestEntry, len(changes.manifest.Entries))}
	for _, entry := range changes.manifest.Entries {
		files.entries[session.QualifyCheckpointPath(entry.Path, roots)] = entry
	}
	return files, func() {}, nil
}

// workspaceFiles is a result still in its workspace.
type workspaceFiles struct {
	baseline *workspacebaseline.Reader
	promote  PromoteRoots
	task     *api.WorkerTask
}

func openWorkspaceFiles(ctx context.Context, promote PromoteRoots, task *api.WorkerTask) (workspaceFiles, func(), error) {
	baseline, err := workspacebaseline.Open(ctx, task.WorkspaceBaselinePath, workspacebaseline.ContentStore(task.WorkspaceBaselinePath))
	if err != nil {
		return workspaceFiles{}, nil, err
	}
	return workspaceFiles{baseline: baseline, promote: promote, task: task}, func() { _ = baseline.Close() }, nil
}

func (w workspaceFiles) versions(ctx context.Context, rel string) (base, left checkpoint.FileVersion, err error) {
	identity, err := w.promote.locateIdentity(w.task, rel)
	if err != nil {
		return base, left, err
	}
	base.Body, base.Exists, err = w.baseline.Bytes(ctx, projectroot.BaselineDisplayPath(w.promote.Roots, identity.RootID, identity.ScopeRel))
	if err != nil {
		return base, left, err
	}
	left.Body, err = readPromoteFile(identity.Branch)
	left.Exists = err == nil
	if os.IsNotExist(err) {
		err = nil
	}
	return base, left, err
}

func (w workspaceFiles) land(ctx context.Context, rel string, project checkpoint.FileVersion) (checkpoint.FileMerge, error) {
	base, left, err := w.versions(ctx, rel)
	if err != nil {
		return checkpoint.FileMerge{}, err
	}
	// A path without a change, or a workspace that is gone, asks for nothing.
	if left.Equal(base) || project.Equal(base) && !session.OverlayWorkspaceAvailable(w.task) {
		return checkpoint.FileMerge{Result: project}, nil
	}
	return checkpoint.MergeFile(base, project, left), nil
}

// storedFiles is a result stored as a checkpoint.
type storedFiles struct {
	store   checkpoint.Contents
	entries map[string]checkpoint.ManifestEntry
}

func (f storedFiles) versions(_ context.Context, rel string) (base, left checkpoint.FileVersion, err error) {
	entry, ok := f.entries[rel]
	if !ok {
		return base, left, fmt.Errorf("the result does not change %s", rel)
	}
	if len(entry.CandidateBases) > 0 {
		return base, left, fmt.Errorf("%s has more than one possible earlier version", rel)
	}
	if entry.DirectoryReplaced {
		return base, left, fmt.Errorf("%s: %w", rel, errNotAFile)
	}
	if base, err = f.version(rel, entry.Base.Kind, entry.Base.SHA256); err != nil || entry.Deleted {
		return base, left, err
	}
	left, err = f.version(rel, entry.Kind, entry.Final.SHA256)
	return base, left, err
}

func (f storedFiles) version(rel string, kind layeredfs.EntryKind, sha string) (checkpoint.FileVersion, error) {
	switch kind {
	case layeredfs.EntryAbsent:
		return checkpoint.FileVersion{}, nil
	case layeredfs.EntryRegular:
		body, err := f.store.ReadBlob(sha)
		return checkpoint.FileVersion{Exists: err == nil, Body: body}, err
	default:
		return checkpoint.FileVersion{}, fmt.Errorf("%s: %w", rel, errNotAFile)
	}
}
