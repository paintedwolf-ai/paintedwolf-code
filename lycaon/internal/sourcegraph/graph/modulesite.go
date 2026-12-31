package graph

import (
	"cmp"
	"slices"
	"strconv"
	"strings"
)

// importTarget is where an import, as its file writes it, leads.
type importTarget struct {
	place importPlace
	// name is the module as the analysis keys it: a package directory for Go,
	// a file without its extension for JavaScript and TypeScript. For
	// placeUnread it is the manifest instead.
	name string
	// requirement is the packages row that decides the import, if a manifest
	// asks for its package.
	requirement string
	// module is the import with the name its package has, where the manifest or
	// the import gives it another one.
	module string
}

type importPlace uint8

const (
	// placeElsewhere is outside this inventory: the standard library, or a
	// package that is not part of the project.
	placeElsewhere importPlace = iota
	// placeHere is a module of this inventory.
	placeHere
	// placeNoModule is an import in a file that belongs to no module.
	placeNoModule
	// placeUnread is decided by a manifest that could not be used.
	placeUnread
	// placeOutsideScope may be decided by files outside the analyzed prefix.
	placeOutsideScope
)

// locate finds what an import written in the file from refers to.
func (l sourceLayout) locate(lang, from, written string) importTarget {
	switch {
	case lang == "python" && strings.HasPrefix(written, "."):
		return l.relativePython(from, written)
	case lang == "go":
		return l.golang.locate(from, written)
	case has(crateLanguages, lang):
		return l.locateCrate(lang, from, written)
	case lang == "dart":
		return l.dart.locate(from, written)
	case has(webLanguages, lang):
		return l.web.locate(from, written)
	}
	return importTarget{place: placeHere, name: written}
}

// packageRow is a package that a manifest declares or requires.
type packageRow struct {
	path      string
	line      int
	declares  bool
	ecosystem string
	name      string
	// version is as the manifest writes it, a range included.
	version string
	// local is the directory a required package is taken from by path.
	local string
}

func (r packageRow) role() string {
	if r.declares {
		return "declares"
	}
	return "requires"
}

func (r packageRow) id() string {
	return fingerprint("package", r.path, strconv.Itoa(r.line), r.role(), r.ecosystem, r.name)
}

// packageRows collects what all manifests of an inventory say.
type packageRows struct{ list []packageRow }

func (p *packageRows) add(r packageRow) string {
	p.list = append(p.list, r)
	return r.id()
}

func (p *packageRows) sorted() []packageRow {
	return slices.SortedFunc(slices.Values(p.list), func(a, b packageRow) int {
		return cmp.Or(cmp.Compare(a.path, b.path), cmp.Compare(a.line, b.line), cmp.Compare(a.name, b.name))
	})
}
