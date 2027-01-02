package gitcmd

import (
	"fmt"
	"os"
	"path"
	"strings"

	"github.com/lycaon/lycaon/internal/git"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/pkg/api"
)

type trackedMove struct {
	from, to  string
	entries   []git.IndexEntry
	expected  map[string]trackedEntry
	problem   string
	overwrite bool
	moves     []native.FilePair
	// onDisk holds both names of each tracked file the move of the files shows
	// to a reviewer. A file missing on disk moves in the index alone.
	onDisk map[string]bool
}

func (r *fileMutation) move() error {
	operands, err := fileOperands(r.ctx, r.p, r.dir, r.repo.Root)
	if err != nil {
		return err
	}
	destination := operands[len(operands)-1]
	sources := operands[:len(operands)-1]
	info, found, err := r.p.paths.LookupOperand(r.ctx, native.GitEntryAbs(r.repo.Root, destination))
	if err != nil {
		return err
	}
	directory := found && info.Mode.IsDir()
	rawDestination := r.p.Argv.Operands()[len(operands)-1].Value
	if !directory && len(sources) == 1 && strings.HasSuffix(rawDestination, "/") {
		r.fail(128, "fatal: destination directory does not exist, source=%s, destination=%s", sources[0], rawDestination)
		return nil
	}
	if len(sources) > 1 && !directory {
		r.fail(128, "fatal: destination '%s' is not a directory", destination)
		return nil
	}
	var plans []trackedMove
	targets := map[string]bool{}
	for _, source := range sources {
		target := destination
		if directory {
			target = path.Join(destination, path.Base(source))
		}
		if has(r.p.Argv, "-n") {
			fmt.Fprintf(r.out, "Checking rename of '%s' to '%s'\n", source, target)
		}
		plan, err := r.planMove(source, target)
		if err != nil {
			return err
		}
		if targets[target] {
			plan.problem = "multiple sources use the same destination"
		}
		targets[target] = true
		if plan.problem != "" && !has(r.p.Argv, "-k") {
			r.fail(128, "fatal: %s, source=%s, destination=%s", plan.problem, source, target)
			return nil
		}
		if has(r.p.Argv, "-n") {
			for _, pair := range plan.moves[1:] {
				fmt.Fprintf(r.out, "Checking rename of '%s' to '%s'\n", pair.From, pair.To)
			}
		}
		plans = append(plans, plan)
	}
	if !has(r.p.Argv, "-n") {
		if err := r.reviewMoves(plans); err != nil {
			return err
		}
		var overwritten []string
		for _, plan := range plans {
			for _, entry := range plan.entries {
				if plan.problem == "" && !entry.Remove && plan.expected[entry.Path].path != "" {
					overwritten = append(overwritten, entry.Path)
				}
			}
		}
		settle, err := r.p.mutations().CheckUnstaging(r.ctx, r.tc, r.repo.Root, overwritten)
		if err != nil {
			return err
		}
		defer settle()
	}
	for _, plan := range plans {
		if plan.problem != "" {
			if !has(r.p.Argv, "-k") {
				r.fail(128, "fatal: %s, source=%s, destination=%s", plan.problem, plan.from, plan.to)
			}
			continue
		}
		if has(r.p.Argv, "-n") {
			for _, pair := range plan.moves {
				fmt.Fprintf(r.out, "Renaming %s to %s\n", pair.From, pair.To)
			}
			continue
		}
		if plan.overwrite {
			fmt.Fprintf(r.stderr, "warning: overwriting '%s'\n", plan.to)
		}
		result, err := r.p.filesystem.Operations.Move.Move(r.ctx, native.MoveInput{Memory: r.p.filesystem.Revisions.Memory, Pairs: []native.FilePair{{From: native.GitEntryAbs(r.repo.Root, plan.from), To: native.GitEntryAbs(r.repo.Root, plan.to)}}, Directories: true, NoClobber: !plan.overwrite, SaveDraftsAfterReview: true}, r.reviewContext(plan.expected, func() error {
			if plan.overwrite {
				return nil
			}
			_, err := os.Lstat(native.GitEntryAbs(r.repo.Root, plan.to))
			if os.IsNotExist(err) {
				return nil
			}
			if err != nil {
				return err
			}
			return preconditionReject(git.Refusal(git.RefusedRepositoryChanged, plan.to))
		}))
		r.effects = r.effects || len(result.Moved) > 0 || len(result.DestinationCopied) > 0
		if err != nil {
			return err
		}
		if len(result.Skipped) != 0 {
			return preconditionReject(git.Refusal(git.RefusedRepositoryChanged, plan.to))
		}
		r.followed = plan.onDisk
		err = r.stage(plan.entries, plan.expected, nil)
		r.followed = nil
		if err != nil {
			return err
		}
		if r.status != 0 {
			return nil
		}
		if has(r.p.Argv, "-v") {
			for _, pair := range plan.moves {
				fmt.Fprintf(r.out, "Renaming %s to %s\n", pair.From, pair.To)
			}
		}
	}
	return nil
}

