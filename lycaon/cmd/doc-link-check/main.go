// Command doc-link-check validates documentation links, anchors and named files
// under docs/, and the links into docs/ from the files that cite it.
package main

import (
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

var (
	linkRe     = regexp.MustCompile(`\]\(([^()\s]+)(?:\s+"[^"]*")?\)`)
	headingRe  = regexp.MustCompile(`^#{1,6}\s+(.*?)\s*$`)
	explicitRe = regexp.MustCompile(`\s*\{#([A-Za-z0-9_-]+)\}\s*$`)
	htmlAnchor = regexp.MustCompile(`<a\s+(?:id|name)="([A-Za-z0-9_-]+)"`)
	inlineCode = regexp.MustCompile("`[^`]*`")
	labelRe    = regexp.MustCompile(`\[[^\]]*\]\([^()\s]+\)`)
	codePath   = regexp.MustCompile("`([A-Za-z0-9_-][A-Za-z0-9_.@-]*)/([A-Za-z0-9_.@/-]*)(?::[0-9]+)?`")
)

func main() {
	root := flag.String("root", "", "repository root (defaults to cwd)")
	flag.Parse()
	if *root == "" {
		wd, err := os.Getwd()
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		*root = wd
	}
	os.Exit(run(*root, os.Stderr))
}

// run checks every link and named file in docs/, and the links into docs/ from
// the agent policy, READMEs, and shipped config that cite it.
func run(root string, stderr io.Writer) int {
	docsDir := filepath.Join(root, "docs")
	docs, err := markdownUnder(docsDir)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	inbound, err := inboundFiles(root)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}

	anchors := map[string]map[string]bool{}
	var problems []string
	for _, file := range docs {
		anchors[file] = fileAnchors(file)
	}
	for _, file := range docs {
		problems = append(problems, checkFile(file, "", anchors)...)
		problems = append(problems, checkNamedFiles(root, file)...)
	}
	for _, file := range inbound {
		problems = append(problems, checkFile(file, docsDir, anchors)...)
	}
	if len(problems) > 0 {
		sort.Strings(problems)
		for _, p := range problems {
			fmt.Fprintln(stderr, p)
		}
		fmt.Fprintf(stderr, "doc-link-check: %d broken link(s)\n", len(problems))
		return 1
	}
	return 0
}

// inboundFiles lists the files outside docs/ whose links into docs/ are
// checked: the three AGENTS.md files, README.md, scripts/**/README.md, and
// lycaon/config/**/*.md.
func inboundFiles(root string) ([]string, error) {
	var files []string
	for _, name := range []string{"AGENTS.md", "lycaon/AGENTS.md", "lycaon-den/AGENTS.md", "README.md"} {
		path := filepath.Join(root, filepath.FromSlash(name))
		if _, err := os.Stat(path); err != nil {
			return nil, err
		}
		files = append(files, path)
	}
	scripts, err := markdownUnder(filepath.Join(root, "scripts"))
	if err != nil {
		return nil, err
	}
	for _, file := range scripts {
		if filepath.Base(file) == "README.md" {
			files = append(files, file)
		}
	}
	config, err := markdownUnder(filepath.Join(root, "lycaon", "config"))
	if err != nil {
		return nil, err
	}
	return append(files, config...), nil
}

// checkNamedFiles reports the files and directories that file names in code
// style but the repository lacks. A name counts when it starts at a directory of
// the repository root. Patterns, placeholders and link labels are not names.
func checkNamedFiles(root, file string) []string {
	var problems []string
	for i, line := range prunedLines(file) {
		for _, m := range codePath.FindAllStringSubmatch(labelRe.ReplaceAllString(line, ""), -1) {
			if info, err := os.Stat(filepath.Join(root, m[1])); err != nil || !info.IsDir() {
				continue
			}
			name := m[1] + "/" + m[2]
			if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(name))); err != nil {
				problems = append(problems, fmt.Sprintf("%s:%d: named file does not exist: %s", file, i+1, name))
			}
		}
	}
	return problems
}

