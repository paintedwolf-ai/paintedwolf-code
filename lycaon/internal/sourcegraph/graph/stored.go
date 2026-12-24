package graph

import (
	"cmp"
	"context"
	"path"
	"slices"

	"github.com/lycaon/lycaon/internal/sourcegraph/filefacts"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
)

// Stored binds the stored facts of the listed files for one question. It keeps
// the listing, the names that follow from paths, and what it has looked up.
type Stored struct {
	facts   *filefacts.Reader
	root    string
	partial bool
	files   []*storedFile
	byPath  map[string]*storedFile
	byID    map[int64]*storedFile
	modules map[namespace][]*storedFile
	layout  sourceLayout
	writes  pythonMutations
	leftOut leftOutIndex
	omitted []omission

	members  map[memberKey][]decl
	forwards map[memberKey]*filefacts.Forward
	packages map[string][]decl
	goFuncs  map[string][]storedFunction
	err      error
}

// storedFile is a listed file. Its facts are missing when problem is set.
type storedFile struct {
	File
	id      int64
	head    filefacts.File
	problem string
	module  string
	prefix  string
	loss    *loss
}

type memberKey struct {
	file  int64
	scope int
	name  string
}

type storedFunction struct {
	pkg string
	decl
}

var _ origins = (*Stored)(nil)

// NewStored reads what is stored of the listed files. Partial says that the
// listing can lack files.
func NewStored(ctx context.Context, facts *filefacts.Reader, id Identity, version string, files []File, partial bool, visible func(File) bool) (*Stored, error) {
	s := &Stored{
		facts: facts, root: fingerprint(id.RootID, id.Visibility, id.SnapshotID, version), partial: partial, layout: layoutOf(files),
		byPath: make(map[string]*storedFile, len(files)), byID: make(map[int64]*storedFile, len(files)), modules: make(map[namespace][]*storedFile, len(files)),
		members: map[memberKey][]decl{}, forwards: map[memberKey]*filefacts.Forward{}, packages: map[string][]decl{}, goFuncs: map[string][]storedFunction{},
	}
	for _, f := range files {
		file := &storedFile{File: f, problem: "not_read"}
		if _, ok := providers[f.Lang]; !ok {
			file.problem = "missing_grammar"
		}
		s.files = append(s.files, file)
		s.byPath[f.Path] = file
	}
	slices.SortFunc(s.files, func(a, b *storedFile) int { return cmp.Compare(a.Path, b.Path) })
	heads, err := facts.Heads()
	if err != nil {
		return nil, err
	}
	for _, h := range heads {
		if file := s.byPath[h.Path]; file != nil && file.Lang == h.Lang {
			file.id, file.head, file.problem = h.ID, h.File, h.Problem
			s.byID[h.ID] = file
		}
	}
	for _, file := range s.files {
		s.place(file)
	}
	if err := facts.Changed(func(id int64, m filefacts.Module) {
		if file := s.byID[id]; file != nil {
			s.writes.include(s.layout, file.File, []moduleRef{moduleOf(m)})
		}
	}); err != nil {
		return nil, err
	}
	s.leftOut.init(partial, visible)
	if partial {
		s.omitted = append(s.omitted, omission{reason: "inventory_partial"})
	}
	for _, file := range s.files {
		o := omission{file: file.File, reason: file.problem, loss: file.loss, header: file.head.Header}
		if o.reason == "" {
			if !file.head.Broken {
				continue
			}
			o.reason = "parse_recovery"
		}
		s.omitted = append(s.omitted, o)
		// Without a source the header of a file comes from its facts.
		if err := s.leftOut.add(ctx, nil, s.layout, o); err != nil {
			return nil, err
		}
	}
	return s, nil
}

func (s *Stored) place(file *storedFile) {
	if file.problem != "" {
		return
	}
	file.prefix = filePrefix(s.root, file.File)
	names := s.layout.moduleNames(file.File)
	file.module = names[0]
	for _, name := range names {
		key := moduleKey(file.Lang, name)
		s.modules[key] = append(s.modules[key], file)
	}
	if file.head.Broken {
		file.loss = &loss{imports: file.head.LostImports, words: make(map[string]bool, len(file.head.Lost))}
		for _, word := range file.head.Lost {
			file.loss.words[word] = true
		}
	}
	file.head.Lost = nil
}

func (s *Stored) fail(err error) {
	if s.err == nil {
		s.err = err
	}
}

func moduleOf(m filefacts.Module) moduleRef {
	return moduleRef{name: m.Name, from: anchor(m.From), own: m.Own}
}