// reviewMoves settles the path rules for every move before the first.
func (r *fileMutation) reviewMoves(plans []trackedMove) error {
	changes := make([]native.RuledChange, 0, len(plans))
	for _, plan := range plans {
		if plan.problem == "" {
			changes = append(changes, native.RuledChange{Op: api.SourceChangeOpRename, From: r.entry(plan.from), To: native.GitEntryAbs(r.repo.Root, plan.to), Whole: true})
		}
	}
	return r.reviewRuled(changes)
}

func (r *fileMutation) planMove(source, target string) (trackedMove, error) {
	plan := trackedMove{from: source, to: target, expected: map[string]trackedEntry{}, onDisk: map[string]bool{}, moves: []native.FilePair{{From: source, To: target}}}
	if source == "." || target == "." || source == target || strings.HasPrefix(target, source+"/") {
		plan.problem = "can not move directory into itself"
		return plan, nil
	}
	info, err := os.Lstat(native.GitEntryAbs(r.repo.Root, source))
	if os.IsNotExist(err) {
		plan.problem = "bad source"
		return plan, nil
	}
	if err != nil {
		return plan, err
	}
	if info.IsDir() {
		if _, err := os.Stat(native.GitEntryAbs(r.repo.Root, path.Join(source, ".git"))); err == nil {
			return plan, unsupportedFileForm(r.p, source, "a directory without a nested repository")
		}
	}
	destInfo, destErr := os.Lstat(native.GitEntryAbs(r.repo.Root, target))
	if destErr == nil {
		if destInfo.IsDir() || info.IsDir() {
			plan.problem = "destination already exists"
			return plan, nil
		}
		if !has(r.p.Argv, "-f") {
			plan.problem = "destination exists"
			return plan, nil
		}
		plan.overwrite = true
	} else if !os.IsNotExist(destErr) {
		return plan, destErr
	}
	tracked := map[string]trackedEntry{}
	for _, entry := range r.index {
		tracked[entry.path] = entry
	}
	var writes []git.IndexEntry
	for _, entry := range r.index {
		if !matchesDirPrefix(entry.path, source) {
			continue
		}
		if entry.mode == "160000" {
			return plan, unsupportedFileForm(r.p, entry.path, "ordinary tracked files")
		}
		if entry.mode != "100644" && entry.mode != "100755" && entry.mode != "120000" {
			return plan, unsupportedFileForm(r.p, entry.path, "regular files or symbolic links")
		}
		name := target + strings.TrimPrefix(entry.path, source)
		if info.IsDir() {
			plan.moves = append(plan.moves, native.FilePair{From: entry.path, To: name})
		}
		if _, err := os.Lstat(native.GitEntryAbs(r.repo.Root, entry.path)); err == nil {
			plan.onDisk[entry.path], plan.onDisk[name] = true, true
		} else if !os.IsNotExist(err) {
			return plan, err
		}
		plan.expected[entry.path] = entry
		plan.expected[name] = tracked[name]
		plan.entries = append(plan.entries, git.IndexEntry{Path: entry.path, Remove: true})
		writes = append(writes, git.IndexEntry{Path: name, Mode: entry.mode, ObjectID: entry.oid})
	}
	if len(plan.entries) == 0 {
		plan.problem = "not under version control"
		return plan, nil
	}
	plan.entries = append(plan.entries, writes...)
	return plan, nil
}
