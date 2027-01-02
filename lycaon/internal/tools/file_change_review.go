package tools

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"iter"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/agentpolicy"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sourceblob"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/pkg/api"
)

// FileChangeTargetIndex is the file-change target naming a Git staging change.
const FileChangeTargetIndex = "index"

// FileChange binds a display preview to the resolved mutation paths.
type FileChange struct {
	// RecoveryLoss requires consent for a removal the host cannot undo.
	RecoveryLoss bool
	// Repositories counts Git repositories that go with a folder and need consent.
	Repositories int
	// Removes marks a change that only takes an entry away.
	Removes  bool
	Preview  api.ApprovalFileChange
	Path     string
	FromPath string
	// Folder marks a change of a whole folder at Path.
	Folder bool
	// Kind says what happens to the files. Empty means the preview's content.
	Kind hitl.FileChangeKind
	// Announced marks a change that the card shows for the whole command, before
	// the step that makes it has worked out the result. Its answer holds for what
	// that step does to the file as it was shown.
	Announced bool
	// FoundName marks a file whose name neither the call nor a person chose.
	FoundName bool
}

// ChangesFiles reports a change to files a person may have to review: their
// text, their place or their metadata. Staging and a new folder change none.
func (c FileChange) ChangesFiles() bool {
	return c.Preview.Target != FileChangeTargetIndex && !c.makesFolder()
}

// makesFolder reports a change that only creates a folder.
func (c FileChange) makesFolder() bool {
	return c.Folder && c.Preview.Operation == string(api.SourceChangeOpCreate)
}

// Target states what the change does to one of its paths, exactly enough that
// another change of the same file is not mistaken for it.
func (c FileChange) Target(path string) hitl.NativePathTarget {
	kind := c.Kind
	switch {
	case c.Preview.Target == FileChangeTargetIndex:
		kind = hitl.FileStaging
	case kind == "":
		kind = hitl.FileContent
	}
	if c.Announced {
		// The command works the result out after the answer, as a shown command does.
		return hitl.NativePathTarget{Path: path, Write: true, Change: hitl.FileContent, RecoveryLoss: c.RecoveryLoss, Repositories: c.Repositories, FoundName: c.FoundName}
	}
	result := c.Preview.Operation + ":" + c.Preview.AfterSHA256 + ":" + c.Preview.PreviewNote
	if c.FromPath != "" {
		result += ":" + c.FromPath + ":" + c.Path
	}
	return hitl.NativePathTarget{Path: path, Write: true, Change: kind, Result: result, RecoveryLoss: c.RecoveryLoss, Repositories: c.Repositories, FoundName: c.FoundName}
}

// Matches reports whether c and other describe the exact same file change
// across paths, kind, operation, before/after hashes, preview note, and
// recovery-loss status.
func (c FileChange) Matches(other FileChange) bool {
	return c.Target(c.Path) == other.Target(other.Path) &&
		c.Target(c.FromPath) == other.Target(other.FromPath) &&
		c.Preview.BeforeSHA256 == other.Preview.BeforeSHA256
}

// FileChangeReviewer runs the ordinary approval gate with prepared file evidence.
type FileChangeReviewer func(context.Context, []FileChange) error

// FileChangeAsks reports whether a prepared change needs a person's answer. An
// error means the change is refused without asking. A call that can ask nobody
// has none.
type FileChangeAsks func(context.Context, FileChange) (bool, error)

type approvedFileChangesKey struct{}

// WithApprovedFileChanges marks changes already approved in a coupled upfront
// review so subsequent individual halves on the same context do not re-ask.
func WithApprovedFileChanges(ctx context.Context, changes ...FileChange) context.Context {
	if len(changes) == 0 {
		return ctx
	}
	existing, _ := ctx.Value(approvedFileChangesKey{}).([]FileChange)
	merged := make([]FileChange, 0, len(existing)+len(changes))
	merged = append(merged, existing...)
	merged = append(merged, changes...)
	return context.WithValue(ctx, approvedFileChangesKey{}, merged)
}

func filterApprovedFileChanges(ctx context.Context, changes []FileChange) []FileChange {
	approved, _ := ctx.Value(approvedFileChangesKey{}).([]FileChange)
	if len(approved) == 0 {
		return changes
	}
	var remaining []FileChange
	for _, change := range changes {
		matched := false
		for _, done := range approved {
			if change.Matches(done) {
				matched = true
				break
			}
		}
		if !matched {
			remaining = append(remaining, change)
		}
	}
	return remaining
}

