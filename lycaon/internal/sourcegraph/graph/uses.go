package graph

import (
	"context"
	"path"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/filekind"
	"github.com/lycaon/lycaon/internal/sourcegraph/filefacts"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
)

// UsesOutcome says how much was read of what can hold a use.
type UsesOutcome uint8

const (
	// UsesUnknown means that nothing could be asked.
	UsesUnknown UsesOutcome = iota
	// UsesTooMany means that the limit does not cover the files to read.
	UsesTooMany
	// UsesReadInPart means that a use can be missing.
	UsesReadInPart
	// UsesReadWhole is the only outcome in which no uses means that there are
	// none.
	UsesReadWhole
)

// UseKind says what a place does with a declaration.
type UseKind uint8

const (
	// UseNames is a place that says the name without calling it, so that
	// calls the source does not show can follow from it.
	UseNames UseKind = iota
	// UseMayCall is a call of the name that the source does not decide.
	UseMayCall
	UseCalls
)

// Use is one place that uses a declaration, under the name written there.
type Use struct {
	Place
	Name string
	Kind UseKind
}

// UseLimit bounds the files a question reads and their size.
type UseLimit struct {
	Files int
	Bytes int64
}

// Uses answers where a declaration is used.
type Uses struct {
	Outcome UsesOutcome
	Places  []Use
	// Mentioning counts the files whose text holds the name.
	Mentioning int
	// Files and Bytes were read as syntax, Partial of the files not whole.
	Files, Partial int
	Bytes          int64
}

// Uses returns the uses of the declaration that starts at a place.
func (s *Source) Uses(ctx context.Context, at Place, limit UseLimit) (Uses, error) {
	return s.uses(ctx, at, "", limit)
}

// UsesOfRemoved returns the calls that led to a function which its file no
// longer declares, and the other places that still say its name.
func (s *Source) UsesOfRemoved(ctx context.Context, file, name string, limit UseLimit) (Uses, error) {
	return s.uses(ctx, Place{Path: file}, name, limit)
}

type useSearch struct {
	*reach
	target File
	// index is the node of the declaration, or 0 when it is gone.
	index int
	// names are the ones the declaration can be reached by.
	names []string
	found Uses
}

func (s *Source) uses(ctx context.Context, at Place, removed string, limit UseLimit) (Uses, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ctx, err := s.acquisition(ctx)
	if err != nil {
		return Uses{}, err
	}
	r, err := s.newReach(ctx)
	if err != nil {
		return Uses{}, err
	}
	defer r.release()
	r.most = &limit
	q := &useSearch{reach: r, target: File{Path: at.Path, Lang: filekind.LanguageForPath(at.Path)}}
	if removed != "" {
		q.names = []string{removed}
	} else if err := q.declaration(at); err != nil {
		return Uses{}, err
	}
	if !r.tooMany && (len(q.names) == 0 || lastWord(q.names[0]) == "") {
		return Uses{}, s.valid(ctx)
	}
	files, whole := q.candidates()
	for _, f := range files {
		if r.err != nil || r.tooMany {
			break
		}
		if err := q.search(ctx, f); err != nil {
			return Uses{}, err
		}
	}
	if r.err != nil {
		return Uses{}, r.err
	}
	q.found.Files, q.found.Bytes = r.readFiles, r.readBytes
	switch {
	case r.tooMany:
		q.found.Places, q.found.Outcome = nil, UsesTooMany
	case !whole || q.found.Partial > 0 || r.leftOut.partial:
		q.found.Outcome = UsesReadInPart
	default:
		q.found.Outcome = UsesReadWhole
	}
	return q.found, s.valid(ctx)
}

// declaration finds the declaration that starts at a place.
func (q *useSearch) declaration(at Place) error {
	files, err := q.pin(at.Path)
	if err != nil || len(files) != 1 {
		return err
	}
	q.target = files[0]
	q.need(files)
	if q.err != nil || q.docByPath[at.Path] == nil {
		return q.err
	}
	doc := q.docByPath[at.Path]
	for _, d := range doc.decls {
		if d.index != 0 && d.node.Line == at.Line && d.node.Column == at.Column {
			q.index, q.names = d.index, []string{strings.Clone(lastSegment(d.name))}
			break
		}
	}
	return nil
}

