package graph

import (
	"context"
	"iter"
	"path"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/callform"
)

// OpenReasons lists every reason a place can be open for.
var OpenReasons = []OpenReason{OpenCall, OpenValue, OpenMember, OpenImport, OpenText, OpenMacro, OpenLost, OpenContainer, OpenComputed, OpenLanguage, OpenAttribute, OpenUnread}

// OpenReason says why a place may lead to a call that is not followed.
type OpenReason string

const (
	// OpenCall is a call by the name that is not bound to one declaration.
	OpenCall OpenReason = "unfollowed_call"
	// OpenValue is a use of the function without calling it.
	OpenValue OpenReason = "handed_on"
	// OpenMember is the name as a member of something not known.
	OpenMember OpenReason = "member"
	// OpenImport is an import of the name that is not followed.
	OpenImport OpenReason = "import"
	// OpenText is the name in text that is not read as code: a string, the
	// body of a C macro or a comment that directs a tool.
	OpenText OpenReason = "text"
	// OpenMacro is the name among the arguments or in the body of a macro.
	OpenMacro OpenReason = "macro_text"
	// OpenLost is the name in text that a syntax error hides.
	OpenLost OpenReason = "syntax_error"
	// OpenContainer is the module of the function used as a value.
	OpenContainer OpenReason = "module_handed_on"
	// OpenComputed is a member chosen at run time, which reaches any method.
	OpenComputed OpenReason = "computed_member"
	// OpenLanguage is a declaration that the language or a tool calls itself.
	OpenLanguage OpenReason = "called_by_language"
	// OpenAttribute is a decorator or attribute that receives the function.
	OpenAttribute OpenReason = "decorated"
	// OpenUnread is a file that was not read.
	OpenUnread OpenReason = "unread_file"
)

// Place is one position in a file. Line is zero for a file as a whole.
type Place struct {
	Path         string
	Line, Column int
	Reason       OpenReason
}

// Places answers who calls one declaration. Callers are the calls proven to
// run it. Open are the places that may lead to another call. Without open
// places the callers are all there are.
type Places struct{ Callers, Open []Place }

// LoadPlaces looks at every place of the inventory that says the name of a
// declaration, or a name it can be reached under. A place counts as open
// unless it is proven harmless.
func (s *Source) LoadPlaces(ctx context.Context, definitionID string) (Places, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ctx, err := s.acquisition(ctx)
	if err != nil {
		return Places{}, err
	}
	if err := s.list(ctx); err != nil {
		return Places{}, err
	}
	if err := s.analyze(ctx, closure([]string{"calls"}), "", nil); err != nil {
		return Places{}, err
	}
	a := s.live
	for _, d := range a.docs {
		for i, dec := range d.decls {
			if i != 0 && dec.id == definitionID {
				q := newPlaceSearch(a, d, i)
				if err := q.run(ctx); err != nil {
					return Places{}, err
				}
				return q.out, s.valid(ctx)
			}
		}
	}
	return Places{}, ErrRevoked
}

// spelling is one name the declaration can be reached under. Within is the
// only file that uses it, or empty for a name every file can use.
type spelling struct{ name, within string }

type placeSearch struct {
	a         *analysis
	doc       *document
	target    int
	dec       decl
	method    bool
	module    map[string]bool // words that can name the module of the target
	dirs      map[string]bool // directory and file names of the project
	spellings []spelling
	said      map[spelling]bool
	handles   []spelling // names bound to a module that can hold the target
	held      map[spelling]bool
	seen      map[Place]bool
	out       Places
}

func newPlaceSearch(a *analysis, d *document, i int) *placeSearch {
	q := &placeSearch{a: a, doc: d, target: i, dec: d.decls[i], module: map[string]bool{}, dirs: map[string]bool{}, said: map[spelling]bool{}, held: map[spelling]bool{}, seen: map[Place]bool{}}
	owner := d.definitions[d.owner[i]]
	q.method = owner.index != 0 && owner.kind == "class" && d.unit.nodes[owner.index].Kind != "mod_item" || has("method_declaration method_definition", d.unit.nodes[i].Kind)
	for word := range pathWords(d.unit.file.Path) {
		q.module[word] = true
	}
	if d.packageName != "" {
		q.module[d.packageName] = true
	}
	for _, other := range a.docs {
		for word := range pathWords(other.unit.file.Path) {
			q.dirs[word] = true
		}
	}
	q.say(spelling{name: q.dec.name})
	return q
}

