package mutation

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

// mutationPathTargets records the exact operands the mutation owners bind as
// files. Member names, modes, templates and replacement text are not paths.
func mutationPathTargets(argv commandprogram.BoundArgv, paths *projectpaths.ProgramPaths) []commandprogram.PathTarget {
	targets := []commandprogram.PathTarget{}
	add := func(path commandprogram.Field, write bool) {
		projectpaths.AddFileTarget(&targets, path, write)
	}
	// Preserve virtual operands before -C/-d normalization, including
	// any traversal that would clean away the virtual folder.
	addIn := func(dir string, field commandprogram.Field, write bool) {
		field.Value = inDir(paths, dir, field.Value)
		add(field, write)
	}
	option := func(key string, write bool) {
		for _, item := range argv.Items {
			if item.Option != nil && item.Option.Key == key {
				for _, value := range item.Option.Values {
					add(value, write)
				}
			}
		}
	}
	flag := func(key string) bool { _, ok := argv.Last(key); return ok }
	operands := argv.Operands()
	switch argv.Command {
	case "rm", "rmdir", "mkdir", "tee":
		for _, path := range operands {
			add(path, true)
		}
	case "ln":
		if len(operands) == 2 {
			// Only relative-link computation reads the target. Plain -s
			// stores target text even when the destination does not exist.
			if flag("-r") {
				add(operands[0], false)
			}
			add(operands[1], true)
		}
	case "mv", "cp":
		for i, path := range operands {
			add(path, argv.Command == "mv" || i == len(operands)-1)
		}
		for _, path := range replacedIn(paths.Cwd().Abs, operands.Values()) {
			add(commandprogram.Field{Value: path}, true)
		}
	case "chmod", "chown":
		for _, path := range operands[min(1, len(operands)):] {
			add(path, true)
		}
	case "touch":
		option("-r", false)
		for _, path := range operands {
			add(path, true)
		}
	case "mktemp":
		// The template is a name beneath the session scratch directory.
	case "tar":
		option("-C", flag("-x"))
		option("-f", flag("-c"))
		option("-T", false)
		option("-X", false)
		if flag("-c") {
			// Members are read under -C, the way tar changes directory first.
			dir := ""
			if value, ok := argv.Last("-C"); ok && len(value.Values) > 0 {
				dir = value.Values[0].Value
			}
			for _, path := range operands {
				addIn(dir, path, false)
			}
		}
	case "patch":
		// Sections name their own files inside the patch; those bind when it
		// is read. These are the names argv itself gives.
		dir := ""
		if value, ok := argv.Last("-d"); ok && len(value.Values) > 0 {
			// The directory changes interpretation of the patch names but is
			// not itself a mutation. Preserve invalid virtual prefixes for
			// rejection without requesting authority over the whole directory.
			prefix := value.Values[0]
			if projectpaths.MissingDatabaseNamespace(prefix) || projectpaths.DatabaseAddress(paths, prefix.Value) {
				add(prefix, false)
			}
			dir = prefix.Value
		}
		for _, item := range argv.Items {
			if item.Option != nil && item.Option.Key == "-i" {
				for _, value := range item.Option.Values {
					addIn(dir, value, false)
				}
			}
		}
		if len(operands) > 0 {
			addIn(dir, operands[0], !flag("--dry-run"))
		}
		if len(operands) > 1 {
			addIn(dir, operands[1], false)
		}
	case "zip":
		if len(operands) > 0 {
			add(operands[0], true)
		}
		for _, path := range operands[min(1, len(operands)):] {
			add(path, false)
		}
	case "unzip":
		if len(operands) > 0 {
			add(operands[0], false)
		}
		option("-d", true)
	case "gzip", "gunzip", "zcat":
		stream := argv.Command == "zcat" || flag("-c") || flag("-t") || flag("-l")
		for _, path := range operands {
			decompress := argv.Command == "gunzip" || flag("-d") || flag("-t")
			if !stream && !decompress && strings.HasSuffix(path.Value, ".gz") {
				continue
			}
			if !stream && decompress {
				if _, ok := gunzipOutput(path.Value); !ok {
					continue
				}
			}
			add(path, !stream && !flag("-k"))
			if stream {
				continue
			}
			output := path.Value + ".gz"
			if decompress {
				var ok bool
				output, ok = gunzipOutput(path.Value)
				if !ok {
					continue
				}
			}
			path.Value = output
			add(path, true)
		}
	case "edit", "replace-lines":
		option("--path", true)
	case "code-rewrite":
		option("--path", !flag("--dry-run"))
	}
	return targets
}

// replacedIn returns the entries a copy or move into a folder replaces there.
func replacedIn(cwd string, operands []string) []string {
	if len(operands) < 2 {
		return nil
	}
	at := func(path string) string {
		if filepath.IsAbs(path) {
			return path
		}
		return filepath.Join(cwd, path)
	}
	folder := operands[len(operands)-1]
	if info, err := os.Stat(at(folder)); err != nil || !info.IsDir() {
		return nil
	}
	var replaced []string
	for _, source := range operands[:len(operands)-1] {
		entry := filepath.Join(folder, filepath.Base(at(source)))
		if _, err := os.Lstat(at(entry)); err == nil {
			replaced = append(replaced, entry)
		}
	}
	return replaced
}
