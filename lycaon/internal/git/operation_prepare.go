package git

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/gitstate"
	"github.com/lycaon/lycaon/internal/sourceblob"
)

type preparedOperation struct {
	operationPlan
	scratch       string
	result        OperationResult
	files         []RestoreFile
	written       []string
	removeScratch func()
	inputs        map[string]RestoreContent
	status        string
	copied        int64
	previewBytes  int64
	nestedHeads   map[string]string
	expectedIndex operationIndex
	expectedState RepositoryState
}

type operationVisitKey struct{}

func recordOperationVisits(ctx context.Context, count int) {
	if observe, ok := ctx.Value(operationVisitKey{}).(func(int)); ok {
		observe(count)
	}
}

func (p *preparedOperation) close() { p.removeScratch() }

func prepareOperation(ctx context.Context, repo gitrepo.Repo, plan operationPlan) (*preparedOperation, error) {
	p := &preparedOperation{operationPlan: plan, inputs: map[string]RestoreContent{}, nestedHeads: map[string]string{}}
	p.result = OperationResult{Available: true, Paths: []string{}}
	var rawStatus string
	var err error
	p.result.Before, rawStatus, err = readRepositoryStateAndStatus(ctx, repo.Root)
	if err != nil {
		return nil, err
	}
	if p.result.Before.Branch != "" {
		p.opts.ExtraConfig = append(p.opts.ExtraConfig, "branch."+p.result.Before.Branch+".mergeOptions=")
	}
	if err := p.checkState(ctx, repo); err != nil {
		return nil, err
	}
	if err := p.captureMetadata(repo); err != nil {
		return nil, err
	}
	if len(p.addPaths()) == 0 && p.inputs[filepath.Join(repo.GitDir, "index")].SHA256 == p.result.Before.Index {
		p.status = rawStatus
	} else {
		raw, err := restoreGit(ctx, repo.Root, hermeticOpts(0), p.statusArgs()...)
		if err != nil {
			return nil, err
		}
		p.status = string(raw)
	}
	recordOperationVisits(ctx, strings.Count(p.status, "\x00"))
	p.scratch, p.removeScratch, err = gitexec.MakeScratch(ctx, "git-operation-*")
	if err != nil {
		return nil, err
	}
	rehearsing, err := gitexec.InCopy(ctx, p.scratch)
	if err != nil {
		p.close()
		return nil, err
	}
	if err = p.rehearse(gitstate.Rehearse(rehearsing), repo); err != nil {
		var precondition *OperationError
		if errors.As(err, &precondition) {
			p.close()
			return nil, err
		}
		p.result.Status, p.result.ExitCode = OperationFailed, -1
		return p, err
	}
	if err = p.validate(ctx, repo); err != nil {
		p.close()
		return nil, err
	}
	return p, nil
}

func (p *preparedOperation) checkState(ctx context.Context, repo gitrepo.Repo) error {
	replaceEntries, _ := os.ReadDir(filepath.Join(repo.CommonDir, "refs", "replace"))
	packed, packedErr := packedRefsHave(repo.CommonDir, "refs/replace/")
	if len(replaceEntries) > 0 || packed || packedErr != nil {
		replacements, err := restoreGit(ctx, repo.Root, hermeticOpts(0), "for-each-ref", "--count=1", "--format=%(refname)", "refs/replace/")
		if err != nil {
			return err
		}
		if len(replacements) != 0 {
			return operationRefusal("replacement_history_unsupported")
		}
	}
	if _, err := os.Lstat(filepath.Join(repo.CommonDir, "info", "grafts")); err == nil {
		return operationRefusal("replacement_history_unsupported")
	} else if !os.IsNotExist(err) {
		return err
	}

	state := p.result.Before
	r := p.request
	if r.Kind == "merge" {
		continuing := r.continuing()
		if continuing && state.MergeHead == "" {
			return operationRefusal("no_merge_in_progress")
		}
		if !continuing && state.MergeHead != "" {
			return operationRefusal("merge_in_progress")
		}
	}
	_, sequenceKind := sequenceKinds[r.Kind]
	if len(state.Conflicts) > 0 && !((r.Kind == "merge" || sequenceKind) && r.continuing()) && !r.indexOnly() && !(r.Kind == "reset" && r.Mode == "hard") {
		return operationRefusal("unresolved_conflicts", state.Conflicts...)
	}
	inProgress, err := sequenceInProgress(repo)
	if err != nil {
		return err
	}
	_, sequence := sequenceKinds[r.Kind]
	switch {
	case sequence && r.continuing():
		if inProgress != r.Kind {
			return operationRefusal("no_" + strings.ReplaceAll(r.Kind, "-", "_") + "_in_progress")
		}
	case inProgress != "" && !r.indexOnly() && !(r.Kind == "reset" && r.Mode == "hard"):
		return operationRefusal("operation_in_progress", inProgress)
	}
	return nil
}

