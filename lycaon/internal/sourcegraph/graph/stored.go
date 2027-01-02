package graph

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"path"
	"slices"
	"strings"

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
	goFiles  map[string][]goFile
	swift    map[string][]decl
	// bound holds what references of the current question were found to mean.
	bound map[boundKey]boundReference
	// asks is set while files that are not read may be asked for.
	asks bool
	// narrower is a directory that holds at most half of the last question.
	narrower string
	defSpans map[string]relation.DefinitionSpan
	err      error
}

const notRead = "not_read"

// storedFile is a listed file. Its facts are missing when problem is set, and
// can still be asked for when it is unread.
type storedFile struct {
	File
	unread  bool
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
func (src *Source) NewStored(ctx context.Context, facts *filefacts.Reader, files []File, partial bool) (*Stored, error) {
	layout, err := src.layoutFrom(ctx, files, true, &src.liveReleases)
	if err != nil {
		return nil, err
	}
	// Layout reads manifests independently of syntax. An unread manifest
	// cannot supply a stale digest to that read.
	for _, f := range files {
		if IsManifest(f.Path) && facts.Unread.Has(f.Path) {
			facts.Unread.Read(f.Path)
		}
	}
	files = sources(files)
	visible := src.visible()
	s := &Stored{
		facts: facts, root: src.rowRoot(), partial: partial, layout: layout,
		byPath: make(map[string]*storedFile, len(files)), byID: make(map[int64]*storedFile, len(files)), modules: make(map[namespace][]*storedFile, len(files)),
		members: map[memberKey][]decl{}, forwards: map[memberKey]*filefacts.Forward{}, packages: map[string][]decl{}, goFuncs: map[string][]storedFunction{},
		goFiles: map[string][]goFile{}, swift: map[string][]decl{},
	}
	for _, f := range files {
		file := &storedFile{File: f, problem: notRead}
		file.unread = facts.Unread.Has(f.Path)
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
		if file := s.byPath[h.Path]; file != nil && file.Lang == h.Lang && !file.unread {
			file.id, file.calls, file.head, file.problem = h.ID, h.Calls, h.File, h.Problem
			s.byID[h.ID] = file
		}
	}
	unread := map[string][]string{}
	for _, file := range s.files {
		if layout.unknownPackage(file.File) {
			file.problem, file.unread, file.loss = "inventory_partial", false, pythonPathLoss(file.Path)
		}
		s.place(file)
		if file.unread {
			unread[file.searchSet()] = append(unread[file.searchSet()], file.Path)
		}
	}
	if err := facts.Changed(func(id int64, m filefacts.Module) {
		if file := s.byID[id]; file != nil {
			s.writes.include(s.layout, file.File, []moduleRef{moduleOf(m)})
		}
	}); err != nil {
		return nil, err
	}
	s.leftOut.init(partial, visible, s.layout.unread)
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
		if file.unread {
			o.loss = s.unreadLoss(file, unread)
		} else {
			s.omitted = append(s.omitted, o)
		}
		// Without a source the header of a file comes from its facts.
		if err := s.leftOut.add(ctx, nil, s.layout, o); err != nil {
			return nil, err
		}
	}
	return s, nil
}

// searchSet names the files that are searched together for one that is not
// read. It is empty where the path says what the file is called, and then only
// that file is asked for.
func (file *storedFile) searchSet() string {
	switch moduleIdentityOf(file.Lang) {
	case pathModule:
		return ""
	case goDirectory:
		return file.Lang + "/" + path.Dir(file.Path)
	default:
		return file.Lang
	}
}

// unreadLoss knows of a file that is not read what the search of its text told.
func (s *Stored) unreadLoss(file *storedFile, unread map[string][]string) *loss {
	set, dir := file.searchSet(), moduleIdentityOf(file.Lang) == goDirectory
	return &loss{unread: func(name, module string) bool {
		if set == "" {
			return s.asked(file)
		}
		if !dir {
			// A file that decides what a name in a module is says both.
			name = strings.TrimSpace(name + " " + lastSegment(module))
		}
		if s.facts.Unread.Settled(set, name) {
			return false
		}
		if s.asks {
			s.facts.Unread.Search(set, name, unread[set])
		}
		return true
	}}
}