// candidates reads the files that say a name of the declaration. A re-export
// can give it a further name. It reports whether these are all such files.
func (q *useSearch) candidates() ([]File, bool) {
	var out []File
	seen := map[string]bool{}
	origins := []File{q.target}
	whole := true
	for next := 0; next < len(q.names) && q.err == nil && !q.tooMany; next++ {
		var fresh []File
		for _, f := range q.mentioning(q.names[next]) {
			if !seen[f.Path] {
				seen[f.Path] = true
				fresh = append(fresh, f)
			}
		}
		q.found.Mentioning += len(fresh)
		if !q.fits(fresh) {
			fresh, whole = q.importing(fresh, origins), false
		}
		q.need(fresh)
		out = append(out, fresh...)
		for _, f := range fresh {
			ef := q.docByPath[f.Path]
			if ef == nil {
				continue
			}
			for sym, again := range ef.reexports {
				if !slices.Contains(q.names, again.name) {
					continue
				}
				origins = append(origins, f)
				if !slices.Contains(q.names, sym.name) {
					q.names = append(q.names, sym.name)
				}
			}
		}
	}
	return out, whole
}

// useFamily joins the languages whose files import each other.
func useFamily(lang string) string {
	if lang == "vue" {
		lang = "javascript"
	}
	return moduleKey(lang, "").lang
}

// mentioning returns the files of the declaration's language that say a name.
func (q *useSearch) mentioning(name string) []File {
	family := useFamily(q.target.Lang)
	var files []File
	for _, f := range q.inventory {
		// Only the text of a file without an extension shows its language.
		if f.Lang == "" || useFamily(f.Lang) == family {
			files = append(files, f)
		}
	}
	files = q.holding(files, lastWord(name))
	if q.near == nil || q.err != nil || len(files) == 0 {
		return files
	}
	paths := make([]string, len(files))
	for i, f := range files {
		paths[i] = f.Path
	}
	files, q.err = q.pin(paths...)
	return slices.DeleteFunc(files, func(f File) bool { return useFamily(f.Lang) != family })
}

func (q *useSearch) holding(files []File, word string) []File {
	if q.near == nil || q.err != nil || word == "" {
		return files
	}
	files, q.err = q.near.Mentioning(q.ctx, files, word)
	return files
}

// importing keeps the files beside an origin and those that say the last word
// of a module or package it is imported by.
func (q *useSearch) importing(files, origins []File) []File {
	keep := map[string]bool{}
	for _, origin := range origins {
		words := map[string]bool{}
		for _, name := range q.layout.moduleNames(origin) {
			words[lastWord(name)] = true
		}
		for pkg, entries := range q.packages {
			if slices.ContainsFunc(entries, func(e decl) bool { return e.file == origin.Path }) {
				words[lastWord(pkg.name)] = true
			}
		}
		delete(words, "")
		for _, f := range files {
			keep[f.Path] = keep[f.Path] || path.Dir(f.Path) == path.Dir(origin.Path)
		}
		for word := range words {
			for _, f := range q.holding(files, word) {
				keep[f.Path] = true
			}
		}
	}
	return slices.DeleteFunc(slices.Clone(files), func(f File) bool { return !keep[f.Path] })
}

// search collects the uses in one file.
func (q *useSearch) search(ctx context.Context, f File) error {
	if _, ok := providers[f.Lang]; !ok || f.Size > MaxFileBytes {
		q.found.Partial++
		return nil
	}
	s := q.source
	e, err := s.cache.get(ctx, key{s.version, f}, s.parser, s.view, s.transient)
	if unreadable(err) {
		q.found.Partial++
		return nil
	}
	if err != nil {
		return err
	}
	defer s.cache.unpin(e)
	var charged []func()
	defer func() { rollbackSlice(&charged, 0) }()
	if err := s.chargeTo(ctx, &charged, demand{"calls": true}.estimate(e.data)); err != nil {
		return err
	}
	d, err := bindAlone(ctx, e.data, q.layout)
	if err != nil {
		return err
	}
	if e.data.malformed || len(e.data.gaps) > 0 {
		q.found.Partial++
	}
	names, settled := q.settled(d)
	q.calls(d, names, settled)
	q.mentions(e.data, names, settled)
	return ctx.Err()
}

// settled returns the names the declaration has in a file, and marks the nodes
// that say one of them only to declare or import something.
func (q *useSearch) settled(d *document) ([]string, []bool) {
	u := d.unit
	names := slices.Clone(q.names)
	settled := make([]bool, len(u.nodes))
	for _, table := range []map[symbol]imported{d.links.imports, d.links.reexports} {
		for k, imp := range table {
			if slices.Contains(q.names, lastSegment(imp.name)) && !slices.Contains(names, k.name) {
				names = append(names, k.name)
			}
			settled[imp.node] = imp.node > 0
		}
	}
	for i, n := range u.nodes {
		if n.Parent > 0 && settled[n.Parent] {
			settled[i] = true
		}
	}
	for i, dec := range d.decls {
		root := u.field(i, "name", "declarator")
		if root < 0 {
			root = i
		}
		if leaf := u.namedLeaf(root, dec.name, false); i > 0 && leaf >= 0 {
			settled[leaf] = true
		}
	}
	return names, settled
}

