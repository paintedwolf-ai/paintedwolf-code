package git

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/gitargv"
	"github.com/lycaon/lycaon/internal/gitexec"
)

// A private index limits stash capture and restoration to the selected paths.
func (p *operationPlan) runStash(ctx context.Context, dir string) ([]byte, int, error) {
	paths, err := p.stashPaths(ctx, dir)
	if err != nil {
		return nil, -1, err
	}
	scratch, err := gitexec.MakeScratch(ctx, "git-stash-index-*")
	if err != nil {
		return nil, -1, err
	}
	defer func() { _ = os.RemoveAll(scratch) }()
	opts := p.opts
	opts.IndexFile = filepath.Join(scratch, "index")
	if _, err := restoreGit(ctx, dir, opts, "read-tree", "HEAD"); err != nil {
		return nil, -1, err
	}
	headIndex, err := readOperationIndex(ctx, dir, opts)
	if err != nil {
		return nil, -1, err
	}
	if err := p.stageStashPaths(ctx, dir, opts, paths); err != nil {
		return nil, -1, err
	}
	before, err := readOperationIndex(ctx, dir, opts)
	if err != nil {
		return nil, -1, err
	}
	var out []byte
	var code int
	var runErr error
	if p.request.Action == "save" {
		out, runErr = p.saveStash(ctx, dir, opts, headIndex, before)
		if runErr != nil {
			// Preparing snapshots changes only the temporary index. A failed
			// save never publishes those staging changes into the live index.
			return out, -1, runErr
		}
	} else {
		out, code, runErr = gitexec.Run(ctx, dir, p.args, opts)
	}
	after, err := readOperationIndex(ctx, dir, opts)
	if err != nil {
		return out, code, fmt.Errorf("observe stash index: %w", err)
	}
	if err := publishIndexDelta(ctx, dir, p.opts, before, after); err != nil {
		return out, code, fmt.Errorf("publish stash index: %w", err)
	}
	return out, code, runErr
}

// popStash drops the entry it applied, and keeps it when Git could not apply all
// of it.
func (p *operationPlan) popStash(ctx context.Context, dir string) ([]byte, int, error) {
	p.stashApplied = false
	out, code, err := p.runStash(ctx, dir)
	if err != nil || code != 0 {
		return append(out, "\nThe stash entry is kept.\n"...), code, err
	}
	p.stashApplied = true
	dropped, code, err := p.dropStash(ctx, dir)
	out = append(out, dropped...)
	if err != nil || code != 0 {
		out = append(out, "\nThe stash was applied, but its entry was not dropped.\n"...)
	}
	return out, code, err
}

func (p *operationPlan) dropStash(ctx context.Context, dir string) ([]byte, int, error) {
	entries, err := readStashes(ctx, dir)
	if err != nil {
		return nil, -1, err
	}
	selector, err := selectStash(entries, p.stashOID, p.stashEntry)
	if err != nil {
		return nil, -1, err
	}
	return p.dropSelectedStash(ctx, dir, entries, selector)
}

// dropSelectedStash drops the entry that had the given selector in before. Git
// drops by position, and Git commands outside this host take no lease, so an
// entry stashed since then can be dropped instead. That one is put back.
func (p *operationPlan) dropSelectedStash(ctx context.Context, dir string, before []StashEntry, selector string) ([]byte, int, error) {
	out, code, runErr := gitexec.Run(ctx, dir, []string{"stash", "drop", gitargv.EndOfOptions, selector}, p.opts)
	// Cancellation can stop Git after it dropped an entry.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	after, err := readStashes(ctx, dir)
	if err != nil {
		return out, code, errors.Join(runErr, err)
	}
	wrong, found := wronglyDroppedStash(before, after, p.stashOID, droppedStashObject(out))
	if !found {
		if runErr == nil && code == 0 && countStash(after, p.stashOID) >= countStash(before, p.stashOID) {
			runErr = fmt.Errorf("stash entry %s is still listed", p.stashOID)
		}
		return out, code, runErr
	}
	if wrong.Subject == "" {
		subject, err := restoreGit(ctx, dir, p.opts, "log", "-1", "--format=%s", wrong.OID, "--")
		if err != nil {
			return nil, code, fmt.Errorf("stash entry %s of another command was dropped and is not listed any more: %w", wrong.OID, err)
		}
		wrong.Subject = strings.TrimSpace(string(subject))
	}
	if _, err := restoreGit(ctx, dir, p.opts, "stash", "store", "-m", wrong.Subject, wrong.OID); err != nil {
		return nil, code, fmt.Errorf("stash entry %s of another command was dropped and is not listed any more: %w", wrong.OID, err)
	}
	return nil, code, errors.New("the stash entries changed at that moment; the entry of another command was dropped and put back")
}