// pathWords yields the directories of a file and its name without suffixes.
func pathWords(file string) iter.Seq[string] {
	return func(yield func(string) bool) {
		for part := range strings.SplitSeq(file, "/") {
			name, _, _ := strings.Cut(part, ".")
			if name != "" && !has("__init__ index mod lib main", name) && !yield(name) {
				return
			}
		}
	}
}

func (q *placeSearch) say(name spelling) {
	if name.name != "" && !q.said[name] {
		q.said[name] = true
		q.spellings = append(q.spellings, name)
	}
}

func (q *placeSearch) hold(name spelling) {
	if name.name != "" && !q.held[name] {
		q.held[name] = true
		q.handles = append(q.handles, name)
	}
}

func (q *placeSearch) run(ctx context.Context) error {
	for _, o := range q.a.omissions {
		if q.a.docByPath[o.file.Path] == nil {
			q.open(Place{Path: o.file.Path, Reason: OpenUnread})
		}
	}
	q.declaration()
	// A name found on the way, such as an alias, is searched for as well.
	for k := 0; k < len(q.spellings); k++ {
		name := q.spellings[k]
		for _, d := range q.a.docs {
			if err := ctx.Err(); err != nil {
				return err
			}
			if name.within != "" && name.within != d.unit.file.Path {
				continue
			}
			for start := range wordStarts(d.unit.text, name.name) {
				q.classify(d, start, name.name)
			}
		}
	}
	if q.method {
		q.computedMembers()
	} else if has("python "+webLanguages, q.doc.unit.file.Lang) {
		q.containers()
	}
	order := func(x, y Place) int {
		if c := strings.Compare(x.Path, y.Path); c != 0 {
			return c
		}
		if x.Line != y.Line {
			return x.Line - y.Line
		}
		return x.Column - y.Column
	}
	slices.SortFunc(q.out.Callers, order)
	slices.SortFunc(q.out.Open, order)
	return nil
}

func (q *placeSearch) open(p Place) {
	if !q.seen[p] {
		q.seen[p] = true
		q.out.Open = append(q.out.Open, p)
	}
}

func (q *placeSearch) openAt(d *document, start int, reason OpenReason) {
	q.open(d.unit.place(start, reason))
}

func (u *unit) place(start int, reason OpenReason) Place {
	line := strings.LastIndexByte(u.text[:start], '\n')
	return Place{Path: u.file.Path, Line: strings.Count(u.text[:start], "\n") + 1, Column: start - line, Reason: reason}
}

// wordStarts yields where a text has a name as a whole word.
func wordStarts(text, name string) iter.Seq[int] {
	return func(yield func(int) bool) {
		for from := 0; ; {
			at := strings.Index(text[from:], name)
			if at < 0 {
				return
			}
			at += from
			from = at + len(name)
			before, after := strings.ToValidUTF8(text[max(0, at-4):at], "."), strings.ToValidUTF8(text[from:min(len(text), from+4)], ".")
			if last := []rune(before); len(last) > 0 && wordRune(last[len(last)-1]) {
				continue
			}
			if first := []rune(after); len(first) > 0 && wordRune(first[0]) {
				continue
			}
			if !yield(at) {
				return
			}
		}
	}
}

// at is the smallest node over a byte range.
func (u *unit) at(start, end int) int {
	i := 0
	for {
		next := 0
		for c := u.first[i]; c != 0; c = u.next[c] {
			if u.nodes[c].Start <= start && end <= u.nodes[c].End {
				next = c
				break
			}
		}
		if next == 0 {
			return i
		}
		i = next
	}
}

func (u *unit) commentAt(start int) (string, bool) {
	k, ok := slices.BinarySearchFunc(u.comments, start, func(c CommentSpan, at int) int {
		switch {
		case c.End <= at:
			return -1
		case c.Start > at:
			return 1
		}
		return 0
	})
	if !ok {
		return "", false
	}
	return u.text[u.comments[k].Start:u.comments[k].End], true
}

// directs reports a comment that a tool reads as code.
func (u *unit) directs(comment string) bool {
	if u.file.Lang != "go" {
		return false
	}
	return strings.HasPrefix(comment, "//go:linkname") || strings.HasPrefix(comment, "//export") || strings.HasPrefix(comment, "//go:cgo") || strings.Contains(u.text, `import "C"`)
}

