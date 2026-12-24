package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/repomap"
)

// unit is one harvested definition: where it is and what the engine could read.
type unit struct {
	Repo   string `json:"repo"`
	File   string `json:"file"`
	Line   int    `json:"line"`
	Symbol string `json:"symbol"`
	Kind   string `json:"kind"`
	Lang   string `json:"lang"`
	Doc    string `json:"doc,omitempty"`
	Code   string `json:"code"`
}

// pair is one evaluation example: a task written for a unit.
type pair struct {
	Repo   string `json:"repo"`
	File   string `json:"file"`
	Line   int    `json:"line"`
	Symbol string `json:"symbol"`
	// Task is a natural-language request; Query is what a person would type
	// into project search for the same unit.
	Task   string `json:"task"`
	Query  string `json:"query,omitempty"`
	Lang   string `json:"lang,omitempty"`
	Source string `json:"source,omitempty"`
}

const (
	unitCodeRunes    = 1200
	unitDocLines     = 6
	unitsPerFileMax  = 60
	harvestMaxFiles  = 3000
	harvestFileBytes = 256 * 1024
)

func runHarvest(ctx context.Context, args []string) error {
	fs := newFlags("harvest")
	repo := fs.String("repo", "", "repository root to harvest")
	name := fs.String("name", "", "repository name recorded on every unit")
	out := fs.String("out", "", "units JSONL to write")
	include := fs.String("include", "", "comma-separated repo-relative directories; empty harvests the whole root")
	maxFiles := fs.Int("max-files", harvestMaxFiles, "stop after this many source files")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *repo == "" || *name == "" || *out == "" {
		return errors.New("harvest needs --repo, --name, and --out")
	}
	var folders []string
	for _, dir := range strings.Split(*include, ",") {
		if dir = strings.TrimSpace(dir); dir != "" {
			folders = append(folders, path.Clean(filepath.ToSlash(dir)))
		}
	}
	units, files, err := harvestUnits(ctx, *repo, *name, folders, *maxFiles)
	if err != nil {
		return err
	}
	if err := writeJSONL(*out, units); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "harvested %d units from %d files (%s)\n", len(units), files, *name)
	return nil
}

func harvestUnits(ctx context.Context, root, name string, folders []string, maxFiles int) (units []unit, files int, err error) {
	_, err = repomap.WalkSourceFiles(ctx, repomap.SourceWalkOptions{
		Root: root, MaxFiles: maxFiles, MaxFileBytes: harvestFileBytes, PathIncluded: withinFolders(folders),
	}, func(rel, abs string) error {
		files++
		units = append(units, fileUnits(ctx, name, rel, abs)...)
		return ctx.Err()
	})
	if err != nil {
		return nil, files, fmt.Errorf("walk %s: %w", root, err)
	}
	return units, files, nil
}

// withinFolders admits the named folders and the way down to them. No names
// admit the whole root.
func withinFolders(folders []string) func(rel string, isDir bool) bool {
	return func(rel string, isDir bool) bool {
		return len(folders) == 0 || slices.ContainsFunc(folders, func(folder string) bool {
			return folder == "." || rel == folder || strings.HasPrefix(rel, folder+"/") ||
				isDir && (rel == "." || strings.HasPrefix(folder, rel+"/"))
		})
	}
}

// fileUnits returns a file's rankable definitions. A file that cannot be read
// or parsed contributes none rather than ending the harvest.
func fileUnits(ctx context.Context, repo, rel, abs string) []unit {
	src, err := os.ReadFile(abs) //nolint:gosec // G304 — the walk yields paths under the chosen root
	if err != nil {
		return nil
	}
	spans, lang, supported, err := repomap.DefinitionSpans(ctx, "", rel, src)
	if err != nil || !supported || !codeLanguage(lang) {
		return nil
	}
	lines := strings.Split(string(src), "\n")
	var units []unit
	for i, span := range spans {
		if i >= unitsPerFileMax {
			break
		}
		if strings.TrimSpace(span.Name) == "" {
			continue
		}
		units = append(units, unit{
			Repo: repo, File: rel, Line: span.StartRow + 1, Symbol: span.Name, Kind: span.Kind, Lang: lang,
			Doc:  leadingComment(lang, lines, span.StartRow),
			Code: boundRunes(string(src[span.StartByte:min(span.EndByte, len(src))]), unitCodeRunes),
		})
	}
	return units
}

// configLanguages have definitions but no prose worth ranking against.
var configLanguages = map[string]bool{
	"toml": true, "yaml": true, "json": true, "markdown": true, "html": true, "css": true, "xml": true, "ini": true,
}

func codeLanguage(lang string) bool {
	return !configLanguages[strings.ToLower(lang)]
}

// commentMarkers are the line-comment prefixes of a language family. Rust
// attributes and C preprocessor lines start with # but are not comments.
func commentMarkers(lang string) []string {
	switch strings.ToLower(lang) {
	case "python", "ruby", "shell", "bash", "perl", "elixir", "r":
		return []string{"#"}
	case "lua", "haskell", "sql":
		return []string{"--"}
	default:
		return []string{"///", "//!", "//", "/**", "/*", "*/", "*"}
	}
}

// leadingComment returns the comment lines directly above a definition.
func leadingComment(lang string, lines []string, row int) string {
	markers := commentMarkers(lang)
	var out []string
	for i := row - 1; i >= 0 && len(out) < unitDocLines; i-- {
		text := strings.TrimSpace(lines[i])
		if text == "" {
			break
		}
		marker := ""
		for _, m := range markers {
			if strings.HasPrefix(text, m) {
				marker = m
				break
			}
		}
		if marker == "" {
			// Decorators and attributes sit between the comment and the definition.
			if strings.HasPrefix(text, "#[") || strings.HasPrefix(text, "@") {
				continue
			}
			break
		}
		out = append(out, strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(text, marker), "*/")))
	}
	slices.Reverse(out)
	return strings.TrimSpace(strings.Join(out, " "))
}

func boundRunes(text string, limit int) string {
	runes := []rune(strings.TrimSpace(text))
	if len(runes) <= limit {
		return string(runes)
	}
	return string(runes[:limit])
}

// corpus identifies a checkout with harvested units for the selected repository.
type corpus struct {
	name string
	root string
}

func loadCorpus(unitsPath, name, root string) (*corpus, error) {
	var units []unit
	if err := readJSONL(unitsPath, &units); err != nil {
		return nil, err
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	for _, u := range units {
		if u.Repo == name {
			return &corpus{name: name, root: abs}, nil
		}
	}
	return nil, fmt.Errorf("no units for repository %q in %s", name, unitsPath)
}

func writeJSONL[T any](name string, rows []T) (err error) {
	if err := os.MkdirAll(filepath.Dir(name), 0o750); err != nil {
		return err
	}
	f, err := os.Create(name) //nolint:gosec // G304 — output path chosen on the command line
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	w := bufio.NewWriter(f)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	for _, row := range rows {
		if err := enc.Encode(row); err != nil {
			return err
		}
	}
	return w.Flush()
}

func readJSONL[T any](name string, into *[]T) error {
	f, err := os.Open(name) //nolint:gosec // G304 — input path chosen on the command line
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 1<<20), 64<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var row T
		if err := json.Unmarshal([]byte(line), &row); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		*into = append(*into, row)
	}
	return sc.Err()
}
