package graph

import (
	"cmp"
	"context"
	"encoding/json"
	"path"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/sourcegraph/filefacts"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
)

const maxLeftOutPaths = 20

type certainty uint8

const (
	certain certainty = iota
	uncertainAmbiguous
	uncertainLeftOut
)

// paramShape captures the declaring file's parameter facts needed for
// cross-file arity, Swift external-label and C++ scalar-literal narrowing.
type paramShape struct {
	count int
	// special is one plus the first variadic or separator position, or zero.
	special int
	labels  []string
	literal []string
	exact   bool
	// optional is how many parameters a call can leave out.
	optional uint8
}

// decl is a document-free declaration record returned by origins lookups.
type decl struct {
	id        string
	file      string
	index     int
	node      Node
	kind      string
	name      string
	qualified string
	reach     string
	static    bool
	direct    bool
	params    paramShape
}

// reexport says where a JavaScript or TypeScript module takes a name it
// exports from, as it writes it. Without a module it is a declaration of its
// own.
type reexport struct {
	reach        string
	invalid      bool
	module, name string
}

// origins answers the cross-file lookup questions for both the documents
// store and the stored facts. A module or package is asked for with the
// name wanted from it, because a file with a syntax error leaves only the names
// uncertain that its lost text spells. No name asks about the whole set.
type origins interface {
	crateOf(file File) cratePlace
	moduleOrigins(lang, module, name string) ([]decl, certainty, string)
	packageOrigins(lang, pkg, name string) ([]decl, certainty, string)
	locate(lang, from, written string) importTarget
	goPackage(dir string) ([]goFile, certainty, string)
	goPackageFunctions(dir, pkg, name string, includeTests bool) ([]decl, certainty, string)
	originDecls(origin decl, name string) []decl
	originReexport(origin decl, name string) (reexport, bool)
	// originStars lists the modules whose exports a module passes on.
	originStars(origin decl) []filefacts.Star
	pythonModuleKind(module string) (pythonModule, certainty, string)
}

var _ origins = (*analysis)(nil)

type originLeftOutDetail struct {
	Lang   string   `json:"lang"`
	Set    string   `json:"set"`
	Causes []string `json:"causes"`
	Paths  []string `json:"paths,omitempty"`
	Count  int      `json:"count"`
}

// leftOutIndex tracks which module, package, directory or language-wide sets
// are uncertain because the inventory is partial or files were left out.
type leftOutIndex struct {
	partial   bool
	byLang    map[string][]omission
	byPackage map[namespace][]omission
	byModule  map[namespace][]omission
	byGoDir   map[string][]omission
	visible   func(File) bool
	// unread holds the manifests of the layout that could not be used.
	unread  map[string]string
	emitted map[namespace]bool
}

func (l *leftOutIndex) init(partial bool, visible func(File) bool, unread map[string]string) {
	l.unread = unread
	l.partial = partial
	l.visible = visible
	l.byLang = map[string][]omission{}
	l.byPackage = map[namespace][]omission{}
	l.byModule = map[namespace][]omission{}
	l.byGoDir = map[string][]omission{}
	l.emitted = map[namespace]bool{}
}

func (l *leftOutIndex) add(ctx context.Context, s *Source, layout sourceLayout, o omission) error {
	f := o.file
	if f.Path == "" || o.reason == "missing_grammar" {
		return nil
	}
	switch moduleIdentityOf(f.Lang) {
	case pythonLayout, declaredPackage:
		l.byLang[f.Lang] = append(l.byLang[f.Lang], o)
	case headerPackage:
		pkg, known := o.header, o.header != ""
		if s != nil && !known {
			var err error
			if pkg, known, err = s.headerPackage(ctx, f); err != nil {
				return err
			}
		}
		if !known {
			l.byLang[f.Lang] = append(l.byLang[f.Lang], o)
			break
		}
		k := namespace{f.Lang, pkg}
		l.byPackage[k] = append(l.byPackage[k], o)
	case goDirectory:
		dir := path.Dir(f.Path)
		l.byGoDir[dir] = append(l.byGoDir[dir], o)
	case pathModule:
		for _, name := range layout.moduleKeys(f) {
			k := moduleKey(f.Lang, name)
			l.byModule[k] = append(l.byModule[k], o)
		}
	}
	return nil
}

// uncertain reports whether a left-out file could declare name in a module, or
// change what it means there.
func uncertain(list []omission, name, module string) bool {
	return slices.ContainsFunc(list, func(o omission) bool {
		if o.loss != nil && o.loss.unread != nil {
			return o.loss.unread(name, module)
		}
		return o.loss.hides(name)
	})
}