// classify opens the place of one word unless it is proven harmless.
func (q *placeSearch) classify(d *document, start int, name string) {
	u := d.unit
	if comment, ok := u.commentAt(start); ok {
		if u.directs(comment) {
			q.openAt(d, start, OpenText)
		}
		return
	}
	i := u.at(start, start+len(name))
	if u.importPath(i) {
		return
	}
	if u.unread(i) {
		q.openAt(d, start, OpenLost)
		return
	}
	if u.first[i] != 0 || strings.TrimPrefix(u.raw(i), "r#") != name || strings.Contains(u.nodes[i].Kind, "string") {
		q.openAt(d, start, OpenText)
		return
	}
	if !q.related(d) {
		q.foreign(d, i)
		return
	}
	if u.ancestor(i, "token_tree macro_definition macro_rules") > 0 {
		if q.declares(d, i) {
			return
		}
		q.openAt(d, start, OpenMacro)
		return
	}
	if q.declares(d, i) || q.isLabel(d, i) {
		return
	}
	if site := d.calledFrom(i); site > 0 {
		q.call(d, i, site)
		return
	}
	if stmt := u.ancestor(i, "import_from_statement import_statement export_statement use_declaration import_declaration"); stmt > 0 && (u.nodes[stmt].Kind != "export_statement" || u.ancestor(i, "export_specifier namespace_export") > stmt) {
		q.imported(d, i, stmt)
		return
	}
	if member, root := u.memberOf(i); member > 0 {
		if !q.reaches(d, i, root) {
			return
		}
		// A module that can hold the function hands on the function itself.
		reason := OpenValue
		if q.method {
			reason = OpenMember
		}
		q.openAt(d, start, reason)
		return
	}
	if q.nearest(d, i, name) != bindsOther {
		q.openAt(d, start, OpenValue)
	}
}

// importPath reports the path of an import, whose names are looked at one by one.
func (u *unit) importPath(i int) bool {
	for p := i; p > 0; p = u.nodes[p].Parent {
		n := u.nodes[p]
		switch u.nodes[n.Parent].Kind {
		case "import_statement", "export_statement":
			return n.Field == "source"
		case "import_from_statement":
			return n.Field == "module_name"
		case "import_spec":
			return n.Field == "path"
		}
	}
	return false
}

const webLanguages = "javascript typescript vue"

// related reports a file that can name the target in its own code.
func (q *placeSearch) related(d *document) bool {
	from, in := q.doc.unit.file.Lang, d.unit.file.Lang
	return from == in || has(webLanguages, from) && has(webLanguages, in)
}

// foreign looks at a word in another language. Its code can name only a C
// function, and the text of a document can name any function for a tool.
func (q *placeSearch) foreign(d *document, i int) {
	start := d.unit.nodes[i].Start
	switch {
	case d.provider.scope == structural:
		q.openAt(d, start, OpenText)
	case q.doc.unit.file.Lang != "c" || q.declares(d, i):
	case d.calledFrom(i) > 0:
		q.openAt(d, start, OpenCall)
	default:
		q.openAt(d, start, OpenValue)
	}
}

// stands reports a declaration without a body, which can stand for the target.
func stands(n Node) bool {
	return has("declaration function_declarator init_declarator function_signature function_signature_item method_signature abstract_method_signature method_spec method_elem", n.Kind)
}

// declares reports the word that a declaration gives its name with.
func (q *placeSearch) declares(d *document, i int) bool {
	u := d.unit
	name := strings.TrimPrefix(u.raw(i), "r#")
	for p := i; p > 0; p = u.nodes[p].Parent {
		if dec, ok := d.decls[p]; ok && dec.name == name {
			for start := range wordStarts(u.raw(p), name) {
				return u.nodes[p].Start+start == u.nodes[i].Start
			}
		}
		// A prototype or signature declares the name without a body.
		kind := u.nodes[p].Kind
		if has("function_signature method_signature abstract_method_signature function_signature_item method_elem method_spec trait_function", kind) {
			return u.field(p, "name") == i
		}
		if kind == "function_declarator" && p != i {
			return u.field(p, "declarator") == i
		}
	}
	return false
}

// isLabel reports a word that the grammar reads as the name of a type, a
// field, a key, a jump label or a keyword argument. None of these is a function.
func (q *placeSearch) isLabel(d *document, i int) bool {
	u := d.unit
	n := u.nodes[i]
	// The key of a Go literal is a field, because a function is no map key.
	key := i
	if u.nodes[n.Parent].Kind == "literal_element" {
		key = n.Parent
	}
	if element := u.nodes[key].Parent; element > 0 && u.nodes[element].Kind == "keyed_element" && u.first[element] == key && u.next[key] != 0 {
		return !q.method
	}
	if has("type_identifier statement_identifier label_name", n.Kind) {
		return true
	}
	if n.Field == "name" && u.nodes[n.Parent].Kind == "keyword_argument" {
		return true
	}
	if q.method {
		return false
	}
	switch u.nodes[n.Parent].Kind {
	case "pair", "field_definition", "public_field_definition", "property_signature", "field_declaration", "field_initializer", "field_designator", "method_definition":
		return has("property_identifier field_identifier private_property_identifier", n.Kind) && u.first[n.Parent] == i
	}
	return n.Kind == "field_identifier" && u.nodes[n.Parent].Kind != "selector_expression" && u.nodes[n.Parent].Kind != "field_expression"
}

