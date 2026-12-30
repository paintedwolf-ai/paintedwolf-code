package graph

import (
	"cmp"
	"context"
	"errors"
	"path"
	"slices"
	"strings"
	"unicode"

	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
)

// Place is a one-based line and UTF-8 byte column in a file.
type Place struct {
	Path         string
	Line, Column int
}

// Declared is one declaration a name refers to. The range spans the whole
// declaration.
type Declared struct {
	Path, Name, Kind         string
	Start, End, Line, Column int
	// Text is the file the coordinates refer to, held for the caller to read
	// the line without reopening a possibly changed file.
	Text string
}

// Refers returns what the name at a place refers to. It is empty when the
// source does not decide it, and holds several declarations when they share
// the name in one scope.
func (s *Source) Refers(ctx context.Context, at Place) ([]Declared, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ctx, err := s.acquisition(ctx)
	if err != nil {
		return nil, err
	}
	r, err := s.newReach(ctx)
	if err != nil {
		return nil, err
	}
	defer r.release()
	files, err := r.pin(at.Path)
	if err != nil || len(files) != 1 {
		return nil, err
	}
	found, err := s.refers(ctx, r, files[0], at)
	if err == nil {
		err = r.err
	}
	if err == nil {
		err = s.valid(ctx)
	}
	switch {
	case unreadable(err):
		return nil, nil
	case err != nil:
		return nil, err
	}
	return found, nil
}

// unreadable reports a file that gives no syntax. It leaves a question
// undecided and does not fail it.
func unreadable(err error) bool {
	return errors.Is(err, ErrSourceChanged) || errors.Is(err, ErrLimit) || errors.Is(err, errParse) || errors.Is(err, ErrSyntax)
}

func (s *Source) refers(ctx context.Context, r *reach, f File, at Place) ([]Declared, error) {
	provider, ok := providers[f.Lang]
	if !ok || f.Size > MaxFileBytes {
		return nil, nil
	}
	e, err := s.cache.get(ctx, key{s.version, f}, s.parser, s.view, s.transient)
	if err != nil {
		return nil, err
	}
	defer s.cache.unpin(e)
	u := e.data
	i, offset := u.locate(at)
	if i <= 0 || u.fault(i) {
		return nil, nil
	}
	if provider.scope == structural {
		if u.malformed {
			return nil, nil
		}
		return s.linked(ctx, r, u, i)
	}
	if err := s.chargeTo(ctx, &r.releases, demand{"calls": true}.estimate(u)); err != nil {
		return nil, err
	}
	d, err := bindAlone(ctx, u, r.layout)
	if err != nil {
		return nil, err
	}
	var out []Declared
	for _, dec := range d.refersTo(r, i, offset) {
		var text string
		if dec.file == u.file.Path {
			text = u.text
		} else if target := r.docByPath[dec.file]; target != nil {
			text = target.unit.text
		}
		out = append(out, Declared{dec.file, dec.name, dec.kind, dec.node.Start, dec.node.End, dec.node.Line, dec.node.Column, text})
	}
	return out, nil
}

// locate returns the innermost node at a place and its byte offset.
func (u *unit) locate(at Place) (int, int) {
	offset := 0
	for line := 1; line < at.Line; line++ {
		end := strings.IndexByte(u.text[offset:], '\n')
		if end < 0 {
			return -1, 0
		}
		offset += end + 1
	}
	offset += at.Column - 1
	found := -1
	for i, n := range u.nodes {
		if n.Start <= offset && offset < n.End {
			found = i
		}
	}
	return found, offset
}

// nameSeparators end one segment of a qualified name written as one leaf.
const nameSeparators = ".:/\\"

func lastSegment(name string) string {
	name = strings.TrimRight(name, nameSeparators)
	return name[strings.LastIndexAny(name, nameSeparators)+1:]
}

