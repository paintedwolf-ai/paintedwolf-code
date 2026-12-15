package graph

import (
	"context"
	"encoding/json"
	"path"
	"strings"
)

type npmPackage struct {
	self         packageWitness
	entry        string
	dependencies map[string]packageWitness
}

func npmEvidence(ctx context.Context, a *analysis) error {
	var manifest *document
	for _, d := range a.docs {
		if path.Base(d.file.Path) == "package.json" {
			if d.file.Path != "package.json" || manifest != nil {
				return nil
			}
			manifest = d
		}
	}
	if manifest == nil || len(a.omissions) != 0 {
		return nil
	}
	pkg, ok := readNPM(manifest)
	if !ok {
		manifest.gap(0, packageRelation, "unknown_package")
		return nil
	}
	for _, d := range a.docs {
		if err := ctx.Err(); err != nil {
			return err
		}
		// No parent/package lookup across a possibly hidden nested boundary.
		if d.file.Lang != "javascript" || path.Dir(d.file.Path) != "." || path.Ext(d.file.Path) != ".js" {
			continue
		}
		if !pkg.collect(d) {
			d.gap(0, packageRelation, "unknown_package_member")
		}
	}
	return nil
}

// Decode only scalar values at their CST-proven positions. Reject competing
// decoded keys, including escape aliases, instead of using last-writer wins.
func objectFields(d *document, obj int) (map[string]int, bool) {
	if obj <= 0 || d.nodes[obj].Kind != "object" {
		return nil, false
	}
	fields := map[string]int{}
	for j := d.first[obj]; j > 0; j = d.next[j] {
		k, v := d.field(j, "key"), d.field(j, "value")
		key, ok := jsonText(d, k)
		if !ok || fields[key] != 0 || v <= 0 {
			return nil, false
		}
		fields[key] = v
	}
	return fields, true
}

func jsonText(d *document, i int) (string, bool) {
	var text string
	if i <= 0 || d.nodes[i].Kind != "string" || json.Unmarshal([]byte(d.raw(i)), &text) != nil {
		return "", false
	}
	return text, true
}

func npmName(name string) bool {
	if len(name) == 0 || len(name) > 214 {
		return false
	}
	parts := strings.Split(name, "/")
	if strings.HasPrefix(name, "@") {
		if len(parts) != 2 {
			return false
		}
		parts[0] = parts[0][1:]
	} else if len(parts) != 1 {
		return false
	}
	for _, p := range parts {
		if p == "" || p[0] == '.' || p[0] == '_' || strings.Trim(p, "abcdefghijklmnopqrstuvwxyz0123456789_-.") != "" {
			return false
		}
	}
	return true
}

func readNPM(d *document) (npmPackage, bool) {
	var pkg npmPackage
	if d.file.Lang != "json" || len(d.text) > 64<<10 || !json.Valid([]byte(d.text)) {
		return pkg, false
	}
	fields, ok := objectFields(d, d.first[0])
	if !ok {
		return pkg, false
	}
	for _, k := range []string{"workspaces", "overrides", "resolutions", "optionalDependencies", "peerDependencies", "bundledDependencies", "bundleDependencies", "devDependencies"} {
		if fields[k] != 0 {
			return pkg, false
		}
	}
	kind, _ := jsonText(d, fields["type"])
	name, _ := jsonText(d, fields["name"])
	version, _ := jsonText(d, fields["version"])
	if kind != "module" || !npmName(name) || !exactRelease(version) {
		return pkg, false
	}
	witness := func(name, version string, i int) packageWitness {
		return packageWitness{name, version, d.file.Path, d.file.Digest, d.nodes[i].Line}
	}
	pkg.self = witness(name, version, fields["version"])
	if strings.HasPrefix(name, "@") {
		pkg.entry, _ = jsonText(d, fields["exports"])
	}
	pkg.dependencies = map[string]packageWitness{}
	if fields["dependencies"] != 0 {
		deps, ok := objectFields(d, fields["dependencies"])
		if !ok {
			return pkg, false
		}
		for n, i := range deps {
			v, _ := jsonText(d, i)
			if n != name && strings.HasPrefix(n, "@") && npmName(n) && exactRelease(v) {
				pkg.dependencies[n] = witness(n, v, i)
			}
		}
	}
	return pkg, true
}

func (pkg npmPackage) collect(d *document) bool {
	// Restrict witnesses to a closed subset of ES modules. Stage all rows
	// until the entire file has been checked for aliases and collisions.
	type item struct {
		i    int
		role string
		w    packageWitness
	}
	var facts []item
	seen := map[string]bool{}
	for j := d.first[0]; j != 0; j = d.next[j] {
		switch d.nodes[j].Kind {
		case "import_statement":
			src := d.raw(d.field(j, "source"))
			if len(src) < 2 || len(src) > 216 || src[0] != src[len(src)-1] || src[0] != '\'' && src[0] != '"' {
				return false
			}
			w, ok := pkg.dependencies[src[1:len(src)-1]]
			clause := d.first[j]
			group := d.first[clause]
			if !ok || clause == 0 || group == 0 || d.nodes[group].Kind != "named_imports" || d.next[group] != 0 {
				return false
			}
			for k := d.first[group]; k != 0; k = d.next[k] {
				i := d.field(k, "name")
				if i <= 0 || d.nodes[i].Kind != "identifier" || d.field(k, "alias") >= 0 {
					return false
				}
				facts = append(facts, item{i, "import", w})
			}
		case "export_statement":
			decl := d.first[j]
			if pkg.entry != "./"+d.file.Path || decl == 0 || d.nodes[decl].Kind != "function_declaration" || strings.TrimSpace(d.text[d.nodes[j].Start:d.nodes[decl].Start]) != "export" {
				return false
			}
			i := d.field(decl, "name")
			if i <= 0 {
				return false
			}
			facts = append(facts, item{i, "export", pkg.self})
		case "function_declaration":
			seen[d.name(d.field(j, "name"))] = true
		case "expression_statement", "empty_statement":
		default:
			return false
		}
	}
	for _, fact := range facts {
		name := d.raw(fact.i)
		if name == "" || len(name) > 256 || strings.Contains(name, "\\") || seen[name] {
			return false
		}
		seen[name] = true
	}
	for _, fact := range facts {
		d.packageFact(fact.i, "npm", fact.role, d.raw(fact.i), fact.w)
	}
	return true
}
