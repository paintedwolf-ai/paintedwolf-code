package graph

import (
	"encoding/json"
	"path"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
)

// structuralIndex lives only for the binding pass. It owns the visible
// cross-file declarations, never syntax or a reference to a later snapshot.
type structuralIndex struct {
	fields   map[fieldName][]binding
	messages map[string][]binding
	byPath   map[string]*document
}

// resolve emits semantic relationships for document constructs.
// Delimiters and strings alone never constitute a reference.
func (idx *structuralIndex) resolve(d *document) {
	switch d.unit.file.Lang {
	case "dockerfile":
		linkStages(d)
	case "hcl":
		idx.linkLocalFields(d)
	case "html":
		linkLabels(d)
	case "xml":
		linkNamespaces(d)
	case "yaml":
		linkAnchors(d)
	case "proto":
		idx.linkMessageTypes(d)
	case "promql":
		linkSelectors(d)
	}
}

func (u *unit) ancestor(i int, kinds string) int {
	for j := u.nodes[i].Parent; j >= 0; j = u.nodes[j].Parent {
		if has(kinds, u.nodes[j].Kind) {
			return j
		}
	}
	return -1
}

func (d *document) link(i int, to *document, target int, name string) {
	n := d.unit.nodes[i]
	var dest any
	resolution := "unresolved"
	if target >= 0 {
		resolution = "resolved"
		dest = to.ids[target]
		d.analysis.emit("edges", d.ids[i], dest, relation.EdgeResolves, "proven", d.ids[i])
	} else {
		d.gap(i, "refs", "unresolved_reference")
		d.gap(i, "edges", "unresolved_reference")
	}
	d.analysis.emit("refs", d.ids[i], name, dest, d.ids[d.owner[i]], d.unit.file.Path, int64(n.Line), int64(n.Column), resolution)
}

func linkStages(d *document) {
	prior := map[string]int{}
	for i, n := range d.unit.nodes {
		switch n.Kind {
		case "image_alias":
			name := strings.ToLower(d.unit.name(i))
			if _, exists := prior[name]; exists {
				prior[name] = -1
			} else {
				prior[name] = i
			}
		case "param":
			if d.unit.nodes[n.Parent].Kind != "copy_instruction" {
				continue
			}
			if raw, ok := strings.CutPrefix(d.unit.raw(i), "--from="); ok {
				if stage, found := prior[strings.ToLower(raw)]; found {
					d.link(i, d, stage, raw)
				}
			}
		}
	}
}

func linkAnchors(d *document) {
	var previous map[string]int
	for i, n := range d.unit.nodes {
		switch n.Kind {
		case "document":
			previous = map[string]int{}
		case "anchor_name":
			if previous != nil {
				previous[d.unit.name(i)] = i
			}
		case "alias_name":
			target, ok := previous[d.unit.name(i)]
			if !ok {
				target = -1
			}
			d.link(i, d, target, d.unit.name(i))
		}
	}
}

func linkLabels(d *document) {
	ids := map[string][]int{}
	hidden := map[int]bool{}
	var uses []int
	for i, n := range d.unit.nodes {
		if n.Kind != "attribute" {
			continue
		}
		key := d.unit.first[i]
		if key == 0 || d.unit.next[key] == 0 {
			continue
		}
		value := d.unit.next[key]
		switch strings.ToLower(d.unit.name(key)) {
		case "type":
			if strings.EqualFold(d.unit.name(value), "hidden") {
				hidden[n.Parent] = true
			}
		case "id":
			ids[d.unit.name(value)] = append(ids[d.unit.name(value)], value)
		case "for":
			if strings.EqualFold(d.unit.name(d.unit.first[n.Parent]), "label") {
				uses = append(uses, value)
			}
		}
	}
	for _, i := range uses {
		name := d.unit.name(i)
		target := -1
		if matched := ids[name]; name != "" && len(matched) == 1 {
			j := matched[0]
			tag := d.unit.nodes[d.unit.nodes[j].Parent].Parent
			if !hidden[tag] && has("input button meter output progress select textarea", strings.ToLower(d.unit.name(d.unit.first[tag]))) && !strings.Contains(name, "&") {
				target = j
			}
		}
		d.link(i, d, target, name)
	}
}

