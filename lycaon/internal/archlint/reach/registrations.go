package reach

import (
	"go/token"
	"go/types"
	"path"

	"golang.org/x/tools/go/callgraph/rta"
	"golang.org/x/tools/go/ssa"
)

// Host functions can be filtered by the current declaration before install.
// Trace only the backing arrays that feed the returned registration slice.
func (f productFlow) registeredProviders(prog *ssa.Program, res *rta.Result) {
	for _, pkg := range prog.AllPackages() {
		build := pkg.Func("buildHostBindingRegistrations")
		if build == nil || pkg.Var("hostTypedDomainBindings") == nil {
			continue
		}
		if _, ok := res.Reachable[build]; !ok {
			continue
		}
		installed := map[ssa.Value]bool{}
		seen := map[ssa.Value]bool{}
		for _, block := range build.Blocks {
			if ret, ok := block.Instrs[len(block.Instrs)-1].(*ssa.Return); ok && len(ret.Results) > 0 {
				traceBindingArrays(pkg, ret.Results[0], installed, seen)
			}
		}
		for array := range installed {
			for _, store := range arrayStores(array) {
				call, ok := store.Val.(*ssa.Call)
				if !ok || !localOperation(pkg, call, "CallableBinding") || len(call.Call.Args) < 2 {
					continue
				}
				args := call.Call.Args
				key, ok := args[0].(*ssa.Call)
				if !ok || !localOperation(pkg, key, "NewFunctionKey") || len(key.Call.Args) == 0 || !concreteProvider(args[len(args)-1]) {
					continue
				}
				if name, ok := stringConst(key.Call.Args[0]); ok {
					f.providers[name] = true
				}
			}
		}
		f.catalogProviders(pkg, res)
	}
}

func localOperation(pkg *ssa.Package, call *ssa.Call, name string) bool {
	fn := call.Call.StaticCallee()
	if fn == nil || fn.Signature.Recv() != nil {
		return false
	}
	obj, ok := fn.Object().(*types.Func)
	return ok && obj.Origin() == pkg.Pkg.Scope().Lookup(name)
}

func arrayStores(array ssa.Value) []*ssa.Store {
	var stores []*ssa.Store
	if array.Referrers() == nil {
		return nil
	}
	for _, use := range *array.Referrers() {
		addr, ok := use.(*ssa.IndexAddr)
		if !ok || addr.X != array {
			continue
		}
		for _, ref := range *addr.Referrers() {
			if store, ok := ref.(*ssa.Store); ok && store.Addr == addr {
				stores = append(stores, store)
			}
		}
	}
	return stores
}

// The catalog producer uses the same descriptor table for registration and
// publication. Require both paths, the actual accessor's returned table and a
// concrete reader paired with the fact name in the same element.
func (f productFlow) catalogProviders(pkg *ssa.Package, res *rta.Result) {
	for _, name := range []string{"toolPropertyRegistrations", "publishToolPropertyBindings", "bindToolProperty", "buildToolPropertyIndexes"} {
		if _, ok := res.Reachable[pkg.Func(name)]; !ok {
			return
		}
	}
	index := pkg.Func("buildToolPropertyIndexes")
	for _, block := range index.Blocks {
		for _, instr := range block.Instrs {
			update, ok := instr.(*ssa.MapUpdate)
			if !ok || !returnedIndex(update.Map) {
				continue
			}
			if source := catalogSource(update.Value, pkg); source != nil {
				f.catalogReaders(source)
				return
			}
		}
	}
}

func returnedIndex(value ssa.Value) bool {
	if value.Referrers() == nil {
		return false
	}
	for _, ref := range *value.Referrers() {
		if _, ok := ref.(*ssa.Return); ok {
			return true
		}
	}
	return false
}