// ReviewFileChanges authorizes prepared changes before they reach their
// destinations. It is the only place that decides review and progress and that
// reserves a worker's files, so every write calls it, whoever owns the file. A
// review can wait for a person, so progress is checked again after it, and only
// an approved change reserves. A refusal is a *toolrejection.ChangeRefused.
func (tc ToolContext) ReviewFileChanges(ctx context.Context, changes ...FileChange) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	targets := tc.workerWriteTargets(changes)
	err := tc.checkWorkerScope(ctx, targets)
	if err == nil {
		err = tc.checkMutationProgress(ctx, changes)
	}
	if err == nil {
		err = reviewFileChanges(ctx, tc, changes)
	}
	if err == nil {
		err = tc.checkMutationProgress(ctx, changes)
	}
	if err == nil {
		err = tc.reserveWorkerFiles(ctx, targets)
	}
	if err == nil || ctx.Err() != nil {
		return err
	}
	return &toolrejection.ChangeRefused{Err: err}
}

// workerWriteTargets lists the files that a worker is about to change. Its
// scratch belongs to it alone and needs no reservation.
func (tc ToolContext) workerWriteTargets(changes []FileChange) []WorkerWriteTarget {
	if strings.TrimSpace(tc.Identity.WorkerJobID) == "" || tc.Source.WorkerCoord == nil {
		return nil
	}
	var targets []WorkerWriteTarget
	for _, change := range changes {
		if change.Preview.Target == FileChangeTargetIndex {
			continue
		}
		for _, path := range []string{change.Path, change.FromPath} {
			if path == "" {
				continue
			}
			root, rel, ok := tc.SourceLocation(path)
			if !ok && tc.InSessionScratch(path) {
				continue
			}
			target := WorkerWriteTarget{Path: path}
			if ok && rel != "" && rel != "." && !change.makesFolder() {
				target = WorkerWriteTarget{RootID: root.ID, Path: projectroot.DisplayPath(tc.Source.Roots, tc.Source.ActiveRootID, root.ID, rel)}
			}
			targets = append(targets, target)
		}
	}
	return targets
}

func (tc ToolContext) checkWorkerScope(ctx context.Context, targets []WorkerWriteTarget) error {
	if len(targets) == 0 {
		return nil
	}
	return tc.Source.WorkerCoord.CheckWorkerScope(ctx, tc, targets[0].Path)
}

func (tc ToolContext) reserveWorkerFiles(ctx context.Context, targets []WorkerWriteTarget) error {
	if len(targets) == 0 {
		return nil
	}
	return tc.Source.WorkerCoord.BeforeWorkerWrite(ctx, tc, targets...)
}

func (tc ToolContext) checkMutationProgress(ctx context.Context, changes []FileChange) error {
	if tc.Effects.CheckMutationProgress == nil {
		return nil
	}
	for _, change := range changes {
		if change.Removes || change.Preview.RootID == "" || change.Preview.Target == FileChangeTargetIndex {
			continue
		}
		if err := tc.Effects.CheckMutationProgress(ctx, change.Preview.RootID, change.Path); err != nil {
			return err
		}
	}
	return nil
}

// ReviewRuledFiles asks once about the files in a folder that a path rule
// covers, before one change takes the folder as a whole. That change has its own
// review, which also reserves a worker's files.
func (tc ToolContext) ReviewRuledFiles(ctx context.Context, changes []FileChange) error {
	return reviewFileChanges(ctx, tc, changes)
}