// calledFrom is the call whose callee ends in a word, or zero.
func (d *document) calledFrom(i int) int {
	for p := d.unit.nodes[i].Parent; p > 0; p = d.unit.nodes[p].Parent {
		if d.callSite(p) && d.unit.calledNode(p) == i {
			return p
		}
		if d.unit.nodes[p].End != d.unit.nodes[i].End && !has("generic_function template_function index_expression", d.unit.nodes[p].Kind) {
			return 0
		}
	}
	return 0
}

func (q *placeSearch) call(d *document, i, site int) {
	ref := d.callReference(site)
	options, basis := ref.options, ref.basis
	if ref.deferred.kind != deferNone {
		options, basis = bindDeferred(d.analysis.origins, func(string, string) {}, d.module, ref.deferred)
	}
	start := d.unit.nodes[i].Start
	if proven(options, basis) && (options[0].id == q.dec.id || !stands(options[0].node)) {
		if options[0].id == q.dec.id {
			if p := d.unit.place(start, ""); !q.seen[p] {
				q.seen[p] = true
				q.out.Callers = append(q.out.Callers, p)
			}
		}
		return
	}
	if d.runs(site) != q.dec.kind && callform.Apart(d.unit.file.Lang, d.runs(site)) {
		return
	}
	if member, root := d.unit.memberOf(i); member > 0 {
		if q.reaches(d, i, root) {
			q.openAt(d, start, OpenCall)
		}
		return
	}
	if q.nearest(d, i, strings.TrimPrefix(d.unit.raw(i), "r#")) != bindsOther {
		q.openAt(d, start, OpenCall)
	}
}

// memberOf is the member expression that a word selects from and the
// expression it selects from, or zero.
func (u *unit) memberOf(i int) (member, receiver int) {
	p := u.nodes[i].Parent
	if p <= 0 || u.first[p] == i || !has("attribute member_expression selector_expression field_expression scoped_identifier scoped_type_identifier", u.nodes[p].Kind) {
		return 0, 0
	}
	return p, u.first[p]
}

// reaches reports whether a member of an expression can be the target. A value
// has a function as its member only if something says the function's name or
// hands on its module, and both are places of their own.
func (q *placeSearch) reaches(d *document, i, root int) bool {
	if q.method {
		return true
	}
	u := d.unit
	lang := u.file.Lang
	if lang == "c" || u.nodes[u.nodes[i].Parent].Kind == "field_expression" {
		return false
	}
	for u.first[root] != 0 {
		if !has("attribute member_expression selector_expression scoped_identifier", u.nodes[root].Kind) {
			return has("scoped_type_identifier bracketed_type generic_type", u.nodes[root].Kind)
		}
		root = u.first[root]
	}
	if !has("identifier package_identifier", u.nodes[root].Kind) {
		return has("crate self super", u.raw(root)) && has("rust cairo", lang)
	}
	name := u.raw(root)
	if has("window globalThis global self module exports", name) && has(webLanguages, lang) {
		return true
	}
	if imp, ok := d.importAt(root, name); ok {
		return q.brings(d, imp) != bindsOther
	}
	switch q.nearest(d, root, name) {
	case bindsOther:
		return false
	case bindsNothing:
		return has("rust cairo", lang) && !has("std core alloc", name) || lang == "go" && q.module[name]
	}
	return true
}

type binds uint8

const (
	bindsOther   binds = iota // proven to be something else
	bindsNothing              // no declaration in sight
	bindsTarget               // the target, or not known
)

func (d *document) importAt(i int, name string) (imported, bool) {
	for owner := d.owner[i]; ; owner = d.owner[owner] {
		if imp, ok := d.imports[symbol{owner, name}]; ok {
			return imp, true
		}
		if owner == 0 {
			return imported{}, false
		}
	}
}

