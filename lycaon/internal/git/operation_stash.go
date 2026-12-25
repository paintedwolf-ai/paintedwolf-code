package git

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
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

// StashStep is how far a stash was applied and its entry dropped.
type StashStep string

const (
	StashUntouched     StashStep = ""
	StashPartlyApplied StashStep = "partly_applied" // some files may have changed; the entry was not dropped
	StashApplied       StashStep = "applied"        // the entry was not dropped
	StashDropUnknown   StashStep = "drop_unknown"   // Git may have dropped an entry, and did not say which
	StashDropped       StashStep = "dropped"        // the entry is not listed any more
)

// StashResult is what applying or dropping a stash is known to have done.
// Whatever fails after it does not change it.
type StashResult struct {
	Step StashStep
	// PutBack is the entry of another command that Git dropped instead, and that
	// is listed again.
	PutBack string
	// Lost are entries that this drop took, or may have taken, and that are not
	// listed any more.
	Lost []string
}

// StoreCommands list the lost entries again.
func (r StashResult) StoreCommands() []string {
	commands := make([]string, 0, len(r.Lost))
	for _, oid := range r.Lost {
		commands = append(commands, "git stash store "+oid)
	}
	return commands
}

func (p *operationPlan) applyStash(ctx context.Context, dir string) ([]byte, int, error) {
	out, code, err := p.runStash(ctx, dir)
	if err == nil && code == 0 {
		p.stashResult.Step = StashApplied
	}
	return out, code, err
}

// popStash drops the entry it applied, and keeps it when Git could not apply all
// of it.
func (p *operationPlan) popStash(ctx context.Context, dir string) ([]byte, int, error) {
	out, code, err := p.applyStash(ctx, dir)
	if p.stashResult.Step != StashApplied {
		return out, code, err
	}
	dropped, code, err := p.dropStash(ctx, dir)
	return append(out, dropped...), code, err
}

// dropStash takes the entry off the list. An entry that another command has
// already taken off needs nothing more.
func (p *operationPlan) dropStash(ctx context.Context, dir string) ([]byte, int, error) {
	entries, err := readStashes(ctx, dir)
	if err != nil {
		return nil, -1, err
	}
	if countStash(entries, p.stashOID) == 0 {
		p.stashResult.Step = StashDropped
		return nil, 0, nil
	}
	selector, err := selectStash(entries, p.stashOID, p.stashEntry)
	if err != nil {
		return nil, -1, err
	}
	return p.dropSelectedStash(ctx, dir, entries, selector)
}

// dropSelectedStash drops the entry that had the given selector in before. Git
// drops by position, and Git commands outside this host take no lease, so an
// entry stashed since then can be dropped instead. Only what Git says it dropped
// is put back: an entry that is merely missing may be gone on purpose.
func (p *operationPlan) dropSelectedStash(ctx context.Context, dir string, before []StashEntry, selector string) ([]byte, int, error) {
	if err := ctx.Err(); err != nil {
		return nil, -1, err
	}
	opts := p.opts
	opts.EnglishMessages = true
	out, code, err := gitexec.Run(ctx, dir, []string{"stash", "drop", gitargv.EndOfOptions, selector}, opts)
	dropped := droppedStashObject(out)
	if dropped == p.stashOID {
		p.stashResult.Step = StashDropped
		return out, code, err
	}
	// Cancellation can stop Git after it dropped an entry.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	refused := dropped == "" && err == nil && code != 0
	var failure error
	switch {
	case dropped != "":
		out, failure = nil, p.putBackStash(ctx, dir, before, dropped)
	case !refused:
		p.stashResult.Step = StashDropUnknown
		failure = errors.New("git did not name the stash entry it dropped")
	}
	after, readErr := readStashes(ctx, dir)
	if readErr != nil {
		return out, code, errors.Join(err, failure, readErr)
	}
	if p.stashResult.Step == StashDropUnknown {
		p.stashResult.Lost = missingStashes(before, after, p.stashOID)
	}
	if countStash(after, p.stashOID) == 0 {
		p.stashResult.Step = StashDropped
		if len(p.stashResult.Lost) == 0 {
			return nil, 0, nil
		}
	} else if p.stashResult.PutBack != "" {
		failure = fmt.Errorf("git dropped stash entry %s of another command instead", dropped)
	}
	return out, code, errors.Join(err, failure)
}

func (p *operationPlan) putBackStash(ctx context.Context, dir string, before []StashEntry, oid string) error {
	p.stashResult.Lost = []string{oid}
	at := slices.IndexFunc(before, func(entry StashEntry) bool { return entry.OID == oid })
	var message string
	if at >= 0 {
		message = before[at].Subject
	} else {
		subject, err := restoreGit(ctx, dir, p.opts, "log", "-1", "--format=%s", oid, "--")
		if err != nil {
			return fmt.Errorf("read stash entry %s of another command: %w", oid, err)
		}
		message = strings.TrimSpace(string(subject))
	}
	if _, err := restoreGit(ctx, dir, p.opts, "stash", "store", "-m", message, oid); err != nil {
		return fmt.Errorf("put back stash entry %s of another command: %w", oid, err)
	}
	p.stashResult.PutBack, p.stashResult.Lost = oid, nil
	return nil
}

// missingStashes lists the entries other than oid that are gone from after.
func missingStashes(before, after []StashEntry, oid string) []string {
	var missing []string
	for _, entry := range before {
		if entry.OID != oid && !slices.Contains(missing, entry.OID) && countStash(after, entry.OID) < countStash(before, entry.OID) {
			missing = append(missing, entry.OID)
		}
	}
	return missing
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

// droppedStashObject reads the object from "Dropped <entry> (<object>)", which
// Git says once an entry is off the list.
func droppedStashObject(out []byte) string {
	for line := range strings.Lines(string(out)) {
		named, ok := strings.CutPrefix(strings.TrimSpace(line), "Dropped ")
		if !ok {
			continue
		}
		oid := strings.TrimSuffix(named[strings.LastIndex(named, "(")+1:], ")")
		if validObjectID(oid) {
			return oid
		}
	}
	return ""
}

// partlyApplied reports whether files that a stash touches are no longer as they
// were before it.
func (p *preparedOperation) partlyApplied(root string) bool {
	for _, file := range p.files {
		if file.IndexOnly {
			continue
		}
		actual, err := readOperationContent(root, file.Path)
		if err != nil || !sameContent(actual, file.Before) {
			return true
		}
	}
	return false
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