func reviewFileChanges(ctx context.Context, tc ToolContext, changes []FileChange) error {
	if err := tc.checkProjectChangeRule(ctx, changes); err != nil {
		return err
	}
	if err := tc.checkChangeTargets(ctx, changes...); err != nil {
		return err
	}
	changes = filterApprovedFileChanges(ctx, changes)
	if len(changes) == 0 {
		return nil
	}
	if tc.Files.FileChangeReview != nil {
		if err := tc.Files.FileChangeReview(ctx, changes); err != nil {
			return err
		}
		return ctx.Err()
	}
	for _, change := range changes {
		if change.RecoveryLoss || change.Repositories > 0 {
			return &toolrejection.ToolReject{Code: policycode.SourceRecoveryApprovalUnavailable, Data: map[string]any{"path": change.Path}}
		}
		if change.Preview.Target == FileChangeTargetIndex {
			continue
		}
		for _, path := range []string{change.Path, change.FromPath} {
			if path == "" {
				continue
			}
			if _, policy := tc.AgentPolicyTarget(path); policy {
				return &toolrejection.ToolReject{Code: policycode.FileChangeApprovalUnavailable, Data: map[string]any{"path": path}}
			}
		}
	}
	return nil
}

func (tc ToolContext) checkChangeTargets(ctx context.Context, changes ...FileChange) error {
	var targets []agentpolicy.Target
	for _, change := range changes {
		for _, path := range []string{change.Path, change.FromPath} {
			targets = append(targets, agentpolicy.Target{Path: path, Mutation: true})
		}
	}
	return tc.CheckPolicyTargets(ctx, targets)
}

// ReviewSeparateFileChanges authorizes prepared changes that stand on their own,
// and returns the outcome of each. Refusing one leaves the others. All that need
// a person are shown in one request, and its answer holds for all of them.
func (tc ToolContext) ReviewSeparateFileChanges(ctx context.Context, changes []FileChange) []error {
	outcomes := make([]error, len(changes))
	var asked []FileChange
	var positions []int
	for i, change := range changes {
		if tc.Files.FileChangeAsks != nil {
			err := tc.checkProjectChangeRule(ctx, []FileChange{change})
			if err == nil {
				err = tc.checkChangeTargets(ctx, change)
			}
			asks := false
			if err == nil {
				asks, err = tc.Files.FileChangeAsks(ctx, change)
			}
			if err != nil {
				outcomes[i] = err
				continue
			}
			if asks {
				asked, positions = append(asked, change), append(positions, i)
				continue
			}
		}
		outcomes[i] = tc.ReviewFileChanges(ctx, change)
	}
	if len(asked) == 0 {
		return outcomes
	}
	answer := tc.ReviewFileChanges(ctx, asked...)
	for _, i := range positions {
		outcomes[i] = answer
	}
	return outcomes
}

// AgentPolicyTarget classifies a change against this invocation's project roots.
func (tc ToolContext) AgentPolicyTarget(path string) (hitl.AgentPolicyTarget, bool) {
	return hitl.AgentPolicyTargetFor(path, ProjectWriteRoot(tc), ConfineRootsForAction(tc)...)
}

// contentReviews carries one invocation's content decisions. Keys hold the
// reviewed text with managed values echoed as references, the same text a
// native tool's preview carries, so review and gate hash to one key. Content
// without a comparison is keyed by the hashes of its exact bytes.
type contentReviews struct {
	mu sync.Mutex
	// decided maps a reviewed proposal to the final bytes the person approved.
	decided map[contentReviewKey]string
	// covered holds approved final bytes the gate releases exactly once.
	covered map[contentReviewKey]bool
}

type contentReviewKey struct {
	path          string
	before, after [32]byte
}

func contentReview(path, before, after string) contentReviewKey {
	return contentReviewKey{fspath.CanonicalPath(path), sha256.Sum256([]byte(before)), sha256.Sum256([]byte(after))}
}

func uncomparedReview(path, beforeSHA256, afterSHA256 string) (contentReviewKey, bool) {
	key := contentReviewKey{path: fspath.CanonicalPath(path)}
	if n, err := hex.Decode(key.after[:], []byte(afterSHA256)); err != nil || n != len(key.after) {
		return contentReviewKey{}, false
	}
	if beforeSHA256 == "" {
		return key, true
	}
	n, err := hex.Decode(key.before[:], []byte(beforeSHA256))
	return key, err == nil && n == len(key.before)
}

