package graph

import (
	"path"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
)

// prefixBinding supplies cross-file resolution context for a prefix-scoped
// analysis. When index is non-nil, files outside prefix resolve through the
// whole-inventory export index; when index is nil, any set that could contain
// a file outside prefix is uncertain with reason outside_scope.
type prefixBinding struct {
	prefix string
	index  *summaryView
}

// combinedOrigins merges the documents store for files under prefix with the
// whole-inventory export index for files outside prefix. When index is nil,
// sets that could hold a file outside prefix return uncertainOutsideScope.
type combinedOrigins struct {
	prefix string
	local  *analysis
	index  *summaryView
}

var _ origins = (*combinedOrigins)(nil)

func (c *combinedOrigins) moduleOrigins(lang, module, name string) ([]decl, certainty, string) {
	if module == "" {
		return nil, certain, ""
	}
	if set, leftOut := c.local.leftOut.moduleLeftOut(lang, module, name); leftOut {
		return nil, uncertainLeftOut, set
	}
	if c.index == nil {
		if !moduleConfinedToPrefix(lang, module, c.prefix) {
			return nil, uncertainOutsideScope, module
		}
		return c.local.moduleOrigins(lang, module, name)
	}
	k := moduleKey(lang, module)
	var matched []decl
	for _, candidate := range c.local.modules[k] {
		if candidate.unit.malformed && candidate.unit.loss.rebinds() {
			return nil, uncertainLeftOut, module
		}
		matched = append(matched, candidate.decls[0])
		if len(matched) > MaxCandidates {
			break
		}
	}
	if len(matched) <= MaxCandidates {
		for _, ef := range c.index.modules[k] {
			if relation.MatchesPrefix(ef.file.Path, c.prefix) || !ef.hasRoot {
				continue
			}
			if ef.rebinds {
				return nil, uncertainLeftOut, module
			}
			matched = append(matched, c.index.declFrom(ef.file, ef.rootDecl))
			if len(matched) > MaxCandidates {
				break
			}
		}
	}
	if len(matched) > 1 {
		return nil, uncertainAmbiguous, ""
	}
	return matched, certain, ""
}

func (c *combinedOrigins) packageOrigins(lang, pkg, name string) ([]decl, certainty, string) {
	if pkg == "" {
		return nil, certain, ""
	}
	if set, leftOut := c.local.leftOut.packageLeftOut(lang, pkg, name); leftOut {
		return nil, uncertainLeftOut, set
	}
	if c.index == nil {
		return nil, uncertainOutsideScope, "*"
	}
	k := namespace{lang, pkg}
	localDecls := c.local.packages[k]
	extEntries := c.index.pkgEntries[k]
	if len(extEntries) == 0 {
		return localDecls, certain, ""
	}
	out := make([]decl, 0, len(localDecls)+len(extEntries))
	out = append(out, localDecls...)
	for _, e := range extEntries {
		if relation.MatchesPrefix(e.file.Path, c.prefix) {
			continue
		}
		out = append(out, c.index.declFrom(e.file, e.decl))
	}
	return out, certain, ""
}

// locate cannot tell without the index which files outside the prefix a
// script's import could name.
func (c *combinedOrigins) locate(lang, from, written string) importTarget {
	to := c.local.locate(lang, from, written)
	if c.index != nil || !has(webLanguages, lang) || to.place == placeUnread {
		return to
	}
	if webRelative(written) {
		if target, ok := within(path.Dir(from), written); ok && relation.MatchesPrefix(target, c.prefix) {
			return to
		}
	}
	return importTarget{place: placeOutsideScope, requirement: to.requirement, module: to.module}
}

func (c *combinedOrigins) goPackage(dir string) ([]goFile, certainty, string) {
	if set, leftOut := c.local.leftOut.goDirLeftOut(dir, goClause); leftOut {
		return nil, uncertainLeftOut, set
	}
	if c.index == nil {
		if !goDirConfinedToPrefix(dir, c.prefix) {
			return nil, uncertainOutsideScope, dir
		}
		return c.local.goFiles[dir], certain, ""
	}
	files := slices.Clone(c.local.goFiles[dir])
	for _, f := range c.index.goFiles[dir] {
		if !relation.MatchesPrefix(f.path, c.prefix) {
			files = append(files, f)
		}
	}
	return files, certain, ""
}