// refersTo binds the name at a node as the calls relation binds a callee.
func (d *document) refersTo(o origins, i, offset int) []decl {
	u := d.unit
	n := u.nodes[i]
	if u.first[i] != 0 {
		return nil
	}
	end := n.End
	if cut := strings.IndexAny(u.text[offset:n.End], nameSeparators); cut >= 0 && strings.TrimLeft(u.text[offset+cut:n.End], nameSeparators+" ") != "" {
		end = offset + cut
	}
	if end == n.End {
		if dec, ok := d.declaredAt(i); ok {
			return []decl{dec}
		}
		if imp, ok := d.importedAt(i, offset); ok {
			return d.importMeaning(o, imp, i)
		}
		if site := d.calledAt(i); site > 0 {
			c := d.callReference(site)
			if c.basis == relation.ReasonConstructorCall && !u.obscures(c.target) {
				c.options, c.basis = d.lookup(site, c.target, &c)
			}
			return d.declared(o, c)
		}
	}
	return d.plainReference(o, i, end)
}

// declared is what a reference binds to, across files where it leads there.
func (d *document) declared(o origins, c callReference) []decl {
	if c.deferred.kind != deferNone {
		c.options, c.basis = bindDeferred(o, func(string, string) {}, d.caller(), c.deferred)
	}
	if len(c.options) > MaxCandidates || namedOnly(c.basis) {
		return nil
	}
	return c.options
}

// declaredAt returns the declaration whose own name is the leaf i.
func (d *document) declaredAt(i int) (decl, bool) {
	u := d.unit
	for a := i; a > 0; a = u.nodes[a].Parent {
		dec, ok := d.decls[a]
		if !ok {
			continue
		}
		root := u.field(a, "name", "declarator")
		if root < 0 {
			root = a
		}
		return dec, u.namedLeaf(root, dec.name, false) == i
	}
	return decl{}, false
}

// namedLeaf returns the first or last leaf below root that spells the last
// segment of name, or -1.
func (u *unit) namedLeaf(root int, name string, last bool) int {
	found, want := -1, lastSegment(name)
	for k := root; want != "" && k < len(u.nodes) && (k == root || u.nodes[k].Parent >= root); k++ {
		if u.first[k] == 0 && lastSegment(u.name(k)) == want {
			found = k
			if !last {
				break
			}
		}
	}
	return found
}

// importedAt returns the import whose name stands at an offset in the leaf i.
func (d *document) importedAt(i, offset int) (imported, bool) {
	name := lastSegment(d.unit.wordAt(i, offset))
	for _, table := range []map[symbol]imported{d.links.imports, d.links.reexports} {
		for key, imp := range table {
			n := d.unit.nodes[imp.node]
			if leaf := d.unit.nodes[i]; leaf.Start < n.Start || leaf.End > n.End {
				continue
			}
			if imp.nameNode == i || name == key.name {
				return imp, true
			}
		}
	}
	return imported{}, false
}

// wordAt is the name of a leaf, or the one at an offset in a leaf that lists
// several, as qw(a b) does.
func (u *unit) wordAt(i, offset int) string {
	n := u.nodes[i]
	before, after := u.text[n.Start:offset], u.text[offset:n.End]
	from, to := strings.LastIndexAny(before, " \t\r\n"), strings.IndexAny(after, " \t\r\n")
	if from < 0 && to < 0 {
		return u.name(i)
	}
	if to < 0 {
		to = len(after)
	}
	return before[from+1:] + after[:to]
}

// importMeaning is the member an import names, or else the module.
func (d *document) importMeaning(o origins, imp imported, i int) []decl {
	if imp.invalid {
		return nil
	}
	module := imp.module
	if imp.name != "" || d.usesModulePaths() {
		var c callReference
		c.options, c.basis = d.lookupImport(imp, i, "", false, &c)
		if found := d.declared(o, c); len(found) > 0 {
			return found
		}
	}
	if imp.name != "" {
		module += "." + imp.name
	}
	find := o.moduleOrigins
	if d.provider.module.declared() {
		find = o.packageOrigins
	}
	if matched, cert, _ := find(d.unit.file.Lang, module, ""); cert == certain && len(matched) == 1 {
		return matched
	}
	return nil
}