func (l *leftOutIndex) moduleLeftOut(lang, module, name string) (string, bool) {
	if moduleIdentityOf(lang) == pythonLayout {
		return l.pythonLeftOut(cmp.Or(name, module), module)
	}
	k := moduleKey(lang, module)
	om := l.byModule[k]
	if l.partial {
		if len(om) > 0 {
			return module, true
		}
		return "*", true
	}
	if uncertain(om, name, module) {
		return module, true
	}
	return "", false
}

// certainPlace doubts that a script's import leads elsewhere when the listing
// is incomplete: a file it leaves out can be what the specifier names.
func (l *leftOutIndex) certainPlace(lang string, to importTarget) importTarget {
	if l.partial && lang != "go" && to.place == placeElsewhere {
		to.place, to.name = placeUnread, "*"
	}
	return to
}

func (l *leftOutIndex) packageLeftOut(lang, pkg, name string) (string, bool) {
	name = cmp.Or(name, pkg)
	if moduleIdentityOf(lang) == headerPackage {
		if l.partial || uncertain(l.byLang[lang], name, pkg) {
			return "*", true
		}
		if om := l.byPackage[namespace{lang, pkg}]; uncertain(om, name, pkg) {
			return pkg, true
		}
		if dot := strings.LastIndexByte(pkg, '.'); dot > 0 {
			parent := pkg[:dot]
			if om := l.byPackage[namespace{lang, parent}]; uncertain(om, name, pkg) {
				return parent, true
			}
		}
		return "", false
	}
	if l.partial || uncertain(l.byLang[lang], name, pkg) {
		return "*", true
	}
	return "", false
}

func (l *leftOutIndex) goDirLeftOut(dir, name string, includeTests bool) (string, bool) {
	om := l.byGoDir[dir]
	if l.partial {
		for _, o := range om {
			if includeTests || !isGoTest(o.file.Path) {
				return dir, true
			}
		}
		return "*", true
	}
	for _, o := range om {
		if !includeTests && isGoTest(o.file.Path) {
			continue
		}
		if o.loss != nil && o.loss.unread != nil {
			if o.loss.unread(name, "") {
				return dir, true
			}
		} else if o.loss.hides(name) {
			return dir, true
		}
	}
	return "", false
}

func (l *leftOutIndex) pythonLeftOut(name, module string) (string, bool) {
	if l.partial || uncertain(l.byLang["python"], name, module) {
		return "*", true
	}
	return "", false
}

func (l *leftOutIndex) omissionsFor(lang, set string) []omission {
	if reason := l.unread[set]; reason != "" {
		return []omission{{file: File{Path: set, Lang: lang}, reason: reason}}
	}
	if set == "*" {
		return l.byLang[lang]
	}
	if moduleIdentityOf(lang) == goDirectory {
		if om := l.byGoDir[set]; len(om) > 0 {
			return om
		}
	}
	if moduleIdentityOf(lang) == headerPackage {
		if om := l.byPackage[namespace{lang, set}]; len(om) > 0 {
			return om
		}
	}
	return l.byModule[moduleKey(lang, set)]
}

func (l *leftOutIndex) emitDiagnostic(a *analysis, lang, set string) {
	if !a.request.calls() {
		return
	}
	key := namespace{lang, set}
	if l.emitted[key] {
		return
	}
	l.emitted[key] = true
	omissions := l.omissionsFor(lang, set)
	causeSet := map[string]bool{}
	if l.partial {
		causeSet["inventory_partial"] = true
	}
	seenPaths := map[string]bool{}
	var visiblePaths []string
	total := 0
	for _, o := range omissions {
		if o.reason != "" {
			causeSet[o.reason] = true
		}
		if o.file.Path == "" || seenPaths[o.file.Path] {
			continue
		}
		seenPaths[o.file.Path] = true
		total++
		if l.visible == nil || l.visible(o.file) {
			visiblePaths = append(visiblePaths, o.file.Path)
		}
	}
	causes := make([]string, 0, len(causeSet))
	for c := range causeSet {
		causes = append(causes, c)
	}
	slices.Sort(causes)
	slices.Sort(visiblePaths)
	if len(visiblePaths) > maxLeftOutPaths {
		visiblePaths = visiblePaths[:maxLeftOutPaths]
	}
	detail, err := json.Marshal(originLeftOutDetail{
		Lang:   lang,
		Set:    set,
		Causes: causes,
		Paths:  visiblePaths,
		Count:  total,
	})
	var detailVal any
	if err == nil {
		detailVal = string(detail)
	}
	a.rows.add("diagnostics", string(relation.ReasonOriginLeftOut), "resolution", "calls", nullable(lang), nil, nil, nil, nullable(set), detailVal, int64(1))
}

