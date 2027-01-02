// Package reach finds production code no shipped program reaches: functions and
// other declarations, context keys read but never set, and tables and columns
// nothing reads.
//
// A program is loaded once per target GOOS without tests. A function is dead
// only when every GOOS that compiles it leaves it unreachable from the roots.
// A GOOS whose cgo files this host cannot type-check is not loaded; a function
// its own files name counts as reached.
package reach

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/archlint"

	"golang.org/x/tools/go/packages"
	"golang.org/x/tools/go/types/typeutil"
)

// archlint.Finding kinds.
const (
	KindDeadFunc        = "dead-func"
	KindUnsetCtxKey     = "unset-context-key"
	KindWriteOnlyTable  = "write-only-table"
	KindWriteOnlyColumn = "write-only-column"
)

// Config selects the program and what is reported.
type Config struct {
	Dir      string
	Patterns []string // main packages that ship or run
	// Scope adds packages whose functions are judged even when no root
	// imports them, so a whole unimported package is reported too.
	Scope []string
	GOOS  []string
	// Unloaded platforms are supported but cannot be type-checked here.
	Unloaded []string
	Tags     []string
	// Report limits findings to matching package paths; Skip removes
	// test-support packages that only tests import.
	Report *regexp.Regexp
	Skip   []*regexp.Regexp
	// Schema is the complete fresh schema; empty skips the liveness of tables
	// and columns, including the columns of stores that code creates.
	Schema string
	// Queried names the //go:embed variables, as "import/path.name", whose
	// tables users read with SQL of their own. No program needs to read their
	// columns. That also covers tables there that users fill for a program, so
	// a column the program stops reading is not reported.
	Queried []string
	// Product names the main packages that ship to users; what only other
	// roots reach does not count as the product emitting or reading anything.
	Product []string
	// Emitters judges declared codes, facts and anchors against what the
	// product reaches; nil skips them.
	Emitters *Emitters
	// ConfigFields reports YAML keys the product decodes but never reads.
	ConfigFields bool
}

// pass is one GOOS load: what it compiles and what its roots reach.
type pass struct {
	compiled  map[string]archlint.Finding // dead-func key → finding for every reported source func
	reachable map[string]bool
	reads     map[string]bool    // tables a reachable function names in a read
	texts     map[sqlText]string // strings reachable functions hold → position
	keysSet   map[string]bool
	keysRead  map[string]archlint.Finding
	embedded  map[types.Object]string // //go:embed variables → their file's text
	queried   map[sqlText]bool        // scoped schemas Config.Queried names
	declared  map[string]archlint.Finding
	used      map[string]bool
	product   productFlow
	config    configFlow
}

// Run loads each GOOS and combines the passes.
func Run(cfg Config) ([]archlint.Finding, error) {
	if len(cfg.GOOS) == 0 {
		return nil, fmt.Errorf("reach: no GOOS")
	}
	abs, err := filepath.Abs(cfg.Dir)
	if err != nil {
		return nil, err
	}
	cfg.Dir = abs
	named, err := namedByUnloaded(cfg)
	if err != nil {
		return nil, err
	}
	var passes []*pass
	for _, goos := range cfg.GOOS {
		p, err := load(cfg, goos, named)
		if err != nil {
			return nil, fmt.Errorf("reach: GOOS=%s: %w", goos, err)
		}
		passes = append(passes, p)
		runtime.GC()
	}
	out := deadFuncs(passes)
	out = append(out, unsetKeys(passes)...)
	out = append(out, unusedDeclarations(passes)...)
	if (cfg.Emitters != nil || cfg.ConfigFields) && len(cfg.Product) == 0 {
		return nil, fmt.Errorf("reach: product checks need product roots")
	}
	if cfg.Emitters != nil {
		out = append(out, cfg.Emitters.findings(passes)...)
	}
	if cfg.ConfigFields {
		out = append(out, unreadConfigFields(passes)...)
	}
	if cfg.Schema != "" {
		tables, err := ParseSchema(cfg.Schema)
		if err != nil {
			return nil, err
		}
		for i := range tables.Tables {
			tables.Tables[i].Pos = relPath(cfg.Dir, tables.Tables[i].Pos)
		}
		for i := range tables.Columns {
			tables.Columns[i].Pos = relPath(cfg.Dir, tables.Columns[i].Pos)
		}
		unread := writeOnlyTables(tables, passes)
		out = append(out, unread...)
		out = append(out, writeOnlyColumns(tables, unread, passes)...)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Kind != out[j].Kind {
			return out[i].Kind < out[j].Kind
		}
		return out[i].Key < out[j].Key
	})
	return out, nil
}

