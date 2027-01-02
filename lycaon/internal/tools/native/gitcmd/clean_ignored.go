package gitcmd

import (
	"context"
	"fmt"
	"io"
	"io/fs"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/git"
	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

// cleanIgnored removes ignored files as rm does. The rehearsal of other changes
// copies what they remove, and ignored folders are often far too large for that.
func cleanIgnored(ctx context.Context, p Prepared, tc tools.ToolContext, repo gitrepo.Repo, paths []string, out *meteredOutput, stderr io.Writer) (toolcontract.ProducerResult, error) {
	if p.filesystem == nil {
		return settleMutationError(unsupportedFileForm(p, p.command.spec.Name, "shared filesystem operations"), toolcontract.EffectNone)
	}
	untracked, err := git.UntrackedEntries(ctx, repo.Root, has(p.Argv, "-X"), paths...)
	if err != nil {
		return settleGitError(err, stderr, toolcontract.EffectNone)
	}
	root, err := fseffect.OpenReadRoot(repo.Root)
	if err != nil {
		return settleMutationError(err, toolcontract.EffectNone)
	}
	defer func() { _ = root.Close() }()
	var removed []string
	for _, entry := range untracked {
		name, folder := strings.CutSuffix(entry, "/")
		if !folder {
			removed = append(removed, entry)
			continue
		}
		if !has(p.Argv, "-d") && !slices.Contains(paths, name) {
			continue
		}
		whole, parts, err := withoutRepositories(root, name)
		if err != nil {
			return settleMutationError(err, toolcontract.EffectNone)
		}
		if whole {
			parts = []string{entry}
		}
		removed = append(removed, parts...)
	}
	certainty := toolcontract.EffectNone
	if len(removed) > 0 {
		places := make([]string, len(removed))
		for i, entry := range removed {
			places[i] = native.GitEntryAbs(repo.Root, strings.TrimSuffix(entry, "/"))
		}
		result, err := p.filesystem.Operations.Delete.Delete(ctx, native.DeleteInput{Memory: p.filesystem.Revisions.Memory, Paths: places, Recursive: true, Force: true, SaveDraftsAfterReview: true}, tc)
		if len(result.Deleted) > 0 {
			certainty = toolcontract.EffectCompleted
		}
		if err != nil {
			return settleGitError(err, stderr, certainty)
		}
	}
	if !has(p.Argv, "-q") {
		for _, entry := range removed {
			fmt.Fprintf(out, "Removing %s\n", entry)
		}
	}
	if out.err != nil {
		return settleMutationError(out.err, certainty)
	}
	return toolcontract.ProducerResult{Status: 0, Terminal: toolcontract.ProducerCompleted, Complete: true, PublicationEligible: true, EffectCertainty: certainty}, nil
}

// withoutRepositories splits an untracked folder around the repositories in it,
// which Git leaves alone. whole is set when it holds none.
func withoutRepositories(root *fseffect.ReadRoot, folder string) (whole bool, parts []string, err error) {
	entries, err := folderEntries(root, folder)
	if err != nil {
		return false, nil, err
	}
	whole = true
	for _, entry := range entries {
		if entry.Name() == ".git" {
			return false, nil, nil
		}
		name := folder + "/" + entry.Name()
		if !entry.IsDir() {
			parts = append(parts, name)
			continue
		}
		inner, below, err := withoutRepositories(root, name)
		if err != nil {
			return false, nil, err
		}
		if inner {
			below = []string{name + "/"}
		}
		whole, parts = whole && inner, append(parts, below...)
	}
	return whole, parts, nil
}

func folderEntries(root *fseffect.ReadRoot, folder string) ([]fs.DirEntry, error) {
	dir, err := projectpaths.OpenFolder(root, folder)
	if err != nil {
		return nil, err
	}
	defer func() { _ = dir.Close() }()
	entries, err := dir.ReadDir(-1)
	slices.SortFunc(entries, func(a, b fs.DirEntry) int { return strings.Compare(a.Name(), b.Name()) })
	return entries, err
}