// wronglyDroppedStash returns the entry that a drop of oid took instead. Git
// names the object it dropped, which finds an entry that came after before was
// read. An entry missing from after counts only while oid is still there:
// otherwise its own command dropped it.
func wronglyDroppedStash(before, after []StashEntry, oid, dropped string) (StashEntry, bool) {
	if dropped != "" && dropped != oid {
		for _, entry := range before {
			if entry.OID == dropped {
				return entry, true
			}
		}
		return StashEntry{OID: dropped}, true
	}
	if countStash(after, oid) < countStash(before, oid) {
		return StashEntry{}, false
	}
	for _, entry := range before {
		if entry.OID != oid && countStash(after, entry.OID) < countStash(before, entry.OID) {
			return entry, true
		}
	}
	return StashEntry{}, false
}

func countStash(entries []StashEntry, oid string) int {
	count := 0
	for _, entry := range entries {
		if entry.OID == oid {
			count++
		}
	}
	return count
}

// droppedStashObject reads the object from Git's last words, "(<object>)".
func droppedStashObject(out []byte) string {
	text := strings.TrimSpace(string(out))
	oid := strings.TrimSuffix(text[strings.LastIndex(text, "(")+1:], ")")
	if !validObjectID(oid) {
		return ""
	}
	return oid
}

func (p *operationPlan) stageStashPaths(ctx context.Context, dir string, opts gitexec.Opts, paths []string) error {
	// An empty scope means no staged entries, not ls-files over the whole index.
	for start := 0; start < len(paths); start += 32 {
		batch := paths[start:min(start+32, len(paths))]
		base, err := readOperationIndex(ctx, dir, opts, batch...)
		if err != nil {
			return err
		}
		staged, err := readOperationIndex(ctx, dir, p.opts, batch...)
		if err != nil {
			return err
		}
		if err := publishIndexDelta(ctx, dir, opts, base, staged); err != nil {
			return err
		}
	}
	return nil
}

func (p *operationPlan) stashPaths(ctx context.Context, dir string) ([]string, error) {
	if p.request.Action == "save" {
		return p.request.Paths, nil
	}
	paths := []string{}
	collect := func(raw []byte) error {
		path, err := parseRepoPath(raw)
		if err != nil {
			return err
		}
		paths = append(paths, path)
		return nil
	}
	for _, ref := range []string{p.stashOID, p.stashOID + "^2"} {
		args := []string{"diff", "--name-only", "--no-renames", "-z", p.stashOID + "^1", ref, "--"}
		if err := gitexec.RunRecords(ctx, dir, args, p.opts, collect); err != nil {
			return nil, err
		}
	}
	untracked, err := ResolveOptionalObject(ctx, dir, p.stashOID+"^3")
	if err != nil {
		return nil, err
	}
	if untracked != "" {
		if err := gitexec.RunRecords(ctx, dir, []string{"ls-tree", "-r", "--name-only", "-z", untracked, "--"}, p.opts, collect); err != nil {
			return nil, err
		}
	}
	return uniquePaths(paths), nil
}

// update-index consumes all removals and replacements under one index lock.
// NUL records preserve tabs, newlines, and leading dashes in repository paths.
func publishIndexDelta(ctx context.Context, dir string, opts gitexec.Opts, before, after operationIndex) error {
	changed := []string{}
	for key, entry := range before {
		if after[key] != entry {
			changed = append(changed, key.path)
		}
	}
	for key, entry := range after {
		if before[key] != entry {
			changed = append(changed, key.path)
		}
	}
	changed = uniquePaths(changed)
	if len(changed) == 0 {
		return nil
	}
	// Every changed path has an entry on one side, and every entry carries the
	// repository's object width, so this also works before the first commit.
	width := 0
	for _, index := range []operationIndex{before, after} {
		for _, entry := range index {
			width = len(entry.oid)
			break
		}
	}
	var input strings.Builder
	for _, path := range changed {
		fmt.Fprintf(&input, "0 %s\t%s%c", strings.Repeat("0", width), path, 0)
		for stage := 0; stage <= 3; stage++ {
			entry, ok := after[operationIndexKey{path, stage}]
			if !ok {
				continue
			}
			mode := uint32(0o100000 | entry.mode.Perm())
			if entry.mode&os.ModeSymlink != 0 {
				mode = 0o120000
			} else if entry.mode.IsDir() {
				mode = 0o160000
			}
			fmt.Fprintf(&input, "%o %s %d\t%s%c", mode, entry.oid, stage, path, 0)
		}
	}
	opts.Input = []byte(input.String())
	if _, err := restoreGit(ctx, dir, opts, "update-index", "-z", "--index-info"); err != nil {
		return err
	}
	if opts.IndexFile == "" {
		_, _, _ = gitexec.Run(ctx, dir, []string{"update-index", "-q", "--unmerged", "--refresh"}, hermeticOpts(0))
	}
	return nil
}