// asked reports whether one of these files is not read, and asks for all such
// when that is allowed.
func (s *Stored) asked(files ...*storedFile) bool {
	found := false
	for _, file := range files {
		found = found || file.unread
		if file.unread && s.asks {
			s.facts.Unread.Read(file.Path)
		}
	}
	return found
}

func (s *Stored) place(file *storedFile) {
	if file.problem != "" && !file.unread {
		return
	}
	if file.problem == "" {
		switch file.Lang {
		case "go":
			if file.head.Header != "" {
				dir := path.Dir(file.Path)
				s.goFiles[dir] = append(s.goFiles[dir], goFile{path: file.Path, pkg: file.head.Header})
			}
		case "swift":
			if pkg := s.layout.swiftTarget(file.Path); pkg != "" {
				s.swift[pkg] = append(s.swift[pkg], decl{file: file.Path})
			}
		}
	}
	file.prefix = filePrefix(s.root, file.File)
	names := s.layout.moduleNames(file.File)
	file.module = names[0]
	for _, name := range s.layout.moduleKeys(file.File) {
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
		qualified: qualify(file.File, file.module, d.Index, d.Qualified), reach: d.Reach, static: d.Static, direct: d.Direct,
		params: paramShape{count: d.Shape.Count, special: d.Shape.Special, labels: d.Shape.Labels, literal: d.Shape.Literal, exact: d.Shape.Exact, optional: uint8(d.Shape.Optional)}, //nolint:gosec // The writer stores an uint8.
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
	files := s.modules[moduleKey(lang, module)]
	files = files[:min(len(files), MaxCandidates+1)]
	if s.asked(files...) {
		return nil, uncertainLeftOut, module
	}
	if len(files) > 1 {
		return nil, uncertainAmbiguous, ""
	}
	if set, leftOut := s.leftOut.moduleLeftOut(lang, module, name); leftOut {
		return nil, uncertainLeftOut, set
	}
	var matched []decl
	for _, file := range files {
		if file.head.Broken && file.loss.rebinds() {
			return nil, uncertainLeftOut, module
		}
		// The first declaration of a file is the module itself.
		matched = append(matched, decl{file: file.Path})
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
	if lang == "swift" {
		return s.swift[pkg], certain, ""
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

func (s *Stored) locate(lang, from, written string) importTarget {
	return s.leftOut.certainPlace(lang, s.layout.locate(lang, from, written))
}

func (s *Stored) goPackage(dir string) ([]goFile, certainty, string) {
	if set, leftOut := s.leftOut.goDirLeftOut(dir, goClause, false); leftOut {
		return nil, uncertainLeftOut, set
	}
	return s.goFiles[dir], certain, ""
}

func (s *Stored) originStars(origin decl) []filefacts.Star {
	return s.byPath[origin.file].head.Stars
}

func (s *Stored) goPackageFunctions(dir, pkg, name string, includeTests bool) ([]decl, certainty, string) {
	if set, leftOut := s.leftOut.goDirLeftOut(dir, name, includeTests); leftOut {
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
	return reexport{reach: found.Reach, invalid: found.Invalid, module: found.Module, name: found.Name}, true
}

func (s *Stored) pythonModuleKind(module string) (pythonModule, certainty, string) {
	if set, leftOut := s.leftOut.pythonLeftOut(lastSegment(module), module); leftOut {
		return pythonUnknown, uncertainLeftOut, set
	}
	candidates := s.modules[moduleKey("python", module)]
	if len(candidates) != 1 || s.writes[module] {
		return pythonUnknown, certain, ""
	}
	if s.asked(candidates[0]) {
		return pythonUnknown, uncertainLeftOut, module
	}
	return moduleKind(pythonModule(candidates[0].head.Python), candidates[0].head.Broken)
}

func (file *storedFile) deferred(ref *filefacts.Reference) deferredRef {
	kind := deferredKind(ref.Kind)
	lang := file.Lang
	if kind == deferImport {
		lang = importLang(file.File)
	}
	return deferredRef{
		kind: kind, runs: ref.Runs, lang: lang, module: ref.Module.Name, name: ref.Name, dir: path.Dir(file.Path), pkg: ref.Package,
		relative: ref.Relative, written: ref.Written,
		args: argShape{count: ref.Arguments.Count, labels: ref.Arguments.Labels, literal: ref.Arguments.Literal, exact: ref.Arguments.Exact},
	}
}

// cover states what is known of a file as a whole and lists its declarations.
func (s *Stored) cover(a *analysis, file *storedFile, q *storedQuestion) {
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
	listed := a.request["definitions"] && (q.declares == nil || q.declares[file.Path])
	if unscoped && !listed {
		return
	}
	read := s.facts.Module
	if listed {
		read = s.facts.Decls
	}
	decls := s.decls(read(file.id))
	if len(decls) == 0 {
		return
	}
	if listed {
		for _, dec := range decls {
			if q.defines(dec) {
				a.definition(dec.id, dec.name, dec.qualified, dec.kind, file.File, dec.node)
			}
		}
	}
	if !unscoped {
		a.recordScope(file.File, decls[0].node, decls[0].id, file.head.DirectProof, file.head.DirectImports)
	}
}

// calls binds the calls of a file that belong to the question. Any call that
// nothing is proven for can run the asked declaration, whatever name it is
// written with, so it is counted.
func (s *Stored) calls(a *analysis, file *storedFile, q *storedQuestion) {
	if file.problem != "" {
		return
	}
	references, err := s.facts.References(file.id)
	if err != nil {
		s.fail(err)
	}
	means, open := make([]boundReference, len(references)), openCalls{}
	var asked []int
	for i, ref := range references {
		s.asks = q.asks(ref)
		means[i] = s.bind(a, file, ref)
		switch {
		case !proven(means[i].options, means[i].basis):
			if !q.sites {
				open.add(a, file.File, classifyUnresolved(len(means[i].options), means[i].basis), ref.Calls)
			}
		case q.takes(means[i].options[0]):
			asked = append(asked, i)
		}
	}
	if !q.sites {
		for _, reason := range slices.Sorted(maps.Keys(file.head.Open)) {
			open.add(a, file.File, relation.UnresolvedCallReason(reason), file.head.Open[reason])
		}
	}
	targets := q.targets[file.id]
	if s.err != nil || q.named() && len(asked)+len(targets) == 0 {
		return
	}
	var sites []filefacts.Site
	if q.named() {
		sites, err = s.facts.SitesOf(file.id, targets, asked)
	} else {
		sites, err = s.facts.Sites(file.id)
	}
	if err != nil {
		s.fail(err)
	}
	decls := s.decls(s.facts.Decls(file.id))
	remaining := max(file.head.Nodes, MaxCandidates)
	for _, site := range sites {
		if s.err != nil {
			return
		}
		meant := boundReference{basis: relation.UnresolvedCallReason(site.Reason)}
		switch {
		case site.Target >= 0:
			meant.options = decls[site.Target : site.Target+1]
		case site.Reference >= 0:
			meant = means[site.Reference]
		default:
			for _, slot := range site.Options {
				meant.options = append(meant.options, decls[slot])
			}
		}
		found := proven(meant.options, meant.basis)
		if !found && !q.sites {
			continue
		}
		n := Node{Kind: site.Kind, Parent: site.Parent, Start: site.Start, End: site.End, Line: site.Line, Column: site.Column}
		at := callPlace{file: file.File, id: nodeID(file.prefix, site.Index, n), node: n, owner: decls[site.Owner]}
		if !found {
			if site.Via != nil {
				meant.through = storedNodeID(file, site.Via.Node)
				meant.member = site.Via.Member
				if site.Via.Path != "" && namesModuleAt(s, file.File, site.Via.Path) {
					meant.member = site.Via.Child
				}
			}
			a.leaveOpen(at, site.Spelling, meant.options, meant.basis, &remaining, meant.through, meant.qualifier, meant.member)
			continue
		}
		var returned any
		if site.Returned != nil {
			returned = bit(*site.Returned)
		}
		a.bound(at, meant.options[0], returned, site.Use)
	}
}

// boundKey is everything that decides what a reference means.
type boundKey struct {
	kind                                             deferredKind
	relative, test, written                          bool
	runs, lang, module, name, dir, pkg, args, caller string
}

type boundReference struct {
	options           []decl
	basis             relation.UnresolvedCallReason
	through           any
	qualifier, member string
}

// maxBound limits the references that a question remembers.
const maxBound = 1 << 16

func (s *Stored) bind(a *analysis, file *storedFile, stored filefacts.Reference) boundReference {
	ref := file.deferred(&stored)
	key := boundKey{kind: ref.kind, relative: ref.relative, written: ref.written, runs: ref.runs, lang: ref.lang, module: ref.module, name: ref.name, pkg: ref.pkg}
	switch ref.kind {
	case deferGoPackage:
		key.dir = ref.dir
		key.test = isGoTest(file.Path)
	case deferPythonChild, deferImport, deferModulePath, deferGoImport, deferNamed:
		key.caller = file.Path
	case deferNone:
	}
	if has(narrowedByArguments, ref.lang) {
		key.args = fmt.Sprintf("%#v", stored.Arguments)
	}
	found, ok := s.bound[key]
	if !ok {
		from := caller{path: file.Path, module: file.module}
		var imports []filefacts.Import
		if ref.kind == deferGoImport && ref.module == "" {
			var err error
			imports, err = s.facts.Imports(file.id)
			if err != nil {
				s.fail(err)
				return boundReference{}
			}
			for _, imp := range imports {
				if imp.Problem == "" && imp.Alias == "" {
					from.goImports = append(from.goImports, implicitGoImport{path: imp.Module.Name, node: imp.Index})
				}
			}
		}
		found.options, found.basis = bindDeferred(s, a.noteLeftOut, from, ref)
		if ref.kind == deferGoImport && ref.module == "" && !proven(found.options, found.basis) {
			index, qualifier, member := goRoute(s, from, ref, func(name string) bool {
				return s.goDeclares(file, name)
			})
			found.qualifier, found.member = qualifier, member
			for _, imp := range imports {
				if imp.Index == index {
					found.through = storedNodeID(file, imp.Node)
					break
				}
			}
		}
		if len(s.bound) >= maxBound {
			clear(s.bound)
		}
		s.bound[key] = found
	}
	return found
}

func storedNodeID(file *storedFile, n filefacts.Node) string {
	return nodeID(file.prefix, n.Index, Node{Kind: n.Kind, Parent: n.Parent, Start: n.Start, End: n.End, Line: n.Line, Column: n.Column})
}

func (s *Stored) goDeclares(file *storedFile, name string) bool {
	for _, f := range s.goFiles[path.Dir(file.Path)] {
		if f.pkg != file.head.Header {
			continue
		}
		decls, err := s.facts.Decls(s.byPath[f.path].id)
		if err != nil {
			s.fail(err)
			return false
		}
		for _, d := range decls {
			if d.Index != 0 && d.Scope == 0 && d.Name == name {
				return true
			}
		}
	}
	return false
}

func (s *Stored) imports(a *analysis, file *storedFile, q *storedQuestion) {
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
		s.asks = q.imports(imp) || has(webLanguages, file.Lang) && s.layout.web.locate(file.Path, imp.Module.Name).module == q.Module
		row := s.importTarget(file, imp)
		if q.Module == "" || row.module == q.Module {
			row.emit(a, file.File, id, n, gap)
		}
	}
}

func (s *Stored) importTarget(file *storedFile, imp filefacts.Import) importResult {
	module := imp.Module.Name
	switch file.Lang {
	case "go":
		return goImportRow(s, file.File, module, imp.Alias, nil)
	case "proto":
		if s.byPath[module] == nil || s.byPath[module].problem != "" {
			return importResult{module: module, gap: "missing_import"}
		}
		return importResult{module: module, target: module}
	}
	if imp.Local {
		return importResult{module: module, name: imp.Name, alias: imp.Alias, target: file.Path}
	}
	if has(crateLanguages, file.Lang) && imp.Name != "" {
		full := joinDots(module, imp.Name)
		if namesModuleAt(s, file.File, full) {
			module, imp.Name = full, ""
		}
	}
	matched, cert, to := locateImport(s, file.File, module)
	return importedModule(module, imp.Name, imp.Alias, matched, cert, to)
}