func (file *storedFile) decl(d filefacts.Decl) decl {
	n := Node{Kind: d.Node.Kind, Parent: d.Parent, Start: d.Start, End: d.End, Line: d.Line, Column: d.Column}
	out := decl{
		id: nodeID(file.prefix, d.Index, n), file: file.Path, index: d.Index, node: n, kind: d.Kind, name: d.Name,
		qualified: qualify(file.File, file.module, d.Index, d.Qualified), exported: d.Exported, static: d.Static, direct: d.Direct,
		params: paramShape{count: d.Shape.Count, labels: d.Shape.Labels, literal: d.Shape.Literal, exact: d.Shape.Exact, optional: uint8(d.Shape.Optional)},
	}
	if d.Index == 0 {
		out.name = out.qualified
	}
	return out
}

func (s *Stored) decls(placed []filefacts.Placed, err error) []decl {
	if err != nil {
		s.fail(err)
		return nil
	}
	var out []decl
	for _, d := range placed {
		// A stored file that is not listed is outside what may be read.
		if file := s.byID[d.File]; file != nil && file.problem == "" {
			out = append(out, file.decl(d.Decl))
		}
	}
	return out
}

func (s *Stored) moduleOrigins(lang, module, name string) ([]decl, certainty, string) {
	if module == "" {
		return nil, certain, ""
	}
	if set, leftOut := s.leftOut.moduleLeftOut(lang, module, name); leftOut {
		return nil, uncertainLeftOut, set
	}
	var matched []decl
	for _, file := range s.modules[moduleKey(lang, module)] {
		if file.head.Broken && file.loss.rebinds() {
			return nil, uncertainLeftOut, module
		}
		// The first declaration of a file is the module itself.
		matched = append(matched, decl{file: file.Path})
		if len(matched) > MaxCandidates {
			break
		}
	}
	if len(matched) > 1 {
		return nil, uncertainAmbiguous, ""
	}
	return matched, certain, ""
}

func (s *Stored) packageOrigins(lang, pkg, name string) ([]decl, certainty, string) {
	if pkg == "" {
		return nil, certain, ""
	}
	if set, leftOut := s.leftOut.packageLeftOut(lang, pkg, name); leftOut {
		return nil, uncertainLeftOut, set
	}
	found, ok := s.packages[pkg]
	if !ok {
		found = s.decls(s.facts.InPackage(pkg))
		s.inPathOrder(found)
		s.packages[pkg] = found
	}
	var out []decl
	for _, dec := range found {
		if s.byPath[dec.file].Lang == lang {
			out = append(out, dec)
		}
	}
	return out, certain, ""
}

func (*Stored) inPathOrder(found []decl) {
	slices.SortStableFunc(found, func(a, b decl) int { return cmp.Compare(a.file, b.file) })
}

func (s *Stored) goPackageFunctions(dir, pkg, name string) ([]decl, certainty, string) {
	if set, leftOut := s.leftOut.goDirLeftOut(dir, name); leftOut {
		return nil, uncertainLeftOut, set
	}
	named, ok := s.goFuncs[name]
	if !ok {
		placed, err := s.facts.GoFunctions(name)
		if err != nil {
			s.fail(err)
		}
		for _, d := range placed {
			for _, dec := range s.decls([]filefacts.Placed{d}, nil) {
				named = append(named, storedFunction{d.Package, dec})
			}
		}
		slices.SortStableFunc(named, func(a, b storedFunction) int { return cmp.Compare(a.file, b.file) })
		s.goFuncs[name] = named
	}
	var out []decl
	for _, f := range named {
		if f.pkg == pkg && path.Dir(f.file) == dir {
			out = append(out, f.decl)
		}
	}
	return out, certain, ""
}

func (s *Stored) originDecls(origin decl, name string) []decl {
	file := s.byPath[origin.file]
	if file == nil || file.problem != "" {
		return nil
	}
	key := memberKey{file.id, origin.index, name}
	found, ok := s.members[key]
	if !ok {
		found = s.decls(s.facts.Members(file.id, origin.index, name))
		s.members[key] = found
	}
	return found
}

func (s *Stored) originReexport(origin decl, name string) (reexport, bool) {
	file := s.byPath[origin.file]
	if file == nil || file.problem != "" {
		return reexport{}, false
	}
	key := memberKey{file.id, origin.index, name}
	found, ok := s.forwards[key]
	if !ok {
		var err error
		if found, err = s.facts.Forward(file.id, origin.index, name); err != nil {
			s.fail(err)
		}
		s.forwards[key] = found
	}
	if found == nil {
		return reexport{}, false
	}
	return reexport{invalid: found.Invalid, module: found.Module, name: found.Name}, true
}