// markdownUnder lists the .md files below dir, skipping hidden and dependency
// directories, which hold no maintained docs.
func markdownUnder(dir string) ([]string, error) {
	var files []string
	err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if path != dir && (strings.HasPrefix(d.Name(), ".") || d.Name() == "node_modules") {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasSuffix(path, ".md") {
			files = append(files, path)
		}
		return nil
	})
	sort.Strings(files)
	return files, err
}

// fenceRun returns the leading fence delimiter character and run length when
// trimmed begins with at least three backticks or tildes.
func fenceRun(trimmed string) (byte, int) {
	if len(trimmed) < 3 {
		return 0, 0
	}
	ch := trimmed[0]
	if ch != '`' && ch != '~' {
		return 0, 0
	}
	n := 0
	for n < len(trimmed) && trimmed[n] == ch {
		n++
	}
	if n < 3 {
		return 0, 0
	}
	return ch, n
}

// prunedLines returns the file's lines with fenced code blocks blanked so link
// and heading syntax inside examples never registers.
func prunedLines(path string) []string {
	raw, err := os.ReadFile(path) // #nosec G304 -- repo-relative doc path from the walked tree
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	lines := strings.Split(string(raw), "\n")
	var fenceChar byte
	fenceLen := 0
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		ch, n := fenceRun(trimmed)
		if fenceLen == 0 {
			if n >= 3 && (ch != '`' || !strings.ContainsRune(trimmed[n:], '`')) {
				fenceChar = ch
				fenceLen = n
				lines[i] = ""
			}
			continue
		}
		lines[i] = ""
		if ch == fenceChar && n >= fenceLen && trimmed[n:] == "" {
			fenceChar = 0
			fenceLen = 0
		}
	}
	return lines
}

func fileAnchors(path string) map[string]bool {
	out := map[string]bool{}
	seen := map[string]int{}
	for _, line := range prunedLines(path) {
		// A section reachable by link without being its own heading carries an
		// explicit HTML anchor instead.
		for _, a := range htmlAnchor.FindAllStringSubmatch(line, -1) {
			out[a[1]] = true
		}
		m := headingRe.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		text := m[1]
		if em := explicitRe.FindStringSubmatch(text); em != nil {
			out[em[1]] = true
			continue
		}
		slug := githubSlug(text)
		if n := seen[slug]; n > 0 {
			out[fmt.Sprintf("%s-%d", slug, n)] = true
		} else {
			out[slug] = true
		}
		seen[slug]++
	}
	return out
}

// githubSlug derives a lowercase heading anchor.
func githubSlug(text string) string {
	text = strings.ToLower(strings.ReplaceAll(text, "`", ""))
	var b strings.Builder
	for _, r := range text {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-', r == '_':
			b.WriteRune(r)
		case r == ' ':
			b.WriteRune('-')
		}
	}
	return b.String()
}

// checkFile reports the broken links in file. With a scope, only links that
// resolve inside that directory are checked.
func checkFile(file, scope string, anchors map[string]map[string]bool) []string {
	var problems []string
	dir := filepath.Dir(file)
	for i, line := range prunedLines(file) {
		stripped := inlineCode.ReplaceAllString(line, "")
		for _, m := range linkRe.FindAllStringSubmatch(stripped, -1) {
			target := m[1]
			if strings.Contains(target, "://") || strings.HasPrefix(target, "mailto:") {
				continue
			}
			path, fragment, _ := strings.Cut(target, "#")
			where := fmt.Sprintf("%s:%d", file, i+1)
			resolved := file
			if path != "" {
				resolved = filepath.Clean(filepath.Join(dir, path))
			}
			if scope != "" && !strings.HasPrefix(resolved, scope+string(filepath.Separator)) {
				continue
			}
			if _, err := os.Stat(resolved); err != nil {
				problems = append(problems, fmt.Sprintf("%s: target does not exist: %s", where, target))
				continue
			}
			if fragment == "" {
				continue
			}
			set, indexed := anchors[resolved]
			if !indexed {
				if !strings.HasSuffix(resolved, ".md") {
					continue
				}
				set = fileAnchors(resolved)
				anchors[resolved] = set
			}
			if !set[fragment] {
				problems = append(problems, fmt.Sprintf("%s: no heading for anchor: %s", where, target))
			}
		}
	}
	return problems
}