// nearest finds what a bare name means at a node.
func (q *placeSearch) nearest(d *document, i int, name string) binds {
	lang := d.unit.file.Lang
	for owner := d.owner[i]; ; owner = d.owner[owner] {
		if lang == "python" && owner != d.owner[i] && d.definitions[owner].kind == "class" {
			continue
		}
		k := symbol{owner, name}
		for _, b := range d.symbols[k] {
			if d == q.doc && b.index == q.target {
				return bindsTarget
			}
		}
		if imp, ok := d.imports[k]; ok {
			if len(d.symbols[k]) > 0 {
				return bindsTarget
			}
			return q.brings(d, imp)
		}
		if list := d.symbols[k]; len(list) > 0 {
			here := slices.DeleteFunc(slices.Clone(list), func(b binding) bool { return !d.unit.inBlockOf(b.index, i) })
			if slices.ContainsFunc(here, func(b binding) bool { return stands(d.unit.nodes[b.index]) }) {
				return bindsTarget
			}
			if len(here) > 0 {
				return bindsOther
			}
		}
		for _, m := range d.masks[k] {
			if d.masksAt(m, i) {
				return bindsOther
			}
		}
		if owner == 0 {
			break
		}
	}
	if q.sees(d) {
		return bindsTarget
	}
	return bindsOther
}

const blocks = "block statement_block compound_statement for_statement if_statement for_in_statement switch_statement expression_switch_statement function_body program source_file translation_unit"

// inBlockOf reports whether a node is in the innermost block of a declaration.
// Python has no block scope.
func (u *unit) inBlockOf(declaration, i int) bool {
	if declaration == 0 || u.file.Lang == "python" {
		return true
	}
	block := u.ancestor(u.nodes[declaration].Parent, blocks)
	return block <= 0 || u.within(i, block)
}

func (u *unit) within(i, outer int) bool {
	return u.nodes[outer].Start <= u.nodes[i].Start && u.nodes[i].End <= u.nodes[outer].End
}

// masksAt reports whether a local variable or parameter is what its name means
// at a node.
func (d *document) masksAt(m, i int) bool {
	u := d.unit
	if m == i || u.field(m, "name", "pattern", "declarator") == i || u.first[m] != 0 && u.within(i, m) && u.field(m, "value", "right") < 0 {
		return true
	}
	if params := u.ancestor(m, "parameters formal_parameters parameter_list lambda_parameters"); params > 0 {
		return u.nodes[i].Start >= u.nodes[params].End && u.nodes[i].End <= u.nodes[u.nodes[params].Parent].End
	}
	if u.file.Lang == "python" {
		if clause := u.ancestor(m, "for_in_clause"); clause > 0 {
			return u.within(i, u.nodes[clause].Parent) && !u.within(i, clause)
		}
		return d.owner[m] == d.owner[i] || d.owner[m] != 0
	}
	stmt := u.ancestor(m, "short_var_declaration variable_declarator let_declaration var_spec")
	if stmt < 0 {
		return false
	}
	if u.nodes[i].Start < u.nodes[stmt].End {
		return false
	}
	block := u.ancestor(stmt, blocks)
	return block >= 0 && u.within(i, block)
}

// sees reports whether a name that a file does not declare can still be the
// target there.
func (q *placeSearch) sees(d *document) bool {
	if d == q.doc {
		return true
	}
	from, in := q.doc.unit, d.unit
	if q.method {
		return false
	}
	switch in.file.Lang {
	case "go":
		if from.file.Lang == "go" && path.Dir(from.file.Path) == path.Dir(in.file.Path) {
			return true
		}
		_, dot := d.imports[symbol{0, "."}]
		return dot
	case "python":
		return from.file.Lang == "python" && slices.ContainsFunc(in.nodes, func(n Node) bool { return n.Kind == "wildcard_import" })
	case "javascript", "typescript", "vue":
		return !from.isJSModule()
	case "rust", "cairo":
		return slices.ContainsFunc(in.nodes, func(n Node) bool { return n.Kind == "use_wildcard" })
	case "c":
		if !from.hasStorage(q.target, "static") || strings.HasSuffix(from.file.Path, ".h") {
			return true
		}
		return slices.ContainsFunc(q.a.docs, func(o *document) bool {
			for start := range wordStarts(o.unit.text, path.Base(from.file.Path)) {
				if o.unit.ancestor(o.unit.at(start, start+1), "preproc_include") > 0 || o.unit.nodes[o.unit.at(start, start+1)].Kind == "preproc_include" {
					return true
				}
			}
			return false
		})
	}
	return true
}

func (u *unit) hasStorage(i int, word string) bool {
	for c := u.first[i]; c != 0; c = u.next[c] {
		if u.nodes[c].Kind == "storage_class_specifier" && u.raw(c) == word {
			return true
		}
	}
	return false
}