// Follow the entry stored in a returned lookup map back through the range
// operation. Merely logging the descriptor table cannot install a binding.
func catalogSource(value ssa.Value, host *ssa.Package) *ssa.Package {
	load, ok := singleStoreValue(value).(*ssa.UnOp)
	if !ok || load.Op != token.MUL {
		return nil
	}
	index, ok := load.X.(*ssa.IndexAddr)
	if !ok {
		return nil
	}
	call, ok := index.X.(*ssa.Call)
	if !ok {
		return nil
	}
	fn := call.Call.StaticCallee()
	if fn == nil || fn.Pkg == nil || fn.Pkg.Pkg.Path() != path.Join(path.Dir(host.Pkg.Path()), "toolcontract") || fn != fn.Pkg.Func("ToolPropertyBindings") {
		return nil
	}
	for _, block := range fn.Blocks {
		ret, ok := block.Instrs[len(block.Instrs)-1].(*ssa.Return)
		if !ok || len(ret.Results) != 1 {
			continue
		}
		clone, ok := ret.Results[0].(*ssa.Call)
		if !ok || len(clone.Call.Args) != 1 {
			continue
		}
		callee := clone.Call.StaticCallee()
		if callee == nil || callee.Object() == nil || callee.Object().Pkg() == nil || callee.Object().Pkg().Path() != "slices" || callee.Object().Name() != "Clone" {
			continue
		}
		source, ok := clone.Call.Args[0].(*ssa.UnOp)
		if ok && source.Op == token.MUL && source.X == fn.Pkg.Var("toolPropertyBindings") {
			return fn.Pkg
		}
	}
	return nil
}

func (f productFlow) catalogReaders(pkg *ssa.Package) {
	for _, block := range pkg.Func("init").Blocks {
		for _, instr := range block.Instrs {
			store, ok := instr.(*ssa.Store)
			if !ok || store.Addr != pkg.Var("toolPropertyBindings") {
				continue
			}
			slice, ok := store.Val.(*ssa.Slice)
			if !ok || slice.Low != nil || slice.High != nil || slice.Max != nil || slice.X.Referrers() == nil {
				continue
			}
			for _, slot := range arrayStores(slice.X) {
				load, ok := slot.Val.(*ssa.UnOp)
				if !ok || load.Op != token.MUL {
					continue
				}
				if local, ok := load.X.(*ssa.Alloc); ok && !local.Heap {
					if name := catalogReaderName(local); name != "" {
						f.providers[name] = true
					}
				}
			}
		}
	}
}

// Taking an element's field address can spill a range value to a local.
// Follow only an unambiguous copy, never any other write to that local.
func singleStoreValue(value ssa.Value) ssa.Value {
	load, ok := value.(*ssa.UnOp)
	if !ok || load.Op != token.MUL {
		return value
	}
	local, ok := load.X.(*ssa.Alloc)
	if !ok || local.Heap {
		return value
	}
	var origin ssa.Value
	for _, ref := range *local.Referrers() {
		switch use := ref.(type) {
		case *ssa.Store:
			if origin != nil || use.Addr != local {
				return value
			}
			origin = use.Val
		case *ssa.FieldAddr:
			for _, read := range *use.Referrers() {
				if _, ok := read.(*ssa.UnOp); !ok {
					return value
				}
			}
		case *ssa.UnOp:
		default:
			return value
		}
	}
	return origin
}

func catalogReaderName(elem *ssa.Alloc) string {
	var name string
	var read bool
	for _, use := range *elem.Referrers() {
		addr, ok := use.(*ssa.FieldAddr)
		if !ok || addr.X != elem {
			continue
		}
		for _, ref := range *addr.Referrers() {
			store, ok := ref.(*ssa.Store)
			if !ok || store.Addr != addr {
				continue
			}
			switch fieldOf(elem.Type(), addr.Field).Name() {
			case "FactName":
				name, _ = stringConst(store.Val)
			case "Read":
				read = concreteProvider(store.Val)
			}
		}
	}
	if !read {
		return ""
	}
	return name
}
