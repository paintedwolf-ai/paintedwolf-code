package graph

import (
	"bytes"
	"encoding/json"
	"io"
	"path"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/ecosystem"
	"github.com/tidwall/jsonc"
	"gopkg.in/yaml.v3"
)

// webPackage is what one package.json says about import specifiers.
type webPackage struct {
	name string
	// sealed marks a package whose exports field names all that can be
	// imported from it.
	sealed  bool
	exports []webEntry
	imports []webEntry
	// mains are the files that stand for the package when it has no exports.
	mains []string
	// local holds the directories of dependencies named by path.
	local map[string]string
	// required holds the packages rows of the dependencies.
	required map[string]string
}

// webEntry leads a specifier, which may hold one *, to files. Of the targets
// for different conditions, those that are in the inventory count.
type webEntry struct {
	key     string
	targets []string
}

// webConfig is what one tsconfig.json or jsconfig.json says about specifiers.
// Paths are from the root of the inventory.
type webConfig struct {
	extends, references []string
	base                string
	paths               []webEntry
	// pathsDir is the directory of the file that has the paths.
	pathsDir        string
	outDir, rootDir string
}

// webDependencies are the fields of package.json that make a package available
// to the imports below it.
const webDependencies = "dependencies devDependencies peerDependencies optionalDependencies"

func (w webLayout) readPackage(name string, data []byte) bool {
	dir := path.Dir(name)
	p := &webPackage{local: map[string]string{}, required: map[string]string{}}
	version, declaredAt := "", 1
	var required []packageRow
	line := func(offset int64) int { return 1 + bytes.Count(data[:offset], []byte("\n")) }
	err := jsonFields(data, func(d *json.Decoder, key string) error {
		if has(webDependencies, key) {
			return jsonObject(d, func(dep string) error {
				at := line(d.InputOffset())
				var spec string
				if err := d.Decode(&spec); err != nil {
					return err
				}
				row := packageRow{path: name, line: at, ecosystem: ecosystem.NPM, name: dep, version: spec}
				if local, ok := localSpec(spec); ok {
					row.local, _ = within(dir, local)
					p.local[dep] = row.local
				}
				required = append(required, row)
				return nil
			})
		}
		at := line(d.InputOffset())
		var raw json.RawMessage
		if err := d.Decode(&raw); err != nil {
			return err
		}
		switch key {
		case "name":
			declaredAt = at
			return json.Unmarshal(raw, &p.name)
		case "version":
			return json.Unmarshal(raw, &version)
		case "main", "module", "types", "typings":
			var target string
			if json.Unmarshal(raw, &target) == nil {
				p.mains = append(p.mains, target)
			}
		case "exports":
			p.sealed = string(raw) != "null"
			p.exports = webEntries(raw)
		case "imports":
			p.imports = webEntries(raw)
		case "workspaces":
			if patterns := webWorkspaces(raw); len(patterns) > 0 {
				w.workspaces[dir] = append(w.workspaces[dir], patterns...)
			}
		}
		return nil
	})
	if err != nil {
		return false
	}
	w.packages[dir] = p
	if p.name != "" {
		w.rows.add(packageRow{path: name, line: declaredAt, declares: true, ecosystem: ecosystem.NPM, name: p.name, version: version})
	}
	for _, row := range required {
		if id := w.rows.add(row); p.required[row.name] == "" {
			p.required[row.name] = id
		}
	}
	return true
}

// localSpec is the path in a dependency that is taken from a directory.
func localSpec(spec string) (string, bool) {
	for _, scheme := range []string{"file:", "link:", "portal:"} {
		if rest, ok := strings.CutPrefix(spec, scheme); ok {
			return rest, true
		}
	}
	return "", false
}

// jsonFields visits the fields of a JSON object. The visitor consumes each
// value.
func jsonFields(data []byte, visit func(d *json.Decoder, key string) error) error {
	d := json.NewDecoder(bytes.NewReader(data))
	if err := jsonObject(d, func(key string) error { return visit(d, key) }); err != nil {
		return err
	}
	if _, err := d.Token(); err != io.EOF {
		return ErrSyntax
	}
	return nil
}