func (p *preparedOperation) captureMetadata(repo gitrepo.Repo) error {
	paths := append(repo.LocalConfigFiles(), filepath.Join(repo.CommonDir, "info", "attributes"), filepath.Join(repo.CommonDir, "logs", "refs", "stash"))
	for _, name := range []string{"HEAD", "index", "MERGE_HEAD", "MERGE_MSG", "MERGE_MODE", "ORIG_HEAD", "MERGE_AUTOSTASH", "AUTO_MERGE"} {
		paths = append(paths, filepath.Join(repo.GitDir, name))
	}
	paths = append(paths, filepath.Join(repo.WorktreeStorageDir(), "info", "sparse-checkout"))
	for _, path := range paths {
		if err := p.capture(path); err != nil {
			return err
		}
	}
	return nil
}

func (p *preparedOperation) captureWorkspace(root, path string) error {
	content, err := readOperationContent(root, path)
	if err != nil {
		return err
	}
	content.Bytes = nil
	p.inputs[filepath.Join(root, path)] = content
	return nil
}

func (p *preparedOperation) capture(path string) error {
	content, err := readRestoreContent(path)
	if err != nil {
		return err
	}
	content.Bytes = nil
	p.inputs[path] = content
	return nil
}

func (p *preparedOperation) rehearse(effect gitstate.Effect, repo gitrepo.Repo) error {
	scratch := filepath.Join(p.scratch, "repository")
	if len(p.addPaths()) == 0 {
		if err := p.checkTreeBudget(effect, repo.Root); err != nil {
			return err
		}
	}
	if err := p.prepareScratch(effect, repo, scratch); err != nil {
		return err
	}
	dirty, err := p.copyLocalChanges(effect, repo, scratch)
	if err != nil {
		return err
	}
	if err := p.copyStashes(effect, repo.Root, scratch); err != nil {
		return err
	}
	return p.rehearseResult(effect, repo, scratch, dirty)
}

