package gitcmd

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/lycaon/lycaon/internal/git"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools/native/mutation"
	"github.com/lycaon/lycaon/internal/tools/native/patchapply"
	"github.com/lycaon/lycaon/internal/tools/native/sourceview"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

// compute captures and applies every section before anything lands.
// Any section that cannot apply sets status 1 and nothing changes; a --3way
// conflict still applies and is reported after publication.
func (r *applyRun) compute(sections []*applySection) error {
	failed := false
	for _, s := range sections {
		if has(r.p.Argv, "-v") {
			writeLine(r.stderr, "Checking patch "+s.name+"...")
		}
		problem, err := r.capture(s)
		if err != nil {
			return err
		}
		if problem != "" {
			writeLine(r.stderr, "error: "+s.name+": "+problem)
			failed = true
			continue
		}
		if r.threeWay {
			merged, err := r.merge(s)
			if err != nil {
				return err
			}
			if merged {
				continue
			}
		}
		if !r.direct(s) {
			failed = true
		}
	}
	if failed {
		r.status = 1
	}
	return nil
}

// try computes sections that change nothing.
func (r *applyRun) try(sections []*applySection) error {
	if err := mutation.AdmitPatchTrial(r.tc, patchTargets(sections)); err != nil {
		return err
	}
	return r.compute(sections)
}

func patchTargets(sections []*applySection) []mutation.PatchTarget {
	targets := make([]mutation.PatchTarget, 0, len(sections))
	for _, s := range sections {
		targets = append(targets, s.target)
	}
	return targets
}

// computeReviewed computes sections that will change the work tree, and settles
// the path rules for their files before it says anything about them.
func (r *applyRun) computeReviewed(sections []*applySection) error {
	var err error
	if r.tc, err = r.p.filesystem.OpenPatch(r.ctx, r.tc, patchTargets(sections)); err != nil {
		return err
	}
	stderr, said := r.stderr, &bytes.Buffer{}
	r.stderr = said
	err = r.compute(sections)
	r.stderr = stderr
	if err != nil {
		return err
	}
	steps := make([]mutation.PatchStep, 0, len(sections))
	for _, s := range sections {
		steps = append(steps, mutation.PatchStep{Target: s.target, Change: s.change})
	}
	if r.tc, err = r.p.filesystem.ReviewPatch(r.ctx, r.tc, steps); err != nil {
		return err
	}
	_, err = said.WriteTo(stderr)
	return err
}

// bind resolves a section's paths against the command directory; index
// forms also name them relative to the repository.
func (r *applyRun) bind(s *applySection) error {
	for _, side := range []struct {
		name     string
		abs, rel *string
	}{{s.oldName, &s.target.OldAbs, &s.oldRel}, {s.newName, &s.target.NewAbs, &s.newRel}} {
		if side.name == "" {
			continue
		}
		bound, err := r.p.paths.Bind(r.ctx, r.join(side.name), true)
		if err != nil {
			return err
		}
		*side.abs = bound.Resolved.Abs
		if !r.cached && !r.index {
			continue
		}
		rel, err := filepath.Rel(r.repo.Root, bound.Resolved.Abs)
		if err != nil || sandbox.HasParentTraversal(rel) {
			return &toolrejection.ToolReject{Code: policycode.GitPathDenied, Data: map[string]any{"path": side.name, "tool": r.p.command.spec.Name}}
		}
		*side.rel = filepath.ToSlash(rel)
	}
	return nil
}

