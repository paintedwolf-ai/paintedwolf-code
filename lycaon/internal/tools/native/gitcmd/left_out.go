package gitcmd

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"path"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/git"
	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/tools/native"
)

// nameListing is how a read form lists the files its output shows, one record
// each, relative to the repository.
type nameListing struct {
	// add asks for the names, and drop are the output options that would
	// contradict it.
	add, drop []string
}

var nameListings = map[string]nameListing{
	"status":   {add: []string{"--porcelain=v1", "-z", "--no-renames"}, drop: []string{"-s", "--short", "--porcelain", "-b", "--branch"}},
	"ls-files": {add: []string{"-z", "--full-name"}, drop: []string{"-s", "--stage"}},
	"ls-tree":  {add: []string{"--name-only", "-z", "--full-name"}, drop: []string{"-l", "--long", "--name-status", "--abbrev"}},
	"diff":     {add: []string{"--name-only", "-z", "--no-renames"}, drop: []string{"--name-status", "--quiet", "--exit-code"}},
	"log":      {add: []string{"--name-only", "-z", "--no-renames", "--format=%x00"}, drop: []string{"--name-status", "--graph", "--oneline", "--format", "--pretty"}},
	"show":     {add: []string{"--name-only", "-z", "--no-renames", "--format=%x00"}, drop: []string{"--name-status", "--oneline", "--format", "--pretty"}},
}

// leavingRead runs one read form without the files its call leaves out.
type leavingRead struct {
	p         Prepared
	dir, root string
	pinnedRead
	files  sandbox.LeftOutFiles
	places objectPlaces
}

// leavesOut returns what a read under ctx leaves out, or nil when that is
// nothing.
func leavesOut(ctx context.Context) sandbox.LeftOutFiles {
	return holding(sandbox.LeftOutFilesFrom(ctx))
}

func holding(files sandbox.LeftOutFiles) sandbox.LeftOutFiles {
	if files == nil || files.Key() == "" {
		return nil
	}
	return files
}

// read streams the output of a read form, whose revisions args pins, and
// returns Git's diagnostics and status.
func (p Prepared) read(ctx context.Context, dir, root string, read pinnedRead, places objectPlaces, out io.Writer) ([]byte, int, error) {
	r := leavingRead{p: p, dir: dir, root: root, pinnedRead: read, files: leavesOut(ctx), places: places}
	args := read.args
	if r.files == nil && len(read.treeLabels) == 0 {
		return r.run(ctx, args, nil, out)
	}
	switch p.command.spec.Name {
	case "git ls-tree":
		return r.listTree(ctx, out)
	case "git cat-file":
		return r.catFile(ctx, out)
	case "git show":
		return r.show(ctx, out)
	case "git stash":
		return r.showStash(ctx, out)
	case "git log":
		if !has(p.Argv, "-p") && !has(p.Argv, "--stat") && !has(p.Argv, "--name-only") && !has(p.Argv, "--name-status") {
			return r.run(ctx, args, nil, out)
		}
	}
	return r.readListed(ctx, args, out)
}

func (r leavingRead) run(ctx context.Context, args, excluded []string, out io.Writer) ([]byte, int, error) {
	return git.CommandReader{Excluded: excluded}.ReadCommand(ctx, r.dir, args, r.p.command.config, out)
}

func (r leavingRead) list(ctx context.Context, args []string, out io.Writer) ([]byte, int, error) {
	return gitexec.RunTo(ctx, r.dir, args, gitexec.Opts{Profile: gitexec.ProfileHermetic, Timeout: git.ReadCommandTimeout, ExtraConfig: r.p.command.config}, out)
}

// readListed runs a form that takes pathspecs without the held files it lists.
func (r leavingRead) readListed(ctx context.Context, args []string, out io.Writer) ([]byte, int, error) {
	listing, ok := nameListings[args[0]]
	if !ok || r.files == nil {
		return r.run(ctx, args, nil, out)
	}
	excluded, diagnostics, status, err := r.excluded(ctx, listing.of(args))
	if err != nil || status != 0 {
		return diagnostics, status, err
	}
	if args[0] == "log" && len(excluded) > 0 {
		if err := r.leaveCommits(ctx, excluded); err != nil {
			return nil, 0, err
		}
	}
	return r.run(ctx, args, excluded, out)
}

