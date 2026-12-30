package gitcmd

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/git"
	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/tools"
)

// showsFiles are the read forms whose revisions decide which files' names or
// contents they show.
var showsFiles = map[string]bool{
	"git log": true, "git show": true, "git diff": true, "git shortlog": true, "git blame": true, "git ls-tree": true, "git cat-file": true,
}

// startsAtHead are the forms that read HEAD when they name no revision.
var startsAtHead = map[string]bool{"git log": true, "git show": true}

// pinnedRead is a read form with its revisions replaced by object names, so
// every step of the read sees the same objects.
type pinnedRead struct {
	args []string
	// unplaced are the blobs whose contents the form shows without a path that
	// says which file they belong to.
	unplaced []string
}

// pin resolves the revisions of a read form once. What Git cannot resolve stays
// as written, so Git reports it.
func (p Prepared) pin(ctx context.Context, dir string) (pinnedRead, error) {
	command := p.command
	name := command.spec.Name
	read := pinnedRead{args: command.args}
	if !showsFiles[name] {
		return read, nil
	}
	resolve := func(selector string) (string, error) {
		object, err := git.ResolveOptionalObject(ctx, dir, selector)
		if err != nil {
			return "", ctx.Err()
		}
		return object, nil
	}
	contents := name == "git show" || name == "git diff" || name == "git cat-file" && has(p.Argv, "-p")
	single := func(selector string) (string, error) {
		object, err := resolve(selector)
		if err != nil || object == "" || !contents {
			return object, err
		}
		blob, err := resolve(object + "^{blob}")
		if blob != "" && !slices.Contains(read.unplaced, blob) {
			read.unplaced = append(read.unplaced, blob)
		}
		return object, err
	}
	values := valueOptions(command.spec)
	pathsMarked := slices.Contains(command.args, "--")
	exists := func(word string) bool {
		if !filepath.IsAbs(word) {
			word = filepath.Join(dir, word)
		}
		_, err := os.Lstat(word)
		return err == nil
	}
	args := []string{command.args[0]}
	revisions, inRevisions := false, true
	for i := 1; i < len(command.args); i++ {
		word := command.args[i]
		option, value, attached := strings.Cut(word, "=")
		switch {
		case word == "--":
			args = append(args, command.args[i:]...)
			i = len(command.args)
		case word == "--all":
			rawRefs, err := revParse(ctx, dir, "--all")
			if err != nil {
				return read, err
			}
			var refs []string
			seen := make(map[string]bool, len(rawRefs)+1)
			addCommit := func(ref string) error {
				commit, err := resolve(ref)
				if err != nil || commit == "" || seen[commit] {
					return err
				}
				seen[commit] = true
				refs = append(refs, commit)
				return nil
			}
			for _, r := range rawRefs {
				if err := addCommit(r + "^{commit}"); err != nil {
					return read, err
				}
			}
			if err := addCommit("HEAD"); err != nil {
				return read, err
			}
			if len(refs) == 0 {
				refs = []string{word}
			}
			args, revisions = append(args, refs...), true
		case slices.Contains([]string{"--since", "--after", "--until", "--before"}, option):
			if !attached && i+1 < len(command.args) {
				i++
				value = command.args[i]
			}
			// A relative date moves between two reads.
			limit, err := revParse(ctx, dir, option+"="+value)
			if err != nil {
				return read, err
			}
			if len(limit) != 1 {
				limit = []string{option + "=" + value}
			}
			args = append(args, limit...)
		case values[word] && i+1 < len(command.args):
			args = append(args, word, command.args[i+1])
			i++
		case strings.HasPrefix(word, "-") || !inRevisions:
			args = append(args, word)
		default:
			pinned, err := pinRevision(ctx, dir, word, single)
			if err != nil {
				return read, err
			}
			if name == "git show" && len(pinned) == 1 {
				// Git heads a tree's entries with the name as written.
				object, err := resolve(pinned[0])
				if err != nil {
					return read, err
				}
				if object != "" {
					tree, err := resolve(object + "^{tree}")
					if err != nil {
						return read, err
					}
					if tree != "" && object == tree {
						pinned = []string{word}
					}
				}
			}
			// Without --, a word that names a file is a path, or a mistake Git reports.
			if len(pinned) == 0 || !pathsMarked && name != "git ls-tree" && name != "git cat-file" && exists(word) {
				inRevisions = name == "git blame"
				pinned = []string{word}
			} else {
				revisions = true
			}
			args = append(args, pinned...)
			if name == "git ls-tree" {
				inRevisions = false
			}
		}
	}
	if startsAtHead[name] && !revisions {
		head, err := resolve("HEAD")
		if err != nil {
			return read, err
		}
		if head != "" {
			args = slices.Insert(args, 1, head)
		}
	}
	read.args = args
	return read, nil
}

// pinRevision returns the words that select with object names what word selects,
// or none when word is no revision.
func pinRevision(ctx context.Context, dir, word string, resolve func(string) (string, error)) ([]string, error) {
	if named, ok := revisionPath(word); ok {
		revision := strings.TrimSuffix(word, ":"+named)
		if revision == "" || strings.HasPrefix(revision, ":") {
			// The index names no revision.
			return []string{word}, nil
		}
		if whole, err := resolve(word); err != nil || whole == "" {
			return nil, err
		}
		object, err := resolve(revision)
		if err != nil || object == "" {
			return nil, err
		}
		return []string{object + ":" + named}, nil
	}
	if object, err := resolve(word); err != nil || object != "" {
		return []string{object}, err
	}
	if excluded, ok := strings.CutPrefix(word, "^"); ok {
		object, err := resolve(excluded)
		if err != nil || object == "" {
			return nil, err
		}
		return []string{"^" + object}, nil
	}
	for _, separator := range []string{"...", ".."} {
		from, to, ok := strings.Cut(word, separator)
		if !ok {
			continue
		}
		ends := []string{from, to}
		for i, end := range ends {
			if end == "" {
				end = "HEAD"
			}
			object, err := resolve(end)
			if err != nil || object == "" {
				return nil, err
			}
			ends[i] = object
		}
		return []string{ends[0] + separator + ends[1]}, nil
	}
	// A commit's parents, such as REV^! and REV^@.
	if !strings.Contains(word, "^") {
		return nil, nil
	}
	return revParse(ctx, dir, word)
}

// revParse returns the object names or limits Git expands word to, or none when
// it is neither.
func revParse(ctx context.Context, dir, word string) ([]string, error) {
	out, code, err := gitexec.Run(ctx, dir, []string{"rev-parse", "--revs-only", word}, gitexec.Opts{Profile: gitexec.ProfileHermetic})
	if err != nil {
		return nil, err
	}
	if code != 0 {
		return nil, nil
	}
	return strings.Fields(string(out)), nil
}

// reviewUnplaced asks about contents no path places. A repository outside the
// project is asked about by its folder.
func (p Prepared) reviewUnplaced(ctx context.Context, tc tools.ToolContext, root string, objects []string) error {
	if len(objects) == 0 {
		return nil
	}
	bound, err := p.paths.Bind(ctx, p.commandDir(), false)
	if err != nil || bound.Resolved.External {
		return err
	}
	files := make([]string, len(objects))
	for i, object := range objects {
		files[i] = gitrepo.StoredObjectFile(root, object)
	}
	return tc.ReviewFileReads(ctx, files...)
}