// brings reports whether an import can bind the target or a module that holds it.
func (q *placeSearch) brings(d *document, imp imported) binds {
	first, _, _ := strings.Cut(imp.module, ".")
	last := lastSegment(imp.module)
	switch d.unit.file.Lang {
	case "python":
		for part := range strings.SplitSeq(imp.module+"."+imp.name, ".") {
			if q.dirs[part] {
				return bindsTarget
			}
		}
		if imp.module == "" {
			return bindsTarget
		}
		return bindsOther
	case "go":
		dir := path.Dir(q.doc.unit.file.Path)
		if dir == "." || last == path.Base(dir) || last == q.doc.packageName || len(last) > 1 && last[0] == 'v' && strings.Trim(last[1:], "0123456789") == "" {
			return bindsTarget
		}
		return bindsOther
	case "rust", "cairo":
		if has("std core alloc", first) {
			return bindsOther
		}
	case "javascript", "typescript", "vue":
		if strings.HasPrefix(imp.module, "node:") {
			return bindsOther
		}
		// A module of the project that declares the name itself is not the target.
		if len(imp.origins) == 1 && imp.name != "" && imp.origins[0].file != q.dec.file {
			if from := q.a.docByPath[imp.origins[0].file]; from != nil && len(from.symbols[symbol{0, imp.name}]) > 0 && len(from.reexports) == 0 {
				return bindsOther
			}
		}
	}
	return bindsTarget
}

// imported looks at a word of an import or export list. An import that is
// followed adds the name it binds.
func (q *placeSearch) imported(d *document, i, stmt int) {
	u := d.unit
	start := u.nodes[i].Start
	if u.nodes[stmt].Kind == "export_statement" {
		spec := u.ancestor(i, "export_specifier namespace_export")
		alias := u.name(u.field(spec, "alias"))
		switch {
		case u.nodes[i].Field == "alias":
			return
		case alias == "default" || u.nodes[spec].Kind == "namespace_export":
			q.openAt(d, start, OpenValue)
			return
		case u.field(stmt, "source") < 0 && q.nearest(d, i, u.raw(i)) == bindsOther:
			return
		case alias != "":
			q.say(spelling{name: alias})
		}
		return
	}
	for k, imp := range d.imports {
		n := u.nodes[imp.node]
		if start < n.Start || start >= n.End {
			continue
		}
		if imp.name != "" && imp.name != u.raw(i) {
			return
		}
		if imp.invalid {
			q.openAt(d, start, OpenImport)
			return
		}
		if q.brings(d, imp) == bindsOther {
			return
		}
		if k.name != u.raw(i) {
			// The alias stands for the target in this file, and other files
			// can import it from here.
			q.say(spelling{name: k.name})
		} else if len(imp.origins) != 1 {
			q.openAt(d, start, OpenImport)
		}
		return
	}
	if q.nearest(d, i, u.raw(i)) != bindsOther || !q.method {
		q.openAt(d, start, OpenImport)
	}
}

// declaration opens a function that is called without being named.
func (q *placeSearch) declaration() {
	u, name := q.doc.unit, q.dec.name
	start := u.nodes[q.target].Start
	p := u.nodes[q.target].Parent
	switch u.file.Lang {
	case "python":
		if strings.HasPrefix(name, "__") && strings.HasSuffix(name, "__") {
			q.openAt(q.doc, start, OpenLanguage)
		}
		if p > 0 && u.nodes[p].Kind == "decorated_definition" {
			q.openAt(q.doc, u.nodes[p].Start, OpenAttribute)
		}
	case "javascript", "typescript", "vue":
		raw := u.raw(q.target)
		if has("toString valueOf toJSON then constructor", name) || strings.HasPrefix(name, "[") || strings.HasPrefix(raw, "get ") || strings.HasPrefix(raw, "set ") {
			q.openAt(q.doc, start, OpenLanguage)
		}
		if p > 0 && u.nodes[p].Kind == "export_statement" && strings.HasPrefix(u.raw(p), "export default") {
			q.openAt(q.doc, u.nodes[p].Start, OpenValue)
		}
		for _, near := range []int{u.previous(q.target), u.first[q.target]} {
			if near > 0 && u.nodes[near].Kind == "decorator" {
				q.openAt(q.doc, u.nodes[near].Start, OpenAttribute)
			}
		}
	case "go":
		test := strings.HasSuffix(u.file.Path, "_test.go") && (strings.HasPrefix(name, "Test") || strings.HasPrefix(name, "Benchmark") || strings.HasPrefix(name, "Example") || strings.HasPrefix(name, "Fuzz"))
		if has("init main", name) && !q.method || test || q.method && has("String Error GoString Format", name) {
			q.openAt(q.doc, start, OpenLanguage)
		}
	case "c":
		if name == "main" {
			q.openAt(q.doc, start, OpenLanguage)
		}
		if strings.Contains(u.header(q.target), "__attribute__") {
			q.openAt(q.doc, start, OpenAttribute)
		}
	case "rust", "cairo":
		if name == "main" && !q.method {
			q.openAt(q.doc, start, OpenLanguage)
		}
		if impl := u.ancestor(q.target, "impl_item"); impl > 0 && u.field(impl, "trait") > 0 {
			q.openAt(q.doc, start, OpenLanguage)
		}
		for prev := u.previous(q.target); prev > 0 && u.nodes[prev].Kind == "attribute_item"; prev = u.previous(prev) {
			words := strings.FieldsFunc(u.raw(prev), func(r rune) bool { return !wordRune(r) })
			if len(words) > 0 && !has("inline allow warn deny expect must_use doc cfg deprecated cold track_caller target_feature", words[0]) {
				q.openAt(q.doc, u.nodes[prev].Start, OpenAttribute)
			}
		}
	}
}