// UncomparedDecision reports whether a person approved exactly these bytes in
// the invocation, and covers them at the gate again.
func (tc ToolContext) UncomparedDecision(path, beforeSHA256, afterSHA256 string) bool {
	r := tc.Files.contentReviews
	key, ok := uncomparedReview(path, beforeSHA256, afterSHA256)
	if r == nil || !ok {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.decided[key]; !ok {
		return false
	}
	r.coverKey(key)
	return true
}

// RecordUncomparedApproval records the bytes a content checkpoint approved as a
// whole. The gate releases exactly those bytes once.
func (tc ToolContext) RecordUncomparedApproval(path, beforeSHA256, afterSHA256 string) {
	r := tc.Files.contentReviews
	key, ok := uncomparedReview(path, beforeSHA256, afterSHA256)
	if r == nil || !ok {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.decide(key, "")
	r.coverKey(key)
}

// ContentDecision returns the final bytes already approved for this exact
// proposal in the invocation and covers them at the gate again.
func (tc ToolContext) ContentDecision(path, before, proposed string) (string, bool) {
	r := tc.Files.contentReviews
	if r == nil {
		return "", false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	final, ok := r.decided[contentReview(path, before, proposed)]
	if !ok {
		return "", false
	}
	r.cover(path, before, final)
	return final, true
}

// RecordContentApproval records the final bytes a content checkpoint approved
// for a proposal. The gate releases exactly those bytes once.
func (tc ToolContext) RecordContentApproval(path, before, proposed, final string) {
	r := tc.Files.contentReviews
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.decide(contentReview(path, before, proposed), final)
	r.cover(path, before, final)
}

func (r *contentReviews) decide(key contentReviewKey, final string) {
	if r.decided == nil {
		r.decided = make(map[contentReviewKey]string)
	}
	r.decided[key] = final
}

func (r *contentReviews) cover(path, before, final string) {
	r.coverKey(contentReview(path, before, final))
}

func (r *contentReviews) coverKey(key contentReviewKey) {
	if r.covered == nil {
		r.covered = make(map[contentReviewKey]bool)
	}
	r.covered[key] = true
}

func (r *contentReviews) consume(changes []FileChange) bool {
	if r == nil || len(changes) == 0 {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	keys := make([]contentReviewKey, 0, len(changes))
	for _, change := range changes {
		p := change.Preview
		if p.Target == FileChangeTargetIndex || change.FromPath != "" || (p.Operation != string(api.SourceChangeOpWrite) && p.Operation != string(api.SourceChangeOpCreate)) {
			return false
		}
		// A preview with a note does not show the whole change, so only the
		// approval of its exact bytes covers it.
		key := contentReview(change.Path, p.Before, p.After)
		if p.PreviewNote != "" || !r.covered[key] {
			exact, ok := uncomparedReview(change.Path, p.BeforeSHA256, p.AfterSHA256)
			if !ok || !r.covered[exact] {
				return false
			}
			key = exact
		}
		keys = append(keys, key)
	}
	for _, key := range keys {
		delete(r.covered, key)
	}
	return true
}

// ConsumeContentApproval releases the exact bytes reviewed in this invocation once.
func (tc ToolContext) ConsumeContentApproval(changes []FileChange) bool {
	return tc.Files.contentReviews.consume(changes)
}

// PreviewSizeOnly stands for a file that a review shows before its text is read.
const PreviewSizeOnly = "The change identifies the file and its size, without its text."

// PreviewOmitted stands in for text that a review has no room for.
const PreviewOmitted = "Text preview omitted to keep this review within its content limit. The change identifies its size and content hash."

// FileChangeText returns the text a review shows for one side of a change, or the
// note that stands in for bytes it cannot show.
func FileChangeText(raw []byte, size int64) (string, string) {
	if size > sourceblob.MaxRevisionContentBytes {
		return "", "This file is too large for a text preview. The change identifies its size and content hash."
	}
	if size > int64(len(raw)) {
		return "", PreviewOmitted
	}
	if len(raw) == 0 {
		return "", ""
	}
	text, _, err := textfile.Decode(raw, textfile.LimitsForRaw(sourceblob.MaxRevisionContentBytes))
	if err != nil {
		return "", "This file has no text preview. The change identifies its size and content hash."
	}
	return text, ""
}

// FileBefore describes the existing file a whole-file change replaces. When
// Bytes is omitted (for example, a file above the text preview limit), Size and
// SHA256 still carry what was measured on disk.
type FileBefore struct {
	Exists bool
	Bytes  []byte
	Size   int64
	SHA256 string
}

// FileBeforeBytes constructs a FileBefore from bytes already held in memory.
func FileBeforeBytes(raw []byte, exists bool) FileBefore {
	if !exists {
		return FileBefore{}
	}
	return FileBefore{
		Exists: true,
		Bytes:  raw,
		Size:   int64(len(raw)),
		SHA256: textfile.SHA256(raw),
	}
}

// ContentChange describes a whole-file change whose replacement bytes the caller holds.
func ContentChange(tc ToolContext, path string, before FileBefore, after []byte) FileChange {
	preview := api.ApprovalFileChange{
		Path: path, Operation: string(api.SourceChangeOpCreate),
		AfterSHA256: textfile.SHA256(after), AfterBytes: int64(len(after)),
	}
	innermost := ""
	for _, root := range tc.Source.Roots {
		if rel, err := filepath.Rel(root.Path, path); err == nil && filepath.IsLocal(rel) && len(root.Path) > len(innermost) {
			innermost, preview.RootID, preview.Path = root.Path, root.ID, filepath.ToSlash(rel)
		}
	}
	var beforeNote string
	if before.Exists {
		preview.Operation = string(api.SourceChangeOpWrite)
		preview.BeforeSHA256, preview.BeforeBytes = before.SHA256, before.Size
		preview.Before, beforeNote = FileChangeText(before.Bytes, before.Size)
	}
	preview.After, preview.PreviewNote = FileChangeText(after, preview.AfterBytes)
	if preview.PreviewNote == "" {
		preview.PreviewNote = beforeNote
	}
	return FileChange{Preview: preview, Path: path}
}

// FileReadReviewer asks a person's path rules about files that are open but not
// read yet. approved is the file access of the caller that opened them. For a
// program, whose files no card could name before it ran, it asks about
// sensitive places too.
type FileReadReviewer func(ctx context.Context, approved []pathgrant.Path, reads FileReads) error

// FileReads are the files of one reading step.
type FileReads struct {
	Paths []string
	// Changes are files the same call goes on to change with what it reads, so
	// that one question covers both.
	Changes []string
	// Program marks files that a program opens itself.
	Program bool
}

// FileAsks reports whether a call that names the file is asked before it reads
// or changes it, as long as nobody has answered for that file.
type FileAsks func(path string, write bool) bool

// ReviewFileReads authorizes reading files at the absolute paths the host
// reached. Files that belong to one step are asked together.
func (tc ToolContext) ReviewFileReads(ctx context.Context, paths ...string) error {
	return tc.reviewFileReads(ctx, paths, false)
}

// ReadingToChange returns the context for reading files whose contents the call
// needs to prepare its change of paths.
func (tc ToolContext) ReadingToChange(paths ...string) ToolContext {
	tc.Files.changesAfterRead = slices.DeleteFunc(slices.Clone(paths), func(path string) bool { return path == "" })
	return tc
}

// ReviewProgramReads is ReviewFileReads for files that a program opens itself.
func (tc ToolContext) ReviewProgramReads(ctx context.Context, paths ...string) error {
	return tc.reviewFileReads(ctx, paths, true)
}

func (tc ToolContext) reviewFileReads(ctx context.Context, paths []string, program bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if tc.Files.FileReadReview == nil || len(paths) == 0 {
		return nil
	}
	if err := tc.Files.FileReadReview(ctx, tc.Files.ApprovedFileAccess, FileReads{Paths: paths, Changes: tc.Files.changesAfterRead, Program: program}); err != nil {
		return err
	}
	return ctx.Err()
}

// FilePlacer tells where files lie among the caller's attached folders. A
// worker's copy of a file has the place of the file it copies.
type FilePlacer struct {
	folders []placedFolder
	areas   projectroot.SessionAreas
}

type placedFolder struct {
	root projectroot.RootRef
	// dir is the caller's copy of the folder and home the folder itself.
	dir, home string
}

// NewFilePlacer resolves the caller's folders once for placing many files.
func NewFilePlacer(tc ToolContext) FilePlacer {
	placer := FilePlacer{areas: projectroot.SessionAreas{
		Scratch: fspath.CanonicalPath(tc.Host.SessionScratchDir), Output: fspath.CanonicalPath(tc.Host.SessionOutputDir),
	}}
	for _, root := range ProjectFolders(tc) {
		dir, err := CallerRootDir(tc, root)
		if err != nil {
			continue
		}
		placer.folders = append(placer.folders, placedFolder{root: root, dir: fspath.CanonicalPath(dir), home: fspath.CanonicalPath(root.Path)})
	}
	return placer
}

// ProjectFolders are the project's folders, without the host's namespaces and
// the approved folders outside the project.
func ProjectFolders(tc ToolContext) []projectroot.RootRef {
	return slices.DeleteFunc(slices.Clone(tc.Source.Roots), func(root projectroot.RootRef) bool { return !isProjectFolder(root) })
}

func isProjectFolder(root projectroot.RootRef) bool {
	return !root.External && !root.Outside && root.Path != ""
}

// Folders are the attached folders the placer knows.
func (p FilePlacer) Folders() []projectroot.RootRef {
	folders := make([]projectroot.RootRef, 0, len(p.folders))
	for _, folder := range p.folders {
		folders = append(folders, folder.root)
	}
	return folders
}

// Of returns the places of the file at path: of the entry itself and, for a
// link, of the file it leads to. Nested folders each give a place.
func (p FilePlacer) Of(path string) []projectroot.Place {
	entry := fspath.EntryPath(path)
	places := p.at(entry)
	if target := fspath.CanonicalPath(path); target != "" && target != entry {
		for i := range places {
			places[i].Link = pathgrant.NamedLink(path, target)
		}
		places = append(places, p.at(target)...)
	}
	if info, err := os.Stat(path); err == nil && info.IsDir() {
		for i := range places {
			places[i].Folder = true
		}
	}
	return places
}

// OfFound is Of for an entry a listing gave, at its canonical path.
func (p FilePlacer) OfFound(entry string) []projectroot.Place {
	info, err := os.Lstat(entry)
	if err != nil || info.Mode()&fs.ModeSymlink != 0 {
		return p.Of(entry)
	}
	places := p.at(entry)
	for i := range places {
		places[i].Folder = info.IsDir()
	}
	return places
}

// Contents yields the places that files of the folders at from have, or get,
// below the folder at end. It yields none for a folder it cannot read through;
// a folder that is not there holds no file. The folders are read once, when the
// first question is asked.
func (p FilePlacer) Contents(ctx context.Context, end string, from ...string) iter.Seq[[]projectroot.Place] {
	base := fspath.CanonicalPath(end)
	contents := sync.OnceValue(func() [][]projectroot.Place {
		var files [][]projectroot.Place
		for _, dir := range slices.Compact(from) {
			err := filepath.WalkDir(dir, func(file string, entry fs.DirEntry, err error) error {
				if errors.Is(err, fs.ErrNotExist) && file == dir {
					return nil
				}
				if err != nil {
					return err
				}
				if entry.IsDir() {
					return ctx.Err()
				}
				rel, err := filepath.Rel(dir, file)
				if err != nil {
					return err
				}
				files = append(files, p.at(filepath.Join(base, rel)))
				return nil
			})
			if err != nil {
				files = append(files, nil)
			}
		}
		return files
	})
	return func(yield func([]projectroot.Place) bool) {
		for _, places := range contents() {
			if !yield(places) {
				return
			}
		}
	}
}

// OfChange returns the places at one end of a prepared change.
func (p FilePlacer) OfChange(ctx context.Context, change FileChange, end string) projectroot.FilePlaces {
	places := projectroot.FilePlaces{Own: p.Of(end)}
	if change.Folder && change.ChangesFiles() {
		places.Within = p.Contents(ctx, end, end, cmp.Or(change.FromPath, end))
	}
	return places
}

func (p FilePlacer) at(abs string) []projectroot.Place {
	folds := confine.FoldsCase(abs)
	var places []projectroot.Place
	for _, folder := range p.folders {
		rel, ok := confine.RelUnder(abs, folder.dir)
		if !ok {
			continue
		}
		places = append(places, projectroot.Place{
			Root: folder.root, Rel: rel, Abs: filepath.ToSlash(filepath.Join(folder.home, rel)), FoldsCase: folds,
		})
	}
	if len(places) > 0 {
		return places
	}
	place := projectroot.Place{Rel: filepath.ToSlash(abs), Abs: filepath.ToSlash(abs), FoldsCase: folds}
	if address, ok := p.areas.DisplayAbs(abs, "@"); ok {
		place.Rel = address
	}
	return []projectroot.Place{place}
}