// calls collects the calls that run or may run the declaration.
func (q *useSearch) calls(d *document, names []string, settled []bool) {
	u := d.unit
	for i, n := range u.nodes {
		if u.fault(i) || !d.callSite(i) {
			continue
		}
		written := u.calledAsName(i)
		c := d.callReference(i)
		named := written != "" && slices.Contains(names, written) ||
			c.deferred.kind != deferNone && slices.Contains(q.names, lastSegment(c.deferred.name))
		kind, uses := q.callUse(d, c, named)
		if leaf := u.calledName(i); leaf >= 0 {
			n = u.nodes[leaf]
			settled[leaf] = settled[leaf] || uses || named
		}
		if uses {
			q.found.Places = append(q.found.Places, Use{Place{u.file.Path, n.Line, n.Column}, strings.Clone(written), kind})
		}
	}
}

// mentions collects the places that say a name and are not yet settled.
func (q *useSearch) mentions(u *unit, names []string, settled []bool) {
	for i, n := range u.nodes {
		if u.first[i] != 0 || settled[i] || u.fault(i) || strings.Contains(n.Kind, "comment") {
			continue
		}
		text := u.raw(i)
		if at := slices.IndexFunc(names, func(name string) bool { return saysWord(text, name) }); at >= 0 {
			q.found.Places = append(q.found.Places, Use{Place{u.file.Path, n.Line, n.Column}, names[at], UseNames})
		}
	}
}

// saysWord reports a name in a text that is not part of a longer one.
func saysWord(text, name string) bool {
	for from := 0; name != ""; from++ {
		at := strings.Index(text[from:], name)
		if at < 0 {
			return false
		}
		from += at
		before, _ := utf8.DecodeLastRuneInString(text[:from])
		after, _ := utf8.DecodeRuneInString(text[from+len(name):])
		if !filefacts.WordRune(before) && !filefacts.WordRune(after) {
			return true
		}
	}
	return false
}

func (u *unit) calledAsName(site int) string {
	_, member := u.receiver(site)
	leaf := -1
	if member >= 0 || !u.invokesReceiver(site) && !u.computed(u.callee(site)) {
		leaf = u.calledName(site)
	}
	if leaf < 0 {
		return ""
	}
	name := u.name(leaf)
	if !has("bash powershell", u.file.Lang) {
		name = lastSegment(name)
	}
	return name
}

// callUse decides whether a call runs the declaration. A named call is written
// with one of its names.
func (q *useSearch) callUse(d *document, c callReference, named bool) (UseKind, bool) {
	if c.deferred.kind != deferNone && named {
		c.options, c.basis = bindDeferred(q, func(string, string) {}, d.caller(), c.deferred)
	}
	target := slices.ContainsFunc(c.options, func(dec decl) bool {
		return q.index != 0 && dec.file == q.target.Path && dec.index == q.index
	})
	elsewhere := len(c.options) > 0 && len(c.options) <= MaxCandidates && !namedOnly(c.basis)
	switch {
	case target && proven(c.options, c.basis), q.index == 0 && named && !elsewhere && q.ledToTarget(d, c):
		return UseCalls, true
	case target, named && !elsewhere:
		return UseMayCall, true
	}
	return UseNames, false
}

// ledToTarget reports a call that finds nothing where the removed declaration
// was.
func (q *useSearch) ledToTarget(d *document, c callReference) bool {
	ref := c.deferred
	switch ref.kind {
	case deferNone, deferNamed:
		return d.unit.file.Path == q.target.Path && c.basis == relation.ReasonUnresolvedTarget && !strings.ContainsAny(c.target, nameSeparators)
	case deferGoPackage:
		return c.basis == relation.ReasonUnresolvedTarget && q.target.Lang == "go" && ref.dir == path.Dir(q.target.Path)
	}
	module, name := ref.module, ref.name
	for range MaxCandidates {
		if slices.Contains(q.layout.moduleNames(q.target), module) ||
			slices.ContainsFunc(q.packages[namespace{ref.lang, module}], func(e decl) bool { return e.file == q.target.Path }) {
			return true
		}
		origins, cert, _ := q.moduleOrigins(ref.lang, module, name)
		if cert != certain || len(origins) != 1 {
			return false
		}
		next, ok := q.originReexport(origins[0], name)
		if !ok || next.invalid {
			return false
		}
		module, name = next.module, next.name
	}
	return false
}