// computedMembers opens the members chosen at run time.
func (q *placeSearch) computedMembers() {
	for _, d := range q.a.docs {
		u := d.unit
		if !q.related(d) {
			continue
		}
		for i, n := range u.nodes {
			if u.unread(i) || !d.provider.call(n.Kind) {
				continue
			}
			callee := u.callee(i)
			for callee > 0 && u.nodes[callee].Kind == "parenthesized_expression" {
				callee = u.first[callee]
			}
			if callee <= 0 {
				continue
			}
			computed := false
			switch u.file.Lang {
			case "javascript", "typescript", "vue":
				key := u.field(callee, "index")
				computed = u.nodes[callee].Kind == "subscript_expression" && key > 0 && !has("number string", u.nodes[key].Kind)
			case "python":
				args := u.args(i)
				computed = has("getattr operator.methodcaller methodcaller inspect.getmembers vars", u.raw(callee)) && (len(args) < 2 || u.nodes[args[1]].Kind != "string")
			case "go":
				_, name := u.receiverOf(callee)
				args := u.args(i)
				computed = name > 0 && (u.raw(name) == "MethodByName" && len(args) > 0 && !has("interpreted_string_literal raw_string_literal", u.nodes[args[0]].Kind) || u.raw(name) == "Method" && strings.Contains(u.text, `"reflect"`))
			}
			if computed {
				q.openAt(d, n.Start, OpenComputed)
			}
		}
	}
}

// containers opens the places where a module that holds the target is used as
// a value. Its members can then be called without a word about them.
func (q *placeSearch) containers() {
	for _, d := range q.a.docs {
		if !q.related(d) {
			continue
		}
		within := d == q.doc
		for k, imp := range d.imports {
			if q.holds(d, imp) {
				name, _, _ := strings.Cut(k.name, ".")
				q.hold(spelling{name, d.unit.file.Path})
				within = true
			} else if q.said[spelling{name: k.name}] {
				within = true
			}
		}
		if within {
			q.scopes(d)
		}
		q.modulePaths(d)
	}
	for _, h := range q.handles {
		d := q.a.docByPath[h.within]
		for start := range wordStarts(d.unit.text, h.name) {
			q.handle(d, start, h.name)
		}
	}
}

// holds reports an import of the module of the target or of a package over it.
func (q *placeSearch) holds(d *document, imp imported) bool {
	last := imp.name
	if last == "" {
		last = lastSegment(imp.module)
		if d.unit.file.Lang != "python" {
			last, _, _ = strings.Cut(strings.TrimSuffix(imp.module, "/index")[strings.LastIndexByte(strings.TrimSuffix(imp.module, "/index"), '/')+1:], ".")
			// A relative path such as ".." names a directory over the file.
			if last == "" {
				return true
			}
		}
	} else if d.unit.file.Lang != "python" {
		return false
	}
	return q.module[last] && q.brings(d, imp) != bindsOther
}

// scopes opens the words that stand for every name of a file.
func (q *placeSearch) scopes(d *document) {
	words := "globals locals vars __dict__ eval exec modules getmembers"
	if d.unit.file.Lang != "python" {
		words = "eval"
	}
	for word := range strings.FieldsSeq(words) {
		for start := range wordStarts(d.unit.text, word) {
			i := d.unit.at(start, start+len(word))
			member, _ := d.unit.memberOf(i)
			if has("modules __dict__ getmembers", word) && member == 0 {
				continue
			}
			if _, comment := d.unit.commentAt(start); !comment && d.unit.nodes[i].Kind == "identifier" {
				q.openAt(d, start, OpenContainer)
			}
		}
	}
}

