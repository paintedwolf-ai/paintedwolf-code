package git

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/gitrepo"
)

// refuseUnkeptText refuses to replace or remove the text of an unnamed file
// that nothing else holds: source history has no path for such a file. The
// index holds text only where it stays as it is.
func refuseUnkeptText(ctx context.Context, repo gitrepo.Repo, files []RestoreFile, indexStays bool) error {
	remaining := map[string]bool{}
	for _, file := range files {
		if !file.IndexOnly && file.After.Exists {
			remaining[file.After.SHA256] = true
		}
	}
	var taken []RestoreFile
	for _, file := range files {
		if !NamedPath(file.Path) && !file.IndexOnly && file.Before.Exists && !remaining[file.Before.SHA256] {
			taken = append(taken, file)
		}
	}
	kept, err := keptByGit(ctx, repo, taken, indexStays)
	if err != nil {
		return err
	}
	for i, file := range taken {
		if !kept[i] {
			return operationRefusal("uncommitted_text_would_be_lost", PathText(file.Path))
		}
	}
	return nil
}

// keptByGit reports, for each file, whether Git holds its text elsewhere: in
// the current commit, on the other side of an interrupted operation, or in the
// result Git itself wrote for that operation.
func keptByGit(ctx context.Context, repo gitrepo.Repo, files []RestoreFile, indexStays bool) ([]bool, error) {
	if len(files) == 0 {
		return nil, nil
	}
	texts, err := textObjects(ctx, repo.Root, files)
	if err != nil {
		return nil, err
	}
	interrupted, err := operationInterrupted(repo)
	if err != nil {
		return nil, err
	}
	const staged, merged = ":0:", "AUTO_MERGE:"
	holders := []string{"HEAD:"}
	if indexStays {
		holders = append(holders, staged)
	}
	if interrupted {
		holders = append(holders, "MERGE_HEAD:", "CHERRY_PICK_HEAD:", "REVERT_HEAD^:", "REBASE_HEAD:")
	}
	kept := make([]bool, len(files))
	collect := func(holders []string, decide func(i int, held []string)) error {
		var names []string
		for _, file := range files {
			for _, holder := range holders {
				names = append(names, holder+file.Path)
			}
		}
		objects, err := namedObjects(ctx, repo.Root, names)
		if err != nil {
			return err
		}
		for i := range files {
			decide(i, objects[i*len(holders):(i+1)*len(holders)])
		}
		return nil
	}
	if err := collect(holders, func(i int, held []string) {
		for _, object := range held {
			kept[i] = kept[i] || object == texts[i]
		}
	}); err != nil || !interrupted {
		return kept, err
	}
	// Applying a stash rewrites AUTO_MERGE too, but leaves the index alone.
	err = collect([]string{merged, staged}, func(i int, held []string) {
		kept[i] = kept[i] || held[0] == texts[i] && (held[1] == "" || held[1] == texts[i])
	})
	return kept, err
}

func operationInterrupted(repo gitrepo.Repo) (bool, error) {
	if _, err := os.Lstat(filepath.Join(repo.GitDir, "MERGE_HEAD")); err == nil {
		return true, nil
	} else if !os.IsNotExist(err) {
		return false, err
	}
	kind, err := sequenceInProgress(repo)
	return kind != "", err
}

// textObjects names the object each file would be committed as.
func textObjects(ctx context.Context, root string, files []RestoreFile) ([]string, error) {
	objects := make([]string, len(files))
	var regular []int
	var paths bytes.Buffer
	quote := strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`)
	for i, file := range files {
		if file.Before.Mode&os.ModeSymlink == 0 {
			regular = append(regular, i)
			paths.WriteString(`"` + quote.Replace(file.Path) + "\"\n")
			continue
		}
		target, err := os.Readlink(filepath.Join(root, file.Path))
		if err != nil {
			return nil, err
		}
		link, err := hashObjects(ctx, root, []byte(target), 1, "--stdin")
		if err != nil {
			return nil, err
		}
		objects[i] = link[0]
	}
	if len(regular) == 0 {
		return objects, nil
	}
	hashed, err := hashObjects(ctx, root, paths.Bytes(), len(regular), "--stdin-paths")
	if err != nil {
		return nil, err
	}
	for n, i := range regular {
		objects[i] = hashed[n]
	}
	return objects, nil
}

func hashObjects(ctx context.Context, root string, input []byte, want int, form string) ([]string, error) {
	opts := hermeticOpts(0)
	opts.Input = input
	var out bytes.Buffer
	diagnostics, code, err := gitexec.RunTo(ctx, root, []string{"hash-object", form}, opts, &out)
	if err != nil {
		return nil, err
	}
	objects := strings.Fields(out.String())
	if code != 0 || len(objects) != want {
		return nil, fmt.Errorf("identify local text: git exited %d: %s", code, diagnostics)
	}
	return objects, nil
}

// namedObjects resolves each name to its object, or to "" where there is none.
func namedObjects(ctx context.Context, root string, names []string) ([]string, error) {
	opts := hermeticOpts(0)
	opts.Input = []byte(strings.Join(names, "\x00") + "\x00")
	objects := make([]string, 0, len(names))
	err := gitexec.RunRecords(ctx, root, []string{"cat-file", "--batch-check=%(objectname)", "-Z"}, opts, func(record []byte) error {
		object := string(record)
		if !validObjectID(object) {
			object = ""
		}
		objects = append(objects, object)
		return nil
	})
	if err == nil && len(objects) != len(names) {
		err = fmt.Errorf("resolve Git objects: %d of %d answered", len(objects), len(names))
	}
	return objects, err
}