// capture pins what the section reads: the work tree file through the
// shared patch capture, the index entry, or both for --index. It returns
// Git's reason when the section cannot apply to what it found.
func (r *applyRun) capture(s *applySection) (string, error) {
	file := s.file
	if !r.cached {
		target, err := r.p.filesystem.CapturePatchTarget(r.ctx, r.tc, r.p.execution, s.target.OldAbs, s.target.NewAbs)
		if err != nil && !errors.Is(err, mutation.ErrPatchTargetMissing) {
			return "", err
		}
		s.target, s.before = target, target.Before
		switch {
		case !file.IsNew && !target.Exists:
			return projectpaths.UtilityMessage(syscall.ENOENT), nil
		case (file.IsNew || file.IsRename || file.IsCopy) && target.NewExists:
			return "already exists in working directory", nil
		}
	}
	if !r.cached && !r.index {
		return "", nil
	}
	var scopePaths []string
	if s.oldRel != "" {
		scopePaths = append(scopePaths, s.oldRel)
	}
	if s.newRel != "" && s.newRel != s.oldRel {
		scopePaths = append(scopePaths, s.newRel)
	}
	if err := r.captureStageScope(scopePaths); err != nil {
		return "", err
	}
	rel := s.oldRel
	if file.IsNew {
		rel = s.newRel
	}
	entry, err := r.indexEntry(rel)
	if err != nil {
		return "", err
	}
	s.indexMod = entry.mode
	s.indexOID = entry.oid
	switch {
	case entry.unmerged != "":
		return "is unmerged", nil
	case file.IsNew && entry.oid != "":
		return "already exists in index", nil
	case file.IsNew:
		return "", nil
	case entry.oid == "":
		return "does not exist in index", nil
	}
	maximum := r.p.owners.limit("stream_bytes")
	content, ok, err := r.p.owners.Git.BlobContent(r.ctx, r.repo.Root, entry.oid, int(maximum))
	if err != nil {
		return "", err
	}
	if !ok {
		observed, err := r.p.owners.Git.BlobSize(r.ctx, r.repo.Root, entry.oid)
		if err != nil {
			return "", err
		}
		return "", &toolrejection.ToolReject{Code: policycode.CommandLimitExceeded, Data: map[string]any{"limit_id": "stream_bytes", "resource_unit": "bytes", "maximum": maximum, "observed": observed, "path": rel}}
	}
	if (file.IsRename || file.IsCopy) && s.newRel != "" && s.newRel != rel {
		targetEntry, err := r.indexEntry(s.newRel)
		if err != nil {
			return "", err
		}
		s.targetIndexMod = targetEntry.mode
		s.targetIndexOID = targetEntry.oid
		if targetEntry.unmerged != "" {
			return "is unmerged", nil
		}
		if targetEntry.oid != "" {
			return "already exists in index", nil
		}
	}
	if r.cached {
		s.before = content
		return "", nil
	}
	if !bytes.Equal(content, s.before) {
		return "does not match index", nil
	}
	return "", nil
}

type indexRecord struct {
	mode, oid string
	unmerged  string
}

func (r *applyRun) captureStageScope(paths []string) error {
	scope, err := git.ReadStageScope(r.ctx, r.repo.Root, paths...)
	if err != nil {
		return err
	}
	if r.stageScope == nil {
		r.stageScope = []git.ExpectedIndexEntry{}
	}
	type scopeKey struct {
		path  string
		stage int
	}
	seen := make(map[scopeKey]bool, len(r.stageScope))
	for _, entry := range r.stageScope {
		seen[scopeKey{path: entry.Path, stage: entry.Stage}] = true
	}
	for _, entry := range scope {
		key := scopeKey{path: entry.Path, stage: entry.Stage}
		if !seen[key] {
			seen[key] = true
			r.stageScope = append(r.stageScope, entry)
		}
	}
	return nil
}

// indexEntry reads one path's index state (stage 0 or unmerged stages) through the read door.
func (r *applyRun) indexEntry(rel string) (indexRecord, error) {
	var out bytes.Buffer
	diagnostics, code, err := (git.CommandReader{}).ReadCommand(r.ctx, r.repo.Root, []string{"ls-files", "--stage", "-z", "--", ":(literal)" + rel}, nil, &out)
	if err != nil {
		return indexRecord{}, err
	}
	if code != 0 {
		return indexRecord{}, fmt.Errorf("read index entry: %s", bytes.TrimSpace(diagnostics))
	}
	var rec indexRecord
	for _, record := range strings.Split(out.String(), "\x00") {
		meta, path, ok := strings.Cut(record, "\t")
		fields := strings.Fields(meta)
		if !ok || path != rel || len(fields) != 3 {
			continue
		}
		if fields[2] == "0" {
			rec.mode = fields[0]
			rec.oid = fields[1]
		} else {
			rec.unmerged += meta + ";"
		}
	}
	return rec, nil
}