func linkNamespaces(d *document) {
	bindings := map[symbol]int{}
	var names []int
	for i, n := range d.unit.nodes {
		switch n.Kind {
		case "Attribute":
			key := d.unit.first[i]
			if key == 0 || d.unit.next[key] == 0 {
				continue
			}
			if prefix, ok := strings.CutPrefix(d.unit.raw(key), "xmlns:"); ok {
				bindings[symbol{d.unit.ancestor(i, "element"), prefix}] = d.unit.next[key]
			}
		case "Name":
			if has("STag EmptyElemTag ETag Attribute", d.unit.nodes[n.Parent].Kind) && strings.Contains(d.unit.raw(i), ":") && !strings.HasPrefix(d.unit.raw(i), "xmlns:") {
				names = append(names, i)
			}
		}
	}
	for _, i := range names {
		prefix, _, _ := strings.Cut(d.unit.raw(i), ":")
		target := -1
		for j := d.unit.ancestor(i, "element"); j >= 0; j = d.unit.ancestor(j, "element") {
			if v, ok := bindings[symbol{j, prefix}]; ok {
				target = v
				break
			}
		}
		d.link(i, d, target, prefix)
	}
}

type fieldName struct{ dir, key string }

// Index the entire authorized module once. A missing or duplicated declaration
// can never win by file traversal order.
func indexStructures(docs []*document) *structuralIndex {
	idx := &structuralIndex{}
	idx.fields = map[fieldName][]binding{}
	idx.byPath = map[string]*document{}
	idx.messages = map[string][]binding{}
	for _, d := range docs {
		if d.unit.malformed {
			continue
		}
		switch d.unit.file.Lang {
		case "hcl":
			for i, n := range d.unit.nodes {
				if n.Kind != "attribute" {
					continue
				}
				group := d.unit.ancestor(i, "block")
				if group < 0 || d.unit.raw(d.unit.first[group]) != "locals" || d.unit.ancestor(group, "block") >= 0 {
					continue
				}
				key := d.unit.first[i]
				k := fieldName{path.Dir(d.unit.file.Path), d.unit.name(key)}
				idx.fields[k] = append(idx.fields[k], binding{doc: d, index: key})
			}
		case "proto":
			idx.byPath[d.unit.file.Path] = d
			pkg := ""
			for j := d.unit.first[0]; j != 0; j = d.unit.next[j] {
				if d.unit.nodes[j].Kind == "package" {
					pkg = strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(d.unit.raw(j), "package"), ";"))
				}
			}
			for _, b := range d.definitions {
				if b.kind != "type" || d.unit.nodes[b.index].Parent != 0 {
					continue
				}
				name := strings.TrimPrefix(pkg+"."+b.name, ".")
				idx.messages[name] = append(idx.messages[name], b)
			}
		}
	}
	return idx
}
func (idx *structuralIndex) linkLocalFields(d *document) {
	for i, n := range d.unit.nodes {
		if n.Kind != "variable_expr" || d.unit.raw(i) != "local" {
			continue
		}
		j := d.unit.next[i]
		if j == 0 || d.unit.nodes[j].Kind != "get_attr" || d.unit.first[j] == 0 {
			d.link(i, d, -1, "local")
			continue
		}
		use := d.unit.first[j]
		key := d.unit.name(use)
		matches := idx.fields[fieldName{path.Dir(d.unit.file.Path), key}]
		if len(matches) == 1 && key != "" && len(d.analysis.omissions) == 0 {
			d.link(use, matches[0].doc, matches[0].index, key)
		} else {
			d.link(use, d, -1, key)
		}
	}
}
func linkSelectors(d *document) {
	for i, n := range d.unit.nodes {
		if n.Kind != "range_vector_selector" {
			continue
		}
		if parent := d.unit.ancestor(i, "function_call"); parent >= 0 {
			d.edge(i, parent, relation.EdgeSelectorInput, "proven")
		}
	}
}