func (c *combinedOrigins) goPackageFunctions(dir, pkg, name string) ([]decl, certainty, string) {
	if set, leftOut := c.local.leftOut.goDirLeftOut(dir, name); leftOut {
		return nil, uncertainLeftOut, set
	}
	if c.index == nil {
		if !goDirConfinedToPrefix(dir, c.prefix) {
			return nil, uncertainOutsideScope, dir
		}
		return c.local.goFunctions[goFunction{dir, pkg, name}], certain, ""
	}
	k := goFunction{dir, pkg, name}
	localDecls := c.local.goFunctions[k]
	extEntries := c.index.goFuncs[k]
	if len(extEntries) == 0 {
		return localDecls, certain, ""
	}
	out := make([]decl, 0, len(localDecls)+len(extEntries))
	out = append(out, localDecls...)
	for _, e := range extEntries {
		if relation.MatchesPrefix(e.file.Path, c.prefix) {
			continue
		}
		out = append(out, c.index.declFrom(e.file, e.decl))
	}
	return out, certain, ""
}

func (c *combinedOrigins) originDecls(origin decl, name string) []decl {
	if c.local.docByPath[origin.file] != nil {
		return c.local.originDecls(origin, name)
	}
	if c.index != nil {
		return c.index.originDecls(origin, name)
	}
	return nil
}

func (c *combinedOrigins) originReexport(origin decl, name string) (reexport, bool) {
	if c.local.docByPath[origin.file] != nil {
		return c.local.originReexport(origin, name)
	}
	if c.index != nil {
		return c.index.originReexport(origin, name)
	}
	return reexport{}, false
}

func (c *combinedOrigins) originStars(origin decl) []string {
	if c.local.docByPath[origin.file] != nil {
		return c.local.originStars(origin)
	}
	if c.index != nil {
		return c.index.originStars(origin)
	}
	return nil
}

func (c *combinedOrigins) pythonModuleKind(module string) (pythonModule, certainty, string) {
	if set, leftOut := c.local.leftOut.pythonLeftOut(lastSegment(module)); leftOut {
		return pythonUnknown, uncertainLeftOut, set
	}
	if c.index == nil {
		return pythonUnknown, uncertainOutsideScope, "*"
	}
	if c.local.writes[module] || c.index.writes[module] {
		return pythonUnknown, certain, ""
	}
	k := moduleKey("python", module)
	var kind pythonModule
	count, malformed := 0, false
	for _, candidate := range c.local.modules[k] {
		count++
		kind, malformed = candidate.py, candidate.unit.malformed
	}
	for _, ef := range c.index.modules[k] {
		if relation.MatchesPrefix(ef.file.Path, c.prefix) {
			continue
		}
		count++
		kind, malformed = ef.py, ef.recovered
	}
	if count != 1 {
		return pythonUnknown, certain, ""
	}
	return moduleKind(kind, malformed)
}

// moduleConfinedToPrefix reports whether every file path that can produce
// module in lang under dotted() must satisfy relation.MatchesPrefix(path, prefix).
//
// Because dotted() collapses '/' and literal '.' to '.', any '.' in module can
// match either '/' or '.' in an admissible path, so prefix cannot prove
// confinement across a '.' boundary. Python is never confined because an unread
// file outside prefix can mutate any imported module or define a package root.
func moduleConfinedToPrefix(lang, module, prefix string) bool {
	if moduleIdentityOf(lang) == pythonLayout || module == "" || prefix == "" {
		return false
	}
	if has(webLanguages, lang) {
		return relation.MatchesPrefix(module, prefix)
	}
	if len(prefix) > len(module) {
		return false
	}
	return !strings.Contains(module[:len(prefix)], ".") && relation.MatchesPrefix(module, prefix)
}

func goDirConfinedToPrefix(dir, prefix string) bool {
	if dir == "" || dir == "." {
		return false
	}
	return relation.MatchesPrefix(dir+"/", prefix)
}

func asciiLower(s string) string {
	var b strings.Builder
	for i := range len(s) {
		c := s[i]
		if 'A' <= c && c <= 'Z' {
			if b.Len() == 0 {
				b.Grow(len(s))
				b.WriteString(s[:i])
			}
			b.WriteByte(c + 'a' - 'A')
		} else if b.Len() > 0 {
			b.WriteByte(c)
		}
	}
	if b.Len() == 0 {
		return s
	}
	return b.String()
}