// direct applies a section exactly (offsets allowed, no fuzz) and reports
// Git's reason when it does not apply.
func (r *applyRun) direct(s *applySection) bool {
	file := s.file
	text, err := file.Apply(s.before, patchapply.Options{})
	switch {
	case err != nil:
		writeLine(r.stderr, "error: binary patch does not apply to '"+s.name+"'")
	case text.Failed > 0:
		r.failures = append(r.failures, text.Failures(s.name)...)
		if !r.cached {
			r.unmatched = append(r.unmatched, sourceview.SearchedText(r.ctx, r.tc, s.target.OldAbs, s.name, s.before, sourceview.Extent{Part: text.PartSearched}))
		}
		for _, hunk := range text.Hunks {
			if hunk.Applied {
				continue
			}
			frag := file.TextFragments[hunk.Number-1]
			if has(r.p.Argv, "-v") {
				var expected strings.Builder
				for _, line := range frag.Lines {
					if line.Old() {
						expected.WriteString(line.Line)
					}
				}
				_, _ = io.WriteString(r.stderr, "error: while searching for:\n"+expected.String()+"\n")
			}
			writeLine(r.stderr, fmt.Sprintf("error: patch failed: %s:%d", s.name, frag.OldPosition))
			break
		}
	case file.IsDelete && len(text.Content) > 0:
		writeLine(r.stderr, "error: removal patch leaves file contents")
	default:
		renamed := s.oldName != "" && s.newName != "" && s.oldName != s.newName && !file.IsCopy
		s.change = mutation.PatchResult{After: text.Content, Write: !file.IsDelete, RemoveOld: file.IsDelete || renamed, Mode: file.ModeChange()}
		return true
	}
	writeLine(r.stderr, "error: "+s.name+": patch does not apply")
	return false
}

// merge applies a section three ways when the patch names a preimage blob
// the repository holds: the patch applies to that blob, and Git's merge-file
// merges the result into the current content. It reports false when the
// section falls back to direct application.
func (r *applyRun) merge(s *applySection) (bool, error) {
	file := s.file
	if file.IsNew || file.IsDelete || file.IsBinary {
		writeLine(r.stderr, "Falling back to direct application...")
		return false, nil
	}
	var base []byte
	ok := false
	if prefix := strings.Trim(file.OldOIDPrefix, "0"); prefix != "" {
		var err error
		base, ok, err = r.p.owners.Git.BlobContent(r.ctx, r.repo.Root, file.OldOIDPrefix, int(r.p.owners.limit("stream_bytes")))
		if err != nil {
			return false, err
		}
	}
	if !ok {
		writeLine(r.stderr, "error: repository lacks the necessary blob to perform 3-way merge.")
		writeLine(r.stderr, "Falling back to direct application...")
		return false, nil
	}
	theirs := patchapply.ApplyText(base, file.TextFragments, patchapply.Options{})
	if theirs.Failed > 0 {
		writeLine(r.stderr, "Falling back to direct application...")
		return false, nil
	}
	merged, conflicts, err := git.MergeFile(r.ctx, s.before, base, theirs.Content)
	if err != nil {
		return false, err
	}
	s.change = mutation.PatchResult{After: merged, Write: true, Mode: file.ModeChange()}
	if conflicts > 0 {
		s.stages = &[3][]byte{base, s.before, theirs.Content}
		writeLine(r.stderr, "Applied patch to '"+s.name+"' with conflicts.")
	} else {
		writeLine(r.stderr, "Applied patch to '"+s.name+"' cleanly.")
	}
	return true, nil
}

// expectedIndex returns the captured index state for every path a section reads
// or targets (including rename/copy destinations).
func (r *applyRun) expectedIndex(sections []*applySection) map[string]trackedEntry {
	expected := make(map[string]trackedEntry, len(sections))
	for _, s := range sections {
		if s.file.IsNew {
			if s.newRel != "" {
				expected[s.newRel] = trackedEntry{path: s.newRel, mode: s.indexMod, oid: s.indexOID}
			}
			continue
		}
		if s.oldRel != "" {
			expected[s.oldRel] = trackedEntry{path: s.oldRel, mode: s.indexMod, oid: s.indexOID}
		}
		if (s.file.IsRename || s.file.IsCopy) && s.newRel != "" && s.newRel != s.oldRel {
			expected[s.newRel] = trackedEntry{path: s.newRel, mode: s.targetIndexMod, oid: s.targetIndexOID}
		}
	}
	return expected
}

func (r *applyRun) checkExpectedIndex(expected map[string]trackedEntry) (string, error) {
	for path, want := range expected {
		got, err := r.indexEntry(path)
		if err != nil {
			return "", err
		}
		if got.oid != want.oid || got.mode != want.mode || got.unmerged != want.unmerged {
			return path, nil
		}
	}
	return "", nil
}

