package gitcmd

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/git"
	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/sandbox"
)

// nameListing is how one read form lists the files its output shows, one record
// each, relative to the repository.
type nameListing struct {
	// add asks for the names, and drop are the output options that would
	// contradict it.
	add, drop []string
}

var nameListings = map[string]nameListing{
	"git status":   {add: []string{"--porcelain=v1", "-z", "--no-renames"}, drop: []string{"-s", "--short", "--porcelain", "-b", "--branch"}},
	"git ls-files": {add: []string{"-z", "--full-name"}, drop: []string{"-s", "--stage"}},
	"git diff":     {add: []string{"--name-only", "-z", "--no-renames"}, drop: []string{"--name-status", "--quiet", "--exit-code"}},
	"git log":      {add: []string{"--name-only", "-z", "--no-renames", "--format="}, drop: []string{"--name-status", "--graph", "--oneline", "--format", "--pretty"}},
	"git show":     {add: []string{"--name-only", "-z", "--no-renames", "--format="}, drop: []string{"--name-status", "--oneline", "--format", "--pretty"}},
}

// leavingRead runs one read form without the files a person's path rules hold.
type leavingRead struct {
	p         Prepared
	dir, root string
	config    []string
	files     sandbox.LeftOutFiles
}

// read streams a read form's output and returns Git's diagnostics and status.
func (p Prepared) read(ctx context.Context, dir, root string, out io.Writer) ([]byte, int, error) {
	run := func(out io.Writer, excluded ...string) ([]byte, int, error) {
		return git.CommandReader{Excluded: excluded}.ReadCommand(ctx, dir, p.command.args, p.command.config, out)
	}
	r := leavingRead{p: p, dir: dir, root: root, config: p.command.config, files: sandbox.LeftOutFilesFrom(ctx)}
	if r.files == nil {
		return run(out)
	}
	for _, operand := range p.command.beforeDash {
		if named, ok := revisionPath(operand); ok && named != "" && r.files.Leave(revisionFile(dir, root, named)) {
			return fmt.Appendf(nil, "fatal: path '%s' does not exist in the revision\n", named), 128, nil
		}
	}
	objects, err := p.objectFiles(ctx)
	if err != nil {
		return nil, 0, err
	}
	if slices.ContainsFunc(objects, r.leaveAll) {
		return fmt.Appendf(nil, "fatal: bad object %s\n", strings.Join(p.command.beforeDash, " ")), 128, nil
	}
	if lines, err := r.treeLines(ctx, slices.Concat(objects...), out); err != nil {
		return nil, 0, err
	} else if lines != nil {
		return run(lines)
	}
	if !r.listsFiles() {
		return run(out)
	}
	excluded, diagnostics, status, err := r.excluded(ctx, r.formArgs(nameListings[p.command.spec.Name]))
	if err != nil || status != 0 {
		return diagnostics, status, err
	}
	if p.command.spec.Name == "git log" && len(excluded) > 0 {
		if err := r.leaveCommits(ctx, excluded); err != nil {
			return nil, 0, err
		}
	}
	return run(out, excluded...)
}

// commitExclusions are the pathspecs that keep held files out of a summary of
// one commit.
func commitExclusions(ctx context.Context, root, commit string) ([]string, error) {
	r := leavingRead{dir: root, root: root, files: sandbox.LeftOutFilesFrom(ctx)}
	if r.files == nil {
		return nil, nil
	}
	excluded, diagnostics, status, err := r.excluded(ctx, append(append([]string{"show"}, nameListings["git show"].add...), commit))
	if err == nil && status != 0 {
		err = fmt.Errorf("list the files of commit %s: status %d: %s", commit, status, diagnostics)
	}
	return excluded, err
}

// listsFiles reports whether the bound form's output shows names or contents of
// files other than those its operands spell out.
func (r leavingRead) listsFiles() bool {
	argv := r.p.Argv
	switch r.p.command.spec.Name {
	case "git log":
		return slices.ContainsFunc([]string{"-p", "--stat", "--name-only", "--name-status"}, func(key string) bool { return has(argv, key) })
	case "git show":
		return !has(argv, "-s") && (len(r.p.command.beforeDash) == 0 ||
			slices.ContainsFunc(r.p.command.beforeDash, func(operand string) bool { return !namesRevisionFile(operand) }))
	}
	_, ok := nameListings[r.p.command.spec.Name]
	return ok
}

func namesRevisionFile(operand string) bool {
	_, named := revisionPath(operand)
	return named
}

// excluded returns the pathspecs that keep held files out of a read whose files
// args lists. A form that stops after a number of commits reaches further once
// some are excluded, so it lists again until no further file is held.
func (r leavingRead) excluded(ctx context.Context, args []string) ([]string, []byte, int, error) {
	var excluded []string
	for {
		var names bytes.Buffer
		diagnostics, status, err := r.names(ctx, git.WithExcluded(args, excluded), &names)
		if err != nil || status != 0 {
			return nil, diagnostics, status, err
		}
		before := len(excluded)
		for name := range strings.SplitSeq(names.String(), "\x00") {
			if args[0] == "status" && len(name) > 3 {
				name = name[3:]
			}
			if held := r.held(name); held != "" {
				if spec := ":(top,exclude,literal)" + held; !slices.Contains(excluded, spec) {
					excluded = append(excluded, spec)
				}
			}
		}
		if len(excluded) == before {
			return excluded, nil, 0, nil
		}
	}
}