func (s *Stored) pythonModuleKind(module string) (pythonModule, certainty, string) {
	if set, leftOut := s.leftOut.pythonLeftOut(lastSegment(module)); leftOut {
		return pythonUnknown, uncertainLeftOut, set
	}
	candidates := s.modules[moduleKey("python", module)]
	if len(candidates) != 1 || s.writes[module] {
		return pythonUnknown, certain, ""
	}
	return moduleKind(pythonModule(candidates[0].head.Python), candidates[0].head.Broken)
}

func (file *storedFile) deferred(ref *filefacts.Reference) deferredRef {
	return deferredRef{
		kind: deferredKind(ref.Kind), runs: ref.Runs, lang: file.Lang, module: moduleOf(ref.Module), name: ref.Name, dir: path.Dir(file.Path), pkg: ref.Package,
		relative: ref.Relative, args: argShape{count: ref.Arguments.Count, labels: ref.Arguments.Labels, literal: ref.Arguments.Literal, exact: ref.Arguments.Exact},
	}
}

// Rows answers for the relations that stored facts hold.
func (s *Stored) Rows(tables []string) (map[string][][]any, error) {
	all := rows{}
	for table := range closure(tables) {
		all[table] = nil
	}
	err := s.Each(tables, func(part map[string][][]any) error {
		for table, found := range part {
			all[table] = append(all[table], found...)
		}
		return nil
	})
	return all, err
}

// Each gives visit the rows of one file after the other, so that an answer
// never has to be held whole.
func (s *Stored) Each(tables []string, visit func(map[string][][]any) error) error {
	want := closure(tables)
	a := newAnalysis(rows{}, want)
	listed := make([]File, len(s.files))
	for i, file := range s.files {
		listed[i] = file.File
	}
	a.files(listed, s.partial)
	a.leftOut = s.leftOut
	a.leftOut.emitted = map[namespace]bool{}
	// What is left out anywhere is known before the first call is bound.
	a.omissions = slices.Clone(s.omitted)
	for _, file := range s.files {
		s.cover(a, file)
		if want["imports"] {
			s.imports(a, file)
		}
		if want.calls() {
			s.calls(a, file, "")
		}
		if s.err != nil {
			return s.err
		}
		if err := visit(a.rows); err != nil {
			return err
		}
		clear(a.rows)
	}
	a.finish()
	return visit(a.rows)
}

// CallsTo answers which calls run a declaration called name. It binds only the
// calls that can: those of a file that writes one of its spellings.
func (s *Stored) CallsTo(name string) ([][]any, error) {
	spellings, err := s.facts.Spellings(name)
	if err != nil {
		return nil, err
	}
	mentions, err := s.facts.Mentions(spellings)
	if err != nil {
		return nil, err
	}
	a := newAnalysis(rows{}, demand{"calls": true})
	for _, file := range s.files {
		if mentions[file.id] > 0 {
			s.calls(a, file, name)
		}
	}
	return a.rows["calls"], s.err
}

// cover states what is known of a file as a whole and lists its declarations.
func (s *Stored) cover(a *analysis, file *storedFile) {
	if file.problem != "" {
		a.omit(file.File, file.problem)
		return
	}
	for _, rel := range semantic {
		if a.request[rel] {
			a.counts[scope{file.Path, rel}] = tally{count: int64(file.head.Nodes)}
		}
	}
	if file.head.Broken {
		a.omit(file.File, "parse_recovery")
	}
	var gaps []SyntaxGap
	for _, g := range file.head.Gaps {
		gaps = append(gaps, SyntaxGap{Reason: g.Reason, Line: g.Line, Column: g.Column})
	}
	a.unread(file.File, gaps)
	placed, err := s.facts.Decls(file.id)
	decls := s.decls(placed, err)
	if len(decls) == 0 {
		return
	}
	if a.request["definitions"] {
		for _, dec := range decls {
			a.definition(dec.id, dec.name, dec.qualified, dec.kind, file.File, dec.node)
		}
	}
	if file.head.HasText && !file.head.Broken && len(gaps) == 0 {
		a.recordScope(file.File, decls[0].node, decls[0].id, file.head.DirectProof, file.head.DirectImports)
	}
}

