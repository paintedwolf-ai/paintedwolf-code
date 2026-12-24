package graph

import (
	"cmp"
	"context"
	"fmt"
	"maps"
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
	// bound holds what references of the current question were found to mean.
	bound map[boundKey]boundReference
	// narrower is a directory that holds at most half of the last question.
	narrower string
	err      error
}

// storedFile is a listed file. Its facts are missing when problem is set.
type storedFile struct {
	File
	id      int64
	calls   int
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
			file.id, file.calls, file.head, file.problem = h.ID, h.Calls, h.File, h.Problem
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
		file.loss = recordedLoss(file.head.Lost, file.head.LostImports)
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
	unscoped := !file.head.HasText || file.head.Broken || len(gaps) > 0 || !a.scoped(file.Lang, file.head.DirectProof, file.head.DirectImports)
	if unscoped && !a.request["definitions"] {
		return
	}
	read := s.facts.Module
	if a.request["definitions"] {
		read = s.facts.Decls
	}
	decls := s.decls(read(file.id))
	if len(decls) == 0 {
		return
	}
	if a.request["definitions"] {
		for _, dec := range decls {
			a.definition(dec.id, dec.name, dec.qualified, dec.kind, file.File, dec.node)
		}
	}
	if !unscoped {
		a.recordScope(file.File, decls[0].node, decls[0].id, file.head.DirectProof, file.head.DirectImports)
	}
}

// calls binds the calls of a file that belong to the question. Any other call
// that nothing is proven for can run the asked declaration under another name,
// so it is counted.
func (s *Stored) calls(a *analysis, file *storedFile, q *storedQuestion) {
	if file.problem != "" {
		return
	}
	sites, err := q.sitesOf(s.facts, file)
	if err != nil {
		s.fail(err)
	}
	open := openCalls{}
	if q.named() {
		s.unsaid(a, file, q, sites, open)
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
		options, basis := s.options(a, file, site, decls)
		found := proven(options, basis)
		if !q.takes(options, found) {
			continue
		}
		if !found && !q.sites {
			open.add(a, file.File, classifyUnresolved(len(options), basis), 1)
			continue
		}
		n := Node{Kind: site.Kind, Parent: site.Parent, Start: site.Start, End: site.End, Line: site.Line, Column: site.Column}
		at := callPlace{file: file.File, id: nodeID(file.prefix, site.Index, n), node: n, owner: decls[site.Owner]}
		if !found {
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
		return s.bind(a, file, *site.Reference)
	}
	options := make([]decl, len(site.Options))
	for i, slot := range site.Options {
		options[i] = decls[slot]
	}
	return options, relation.UnresolvedCallReason(site.Reason)
}

// unsaid counts the open calls of a file apart from those that are written with
// a word of the asked declaration.
func (s *Stored) unsaid(a *analysis, file *storedFile, q *storedQuestion, said []filefacts.Site, open openCalls) {
	left := maps.Clone(file.head.Open)
	for _, site := range said {
		if site.Target < 0 && site.Reference == nil {
			left[openReason(site)]--
		}
	}
	groups, err := s.facts.Groups(file.id)
	if err != nil {
		s.fail(err)
	}
	for _, g := range groups {
		if q.words[g.Word] || q.words[g.Wanted(g.Word)] {
			continue
		}
		if options, basis := s.bind(a, file, g.Reference); !proven(options, basis) {
			if left == nil {
				left = map[string]int{}
			}
			left[string(classifyUnresolved(len(options), basis))] += g.Count
		}
	}
	for _, reason := range slices.Sorted(maps.Keys(left)) {
		open.add(a, file.File, relation.UnresolvedCallReason(reason), left[reason])
	}
}

// boundKey is everything that decides what a reference means.
type boundKey struct {
	kind                                             deferredKind
	relative                                         bool
	runs, lang, module, name, dir, pkg, args, caller string
}

type boundReference struct {
	options []decl
	basis   relation.UnresolvedCallReason
}

// maxBound limits the references that a question remembers.
const maxBound = 1 << 16

func (s *Stored) bind(a *analysis, file *storedFile, stored filefacts.Reference) ([]decl, relation.UnresolvedCallReason) {
	ref := s.layout.placed(file.File, file.deferred(&stored))
	key := boundKey{kind: ref.kind, relative: ref.relative, runs: ref.runs, lang: ref.lang, module: ref.module.name, name: ref.name, pkg: ref.pkg}
	switch ref.kind {
	case deferGoPackage:
		key.dir = ref.dir
	case deferPythonChild:
		key.caller = file.module
	}
	if has(narrowedByArguments, ref.lang) {
		key.args = fmt.Sprintf("%#v", stored.Arguments)
	}
	found, ok := s.bound[key]
	if !ok {
		found.options, found.basis = bindDeferred(s, a.noteLeftOut, file.module, ref)
		if len(s.bound) >= maxBound {
			clear(s.bound)
		}
		s.bound[key] = found
	}
	return found.options, found.basis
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
		if name, _ := s.layout.place(file.File, whole); name != "" && namesModule(lookup(file.Lang, name, "")) {
			ref, imp.Name = whole, ""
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
