package git

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/gitargv"
	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/gitstate"
)

// A private index limits stash capture and restoration to the selected paths.
func (p *operationPlan) runStash(effect gitstate.Effect, dir string) ([]byte, int, error) {
	paths, err := p.stashPaths(effect, dir)
	if err != nil {
		return nil, -1, err
	}
	scratch, err := gitexec.MakeScratch(effect, "git-stash-index-*")
	if err != nil {
		return nil, -1, err
	}
	defer func() { _ = os.RemoveAll(scratch) }()
	opts := p.opts
	opts.IndexFile = filepath.Join(scratch, "index")
	if _, err := changeGit(effect, dir, opts, "read-tree", "HEAD"); err != nil {
		return nil, -1, err
	}
	headIndex, err := readOperationIndex(effect, dir, opts)
	if err != nil {
		return nil, -1, err
	}
	if err := p.stageStashPaths(effect, dir, opts, paths); err != nil {
		return nil, -1, err
	}
	before, err := readOperationIndex(effect, dir, opts)
	if err != nil {
		return nil, -1, err
	}
	var out []byte
	var code int
	var runErr error
	if p.request.Action == "save" {
		runErr = p.saveStash(effect, dir, opts, headIndex, before)
		if runErr != nil {
			// Preparing snapshots changes only the temporary index. A failed
			// save never publishes those staging changes into the live index.
			return out, -1, runErr
		}
	} else {
		out, code, runErr = gitexec.Change(effect, dir, p.args, opts)
	}
	after, err := readOperationIndex(effect, dir, opts)
	if err != nil {
		return out, code, fmt.Errorf("observe stash index: %w", err)
	}
	if err := publishIndexDelta(effect, dir, p.opts, before, after); err != nil {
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
	StashStillListed   StashStep = "still_listed"   // the drop did not take the entry, and may have taken another
	StashDropUnknown   StashStep = "drop_unknown"   // the list could not be read after the drop
	StashDropped       StashStep = "dropped"        // the entry is not listed any more
)

// StashResult is what applying or dropping a stash is known to have done.
// Whatever fails after it does not change it.
type StashResult struct {
	Step StashStep
	// PutBack is the entry of another command that Git dropped, and that is listed
	// again.
	PutBack string
	// Lost are entries that this drop took, or may have taken, and that are not
	// listed any more.
	Lost []StashEntry
	// NotPutBack says that this drop took the entry in Lost, which could not be
	// listed again. Otherwise nobody knows which command took the lost entries.
	NotPutBack bool
}

// Applied reports whether the changes reached the working tree before a
// possible drop. A drop alone has the same final steps without applying.
func (r StashResult) Applied(action string) bool {
	switch r.Step {
	case StashUntouched, StashPartlyApplied:
		return false
	case StashApplied, StashStillListed, StashDropUnknown, StashDropped:
		return OperationRequest{Kind: "stash", Action: action}.appliesStash()
	}
	return false
}

// StoreCommands restores older entries first because each store prepends.
func (r StashResult) StoreCommands() []string {
	commands := make([]string, 0, len(r.Lost))
	for _, entry := range slices.Backward(r.Lost) {
		command := "git stash store "
		if entry.Subject != "" {
			command += "-m " + QuoteWords([]string{entry.Subject}) + " "
		}
		commands = append(commands, command+entry.OID)
	}
	return commands
}

func (p *operationPlan) applyStash(effect gitstate.Effect, dir string) ([]byte, int, error) {
	out, code, err := p.runStash(effect, dir)
	if err == nil && code == 0 {
		p.stashResult.Step = StashApplied
	}
	return out, code, err
}

// popStash drops the entry it applied, and keeps it when Git could not apply all
// of it.
func (p *operationPlan) popStash(effect gitstate.Effect, dir string) ([]byte, int, error) {
	out, code, err := p.applyStash(effect, dir)
	if p.stashResult.Step != StashApplied {
		return out, code, err
	}
	dropped, code, err := p.dropStash(effect, dir)
	return append(out, dropped...), code, err
}

// dropStash takes the entry off the list. An entry that another command has
// already taken off needs nothing more.
func (p *operationPlan) dropStash(effect gitstate.Effect, dir string) ([]byte, int, error) {
	entries, err := readStashes(effect, dir)
	if err != nil {
		return nil, -1, err
	}
	if countStash(entries, p.stashOID) == 0 {
		p.stashResult.Step = StashDropped
		return nil, 0, nil
	}
	selector, err := selectStash(entries, p.stashReviewed, p.stashOID, p.stashEntry)
	if err != nil {
		return nil, -1, err
	}
	return p.dropSelectedStash(effect, dir, entries, selector)
}

// dropSelectedStash drops the entry that had the given selector in before. Git
// drops by position, looks the entry up before it locks the list, and names what
// it looked up. Git commands outside this host take no lease, so another entry
// can stand at the position by then. Only the list says what is gone.
func (p *operationPlan) dropSelectedStash(effect gitstate.Effect, dir string, before []StashEntry, selector string) ([]byte, int, error) {
	if err := effect.Err(); err != nil {
		return nil, -1, err
	}
	opts := p.opts
	opts.EnglishMessages = true
	out, code, err := gitexec.Change(effect, dir, []string{"stash", "drop", gitargv.EndOfOptions, selector}, opts)
	named := droppedStashObject(out)
	refused := named == "" && err == nil && code != 0
	after, readErr := readStashes(effect, dir)
	if readErr != nil {
		if !refused {
			p.stashResult.Step = StashDropUnknown
		}
		return out, code, errors.Join(err, readErr)
	}
	own := countStash(after, p.stashOID) < countStash(before, p.stashOID)
	if own {
		p.stashResult.Step = StashDropped
	}
	if refused {
		if own {
			return nil, 0, nil
		}
		return out, code, nil
	}
	gone := missingStashes(before, after, p.stashOID)
	if named != "" && named != p.stashOID && countStash(before, named) == 0 && countStash(after, named) == 0 {
		gone = append(gone, p.describeStash(effect, dir, named))
	}
	switch {
	case own && len(gone) == 0:
		if named != p.stashOID {
			out = nil
		}
		return out, 0, nil
	case !own && len(gone) == 1 && gone[0].OID == named:
		// Git looked this entry up and it is gone while ours is still listed,
		// so this drop took it.
		err = errors.Join(err, p.putBackStash(effect, dir, gone[0]))
	default:
		// Other commands drop entries too. Nothing says which one this drop took,
		// and another caller may have dropped the rest.
		p.stashResult.Lost = gone
		if !own {
			p.stashResult.Step = StashStillListed
		}
		if len(gone) == 0 {
			err = errors.Join(err, errors.New("the stash entry is still listed"))
		} else {
			err = errors.Join(err, errors.New("another command changed the stashes at the same moment"))
		}
	}
	return nil, code, err
}

// describeStash describes an entry that no list read here has shown.
func (p *operationPlan) describeStash(effect gitstate.Effect, dir, oid string) StashEntry {
	entry := StashEntry{OID: oid}
	// Without a text, Git stores the entry under a general one.
	if subject, err := restoreGit(effect, dir, p.opts, "log", "-1", "--format=%s", oid, "--"); err == nil {
		entry.Subject = strings.TrimSpace(string(subject))
	}
	return entry
}

// putBackStash lists the entry of another command again that Git dropped.
func (p *operationPlan) putBackStash(effect gitstate.Effect, dir string, entry StashEntry) error {
	args := []string{"stash", "store"}
	if entry.Subject != "" {
		args = append(args, "-m", entry.Subject)
	}
	if _, err := changeGit(effect, dir, p.opts, append(args, entry.OID)...); err != nil {
		p.stashResult.Lost, p.stashResult.NotPutBack = []StashEntry{entry}, true
		return fmt.Errorf("put back stash entry %s of another command: %w", entry.OID, err)
	}
	p.stashResult.PutBack = entry.OID
	return fmt.Errorf("git dropped stash entry %s of another command, which is listed again", entry.OID)
}

// missingStashes returns the entries other than oid that after lists less often
// than before.
func missingStashes(before, after []StashEntry, oid string) []StashEntry {
	var missing []StashEntry
	for _, entry := range before {
		if entry.OID != oid && countStash(missing, entry.OID) == 0 && countStash(after, entry.OID) < countStash(before, entry.OID) {
			missing = append(missing, entry)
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

// droppedStashObject reads the object from "Dropped <entry> (<object>)". It is
// the object that Git meant to drop, and the only trace of an entry that was
// saved after the list was read.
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

func (p *operationPlan) stageStashPaths(effect gitstate.Effect, dir string, opts gitexec.Opts, paths []string) error {
	// An empty scope means no staged entries, not ls-files over the whole index.
	for start := 0; start < len(paths); start += 32 {
		batch := paths[start:min(start+32, len(paths))]
		base, err := readOperationIndex(effect, dir, opts, batch...)
		if err != nil {
			return err
		}
		staged, err := readOperationIndex(effect, dir, p.opts, batch...)
		if err != nil {
			return err
		}
		if err := publishIndexDelta(effect, dir, opts, base, staged); err != nil {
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
	untracked, err := p.stashedUntracked(ctx, dir)
	if err != nil {
		return nil, err
	}
	return uniquePaths(append(paths, untracked...)), nil
}

// stashedUntracked are the files the stash holds that no commit had. Git keeps
// them in a third parent, and only when there are some.
func (p *operationPlan) stashedUntracked(ctx context.Context, dir string) ([]string, error) {
	tree, err := ResolveOptionalObject(ctx, dir, p.stashOID+"^3")
	if err != nil || tree == "" {
		return nil, err
	}
	return gitPaths(ctx, dir, "ls-tree", "-r", "--full-tree", "--name-only", "-z", tree)
}

// update-index consumes all removals and replacements under one index lock.
// NUL records preserve tabs, newlines, and leading dashes in repository paths.
func publishIndexDelta(effect gitstate.Effect, dir string, opts gitexec.Opts, before, after operationIndex) error {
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
	if _, err := changeGit(effect, dir, opts, "update-index", "-z", "--index-info"); err != nil {
		return err
	}
	if opts.IndexFile == "" {
		refreshIndex(effect, dir, hermeticOpts(0))
	}
	return nil
}

// refreshIndex notes the size and time of the files that hold what the index
// says, so that Git need not read them again.
func refreshIndex(effect gitstate.Effect, dir string, opts gitexec.Opts) {
	_, _, _ = gitexec.Change(effect, dir, []string{"update-index", "-q", "--unmerged", "--refresh"}, opts)
}
