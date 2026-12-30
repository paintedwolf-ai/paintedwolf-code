package graph

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"path"
	"slices"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
)

type document struct {
	receivers   map[string]bool
	pyWrites    map[symbol]bool
	py          pythonModule
	directProof bool
	reexports   map[symbol]imported
	packageName string
	aliases     map[string]string
	unit        *unit
	components  map[symbol][]binding
	signals     map[symbol][]int
	analysis    *analysis
	provider    descriptor
	module      string
	ids         []string
	enclosing   []int

	flowRemaining      int
	candidateRemaining int

	names       map[int]string
	definitions map[int]binding
	symbols     map[symbol][]binding
	imports     map[symbol]imported
	masks       map[symbol][]int
	parameters  map[int][]int
	returns     map[int][]int
}

type binding struct {
	doc                   *document
	index                 int
	kind, name, qualified string
	at                    place
}

// place is where a name is spelled: bytes of one syntax node. The zero place
// belongs to a name that the source does not spell on its own.
type place struct{ node, start, end int }

func (u *unit) whole(i int) place {
	if i <= 0 {
		return place{}
	}
	return place{i, u.nodes[i].Start, u.nodes[i].End}
}

// spelled finds a name that fills a node, alone, quoted or after a fixed lead.
func (u *unit) spelled(i int, name, lead string) place {
	at := u.whole(i)
	switch raw := u.raw(i); {
	case at.node == 0 || name == "":
		return place{}
	case raw == name:
	case raw == `"`+name+`"` || raw == "'"+name+"'":
		at.start, at.end = at.start+1, at.end-1
	case lead != "" && raw == lead+name:
		at.start += len(lead)
	default:
		return place{}
	}
	return at
}

func (b binding) id() string { return b.doc.ids[b.index] }

type symbol struct {
	scope int
	name  string
}

func moduleName(f File) string {
	return dotted(f, f.Path)
}

func dotted(f File, p string) string {
	name := strings.TrimSuffix(p, path.Ext(p))
	switch f.Lang {
	case "python":
		name = strings.TrimSuffix(name, "/__init__")
	case "go":
		name = path.Dir(p)
		if name == "." {
			return ""
		}
	}
	return strings.ReplaceAll(name, "/", ".")
}

// moduleIndex partitions a source's files once into those whose module name is
// known and those left out because an enclosing Python package marker is
// unknown. Module names are computed only for known files.
type moduleIndex struct {
	known     []File
	uncertain []File
	names     map[string][]string
}

func partitionModules(files []File, pk pythonPackages) moduleIndex {
	out := moduleIndex{
		names: make(map[string][]string, len(files)),
	}
	for _, f := range files {
		if f.Lang == "python" && pk.uncertain(f) {
			out.uncertain = append(out.uncertain, f)
			continue
		}
		out.known = append(out.known, f)
		out.names[f.Path] = pk.computeModuleNames(f)
	}
	return out
}

func (m moduleIndex) knownModuleNames(f File) []string {
	return m.names[f.Path]
}

// omittedModuleNames returns every module name f could define, so excluding or
// omitting f prevents false uniqueness for its language without tainting
// unrelated modules or other languages.
func (m moduleIndex) omittedModuleNames(f File) []string {
	if names, ok := m.names[f.Path]; ok {
		return names
	}
	return possibleModuleNames(f)
}

