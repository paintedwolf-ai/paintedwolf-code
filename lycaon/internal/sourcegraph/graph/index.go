package graph

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"path"
	"strconv"
	"strings"
)

type document struct {
	receivers     map[string]bool
	pyWrites      map[symbol]bool
	py            pythonModule
	directProof   bool
	directImports bool
	reexports     map[symbol]imported
	packageName   string
	aliases       map[string]string
	unit          *unit
	components    map[symbol][]binding
	signals       map[symbol][]int
	analysis      *analysis
	provider      descriptor
	module        string
	ids           []string
	owner         []int

	flowRemaining      int
	candidateRemaining int

	names       map[int]string
	definitions map[int]binding
	decls       map[int]decl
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
	case "rust", "cairo":
		name = strings.TrimSuffix(name, "/mod")
	case "go":
		name = path.Dir(p)
		if name == "." {
			return ""
		}
	}
	return strings.ReplaceAll(name, "/", ".")
}

// pythonPackages holds the inventory directories that contain __init__.py.
type pythonPackages map[string]bool

func packagesOf(files []File) pythonPackages {
	pk := pythonPackages{}
	for _, f := range files {
		if f.Lang == "python" && path.Base(f.Path) == "__init__.py" {
			pk[path.Dir(f.Path)] = true
		}
	}
	return pk
}

// moduleNames lists the names a file is importable under, the name it is
// imported under first. A Python module beneath a regular package is named
// from the parent of its highest enclosing package, its import root;
// directories without __init__.py below that package are namespace
// portions. The path from the attached root stays importable.
func (pk pythonPackages) moduleNames(f File) []string {
	whole := moduleName(f)
	if f.Lang != "python" {
		return []string{whole}
	}
	top := ""
	for dir := path.Dir(f.Path); dir != "."; dir = path.Dir(dir) {
		if pk[dir] {
			top = dir
		}
	}
	root := path.Dir(top)
	if top == "" || root == "." {
		return []string{whole}
	}
	return []string{dotted(f, strings.TrimPrefix(f.Path, root+"/")), whole}
}

func (pk pythonPackages) importRoot(f File) string {
	if f.Lang != "python" {
		return ""
	}
	top := ""
	for dir := path.Dir(f.Path); dir != "."; dir = path.Dir(dir) {
		if pk[dir] {
			top = dir
		}
	}
	if top == "" {
		return ""
	}
	root := path.Dir(top)
	if root == "." {
		return ""
	}
	return root
}