// calledAt returns the call whose callee is named by the leaf i, or -1.
func (d *document) calledAt(i int) int {
	u := d.unit
	for a := i; a > 0; a = u.nodes[a].Parent {
		if d.callSite(a) && u.calledName(a) == i {
			return a
		}
		// The arguments of a Dart call follow its callee.
		if next := u.next[a]; u.file.Lang == "dart" && next > 0 && d.callSite(next) && u.calledName(next) == i {
			return next
		}
	}
	return -1
}

func (u *unit) calledName(site int) int {
	if _, member := u.receiver(site); member >= 0 {
		return u.namedLeaf(member, u.name(member), true)
	}
	root := u.callee(site)
	if root > 0 && u.file.Lang == "dart" && u.nodes[site].Kind == "new_expression" {
		// The class follows the prefix of its import.
		for next := u.next[root]; next != 0 && isName(u.nodes[next].Kind); next = u.next[root] {
			root = next
		}
		return u.namedLeaf(root, u.name(root), true)
	}
	if root < 0 {
		root = u.previous(site)
	}
	if root < 0 {
		return -1
	}
	return u.namedLeaf(root, plainName(u.file.Lang, u.target(site)), true)
}

// plainName drops what a language writes around the name of a callee.
func plainName(lang, target string) string {
	switch lang {
	case "c", "cpp":
		if at := strings.LastIndex(target, "->"); at >= 0 {
			target = target[at+len("->"):]
		}
		return strings.TrimPrefix(target, "template ")
	case "julia":
		return withoutArguments(target, '{', '}')
	case "perl":
		return strings.TrimPrefix(target, "&")
	case "typescript", "tsx", "vue":
		return strings.TrimSuffix(target, "!")
	}
	return target
}

// plainReference binds a name used other than as a callee, together with the
// qualifier written before it.
func (d *document) plainReference(o origins, i, end int) []decl {
	u := d.unit
	if !u.freeName(i) {
		return nil
	}
	start := u.nodes[i].Start
	for p := u.nodes[i].Parent; p > 0; p = u.nodes[p].Parent {
		at := u.nodes[p].Start
		if at < start && !u.qualifier(u.text[at:start]) {
			break
		}
		start = at
	}
	before := strings.TrimSpace(u.text[max(0, start-64):start])
	for _, access := range []string{".", "::", "->", "\\"} {
		if strings.HasSuffix(before, access) {
			return nil
		}
	}
	target := strings.ReplaceAll(u.text[start:end], "::", ".")
	if u.obscures(target) {
		return nil
	}
	qualified := strings.ContainsAny(target, nameSeparators)
	if qualified {
		head := slices.IndexFunc(u.nodes, func(n Node) bool { return n.Start == start && n.End < end })
		for head >= 0 && u.first[head] != 0 {
			head = u.first[head]
		}
		if head >= 0 && d.dynamicReceiver(i, head) {
			return nil
		}
	}
	c := callReference{target: target}
	c.options, c.basis = d.lookup(i, target, &c)
	found := d.declared(o, c)
	if len(found) == 0 && !qualified {
		if imp, ok := d.importInScope(i, target); ok {
			return d.importMeaning(o, imp, i)
		}
	}
	return found
}

// qualifier reports text that is only names, each followed by a separator.
func (u *unit) qualifier(text string) bool {
	separators, letters := ".:", "_$"
	if u.file.Lang == "clojure" {
		separators, letters = "./", "_-*?!"
	}
	return strings.ContainsAny(text[len(text)-1:], separators) && !strings.ContainsFunc(text, func(c rune) bool {
		return !unicode.IsLetter(c) && !unicode.IsDigit(c) && !strings.ContainsRune(separators+letters, c)
	})
}