func (cfg Config) reported(pkgPath string) bool {
	if cfg.Report != nil && !cfg.Report.MatchString(pkgPath) {
		return false
	}
	return !slices.ContainsFunc(cfg.Skip, func(re *regexp.Regexp) bool { return re.MatchString(pkgPath) })
}

func load(cfg Config, goos string, named namedFuncs) (*pass, error) {
	loaded, err := loadProgram(cfg, goos, named)
	if err != nil {
		return nil, err
	}
	prog := loaded.prog

	p := &pass{
		compiled:  map[string]archlint.Finding{},
		reachable: map[string]bool{},
		reads:     map[string]bool{},
		texts:     map[sqlText]string{},
		keysSet:   map[string]bool{},
		keysRead:  map[string]archlint.Finding{},
		embedded:  loaded.embedded,
		queried:   queriedTexts(cfg.Queried, loaded.embedded),
		declared:  map[string]archlint.Finding{},
		used:      map[string]bool{},
	}

	{
		res := reachedFrom(prog, loaded.roots)
		reachablePos := map[token.Position]bool{}
		for fn := range res.Reachable {
			if fn.Pos().IsValid() {
				reachablePos[prog.Fset.Position(fn.Pos())] = true
			}
			scanFunction(prog.Fset, fn, cfg, p)
		}
		liveIfaceMethods := reachableInterfaceMethods(prog.Fset, loaded.repoInterfaces, &res.RuntimeTypes, reachablePos)
		for _, s := range loaded.sources {
			if isMarkerMethod(s, loaded.interfaces[s.fn.Pkg()]) {
				continue
			}
			pos := prog.Fset.Position(s.fn.Pos())
			// cgo writes its generated sources to the build cache; only the
			// module's own files can be edited.
			if !strings.HasPrefix(pos.Filename, cfg.Dir+string(filepath.Separator)) {
				continue
			}
			if named.has(s.fn) {
				reachablePos[pos] = true
			}
			if !reachablePos[pos] && isUninstantiatedSiblingMethod(s.fn, pos, prog.Fset, loaded.pkgStructs[s.fn.Pkg()], loaded.repoInterfaces, liveIfaceMethods, &res.RuntimeTypes, reachablePos) {
				continue
			}
			p.compiled[s.key] = archlint.Finding{
				Kind: KindDeadFunc, Key: s.key, Pos: relPos(cfg.Dir, pos),
				Message: "no shipped program reaches " + s.key,
			}
			if reachablePos[pos] {
				p.reachable[s.key] = true
			}
		}
		resolveUsedDeclarations(loaded, reachablePos, p)
	}
	// Release type-graph references before product RTA and before returning
	// the pass so go/types graphs are not pinned across GOOS iterations.
	p.embedded = nil
	loaded.embedded = nil
	loaded.sources = nil
	loaded.interfaces = nil
	loaded.repoInterfaces = nil
	loaded.pkgStructs = nil
	loaded.declared = nil
	loaded.rootDeclUses = nil
	loaded.funcDeclUses = nil
	loaded.declDeps = nil

	if len(loaded.productRoots) > 0 {
		productRes := reachedFrom(prog, loaded.productRoots)
		p.product = scanProduct(prog, productRes, cfg)
		if cfg.ConfigFields {
			p.config = scanConfig(prog, productRes, cfg)
		}
	}
	return p, nil
}

// mainPaths lists the import paths the root patterns name, without loading
// their syntax a second time.
func mainPaths(lc *packages.Config, patterns []string) (map[string]bool, error) {
	light := *lc
	light.Mode = packages.NeedName
	pkgs, err := packages.Load(&light, patterns...)
	if err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for _, p := range pkgs {
		out[p.PkgPath] = true
	}
	return out, nil
}