// of is a read form with the output that the listing asks for.
func (l nameListing) of(args []string) []string {
	out := append([]string{args[0]}, l.add...)
	rest := args[1:]
	for i := 0; i < len(rest); i++ {
		if rest[i] == "--" {
			return append(out, rest[i:]...)
		}
		option, _, attached := strings.Cut(rest[i], "=")
		if !slices.Contains(l.drop, option) {
			out = append(out, rest[i])
		} else if !attached && (option == "--format" || option == "--pretty") {
			i++
		}
	}
	return out
}

// excluded returns the pathspecs that keep held files out of a read whose files
// args lists. A form that stops after a number of commits reaches further once
// some are excluded, so it lists again until no further file is held.
func (r leavingRead) excluded(ctx context.Context, args []string) ([]string, []byte, int, error) {
	var excluded []string
	for {
		var names bytes.Buffer
		diagnostics, status, err := r.list(ctx, git.WithExcluded(args, excluded), &names)
		if err != nil || status != 0 {
			return nil, diagnostics, status, err
		}
		before := len(excluded)
		listed, err := listedNames(args[0], names.String())
		if err != nil {
			return nil, nil, 0, err
		}
		for _, name := range listed {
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

// listedNames extracts verbatim repository-relative paths from a -z listing.
// For log and show with --format=%x00, each commit's file list begins after an
// empty NUL record with a single separator newline before its first filename;
// any further leading newline belongs to the filename itself. Unexpected record
// shapes return an error so the read fails closed instead of dropping names.
func listedNames(subcommand, raw string) ([]string, error) {
	if raw == "" {
		return nil, nil
	}
	parts := strings.Split(raw, "\x00")
	switch subcommand {
	case "log", "show":
		var out []string
		inFiles, firstInCommit := false, false
		for i, part := range parts {
			if part == "" {
				inFiles, firstInCommit = true, true
				continue
			}
			isTagHeader := subcommand == "show" && strings.HasPrefix(part, "tag ") && i+1 < len(parts) && parts[i+1] == ""
			if !inFiles {
				if isTagHeader {
					continue
				}
				return nil, fmt.Errorf("unexpected Git %s listing record before commit header", subcommand)
			}
			if firstInCommit {
				rest, ok := strings.CutPrefix(part, "\n")
				if !ok {
					if isTagHeader {
						inFiles = false
						continue
					}
					return nil, fmt.Errorf("missing separator newline in Git %s listing", subcommand)
				}
				if rest == "" {
					return nil, fmt.Errorf("empty Git %s filename record", subcommand)
				}
				part = rest
				firstInCommit = false
			}
			out = append(out, part)
		}
		return out, nil
	case "status":
		var out []string
		for _, part := range parts {
			if part == "" {
				continue
			}
			if len(part) <= 3 || part[2] != ' ' {
				return nil, fmt.Errorf("unexpected Git status listing record")
			}
			out = append(out, part[3:])
		}
		return out, nil
	default:
		var out []string
		for _, part := range parts {
			if part != "" {
				out = append(out, part)
			}
		}
		return out, nil
	}
}

// held returns the topmost held folder over the repository's file name, the file
// itself, or nothing, and records it as left out.
func (r leavingRead) held(name string) string {
	name = strings.TrimSuffix(name, "/")
	if len(r.diffSides) > 0 {
		return r.heldDifference(name)
	}
	at := func(rel string) string { return native.GitEntryAbs(r.root, rel) }
	if name == "" || !r.files.Holds(at(name)) {
		return ""
	}
	for parent := path.Dir(name); parent != "." && r.files.Holds(at(parent)); parent = path.Dir(parent) {
		name = parent
	}
	r.files.Leave(at(name))
	return name
}

// leaveCommits records the commits that a history no longer lists because they
// change nothing but excluded files.
func (r leavingRead) leaveCommits(ctx context.Context, excluded []string) error {
	listing := nameListing{add: []string{"--format=%H"}, drop: append([]string{"-p", "--patch", "--stat", "--name-only"}, nameListings["log"].drop...)}
	list := func(excluded []string) ([]string, error) {
		var commits bytes.Buffer
		diagnostics, status, err := r.list(ctx, git.WithExcluded(listing.of(r.args), excluded), &commits)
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

// commitExclusions are the pathspecs that keep held names out of the summary
// of one commit.
func commitExclusions(ctx context.Context, root, commit string) ([]string, error) {
	files := leavesOut(ctx)
	if files != nil {
		files = holding(files.ForNames())
	}
	if files == nil {
		return nil, nil
	}
	r := leavingRead{p: Prepared{command: &command{}}, dir: root, root: root, files: files}
	excluded, diagnostics, status, err := r.excluded(ctx, append(append([]string{"show"}, nameListings["show"].add...), "--diff-merges=first-parent", commit))
	if err == nil && status != 0 {
		err = fmt.Errorf("list the files of commit %s: status %d: %s", commit, status, diagnostics)
	}
	return excluded, err
}

// showStash prints the summary of a stash as the difference it is, which takes
// pathspecs.
func (r leavingRead) showStash(ctx context.Context, out io.Writer) ([]byte, int, error) {
	if r.files = holding(r.files.ForNames()); r.files == nil {
		return r.run(ctx, r.args, nil, out)
	}
	stash := "stash@{0}"
	if operands := r.p.command.beforeDash; len(operands) > 1 {
		if stash = operands[1]; strings.Trim(stash, "0123456789") == "" {
			stash = "stash@{" + stash + "}"
		}
	}
	commit, err := git.ResolveOptionalObject(ctx, r.dir, stash+"^{commit}")
	if err != nil {
		return nil, 0, err
	}
	base, err := git.ResolveOptionalObject(ctx, r.dir, stash+"^1")
	if err != nil {
		return nil, 0, err
	}
	if commit == "" || base == "" {
		return r.run(ctx, r.args, nil, out)
	}
	return r.readListed(ctx, []string{"diff", "--stat", base, commit, "--"}, out)
}

func (r leavingRead) listTree(ctx context.Context, out io.Writer) ([]byte, int, error) {
	base := r.root
	if named, ok := revisionPath(r.p.command.beforeDash[0]); ok {
		base = revisionFile(r.dir, r.root, named)
	}
	index := slices.IndexFunc(r.args[1:], func(word string) bool { return !strings.HasPrefix(word, "-") })
	folders := r.places.folders(r.args[index+1], base)
	lines, err := r.treeLines(ctx, nameListings["ls-tree"].of(r.args), folders, r.files, out)
	if err != nil {
		return nil, 0, err
	}
	if has(r.p.Argv, "-z") {
		lines.end = 0
	}
	return r.run(ctx, r.args, nil, lines)
}

func (r leavingRead) catFile(ctx context.Context, out io.Writer) ([]byte, int, error) {
	if has(r.p.Argv, "-p") {
		at := slices.IndexFunc(r.args[1:], func(word string) bool { return !strings.HasPrefix(word, "-") })
		shown, err := r.shownObject(ctx, r.args[1+at])
		if err != nil {
			return nil, 0, err
		}
		if files := holding(r.files.ForNames()); shown.tree != "" && files != nil {
			lines, err := r.treeLines(ctx, shown.listing(), r.treeFolders(shown), files, out)
			if err != nil {
				return nil, 0, err
			}
			out = lines
		}
	}
	return r.run(ctx, r.args, nil, out)
}

// shownObject is what one operand of git show or git cat-file selects.
type shownObject struct {
	word, label string
	tagged      bool
	// tree is set for a tree, whose entries lie in base.
	tree, base string
	// blob is contents alone.
	blob bool
	// known says that the word selects an object.
	known bool
}

func (o shownObject) listing() []string {
	return []string{"ls-tree", "--name-only", "-z", "--full-tree", o.tree}
}

func (r leavingRead) shownObject(ctx context.Context, word string) (shownObject, error) {
	shown := shownObject{word: word, base: r.root}
	object, err := git.ResolveOptionalObject(ctx, r.dir, word)
	if err != nil || object == "" {
		return shown, err
	}
	shown.known = true
	if r.p.command.spec.Name == "git show" {
		target, err := git.ResolveOptionalObject(ctx, r.dir, object+"^{}")
		if err != nil || target == "" {
			return shown, err
		}
		shown.tagged = object != target
		object = target
	}
	blob, err := git.ResolveOptionalObject(ctx, r.dir, object+"^{blob}")
	if err != nil || blob == object {
		shown.blob = blob == object
		return shown, err
	}
	tree, err := git.ResolveOptionalObject(ctx, r.dir, object+"^{tree}")
	if err != nil || tree != object {
		return shown, err
	}
	shown.tree = tree
	if named, ok := revisionPath(word); ok {
		shown.base = revisionFile(r.dir, r.root, named)
	}
	return shown, nil
}

// show prints the objects a git show names. Pathspecs keep held files out of a
// commit's changes, but not out of a tree, so each tree is printed on its own.
func (r leavingRead) show(ctx context.Context, out io.Writer) ([]byte, int, error) {
	options, objects, paths, err := r.shownObjects(ctx)
	if err != nil {
		return nil, 0, err
	}
	if len(objects) == 0 {
		return r.run(ctx, r.args, nil, out)
	}
	var diagnostics []byte
	printed := false
	for len(objects) > 0 {
		count := slices.IndexFunc(objects, func(o shownObject) bool { return o.tree != "" })
		if count < 0 {
			count = len(objects)
		}
		count = max(count, 1)
		section := objects[:count]
		objects = objects[count:]
		if printed && !section[0].blob && !has(r.p.Argv, "--oneline") {
			if _, err := io.WriteString(out, "\n"); err != nil {
				return nil, 0, err
			}
		}
		printed = printed || slices.ContainsFunc(section, func(o shownObject) bool { return !o.blob })
		said, status, err := r.showSection(ctx, options, section, paths, out)
		diagnostics = append(diagnostics, said...)
		if err != nil || status != 0 {
			return diagnostics, status, err
		}
	}
	return diagnostics, 0, nil
}

// showSection prints one tree, or objects among which there is none.
func (r leavingRead) showSection(ctx context.Context, options []string, section []shownObject, paths []string, out io.Writer) ([]byte, int, error) {
	form := func(objects []shownObject) []string {
		args := append([]string{"show"}, options...)
		for _, object := range objects {
			args = append(args, object.word)
		}
		return append(args, paths...)
	}
	if section[0].tree != "" {
		return r.showTree(ctx, section[0], form(section), out)
	}
	changes := slices.DeleteFunc(slices.Clone(section), func(o shownObject) bool { return o.blob })
	if r.files == nil || len(changes) == 0 || has(r.p.Argv, "-s") {
		return r.run(ctx, form(section), nil, out)
	}
	listed := nameListings["show"].of(form(changes))
	if has(r.p.Argv, "--stat") {
		// The summary of a merge compares with its first parent.
		listed = slices.Insert(listed, 1, "--diff-merges=first-parent")
	}
	excluded, diagnostics, status, err := r.excluded(ctx, listed)
	if err != nil || status != 0 {
		return diagnostics, status, err
	}
	return r.run(ctx, form(section), excluded, out)
}

// shownObjects splits a pinned git show into its options, the objects it names
// and its paths with their separator.
func (r leavingRead) shownObjects(ctx context.Context) (options []string, objects []shownObject, paths []string, err error) {
	values := valueOptions(r.p.command.spec)
	rest := r.args[1:]
	for i := 0; i < len(rest); i++ {
		word := rest[i]
		switch {
		case word == "--":
			return options, objects, append(paths, rest[i:]...), nil
		case strings.HasPrefix(word, "-"):
			options = append(options, word)
			if values[word] && i+1 < len(rest) {
				i++
				options = append(options, rest[i])
			}
		case len(paths) > 0:
			paths = append(paths, word)
		default:
			object, err := r.shownObject(ctx, word)
			if err != nil {
				return nil, nil, nil, err
			}
			if !object.known && !strings.HasPrefix(word, "^") && !strings.Contains(word, "..") {
				paths = append(paths, word)
				continue
			}
			object.label = r.treeLabels[i+1]
			objects = append(objects, object)
		}
	}
	return options, objects, paths, nil
}

// treeLines filters the printed entries of a tree by the names that args
// lists in the same order.
func (r leavingRead) treeLines(ctx context.Context, args []string, folders []string, files sandbox.LeftOutFiles, out io.Writer) (*keptLines, error) {
	lines := &keptLines{out: out, end: '\n'}
	var names bytes.Buffer
	diagnostics, status, err := r.list(ctx, args, &names)
	if err == nil && status != 0 {
		err = fmt.Errorf("list the entries of a tree: status %d: %s", status, diagnostics)
	}
	if err != nil {
		return nil, err
	}
	for _, name := range strings.Split(names.String(), "\x00") {
		if name == "" {
			continue
		}
		keep := !leaveTreeEntry(files, folders, name)
		lines.keep = append(lines.keep, keep)
		if r.p.command.spec.Name == "git show" {
			// Unlike ls-tree, show writes the name verbatim.
			for range strings.Count(name, "\n") {
				lines.keep = append(lines.keep, keep)
			}
		}
	}
	return lines, nil
}

// keptLines passes on a header and those of the following records it keeps.
type keptLines struct {
	out     io.Writer
	header  int
	label   string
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
			if k.header == 2 && k.label != "" {
				record = fmt.Appendf(nil, "tree %s\n", k.label)
			}
			k.header--
		} else if len(k.keep) == 0 {
			return 0, fmt.Errorf("more Git tree entries than listed")
		} else {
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