// leaveCommits records the commits that a history no longer lists because they
// change nothing but excluded files.
func (r leavingRead) leaveCommits(ctx context.Context, excluded []string) error {
	args := r.formArgs(nameListing{add: []string{"--format=%H"}, drop: append([]string{"-p", "--patch", "--stat", "--name-only"}, nameListings["git log"].drop...)})
	list := func(excluded []string) ([]string, error) {
		var commits bytes.Buffer
		diagnostics, status, err := r.names(ctx, git.WithExcluded(args, excluded), &commits)
		if err == nil && status != 0 {
			err = fmt.Errorf("list the commits of git log: status %d: %s", status, diagnostics)
		}
		return strings.Fields(commits.String()), err
	}
	all, err := list(nil)
	if err != nil {
		return err
	}
	listed, err := list(excluded)
	if err != nil {
		return err
	}
	kept := map[string]bool{}
	for _, commit := range listed {
		kept[commit] = true
	}
	left := 0
	for _, commit := range all {
		if !kept[commit] {
			left++
		}
	}
	r.files.LeaveCommits(left)
	return nil
}

func (r leavingRead) names(ctx context.Context, args []string, out io.Writer) ([]byte, int, error) {
	return gitexec.RunTo(ctx, r.dir, args, gitexec.Opts{Profile: gitexec.ProfileHermetic, Timeout: git.ReadCommandTimeout, ExtraConfig: r.config}, out)
}

// held returns the topmost held folder over the repository's file name, the file
// itself, or nothing, and records it as left out.
func (r leavingRead) held(name string) string {
	name = strings.TrimSuffix(name, "/")
	at := func(rel string) string { return filepath.Join(r.root, filepath.FromSlash(rel)) }
	if name == "" || !r.files.Holds(at(name)) {
		return ""
	}
	for parent := path.Dir(name); parent != "." && r.files.Holds(at(parent)); parent = path.Dir(parent) {
		name = parent
	}
	r.files.Leave(at(name))
	return name
}

// formArgs is the bound form with the output that listing asks for.
func (r leavingRead) formArgs(listing nameListing) []string {
	args := append([]string{r.p.command.args[0]}, listing.add...)
	rest := r.p.command.args[1:]
	for i := 0; i < len(rest); i++ {
		if rest[i] == "--" {
			return append(args, rest[i:]...)
		}
		if r.p.command.spec.Name == "git show" && namesRevisionFile(rest[i]) {
			continue
		}
		option, _, attached := strings.Cut(rest[i], "=")
		if !slices.Contains(listing.drop, option) {
			args = append(args, rest[i])
		} else if !attached && (option == "--format" || option == "--pretty") {
			i++
		}
	}
	return args
}

// leaveAll leaves files out when a rule holds every one of them. Contents that
// also lie in an open file are open.
func (r leavingRead) leaveAll(files []string) bool {
	if slices.ContainsFunc(files, func(file string) bool { return !r.files.Holds(file) }) {
		return false
	}
	for _, file := range files {
		r.files.Leave(file)
	}
	return true
}

// treeLines filters the output of a form that prints one tree's entries, which
// lies at trees when the command names it by object alone. It is nil for any
// other output.
func (r leavingRead) treeLines(ctx context.Context, trees []string, out io.Writer) (io.Writer, error) {
	command := r.p.command
	if len(command.beforeDash) == 0 {
		return nil, nil
	}
	if named, ok := revisionPath(command.beforeDash[0]); ok {
		trees = []string{revisionFile(r.dir, r.root, named)}
	} else if len(trees) == 0 {
		trees = []string{r.root}
	}
	lines := &keptLines{out: out, end: '\n'}
	args := []string{"ls-tree", "--name-only", "-z", "--full-name"}
	switch {
	case command.spec.Name == "git ls-tree":
		if has(r.p.Argv, "-z") {
			lines.end = 0
		}
		for _, option := range []string{"-r", "-t", "-d", "--full-tree"} {
			if has(r.p.Argv, option) {
				args = append(args, option)
			}
		}
		args = append(append(args, command.beforeDash...), command.afterDash...)
	case command.spec.Name == "git show" && len(command.beforeDash) == 1, command.spec.Name == "git cat-file" && has(r.p.Argv, "-p"):
		object, err := git.ResolveOptionalObject(ctx, r.root, command.beforeDash[0])
		if err != nil || object == "" {
			return nil, err
		}
		tree, err := git.ResolveOptionalObject(ctx, r.root, object+"^{tree}")
		if err != nil || tree != object {
			return nil, err
		}
		if command.spec.Name == "git show" {
			// Git heads the entries with the tree's name and an empty line.
			lines.header = 2
		}
		args = append(args, "--full-tree", tree)
	default:
		return nil, nil
	}
	var names bytes.Buffer
	if _, status, err := r.names(ctx, args, &names); err != nil || status != 0 {
		// Git reports its own error for the form as written.
		return nil, err
	}
	for name := range strings.SplitSeq(strings.TrimSuffix(names.String(), "\x00"), "\x00") {
		entries := make([]string, len(trees))
		for i, tree := range trees {
			entries[i] = filepath.Join(tree, filepath.FromSlash(name))
		}
		lines.keep = append(lines.keep, !r.leaveAll(entries))
	}
	return lines, nil
}

// keptLines passes on a header and those of the following records it keeps.
type keptLines struct {
	out     io.Writer
	header  int
	keep    []bool
	end     byte
	pending []byte
}

func (k *keptLines) Write(raw []byte) (int, error) {
	k.pending = append(k.pending, raw...)
	for {
		at := bytes.IndexByte(k.pending, k.end)
		if at < 0 {
			return len(raw), nil
		}
		record := k.pending[:at+1]
		k.pending = k.pending[at+1:]
		if k.header > 0 {
			k.header--
		} else if len(k.keep) > 0 {
			kept := k.keep[0]
			if k.keep = k.keep[1:]; !kept {
				continue
			}
		}
		if _, err := k.out.Write(record); err != nil {
			return 0, err
		}
	}
}