func (p *preparedOperation) prepareScratch(effect gitstate.Effect, repo gitrepo.Repo, scratch string) error {
	if _, err := changeGit(effect, p.scratch, p.opts, "clone", "--shared", "--no-checkout", "--no-hardlinks", "--", repo.Root, scratch); err != nil {
		return err
	}
	if err := p.prepareConfig(effect, repo, scratch); err != nil {
		return err
	}
	// Materialize the baseline before copying the live index and dirty files.
	if p.result.Before.Head != "" && len(p.addPaths()) == 0 {
		if _, err := changeGit(effect, scratch, p.opts, "checkout", "--detach", p.result.Before.Head, "--"); err != nil {
			return err
		}
	}
	if p.result.Before.Branch != "" {
		ref := "refs/heads/" + p.result.Before.Branch
		if p.result.Before.Head != "" {
			if err := writeScratchRef(scratch, ref, p.result.Before.Head); err != nil {
				if _, err := changeGit(effect, scratch, p.opts, "update-ref", ref, p.result.Before.Head); err != nil {
					return err
				}
			}
		}
		if err := writeScratchRef(scratch, "HEAD", "ref: "+ref); err != nil {
			if _, err := changeGit(effect, scratch, p.opts, "symbolic-ref", "HEAD", ref); err != nil {
				return err
			}
		}
	}
	for ref, oid := range p.refs {
		if strings.HasPrefix(ref, "refs/heads/") && oid != "" {
			if err := writeScratchRef(scratch, ref, oid); err != nil {
				if _, err := changeGit(effect, scratch, p.opts, "update-ref", ref, oid); err != nil {
					return err
				}
			}
		}
	}
	if err := p.copyIndex(effect, repo, scratch); err != nil {
		return err
	}
	if _, sequence := sequenceKinds[p.request.Kind]; sequence && p.request.continuing() {
		if err := p.copySequenceState(repo, scratch); err != nil {
			return err
		}
	}
	// Preserve merge control state only for the named continuation, abort, or staging.
	if (p.request.Kind == "merge" && p.request.continuing()) || p.request.indexOnly() {
		for _, name := range []string{"MERGE_HEAD", "MERGE_MSG", "MERGE_MODE", "ORIG_HEAD", "MERGE_AUTOSTASH", "AUTO_MERGE"} {
			if err := p.copyFile(filepath.Join(repo.GitDir, name), filepath.Join(scratch, ".git", name)); err != nil {
				return err
			}
		}
	}
	return nil
}

func (p *preparedOperation) copyLocalChanges(effect gitstate.Effect, repo gitrepo.Repo, scratch string) ([]string, error) {
	if p.request.Kind == "stage" || (p.status == "" && len(p.addPaths()) == 0) {
		return nil, nil
	}
	var staged []string
	stagedArgs := []string{"diff", "--cached", "--name-only", "--no-renames", "-z", "HEAD", "--"}
	if p.result.Before.Head == "" {
		stagedArgs = []string{"ls-files", "--cached", "-z", "--"}
	}
	stagedArgs = append(stagedArgs, p.addPaths()...)
	staged, err := gitPaths(effect, repo.Root, stagedArgs...)
	if err != nil {
		return nil, err
	}
	recordOperationVisits(effect, len(staged))
	indexPath := filepath.Join(repo.GitDir, "index")
	if err := p.capture(indexPath); err != nil {
		return nil, err
	}
	if p.inputs[indexPath].SHA256 != p.result.Before.Index {
		p.result.Before.Index = p.inputs[indexPath].SHA256
		if err := p.copyIndex(effect, repo, scratch); err != nil {
			return nil, err
		}
	}
	dirtyArgs := []string{"ls-files", "--modified", "--deleted", "--others", "--exclude-standard", "-z"}
	if paths := p.addPaths(); len(paths) > 0 {
		dirtyArgs = append(dirtyArgs, "--")
		dirtyArgs = append(dirtyArgs, paths...)
	}
	dirty, err := gitPaths(effect, repo.Root, dirtyArgs...)
	if err != nil {
		return nil, err
	}
	recordOperationVisits(effect, len(dirty))
	if paths := p.addPaths(); len(paths) > 0 {
		trackedArgs := append([]string{"ls-files", "--cached", "-z", "--"}, paths...)
		tracked, err := gitPaths(effect, repo.Root, trackedArgs...)
		if err != nil {
			return nil, err
		}
		recordOperationVisits(effect, len(tracked))
		dirty = append(dirty, tracked...)
	}
	dirty = uniquePaths(append(dirty, staged...))
	for _, path := range dirty {
		if err := assertOperationParents(repo.Root, path); err != nil {
			return nil, err
		}
	}
	for _, path := range dirty {
		if p.request.Kind == "add" {
			if info, err := os.Lstat(filepath.Join(repo.Root, path)); err == nil && info.IsDir() {
				if err := p.copyNestedRepo(effect, repo.Root, scratch, path); err != nil {
					return nil, err
				}
				continue
			}
		}
		if err := p.captureWorkspace(repo.Root, path); err != nil {
			return nil, err
		}
		if err := p.copyFileFrom(repo.Root, path, filepath.Join(scratch, path)); err != nil {
			return nil, err
		}
	}
	return dirty, nil
}