// modulePaths opens the strings that name a module of the target, except those
// of an import whose names are known.
func (q *placeSearch) modulePaths(d *document) {
	u := d.unit
	python := u.file.Lang == "python"
	for i, n := range u.nodes {
		if n.Kind != "string" || u.unread(i) {
			continue
		}
		text := u.name(i)
		if text == "" || strings.ContainsAny(text, " \t\n{}$%()<>,;") {
			continue
		}
		text = strings.TrimSuffix(strings.TrimRight(text, "/"), "/index")
		last := text[strings.LastIndexAny(text, "/")+1:]
		if python {
			last = lastSegment(text)
			for part := range strings.SplitSeq(text, ".") {
				if part != "" && !q.dirs[part] {
					last = ""
				}
			}
		} else {
			last, _, _ = strings.Cut(last, ".")
		}
		if n.Field == "source" {
			if clause := u.ancestor(i, "import_statement export_statement"); clause > 0 && q.module[last] {
				q.clause(d, clause)
			}
			continue
		}
		if last != "" && last == q.stem() && (python || q.requires(u, i)) {
			q.openAt(d, n.Start, OpenContainer)
		}
	}
}

// stem is the name of the module that declares the target.
func (q *placeSearch) stem() (stem string) {
	for word := range pathWords(q.doc.unit.file.Path) {
		stem = word
	}
	return stem
}

// requires reports the argument of require or import. A relative path always
// counts, because a tool or a wrapper can load it.
func (q *placeSearch) requires(u *unit, i int) bool {
	args := u.nodes[i].Parent
	if args > 0 && u.nodes[args].Kind == "arguments" {
		if fn := u.first[u.nodes[args].Parent]; has("require import", u.raw(fn)) {
			return true
		}
	}
	return strings.HasPrefix(u.name(i), ".")
}

// clause opens an import of a whole module under a name that is not followed.
func (q *placeSearch) clause(d *document, stmt int) {
	u := d.unit
	start := u.nodes[stmt].Start
	if u.nodes[stmt].Kind == "export_statement" {
		if u.field(stmt, "declaration") < 0 && strings.Contains(u.raw(stmt), "* as ") {
			q.openAt(d, start, OpenContainer)
		}
		return
	}
	for i := stmt + 1; i < len(u.nodes) && u.nodes[i].Start < u.nodes[stmt].End; i++ {
		if u.nodes[i].Kind == "identifier" && u.nodes[u.nodes[i].Parent].Kind == "import_clause" && !(q.doc.unit.isJSModule() && !strings.Contains(q.doc.unit.text, "default")) {
			q.openAt(d, start, OpenContainer)
		}
	}
}

// meansImport reports whether a name still means what the file imports under it.
func (q *placeSearch) meansImport(d *document, i int, name string) bool {
	for owner := d.owner[i]; ; owner = d.owner[owner] {
		k := symbol{owner, name}
		for bound := range d.imports {
			if first, _, _ := strings.Cut(bound.name, "."); bound.scope == owner && first == name {
				return true
			}
		}
		if len(d.symbols[k]) > 0 {
			return false
		}
		for _, m := range d.masks[k] {
			if d.masksAt(m, i) {
				return false
			}
		}
		if owner == 0 {
			return true
		}
	}
}

// handle opens a use of a module name other than selecting one member.
func (q *placeSearch) handle(d *document, start int, name string) {
	u := d.unit
	if _, ok := u.commentAt(start); ok {
		return
	}
	i := u.at(start, start+len(name))
	if u.nodes[i].Kind != "identifier" && u.nodes[i].Kind != "property_identifier" && u.nodes[i].Kind != "shorthand_property_identifier" || u.ancestor(i, "import_statement import_from_statement") > 0 {
		return
	}
	if u.nodes[i].Field == "name" && u.nodes[u.nodes[i].Parent].Kind == "keyword_argument" || q.declares(d, i) {
		return
	}
	if !q.meansImport(d, i, name) {
		return
	}
	if member, _ := u.memberOf(i); member > 0 {
		return
	}
	// Each further member can be a module again, up to the last one.
	for {
		p := u.nodes[i].Parent
		if p <= 0 || !has("attribute member_expression", u.nodes[p].Kind) || u.first[p] != i {
			break
		}
		_, member := u.receiverOf(p)
		if member <= 0 || !q.dirs[u.raw(member)] {
			return
		}
		i = p
	}
	q.openAt(d, start, OpenContainer)
}