// JSON Pointer segments are generated from decoded keys and array positions.
// A duplicate object key retains two node identities and an explicit gap.
var pointerEscape = strings.NewReplacer("~", "~0", "/", "~1")

func pointerQuota(u *unit) int { return len(u.text)*3 + len(u.nodes)*64 }

// pointerBuilder accounts for decoded keys and prefix work while projecting
// nodes. Drop these potentially large lookup maps at the end of indexing.
type pointerBuilder struct {
	keys      map[symbol]bool
	items     map[int]int
	remaining int
	cut       bool
}

func (p *pointerBuilder) segment(d *document, i int, prefix, key string) string {
	size := len(prefix) + 1 + len(key)
	if size > p.remaining {
		p.cut = true
		d.gap(i, "nodes", "pointer_limit")
		return ""
	}
	p.remaining -= size
	return prefix + "/" + key
}
func (p *pointerBuilder) pointer(d *document, i int) string {
	if p.cut {
		return ""
	}
	parent := d.unit.nodes[i].Parent
	if parent < 0 {
		return ""
	}
	prefix := d.names[parent]
	if parent == 0 {
		prefix = ""
	}
	if d.unit.nodes[i].Kind == "pair" {
		var key string
		if err := json.Unmarshal([]byte(d.unit.raw(d.unit.field(i, "key"))), &key); err != nil {
			d.gap(i, "nodes", "invalid_key")
			return ""
		}
		k := symbol{parent, key}
		if p.keys[k] {
			d.gap(i, "nodes", "duplicate_key")
			d.gap(i, "edges", "duplicate_key")
		}
		p.keys[k] = true
		return p.segment(d, i, prefix, pointerEscape.Replace(key))
	}
	if d.unit.nodes[parent].Kind == "array" {
		position := p.items[parent]
		p.items[parent]++
		return p.segment(d, i, prefix, strconv.Itoa(position))
	}
	return prefix
}

// messageImports lists the files that a Protocol Buffers file imports.
func (d *document) messageImports() {
	for i, n := range d.unit.nodes {
		if n.Kind == "import" {
			d.bound = append(d.bound, boundImport{node: i, module: moduleRef{name: d.unit.name(d.unit.field(i, "path"))}})
		}
	}
}

func (idx *structuralIndex) linkMessageTypes(d *document) {
	visible := map[*document]bool{d: true}
	d.messageImports()
	for _, imp := range d.bound {
		i, file, n := imp.node, imp.module.name, d.unit.nodes[imp.node]
		target := idx.byPath[file]
		if target == nil {
			d.analysis.emit("imports", d.ids[i], d.unit.file.Path, int64(n.Line), file, nil, nil, "unresolved")
			d.gap(i, "imports", "missing_import")
			d.gap(i, "refs", "missing_import")
			d.gap(i, "edges", "missing_import")
			continue
		}
		d.analysis.emit("imports", d.ids[i], d.unit.file.Path, int64(n.Line), file, nil, target.unit.file.Path, "resolved")
		visible[target] = true
	}
	for i, n := range d.unit.nodes {
		if n.Kind != "message_or_enum_type" {
			continue
		}
		name := strings.TrimPrefix(d.unit.name(i), ".")
		matches := idx.messages[name]
		if len(matches) > MaxCandidates {
			d.link(i, d, -1, name)
			continue
		}
		var found binding
		for _, b := range matches {
			if !visible[b.doc] {
				continue
			}
			if found.doc != nil {
				found = binding{}
				break
			}
			found = b
		}
		if found.doc == nil {
			d.link(i, d, -1, name)
		} else {
			d.link(i, found.doc, found.index, name)
		}
	}
}