// freeName reports a leaf that can name something in scope. Text, keys and
// members of a type do not.
func (u *unit) freeName(i int) bool {
	kind := u.nodes[i].Kind
	if !strings.Contains(kind, "identifier") && !has("name constant sym_name symbol value_name module_name alias className predicateName variable", kind) ||
		has("property_identifier field_identifier statement_identifier shorthand_property_identifier_pattern", kind) {
		return false
	}
	child := i
	for range 2 {
		p := u.nodes[child].Parent
		if p <= 0 {
			return true
		}
		if has("key label attribute", u.nodes[child].Field) || strings.Contains(u.nodes[p].Kind, "enum") ||
			u.first[p] == child && u.next[child] != 0 && has("pair keyword_argument named_argument keyed_element field_initializer", u.nodes[p].Kind) {
			return false
		}
		child = p
	}
	return true
}

func bindAlone(ctx context.Context, u *unit, layout sourceLayout) (*document, error) {
	a := newAnalysis(rows{}, demand{})
	a.layout = layout
	if err := a.index(ctx, "", u); err != nil {
		return nil, err
	}
	a.alone = true
	d := a.docs[0]
	if d.unit.file.Lang == "go" {
		d.packageName, _, _ = extractDocNamespaces(d)
	}
	for i := range u.nodes {
		if u.fault(i) {
			continue
		}
		formImport(d, i)
		loadImport(d, i)
		d.slots(i)
	}
	d.finalizeExports()
	return d, nil
}

func (d *document) importInScope(i int, name string) (imported, bool) {
	for f := range d.frames(i) {
		k := symbol{f.owner, name}
		if d.pyWrites[k] || f.shadowed(name, i) || len(f.declared(name)) > 0 {
			return imported{}, false
		}
		if imp, ok := f.imported(name); ok {
			return imp, true
		}
	}
	return imported{}, false
}

// linked answers for a document language, whose references join it to files
// beside it or files it imports.
func (s *Source) linked(ctx context.Context, r *reach, u *unit, i int) ([]Declared, error) {
	files, err := r.pin(append(r.linkedPaths(u), u.file.Path)...)
	if err != nil {
		return nil, err
	}
	a := newAnalysis(rows{}, demand{"refs": true})
	a.layout = r.layout
	for _, f := range files {
		e, err := s.cache.get(ctx, key{s.version, f}, s.parser, s.view, s.transient)
		if unreadable(err) {
			a.omit(f, "unreadable")
			continue
		}
		if err != nil {
			return nil, err
		}
		defer s.cache.unpin(e)
		if err := s.chargeTo(ctx, &r.releases, a.request.estimate(e.data)); err != nil {
			return nil, err
		}
		if err := a.index(ctx, r.root, e.data); err != nil {
			return nil, err
		}
	}
	d := a.docByPath[u.file.Path]
	if d == nil {
		return nil, nil
	}
	indexStructures(a.docs).resolve(d)
	for j := i; j > 0; j = u.nodes[j].Parent {
		for _, row := range a.rows["refs"] {
			if row[0] == d.ids[j] && row[2] != nil {
				return a.declaredNode(row[2]), nil
			}
		}
	}
	if dec, ok := d.declaredAt(i); ok {
		return a.declaredNode(dec.id), nil
	}
	return nil, nil
}

func (r *reach) linkedPaths(u *unit) []string {
	var paths []string
	switch u.file.Lang {
	case "hcl":
		for _, f := range r.inventory {
			if f.Lang == "hcl" && f.Path != u.file.Path && path.Dir(f.Path) == path.Dir(u.file.Path) {
				paths = append(paths, f.Path)
			}
		}
	case "proto":
		for i, n := range u.nodes {
			if name := u.name(u.field(i, "path")); n.Kind == "import" && name != u.file.Path {
				paths = append(paths, name)
			}
		}
	}
	return paths
}

func (a *analysis) declaredNode(id any) []Declared {
	for _, d := range a.docs {
		for i, n := range d.unit.nodes {
			if d.ids[i] == id {
				name := cmp.Or(d.names[i], d.unit.name(i))
				return []Declared{{d.unit.file.Path, name, d.definitions[i].kind, n.Start, n.End, n.Line, n.Column, d.unit.text}}
			}
		}
	}
	return nil
}