func (p *preparedOperation) rehearseResult(effect gitstate.Effect, repo gitrepo.Repo, scratch string, dirty []string) error {
	var before RepositoryState
	var err error
	if !p.result.Before.Dirty && len(p.result.Before.Conflicts) == 0 && len(p.addPaths()) == 0 && len(dirty) == 0 {
		before, err = readRepositoryMetadata(effect, scratch)
	} else {
		before, err = readRepositoryState(effect, scratch)
	}
	if err != nil {
		return err
	}
	indexBefore, err := readOperationIndex(effect, scratch, hermeticOpts(0))
	if err != nil {
		return err
	}
	out, code, runErr := p.run(effect, scratch)
	after, err := readRepositoryState(effect, scratch)
	if err != nil {
		return err
	}
	p.expectedState = after
	p.result.ExitCode = code
	p.result.Diagnostics = string(out)
	p.result.Status = operationStatus(before, after, code, runErr)
	if runErr != nil {
		return runErr
	}
	if p.result.Status == OperationFailed {
		return nil
	}
	indexAfter, err := readOperationIndex(effect, scratch, hermeticOpts(0))
	if err != nil {
		return err
	}
	// Conflicts that already stood are not the result of a command that failed.
	if code != 0 && before.Head == after.Head && maps.Equal(indexBefore, indexAfter) {
		p.result.Status = OperationFailed
		return nil
	}
	p.written, err = p.writtenPaths(effect, repo.Root, scratch, indexBefore, indexAfter, after)
	if err != nil {
		return err
	}
	if err := refuseReplacingIgnored(effect, repo.Root, p.folderWrites()); err != nil {
		return err
	}
	if !p.request.indexOnly() {
		// Conflicting operations are reviewed too: conflict markers are file effects.
		candidates := append([]string{}, dirty...)
		if !p.result.Before.Dirty && len(dirty) == 0 && !after.Dirty {
			candidates = append(candidates, diffOperationIndexPaths(indexBefore, indexAfter)...)
		} else {
			if p.result.Before.Head != "" && after.Head != "" && p.result.Before.Head != after.Head {
				changed, err := gitPaths(effect, scratch, "diff", "--name-only", "--no-renames", "-z", p.result.Before.Head, after.Head, "--")
				if err != nil {
					return err
				}
				candidates = append(candidates, changed...)
			}
			if after.Dirty {
				changedArgs := []string{"ls-files", "--modified", "--deleted", "--others", "--exclude-standard", "-z"}
				changed, err := gitPaths(effect, scratch, changedArgs...)
				if err != nil {
					return err
				}
				candidates = append(candidates, changed...)
			}
		}
		if err := p.prepareFiles(repo.Root, scratch, uniquePaths(candidates)); err != nil {
			return err
		}
	}
	if err := p.prepareIndexFiles(effect, scratch, indexBefore, indexAfter); err != nil {
		return err
	}
	p.result.Paths = uniquePaths(p.result.Paths)
	if !hasOperationAttributes(repo, scratch, p.result.Paths, indexBefore, indexAfter) {
		return nil
	}
	if err := checkOperationFilters(effect, repo.Root, p.result.Paths); err != nil {
		return err
	}
	return checkOperationFilters(effect, scratch, p.result.Paths)
}

func (p *preparedOperation) prepareFiles(root, scratch string, paths []string) error {
	for _, path := range paths {
		before, err := readOperationContent(root, path)
		if err != nil {
			return err
		}
		after, err := readOperationContent(scratch, path)
		if err != nil {
			return err
		}
		if sameContent(before, after) {
			continue
		}
		// Record every ancestor's attributes used by conversion and review.
		for parent := filepath.Dir(path); ; parent = filepath.Dir(parent) {
			attr := filepath.Join(root, parent, ".gitattributes")
			if _, ok := p.inputs[attr]; !ok {
				if err := assertOperationParents(root, filepath.Join(parent, ".gitattributes")); err != nil {
					return err
				}
				if err := p.captureWorkspace(root, filepath.Join(parent, ".gitattributes")); err != nil {
					return err
				}
			}
			if parent == "." {
				break
			}
		}
		if err := p.appendFile(RestoreFile{Path: path, Before: before, After: after}); err != nil {
			return err
		}
	}
	return nil
}