// publish lands the work tree through the shared patch publication, then
// makes the index changes in one reviewed Git operation.
func (r *applyRun) publish(sections []*applySection) error {
	var expected map[string]trackedEntry
	if r.cached || r.index {
		expected = r.expectedIndex(sections)
		if changedPath, err := r.checkExpectedIndex(expected); err != nil {
			return err
		} else if changedPath != "" {
			writeLine(r.stderr, "error: "+changedPath+": index changed while applying patch")
			r.status = 1
			return nil
		}
	}
	if !r.cached {
		publishTC := r.tc
		if r.index {
			publishTC = (&fileMutation{ctx: r.ctx, p: r.p, tc: r.tc, repo: r.repo}).reviewContext(expected, nil)
		}
		for _, s := range sections {
			effect, err := r.p.filesystem.PublishPatchTarget(r.ctx, publishTC, s.target, s.change)
			if effect.Wrote || effect.Removed {
				r.effects++
			}
			if err != nil {
				if r.index && r.effects > 0 {
					var writtenPaths []string
					for _, sec := range sections {
						if sec.newRel != "" {
							writtenPaths = append(writtenPaths, sec.newRel)
						} else if sec.oldRel != "" {
							writtenPaths = append(writtenPaths, sec.oldRel)
						}
					}
					writeLine(r.stderr, worktreeWrittenIndexRefusedMessage(writtenPaths))
				}
				return err
			}
			if has(r.p.Argv, "-v") && s.stages == nil {
				writeLine(r.stderr, "Applied patch "+s.name+" cleanly.")
			}
		}
	}
	if r.cached || r.index {
		if err := r.stage(sections, expected); err != nil {
			return err
		}
	}
	for _, s := range sections {
		if s.stages != nil {
			writeLine(r.stderr, "U "+s.name)
			r.status = 1
		}
	}
	return nil
}

// stage records the sections' results in the index: new content at stage 0,
// removals, and a conflict's three stages. Its review and session staging
// follow git add, verifying captured index entries across review.
func (r *applyRun) stage(sections []*applySection, expected map[string]trackedEntry) error {
	var entries []git.IndexEntry
	for _, s := range sections {
		if s.change.RemoveOld && s.oldRel != "" {
			entries = append(entries, git.IndexEntry{Path: s.oldRel, Remove: true})
		}
		if !s.change.Write {
			continue
		}
		entries = append(entries, git.IndexEntry{Path: s.newRel, Mode: indexMode(s), Content: s.change.After, Stages: s.stages})
	}
	if len(entries) == 0 {
		return nil
	}
	paths := make([]string, len(entries))
	for i, entry := range entries {
		paths[i] = entry.Path
	}
	tc, err := withRepoRoot(r.tc, r.repo.Root)
	if err != nil {
		return err
	}
	fm := &fileMutation{ctx: r.ctx, p: r.p, tc: tc, repo: r.repo}
	worktreeWritten := !r.cached && r.effects > 0
	expectedEntries := r.stageScope
	if expectedEntries == nil {
		expectedEntries = []git.ExpectedIndexEntry{}
	}
	result, err := r.p.mutations().Operate(r.ctx, fm.reviewContext(expected, nil), git.OperationRequest{
		Kind:            "stage",
		Entries:         entries,
		Paths:           paths,
		ExpectedEntries: expectedEntries,
	})
	if result.Attempted {
		reportStoredFiles(r.ctx, paths)
		r.effects++
	}
	if err != nil {
		if worktreeWritten {
			writeLine(r.stderr, worktreeWrittenIndexRefusedMessage(paths))
		}
		return err
	}
	// Writing a conflict's stages is what was asked, so the unmerged entries
	// that Git then reports are the index this run intended.
	conflictsStaged := result.Status == git.OperationConflicts && result.ExitCode == 0 &&
		slices.ContainsFunc(entries, func(entry git.IndexEntry) bool { return entry.Stages != nil })
	if !result.Status.Succeeded() && !conflictsStaged {
		if worktreeWritten {
			writeLine(r.stderr, worktreeWrittenIndexRefusedMessage(paths))
		}
		writeLine(r.stderr, strings.TrimSpace(result.Diagnostics))
		r.status = max(result.ExitCode, 1)
		return nil
	}
	recordStaged(r.p.owners, tc.ChatSessionID(), r.repo.Root, paths)
	return nil
}

// indexMode is the section's new mode, else the mode the index held.
func indexMode(s *applySection) string {
	if s.file.NewMode != 0 {
		return strconv.FormatUint(uint64(s.file.NewMode), 8)
	}
	if s.indexMod != "" {
		return s.indexMod
	}
	return "100644"
}