func (a *analysis) index(ctx context.Context, root string, u *unit) error {
	n := len(u.nodes)
	d := &document{py: u.pythonModule(), unit: u, analysis: a, provider: providers[u.file.Lang], ids: make([]string, n), owner: make([]int, n),
		flowRemaining: n, candidateRemaining: max(n, MaxCandidates), names: map[int]string{}, definitions: map[int]binding{}, decls: map[int]decl{}, symbols: map[symbol][]binding{}, imports: map[symbol]imported{}, masks: map[symbol][]int{}, parameters: map[int][]int{}, returns: map[int][]int{}}
	a.docs = append(a.docs, d)
	a.docByPath[u.file.Path] = d
	names := a.pythonPackages.moduleNames(u.file)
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
		a.omit(u.file, "visibility_recovery")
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
	if u.file.Lang == "json" && a.request["nodes"] {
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
			d.owner[i] = d.owner[v.Parent]
			if def, ok := d.definitions[v.Parent]; ok && has("function class", def.kind) {
				d.owner[i] = v.Parent
			}
		}
		if root != "" {
			d.ids[i] = nodeID(prefix, i, v)
		}
		if d.unit.file.Lang == "dart" && v.Kind == "function_signature" && d.unit.next[i] > 0 && d.unit.nodes[d.unit.next[i]].Kind == "function_body" {
			dartBodies[d.unit.next[i]] = i
		}
		if d.unit.file.Lang == "dart" && dartBodies[i] != 0 {
			d.owner[i] = dartBodies[i]
		}
		if d.identify(i, tags[[2]int{v.Start, v.End}]) && i != 0 {
			delete(tags, [2]int{v.Start, v.End})
		}
		if i != 0 && d.unit.file.Lang == "json" && a.request["nodes"] {
			d.names[i] = pointers.pointer(d, i)
		}
		if i != 0 && d.unit.file.Lang == "json" && a.request["edges"] && has("object array", d.unit.nodes[v.Parent].Kind) {
			d.edge(v.Parent, i, "member", "proven")
		}
		if a.request["nodes"] {
			a.emit("nodes", d.ids[i], v.Kind, nullable(d.names[i]), u.file.Path, int64(v.Line), int64(v.Column), int64(v.Start), int64(v.End), d.id(v.Parent), u.file.Lang)
		}
		if i != 0 && a.request["edges"] {
			d.edge(v.Parent, i, "contains", "proven")
		}
	}
	if len(u.text) > 0 && !u.malformed {
		d.directProof, d.directImports = d.directScope()
		a.recordScope(d.unit.file, d.unit.nodes[0], d.ids[0], d.directProof, d.directImports)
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

func (d *document) identify(i int, tag Declaration) bool {
	v := d.unit.nodes[i]
	if i == 0 {
		owner := d.module
		if owner == "" {
			owner = d.unit.file.Path
		}
		d.define(0, "module", owner, owner)
		return false
	}
	if d.analysis.request["nodes"] && isName(v.Kind) {
		d.names[i] = d.unit.name(i)
	}
	if d.unit.malformed {
		return false
	}
	// Taggers may span transparent wrappers such as a QL module member,
	// Ruby body_statement, Common Lisp list_lit around defun, or Jsonnet
	// member around field. Let the concrete declaration own that range.
	if tag.Name != "" && !d.provider.function(v.Kind) && !d.provider.container(v.Kind) {
		for c := d.unit.first[i]; c > 0 && d.unit.nodes[c].Start == v.Start && d.unit.nodes[c].End == v.End; c = d.unit.first[c] {
			if d.provider.function(d.unit.nodes[c].Kind) || d.provider.container(d.unit.nodes[c].Kind) || (d.unit.next[c] == 0 && d.unit.first[c] > 0) {
				return false
			}
		}
	}
	tag, keep := d.formDefinition(i, tag)
	if !keep {
		return false
	}
	kind, name := tag.Kind, strings.TrimSpace(tag.Name)
	switch {
	case d.provider.scope == structural:
		if k, text := d.documentName(i); k != "" {
			kind, name = k, text
		} else if kind == "" {
			return false
		}
	case d.provider.function(v.Kind):
		kind = "function"
	case d.provider.container(v.Kind):
		kind = "class"
	case kind == "method":
		kind = "function"
	case kind == "":
		return false
	}
	if name == "" {
		j := d.unit.field(i, "name", "declarator", "operator")
		if j < 0 {
			j = d.unit.firstName(i)
		}
		if j >= 0 && d.unit.nodes[j].Kind == "function_declarator" {
			j = d.unit.field(j, "declarator")
		}
		name = d.unit.name(j)
	}
	if name == "" && kind == "function" {
		name = "<anonymous@" + strconv.Itoa(v.Start) + ">"
	}
	if name == "" {
		return false
	}
	// The synthetic initializer's display identity is not a namespace.
	prefix := d.module
	if d.owner[i] != 0 {
		prefix = d.definitions[d.owner[i]].qualified
	}
	if prefix != "" {
		prefix += "."
	}
	d.define(i, kind, name, prefix+name)
	return true
}
func (d *document) define(i int, kind, name, qualified string) {
	b := binding{d, i, kind, name, qualified}
	d.definitions[i] = b
	v := d.unit.nodes[i]
	d.decls[i] = decl{
		id:        d.ids[i],
		file:      d.unit.file.Path,
		index:     i,
		node:      v,
		kind:      kind,
		name:      name,
		qualified: qualified,
		exported:  d.unit.staticExported(i, name),
		static:    d.unit.isStatic(i),
		direct:    childFunction(v, kind),
		params:    d.unit.paramShape(i, kind),
	}
	d.names[i] = name
	k := symbol{d.owner[i], name}
	if i != 0 {
		d.symbols[k] = append(d.symbols[k], b)
	}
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