func possibleModuleNames(f File) []string {
	whole := moduleName(f)
	if f.Lang != "python" {
		return []string{whole}
	}
	names := []string{whole}
	for dir := path.Dir(f.Path); dir != "." && dir != "/"; dir = path.Dir(dir) {
		root := path.Dir(dir)
		if root == "." || root == "/" {
			continue
		}
		name := dotted(f, strings.TrimPrefix(f.Path, root+"/"))
		if name != "" && !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	return names
}

// pythonPackages records the observed __init__.py marker state for each
// ancestor directory consulted for Python files.
type pythonPackages map[string]PackageMarker

// uncertain reports whether any enclosing directory of f has an unknown
// __init__.py marker state.
func (pk pythonPackages) uncertain(f File) bool {
	if f.Lang != "python" {
		return false
	}
	for dir := path.Dir(f.Path); dir != "." && dir != "/"; dir = path.Dir(dir) {
		if pk[dir] == PackageMarkerUnknown {
			return true
		}
	}
	return false
}

// computeModuleNames lists the names a file is importable under, the name it
// is imported under first. A Python module beneath a regular package is named
// from the parent of its highest enclosing package, its import root;
// directories without __init__.py below that package are namespace portions.
// The path from the attached root stays importable.
func (pk pythonPackages) computeModuleNames(f File) []string {
	whole := moduleName(f)
	if f.Lang != "python" {
		return []string{whole}
	}
	top := ""
	for dir := path.Dir(f.Path); dir != "."; dir = path.Dir(dir) {
		if pk[dir] == PackageMarkerPresent {
			top = dir
		}
	}
	root := path.Dir(top)
	if top == "" || root == "." {
		return []string{whole}
	}
	return []string{dotted(f, strings.TrimPrefix(f.Path, root+"/")), whole}
}

func (a *analysis) index(ctx context.Context, root string, u *unit) error {
	n := len(u.nodes)
	d := &document{py: u.pythonModule(), unit: u, analysis: a, provider: providers[u.file.Lang], ids: make([]string, n), enclosing: make([]int, n),
		flowRemaining: n, candidateRemaining: max(n, MaxCandidates), names: map[int]string{}, definitions: map[int]binding{}, symbols: map[symbol][]binding{}, imports: map[symbol]imported{}, masks: map[symbol][]int{}, parameters: map[int][]int{}, returns: map[int][]int{}}
	a.docs = append(a.docs, d)
	a.byPath[u.file.Path] = d
	if u.file.Lang == "go" {
		dir := path.Dir(u.file.Path)
		a.goDirs[dir] = append(a.goDirs[dir], d)
	}
	names := a.moduleIndex.knownModuleNames(u.file)
	d.module = names[0]
	for _, name := range names {
		key := moduleKey(u.file.Lang, name)
		a.modules[key] = append(a.modules[key], d)
	}
	for _, rel := range semantic {
		if !a.request[rel] {
			continue
		}
		a.counts[scope{u.file.Path, rel}] = tally{count: int64(n)}
	}

	if u.recoveredPublic {
		a.recordOmission(u.file, "visibility_recovery")
	}
	if u.malformed {
		a.omit(u.file, "parse_recovery")
	}
	prefix := filePrefix(root, u.file)
	tags := make(map[[2]int]Declaration)
	for _, tag := range d.unit.decls {
		tags[[2]int{tag.Start, tag.End}] = tag
	}
	var pointers pointerBuilder
	if u.file.Lang == "json" && (a.request["nodes"] || a.request["edges"]) {
		pointers = pointerBuilder{keys: map[symbol]bool{}, items: map[int]int{}, remaining: pointerQuota(u)}
	}
	var dartBodies map[int]int
	if u.file.Lang == "dart" {
		dartBodies = map[int]int{}
	}
	for i, v := range u.nodes {
		if err := ctx.Err(); err != nil {
			return err
		}
		if i != 0 {
			d.enclosing[i] = d.enclosing[v.Parent]
			if def, ok := d.definitions[v.Parent]; ok && has("function class", def.kind) {
				d.enclosing[i] = v.Parent
			}
		}
		if root != "" {
			d.ids[i] = nodeID(prefix, i, v)
		}
		if d.unit.file.Lang == "dart" && v.Kind == "function_signature" && d.unit.next[i] > 0 && d.unit.nodes[d.unit.next[i]].Kind == "function_body" {
			dartBodies[d.unit.next[i]] = i
		}
		if d.unit.file.Lang == "dart" && dartBodies[i] != 0 {
			d.enclosing[i] = dartBodies[i]
		}
		d.identify(i, tags[[2]int{v.Start, v.End}])
		if i != 0 && d.unit.file.Lang == "json" && (a.request["nodes"] || a.request["edges"]) {
			d.names[i] = pointers.pointer(d, i)
		}
		if i != 0 && d.unit.file.Lang == "json" && a.request["edges"] && has("object array", d.unit.nodes[v.Parent].Kind) {
			d.edge(v.Parent, i, relation.EdgeMember, "proven")
		}
		if a.request["nodes"] {
			a.emit("nodes", d.ids[i], v.Kind, nullable(d.names[i]), u.file.Path, int64(v.Line), int64(v.Column), int64(v.Start), int64(v.End), d.id(v.Parent), u.file.Lang)
		}
		if i != 0 && a.request["edges"] {
			d.edge(v.Parent, i, relation.EdgeContains, "proven")
		}
	}
	if len(u.text) > 0 && !u.malformed {
		d.directProof = d.directScope()
		a.recordScope(d.unit.file, d.unit.nodes[0], d.ids[0], d.directProof)
	}
	return nil
}

func fingerprint(parts ...string) string {
	h := sha256.New()
	for _, s := range parts {
		h.Write([]byte(strconv.Itoa(len(s)) + ":" + s))
	}
	return hex.EncodeToString(h.Sum(nil)[:16])
}

func (d *document) id(i int) any {
	if i < 0 {
		return nil
	}
	return d.ids[i]
}
func (d *document) edge(from, to int, kind, certainty string) {
	d.analysis.emit("edges", d.ids[from], d.ids[to], kind, certainty, d.ids[to])
}
func (d *document) gap(i int, rel, reason string) {
	n := d.unit.nodes[i]
	d.analysis.gap(d.unit.file, rel, reason, "resolution", int64(n.Line), int64(n.Column), d.ids[i])
}

func (d *document) identify(i int, tag Declaration) {
	v := d.unit.nodes[i]
	if i == 0 {
		moduleName := d.module
		if moduleName == "" {
			moduleName = d.unit.file.Path
		}
		d.define(0, "module", moduleName, moduleName, place{})
		return
	}
	if d.analysis.request["nodes"] && isName(v.Kind) {
		d.names[i] = d.unit.name(i)
	}
	if d.unit.malformed {
		return
	}
	// Taggers may span transparent wrappers such as a QL module member
	// or Ruby body_statement. Let the concrete declaration own that range.
	if tag.Name != "" && !d.provider.function(v.Kind) && !d.provider.container(v.Kind) {
		for c := d.unit.first[i]; c > 0 && d.unit.nodes[c].Start == v.Start && d.unit.nodes[c].End == v.End; c = d.unit.first[c] {
			if d.provider.function(d.unit.nodes[c].Kind) || d.provider.container(d.unit.nodes[c].Kind) {
				return
			}
		}
	}
	tag, keep := d.formDefinition(i, tag)
	if !keep {
		return
	}
	kind, name := tag.Kind, strings.TrimSpace(tag.Name)
	switch {
	case d.provider.scope == structural:
		if k, text := d.documentName(i); k != "" {
			kind, name = k, text
		} else if kind == "" {
			return
		}
	case d.provider.function(v.Kind):
		kind = "function"
	case d.provider.container(v.Kind):
		kind = "class"
	case kind == "method":
		kind = "function"
	case kind == "":
		return
	}
	named := d.unit.declarationName(i)
	if name == "" {
		j := named
		if d.unit.field(i, "name", "declarator") < 0 {
			if j = d.unit.field(i, "operator"); j < 0 {
				j = d.unit.firstName(i)
			}
		}
		name = d.unit.name(j)
	}
	if name == "" && kind == "function" {
		name = "<anonymous@" + strconv.Itoa(v.Start) + ">"
	}
	if name == "" {
		return
	}
	// The synthetic initializer's display identity is not a namespace.
	prefix := d.module
	if d.enclosing[i] != 0 {
		prefix = d.definitions[d.enclosing[i]].qualified
	}
	if prefix != "" {
		prefix += "."
	}
	var at place
	if d.provider.scope == structural {
		at = d.labelPlace(i, name)
	} else if d.unit.raw(named) == name {
		at = d.unit.whole(named)
	}
	d.define(i, kind, name, prefix+name, at)
}
func (d *document) define(i int, kind, name, qualified string, at place) {
	b := binding{d, i, kind, name, qualified, at}
	d.definitions[i] = b
	d.names[i] = name
	k := symbol{d.enclosing[i], name}
	if i != 0 {
		d.symbols[k] = append(d.symbols[k], b)
	}
	v := d.unit.nodes[i]
	d.analysis.definition(d.ids[i], name, qualified, kind, d.unit.file, v)
}
func (u *unit) firstName(i int) int {
	for j := u.first[i]; j != 0; j = u.next[j] {
		if isName(u.nodes[j].Kind) {
			return j
		}
	}
	return -1
}

func isName(k string) bool {
	return has("identifier field_identifier name simple_identifier type_identifier property_identifier variable_name word Name tag_name", k)
}