// calls binds the calls of a file, or with a name only those that run a
// declaration called so.
func (s *Stored) calls(a *analysis, file *storedFile, name string) {
	if file.problem != "" {
		return
	}
	sites, err := s.facts.Sites(file.id)
	if err != nil {
		s.fail(err)
	}
	if len(sites) == 0 {
		return
	}
	decls := s.decls(s.facts.Decls(file.id))
	remaining := max(file.head.Nodes, MaxCandidates)
	for _, site := range sites {
		if s.err != nil {
			return
		}
		n := Node{Kind: site.Kind, Parent: site.Parent, Start: site.Start, End: site.End, Line: site.Line, Column: site.Column}
		at := callPlace{file: file.File, id: nodeID(file.prefix, site.Index, n), node: n, owner: decls[site.Owner]}
		options, basis := s.options(a, file, site, decls)
		if name != "" && (!proven(options, basis) || options[0].name != name) {
			continue
		}
		if !proven(options, basis) {
			a.leaveOpen(at, site.Spelling, options, basis, &remaining)
			continue
		}
		var returned any
		if site.Returned != nil {
			returned = bit(*site.Returned)
		}
		a.bound(at, options[0], returned, site.Use)
	}
}

// options are the declarations that a call can mean.
func (s *Stored) options(a *analysis, file *storedFile, site filefacts.Site, decls []decl) ([]decl, relation.UnresolvedCallReason) {
	switch {
	case site.Target >= 0:
		return decls[site.Target : site.Target+1], ""
	case site.Reference != nil:
		return bindDeferred(s, a.noteLeftOut, file.module, s.layout.placed(file.File, file.deferred(site.Reference)))
	}
	options := make([]decl, len(site.Options))
	for i, slot := range site.Options {
		options[i] = decls[slot]
	}
	return options, relation.UnresolvedCallReason(site.Reason)
}

func (s *Stored) imports(a *analysis, file *storedFile) {
	if file.problem != "" {
		return
	}
	found, err := s.facts.Imports(file.id)
	if err != nil {
		s.fail(err)
	}
	for _, imp := range found {
		n := Node{Kind: imp.Kind, Parent: imp.Parent, Start: imp.Start, End: imp.End, Line: imp.Line, Column: imp.Column}
		id := nodeID(file.prefix, imp.Index, n)
		gap := func(reason string) {
			a.gap(file.File, "imports", reason, "resolution", int64(n.Line), int64(n.Column), id)
		}
		if imp.Problem != "" {
			gap(imp.Problem)
			continue
		}
		module, target, reason := s.importTarget(file, imp)
		resolution := "resolved"
		switch reason {
		case "":
		case "ambiguous_import":
			resolution = "ambiguous"
			gap(reason)
		default:
			resolution = "unresolved"
			gap(reason)
		}
		a.emit("imports", id, file.Path, int64(n.Line), module, nullable(imp.Alias), nullable(target), resolution)
	}
}

// importTarget is the name of the imported module, and the file it is in or
// the reason why none is known.
func (s *Stored) importTarget(file *storedFile, imp filefacts.Import) (module, target, reason string) {
	if file.Lang == "proto" {
		if s.byPath[imp.Module.Name] == nil || s.byPath[imp.Module.Name].problem != "" {
			return imp.Module.Name, "", "missing_import"
		}
		return imp.Module.Name, imp.Module.Name, ""
	}
	lookup := s.moduleOrigins
	if moduleIdentityOf(file.Lang).declared() {
		lookup = s.packageOrigins
	}
	ref := moduleOf(imp.Module)
	if has("rust cairo", file.Lang) && imp.Name != "" && !imp.Local {
		// A path can name a module or a member of one.
		whole := ref.member(imp.Name)
		if name, _ := s.layout.place(file.File, whole); name != "" {
			if matched, _, _ := lookup(file.Lang, name, ""); len(matched) > 0 {
				ref, imp.Name = whole, ""
			}
		}
	}
	module, ok := s.layout.place(file.File, ref)
	if imp.Local {
		if module == "" {
			module = imp.Name
		}
		if imp.Invalid {
			return module, "", "unresolved_import"
		}
		return module, file.Path, ""
	}
	if module == "" {
		return imp.Name, "", "unresolved_import"
	}
	matched, cert, _ := lookup(file.Lang, module, "")
	if !ok || imp.Invalid {
		matched = nil
	}
	switch {
	case cert == certain && len(matched) == 1:
		return module, matched[0].file, ""
	case cert == uncertainAmbiguous || len(matched) > 1:
		return module, "", "ambiguous_import"
	}
	return module, "", "unresolved_import"
}