// deadFuncs reports a function dead when no GOOS that compiles it reaches it.
// Platform variants share a key, so each of their declarations is reported,
// keyed by its file.
func deadFuncs(passes []*pass) []archlint.Finding {
	dead := map[string]map[string]archlint.Finding{}
	live := map[string]bool{}
	for _, p := range passes {
		for key, f := range p.compiled {
			if p.reachable[key] {
				live[key] = true
				continue
			}
			if dead[key] == nil {
				dead[key] = map[string]archlint.Finding{}
			}
			dead[key][declFile(f.Pos)] = f
		}
	}
	var out []archlint.Finding
	for key, decls := range dead {
		if live[key] {
			continue
		}
		for file, f := range decls {
			if len(decls) > 1 {
				f.Key = key + "@" + path.Base(file)
			}
			out = append(out, f)
		}
	}
	return out
}

// declFile is the file part of a "file:line:column" position.
func declFile(pos string) string {
	file, _, _ := strings.Cut(pos, ":")
	return file
}

func prettyFuncName(fn *types.Func) string {
	if recv := fn.Signature().Recv(); recv != nil {
		t := recv.Type()
		if ptr, ok := t.(*types.Pointer); ok {
			t = ptr.Elem()
		}
		if named, ok := t.(*types.Named); ok {
			return named.Obj().Name() + "." + fn.Name()
		}
	}
	return fn.Name()
}

// isMarkerMethod reports an empty unexported method that seals a package
// interface; nothing calls it by design.
func isMarkerMethod(s sourceFunc, interfaces []*types.Interface) bool {
	sig := s.fn.Signature()
	if !s.emptyBody || sig.Recv() == nil || ast.IsExported(s.fn.Name()) || sig.Params().Len() > 0 || sig.Results().Len() > 0 {
		return false
	}
	return slices.ContainsFunc(interfaces, func(iface *types.Interface) bool {
		return types.Implements(sig.Recv().Type(), iface)
	})
}

func reachableInterfaceMethods(fset *token.FileSet, ifaces []*types.Interface, runtimeTypes *typeutil.Map, reachablePos map[token.Position]bool) map[*types.Interface]map[string]bool {
	out := map[*types.Interface]map[string]bool{}
	rts := runtimeTypes.Keys()
	for _, iface := range ifaces {
		for _, rt := range rts {
			if !types.Implements(rt, iface) {
				continue
			}
			mset := types.NewMethodSet(rt)
			for i := 0; i < iface.NumMethods(); i++ {
				im := iface.Method(i)
				if sel := mset.Lookup(im.Pkg(), im.Name()); sel != nil && reachablePos[fset.Position(sel.Obj().Pos())] {
					if out[iface] == nil {
						out[iface] = map[string]bool{}
					}
					out[iface][im.Name()] = true
				}
			}
		}
	}
	return out
}

// isUninstantiatedSiblingMethod reports a method on an uninstantiated struct
// (such as an in-memory test double) that exists solely to satisfy a
// repository interface whose sibling implementation a shipped program reaches.
func isUninstantiatedSiblingMethod(
	fn *types.Func,
	pos token.Position,
	fset *token.FileSet,
	structs []*types.Named,
	ifaces []*types.Interface,
	live map[*types.Interface]map[string]bool,
	runtimeTypes *typeutil.Map,
	reachablePos map[token.Position]bool,
) bool {
	if fn.Signature().Recv() == nil || !ast.IsExported(fn.Name()) {
		return false
	}
	for _, st := range structs {
		ptr := types.NewPointer(st)
		if runtimeTypes.At(st) != nil || runtimeTypes.At(ptr) != nil {
			continue
		}
		mset := types.NewMethodSet(ptr)
		sel := mset.Lookup(fn.Pkg(), fn.Name())
		if sel == nil || fset.Position(sel.Obj().Pos()) != pos {
			continue
		}
		anyReachable := false
		for i := 0; i < mset.Len(); i++ {
			if reachablePos[fset.Position(mset.At(i).Obj().Pos())] {
				anyReachable = true
				break
			}
		}
		if anyReachable {
			continue
		}
		if slices.ContainsFunc(ifaces, func(iface *types.Interface) bool {
			return live[iface][fn.Name()] && types.Implements(ptr, iface)
		}) {
			return true
		}
	}
	return false
}