func (p *preparedOperation) appendFile(file RestoreFile) error {
	size := int64(len(file.Before.Bytes) + len(file.After.Bytes))
	if size > sourceblob.MaxRevisionContentBytes-p.previewBytes {
		file.Before.Bytes, file.After.Bytes = nil, nil
	} else {
		p.previewBytes += size
	}
	p.files = append(p.files, file)
	p.result.Paths = append(p.result.Paths, file.Path)
	return nil
}

func (p *preparedOperation) validate(ctx context.Context, repo gitrepo.Repo) error {
	if err := p.checkState(ctx, repo); err != nil {
		return err
	}
	for path, expected := range p.inputs {
		rel, err := filepath.Rel(repo.Root, path)
		if err != nil {
			return err
		}
		var actual RestoreContent
		if rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			actual, err = readOperationContent(repo.Root, rel)
		} else {
			actual, err = readRestoreContent(path)
		}
		if err != nil {
			return err
		}
		if !sameContent(expected, actual) {
			return operationRefusal("repository_changed_during_review", path)
		}
	}
	for path, expected := range p.nestedHeads {
		actual, err := ResolveOptionalObject(ctx, filepath.Join(repo.Root, path), "HEAD^{commit}")
		if err != nil {
			return err
		}
		if actual != expected {
			return operationRefusal("repository_changed_during_review", path)
		}
	}

	state, err := readRepositoryMetadata(ctx, repo.Root)
	if err != nil {
		return err
	}
	if state.Head != p.result.Before.Head || state.Branch != p.result.Before.Branch || state.Stash != p.result.Before.Stash || state.MergeHead != p.result.Before.MergeHead {
		return operationRefusal("repository_changed_during_review")
	}
	raw, err := restoreGit(ctx, repo.Root, hermeticOpts(0), p.statusArgs()...)
	if err != nil {
		return err
	}
	if string(raw) != p.status {
		return operationRefusal("repository_changed_during_review")
	}
	recordOperationVisits(ctx, strings.Count(string(raw), "\x00"))
	for _, file := range p.files {
		if file.IndexOnly {
			continue
		}
		current, err := readOperationContent(repo.Root, file.Path)
		if err != nil {
			return err
		}
		if !sameContent(current, file.Before) {
			return operationRefusal("repository_changed_during_review", file.Path)
		}
	}
	return nil
}

// observeFiles lists the reviewed files that changed. The error names the first
// one without its reviewed content.
func observeFiles(root string, files []RestoreFile) ([]ChangedFile, error) {
	var changed []ChangedFile
	var differs error
	for _, file := range files {
		if file.IndexOnly || sameContent(file.Before, file.After) {
			continue
		}
		actual, err := readOperationContent(root, file.Path)
		reviewed := err == nil && sameContent(actual, file.After)
		if !reviewed && differs == nil {
			differs = err
			if err == nil {
				differs = fmt.Errorf("result differs from reviewed Git content: %s", file.Path)
			}
		}
		if err != nil || !sameContent(actual, file.Before) {
			changed = append(changed, ChangedFile{Path: file.Path, Reviewed: reviewed, Removed: err == nil && !actual.Exists})
		}
	}
	return changed, differs
}

func sameContent(a, b RestoreContent) bool {
	return a.Exists == b.Exists && a.Mode == b.Mode && a.SHA256 == b.SHA256
}
func uniquePaths(paths []string) []string {
	seen := map[string]bool{}
	for _, path := range paths {
		seen[path] = true
	}
	out := make([]string, 0, len(seen))
	for path := range seen {
		out = append(out, path)
	}
	sort.Strings(out)
	return out
}
