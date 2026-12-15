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
	ambiguousFlow map[int]bool
	directProof   bool
	reexports     map[symbol]imported
	packageName   string
	aliases       map[string]string
	*unit
	components         map[symbol][]binding
	signals            map[symbol][]int
	analysis           *analysis
	provider           descriptor
	module             string
	ids                []string
	owner              []int
	items              map[int]int
	keys               map[symbol]bool
	pointerRemaining   int
	flowRemaining      int
	candidateRemaining int
	pointerCut         bool
	names              map[int]string
	definitions        map[int]binding
	symbols            map[symbol][]binding
	imports            map[symbol]imported
	masks              map[symbol][]int
	parameters         map[int][]int
	returns            map[int][]int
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
	name := strings.TrimSuffix(f.Path, path.Ext(f.Path))
	switch f.Lang {
	case "python":
		name = strings.TrimSuffix(name, "/__init__")
	case "go":
		name = path.Dir(f.Path)
		if name == "." {
			return ""
		}
	}
	return strings.ReplaceAll(name, "/", ".")
}

func (a *analysis) index(ctx context.Context, root string, u *unit) error {
	n := len(u.nodes)
	d := &document{unit: u, analysis: a, provider: providers[u.file.Lang], module: moduleName(u.file), ids: make([]string, n), owner: make([]int, n),
		keys: map[symbol]bool{}, pointerRemaining: pointerQuota(u), flowRemaining: n, candidateRemaining: max(n, MaxCandidates), items: map[int]int{}, names: map[int]string{}, definitions: map[int]binding{}, symbols: map[symbol][]binding{}, imports: map[symbol]imported{}, masks: map[symbol][]int{}, parameters: map[int][]int{}, returns: map[int][]int{}}
	a.docs = append(a.docs, d)
	a.modules[d.module] = append(a.modules[d.module], d)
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
	for _, tag := range d.decls {
		tags[[2]int{tag.Start, tag.End}] = tag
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
		if d.file.Lang == "dart" && v.Kind == "function_signature" && d.next[i] > 0 && d.nodes[d.next[i]].Kind == "function_body" {
			d.items[d.next[i]] = i
		}
		if d.file.Lang == "dart" && d.items[i] != 0 {
			d.owner[i] = d.items[i]
		}
		d.identify(i, tags[[2]int{v.Start, v.End}])
		if i != 0 && d.file.Lang == "json" && a.request["nodes"] {
			d.names[i] = d.pointer(i)
		}
		if i != 0 && d.file.Lang == "json" && a.request["edges"] && has("object array", d.nodes[v.Parent].Kind) {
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
		d.directProof = d.directScope()
		a.recordScope(d.file, d.nodes[0], d.ids[0], d.directProof)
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
	n := d.nodes[i]
	d.analysis.gap(d.file, rel, reason, "resolution", int64(n.Line), int64(n.Column), d.ids[i])
}

func (d *document) identify(i int, tag Declaration) {
	v := d.nodes[i]
	if i == 0 {
		owner := d.module
		if owner == "" {
			owner = d.file.Path
		}
		d.define(0, "module", owner, owner)
		return
	}
	if d.analysis.request["nodes"] && isName(v.Kind) {
		d.names[i] = d.name(i)
	}
	if d.malformed {
		return
	}
	// Taggers may span transparent wrappers such as a QL module member
	// or Ruby body_statement. Let the concrete declaration own that range.
	if tag.Name != "" && !d.provider.function(v.Kind) && !d.provider.container(v.Kind) {
		for c := d.first[i]; c > 0 && d.nodes[c].Start == v.Start && d.nodes[c].End == v.End; c = d.first[c] {
			if d.provider.function(d.nodes[c].Kind) || d.provider.container(d.nodes[c].Kind) {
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
	if name == "" {
		j := d.field(i, "name", "declarator", "operator")
		if j < 0 {
			j = d.firstName(i)
		}
		if j >= 0 && d.nodes[j].Kind == "function_declarator" {
			j = d.field(j, "declarator")
		}
		name = d.name(j)
	}
	if name == "" && kind == "function" {
		name = "<anonymous@" + strconv.Itoa(v.Start) + ">"
	}
	if name == "" {
		return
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
}
func (d *document) define(i int, kind, name, qualified string) {
	b := binding{d, i, kind, name, qualified}
	d.definitions[i] = b
	d.names[i] = name
	k := symbol{d.owner[i], name}
	if i != 0 {
		d.symbols[k] = append(d.symbols[k], b)
	}
	v := d.nodes[i]
	d.analysis.definition(d.ids[i], name, qualified, kind, d.file, v)
}
func (d *document) firstName(i int) int {
	for j := d.first[i]; j != 0; j = d.next[j] {
		if isName(d.nodes[j].Kind) {
			return j
		}
	}
	return -1
}

func isName(k string) bool {
	return has("identifier field_identifier name simple_identifier type_identifier property_identifier variable_name word Name tag_name", k)
}