func (a *analysis) prepareOrigins(ctx context.Context, s *Source) error {
	if s != nil && s.bind != nil {
		a.leftOut, a.origins = s.bind.leftOut, s.bind
		a.leftOut.emitted = map[namespace]bool{}
		return nil
	}
	a.leftOut.init(a.incomplete, s.visible(), a.layout.unread)
	for _, o := range a.omissions {
		if err := a.leftOut.add(ctx, s, a.layout, o); err != nil {
			return err
		}
	}
	return nil
}

// visible reports which paths may be named, or nil when all may be.
func (s *Source) visible() func(File) bool {
	if s != nil {
		if v, ok := s.view.(PathVisibility); ok {
			return v.PathVisible
		}
	}
	return nil
}

func (a *analysis) noteLeftOut(lang, set string) {
	a.leftOut.emitDiagnostic(a, lang, set)
}

func (a *analysis) moduleOrigins(lang, module, name string) ([]decl, certainty, string) {
	if module == "" {
		return nil, certain, ""
	}
	k := moduleKey(lang, module)
	docs := a.modules[k]
	if len(docs) > 1 {
		return nil, uncertainAmbiguous, ""
	}
	if set, leftOut := a.leftOut.moduleLeftOut(lang, module, name); leftOut {
		return nil, uncertainLeftOut, set
	}
	var matched []decl
	for _, candidate := range docs {
		if candidate.unit.malformed && candidate.unit.loss.rebinds() {
			return nil, uncertainLeftOut, module
		}
		matched = append(matched, candidate.decls[0])
	}
	return matched, certain, ""
}

func (a *analysis) packageOrigins(lang, pkg, name string) ([]decl, certainty, string) {
	if pkg == "" {
		return nil, certain, ""
	}
	if set, leftOut := a.leftOut.packageLeftOut(lang, pkg, name); leftOut {
		return nil, uncertainLeftOut, set
	}
	return a.packages[namespace{lang, pkg}], certain, ""
}

func (a *analysis) locate(lang, from, written string) importTarget {
	return a.leftOut.certainPlace(lang, a.layout.locate(lang, from, written))
}

func (a *analysis) goPackage(dir string) ([]goFile, certainty, string) {
	if set, leftOut := a.leftOut.goDirLeftOut(dir, goClause, false); leftOut {
		return nil, uncertainLeftOut, set
	}
	return a.goFiles[dir], certain, ""
}

func (a *analysis) goPackageFunctions(dir, pkg, name string, includeTests bool) ([]decl, certainty, string) {
	if set, leftOut := a.leftOut.goDirLeftOut(dir, name, includeTests); leftOut {
		return nil, uncertainLeftOut, set
	}
	return a.goFunctions[goFunction{dir, pkg, name}], certain, ""
}

func (a *analysis) originDecls(origin decl, name string) []decl {
	d := a.docByPath[origin.file]
	if d == nil {
		return nil
	}
	syms := d.symbols[symbol{origin.index, name}]
	if len(syms) == 0 {
		return nil
	}
	out := make([]decl, 0, len(syms))
	for _, b := range syms {
		out = append(out, d.decls[b.index])
	}
	return out
}

func (a *analysis) originReexport(origin decl, name string) (reexport, bool) {
	d := a.docByPath[origin.file]
	if d == nil {
		return reexport{}, false
	}
	imp, ok := d.links.reexports[symbol{origin.index, name}]
	if !ok {
		return reexport{}, false
	}
	return reexport{reach: imp.reach, invalid: imp.invalid, module: imp.module, name: imp.name}, true
}

func (a *analysis) originStars(origin decl) []filefacts.Star {
	if d := a.docByPath[origin.file]; d != nil {
		return d.links.stars
	}
	return nil
}

func (a *analysis) pythonModuleKind(module string) (pythonModule, certainty, string) {
	if set, leftOut := a.leftOut.pythonLeftOut(lastSegment(module), module); leftOut {
		return pythonUnknown, uncertainLeftOut, set
	}
	k := moduleKey("python", module)
	candidates := a.modules[k]
	if len(candidates) != 1 || a.writes[module] {
		return pythonUnknown, certain, ""
	}
	return moduleKind(candidates[0].py, candidates[0].unit.malformed)
}

// moduleKind leaves the kind of a Python module open that a syntax error can
// hide.
func moduleKind(kind pythonModule, malformed bool) (pythonModule, certainty, string) {
	if malformed && kind == pythonUnknown {
		return kind, uncertainLeftOut, "*"
	}
	return kind, certain, ""
}

func (a *analysis) bindingOf(dec decl) (binding, bool) {
	d := a.docByPath[dec.file]
	if d == nil {
		return binding{}, false
	}
	b, ok := d.definitions[dec.index]
	return b, ok
}