func jsonObject(d *json.Decoder, visit func(key string) error) error {
	open, err := d.Token()
	if err != nil {
		return err
	}
	if open != json.Delim('{') {
		return ErrSyntax
	}
	for d.More() {
		key, err := d.Token()
		if err != nil {
			return err
		}
		if err := visit(key.(string)); err != nil {
			return err
		}
	}
	_, err = d.Token()
	return err
}

// webEntries reads an exports or imports field: one target, conditions, or
// subpaths with either.
func webEntries(raw json.RawMessage) []webEntry {
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) == nil {
		var out []webEntry
		for key, value := range fields {
			if strings.HasPrefix(key, ".") || strings.HasPrefix(key, "#") {
				out = append(out, webEntry{key, webTargets(value)})
			}
		}
		if len(out) > 0 {
			return out
		}
	}
	if targets := webTargets(raw); len(targets) > 0 {
		return []webEntry{{".", targets}}
	}
	return nil
}

// webTargets collects the targets below conditions and fallback lists.
func webTargets(raw json.RawMessage) []string {
	var target string
	if json.Unmarshal(raw, &target) == nil {
		if target == "" {
			return nil
		}
		return []string{target}
	}
	var out []string
	var fields map[string]json.RawMessage
	var list []json.RawMessage
	if json.Unmarshal(raw, &fields) == nil {
		for _, value := range fields {
			list = append(list, value)
		}
	} else if json.Unmarshal(raw, &list) != nil {
		return nil
	}
	for _, value := range list {
		out = append(out, webTargets(value)...)
	}
	slices.Sort(out)
	return slices.Compact(out)
}

func webWorkspaces(raw json.RawMessage) []string {
	var patterns []string
	if json.Unmarshal(raw, &patterns) == nil {
		return patterns
	}
	var long struct{ Packages []string }
	if json.Unmarshal(raw, &long) != nil {
		return nil
	}
	return long.Packages
}

func (w webLayout) readWorkspace(name string, data []byte) bool {
	var file struct{ Packages []string }
	if yaml.Unmarshal(data, &file) != nil {
		return false
	}
	dir := path.Dir(name)
	w.workspaces[dir] = append(w.workspaces[dir], file.Packages...)
	return true
}

func (w webLayout) readConfig(name string, data []byte) bool {
	var file struct {
		Extends         json.RawMessage
		References      []struct{ Path string }
		Include         []string
		CompilerOptions struct {
			BaseURL   string `json:"baseUrl"`
			Paths     map[string][]string
			OutDir    string `json:"outDir"`
			RootDir   string `json:"rootDir"`
			Composite bool
		} `json:"compilerOptions"`
	}
	if json.Unmarshal(jsonc.ToJSON(data), &file) != nil {
		return false
	}
	dir := path.Dir(name)
	at := func(written string) string {
		if written == "" {
			return ""
		}
		target, _ := within(dir, strings.TrimPrefix(written, "${configDir}/"))
		return target
	}
	c := &webConfig{
		base:    at(file.CompilerOptions.BaseURL),
		outDir:  at(file.CompilerOptions.OutDir),
		rootDir: at(file.CompilerOptions.RootDir),
	}
	// Without a rootDir, the compiler takes the directory that all sources share.
	if c.rootDir == "" && !file.CompilerOptions.Composite && len(file.Include) == 1 {
		shared, _, _ := strings.Cut(file.Include[0], "*")
		c.rootDir = at(strings.TrimSuffix(shared, "/"))
	}
	if file.CompilerOptions.Paths != nil {
		c.pathsDir = dir
		for key, targets := range file.CompilerOptions.Paths {
			c.paths = append(c.paths, webEntry{key, targets})
		}
	}
	var bases []string
	if len(file.Extends) > 0 && json.Unmarshal(file.Extends, &bases) != nil {
		var one string
		if json.Unmarshal(file.Extends, &one) != nil {
			return false
		}
		bases = []string{one}
	}
	for _, base := range bases {
		// A configuration from a package cannot name files of this project.
		if webRelative(base) {
			if base = at(base); path.Ext(base) != ".json" {
				base += ".json"
			}
			c.extends = append(c.extends, base)
		}
	}
	for _, r := range file.References {
		target := at(r.Path)
		if path.Ext(target) != ".json" {
			target = path.Join(target, "tsconfig.json")
		}
		c.references = append(c.references, target)
	}
	w.configs[name] = c
	return true
}
