package refusalwrites

import (
	"go/token"
	"go/types"
	"maps"
	"slices"
	"strings"

	"golang.org/x/tools/go/ssa"
	"golang.org/x/tools/go/ssa/ssautil"
)

// Write is a place that changes a refusal the function did not make.
type Write struct {
	Pos    token.Pos
	Func   string
	Origin string
}

// change is an instruction that writes, with the value it changes.
type change struct {
	at      ssa.Instruction
	pos     token.Pos
	target  ssa.Value
	aspect  aspect
	through string
}

type writers map[*ssa.Function]map[int]bool

// Scan lists the writes into refusals of the type that their function neither
// made nor cloned, and those it cannot follow.
func Scan(prog *ssa.Program, reject *types.Named, modulePrefix string) []Write {
	return ScanPackages(prog, prog.AllPackages(), reject, modulePrefix)
}

// ScanPackages scans only the specified SSA packages within prog, allowing a
// shared SSA program to serve multiple families without cross-contamination.
func ScanPackages(prog *ssa.Program, pkgs []*ssa.Package, reject *types.Named, modulePrefix string) []Write {
	t := &tracer{
		reject: reject, modulePrefix: modulePrefix,
		memberStructs: collectMemberStructs(reject, modulePrefix),
		summaries:     map[question]origins{},
		closures:      map[*ssa.Function][]*ssa.MakeClosure{}, assigned: map[*ssa.Function][]*ssa.Store{},
		methods: map[string][]*ssa.Function{},
	}
	pkgSet := make(map[*ssa.Package]bool, len(pkgs))
	for _, pkg := range pkgs {
		if pkg != nil {
			pkgSet[pkg] = true
		}
	}
	var functions []*ssa.Function
	seenFn := map[*ssa.Function]bool{}
	var addFn func(*ssa.Function)
	addFn = func(fn *ssa.Function) {
		if fn == nil || seenFn[fn] || fn.Blocks == nil || fn.Synthetic != "" && fn.Origin() == nil {
			return
		}
		if !belongsToPackages(fn, pkgSet) {
			return
		}
		seenFn[fn] = true
		functions = append(functions, fn)
		t.index(fn)
		for _, anon := range fn.AnonFuncs {
			addFn(anon)
		}
	}
	for fn := range ssautil.AllFunctions(prog) {
		addFn(fn)
	}
	for _, pkg := range pkgs {
		if pkg == nil {
			continue
		}
		for _, member := range pkg.Members {
			typ, ok := member.(*ssa.Type)
			if !ok {
				continue
			}
			for _, candidate := range []types.Type{typ.Type(), types.NewPointer(typ.Type())} {
				mset := prog.MethodSets.MethodSet(candidate)
				for i := range mset.Len() {
					addFn(prog.MethodValue(mset.At(i)))
				}
			}
		}
	}
	written := t.parameterWriters(functions)
	var changes []change
	for _, fn := range functions {
		changes = append(changes, t.changes(fn, written)...)
	}
	for _, c := range changes {
		t.ask(c.target, c.aspect, c.at)
	}
	t.settle()
	found := map[Write]bool{}
	for _, c := range changes {
		for o := range t.ask(c.target, c.aspect, c.at) {
			if o.isViolation() {
				found[Write{Pos: c.pos, Func: origin0(c.at.Parent()).String(), Origin: strings.TrimSpace(o.String() + " " + c.through)}] = true
			}
		}
	}
	return slices.SortedFunc(maps.Keys(found), func(a, b Write) int {
		if a.Pos != b.Pos {
			return int(a.Pos - b.Pos)
		}
		return strings.Compare(a.Origin, b.Origin)
	})
}

func belongsToPackages(fn *ssa.Function, pkgs map[*ssa.Package]bool) bool {
	if fn.Pkg != nil {
		return pkgs[fn.Pkg]
	}
	if orig := fn.Origin(); orig != nil && orig.Pkg != nil {
		return pkgs[orig.Pkg]
	}
	if parent := fn.Parent(); parent != nil {
		return belongsToPackages(parent, pkgs)
	}
	return true
}

func (t *tracer) index(fn *ssa.Function) {
	if fn.Signature.Recv() != nil {
		t.methods[fn.Name()] = append(t.methods[fn.Name()], fn)
	}
	for _, block := range fn.Blocks {
		for _, instr := range block.Instrs {
			switch instr := instr.(type) {
			case *ssa.MakeClosure:
				inner := instr.Fn.(*ssa.Function)
				t.closures[inner] = append(t.closures[inner], instr)
			case *ssa.Store:
				if field, _, ok := t.factField(instr.Addr); ok && isMutableType(field.Type()) || t.holdsRefusal(instr.Addr) {
					t.assigned[fn] = append(t.assigned[fn], instr)
				}
			}
		}
	}
}

// containerWrites lists the maps and lists an instruction changes.
func (t *tracer) containerWrites(instr ssa.Instruction, written writers) []ssa.Value {
	switch instr := instr.(type) {
	case *ssa.MapUpdate:
		return []ssa.Value{instr.Map}
	case *ssa.Store:
		if place, ok := instr.Addr.(*ssa.IndexAddr); ok {
			return []ssa.Value{place.X}
		}
	case ssa.CallInstruction:
		common := instr.Common()
		if builtin, ok := common.Value.(*ssa.Builtin); ok {
			if slices.Contains([]string{"delete", "clear", "copy"}, builtin.Name()) {
				return common.Args[:1]
			}
			return nil
		}
		if isStandard(common, "maps", "Copy", "DeleteFunc", "Insert") ||
			isStandard(common, "slices", "Sort", "SortFunc", "SortStableFunc", "Reverse", "Delete", "DeleteFunc", "Compact", "CompactFunc", "Replace", "Insert") {
			return common.Args[:1]
		}
		var out []ssa.Value
		callees, given := t.callees(common)
		for _, callee := range callees {
			for index := range written[callee] {
				out = append(out, given[index])
			}
		}
		return out
	}
	return nil
}

func isContainer(typ types.Type) bool {
	switch typ.Underlying().(type) {
	case *types.Map, *types.Slice:
		return true
	}
	return false
}

// parameterWriters finds the maps and lists each function changes for its
// callers, directly or through the functions it calls.
func (t *tracer) parameterWriters(functions []*ssa.Function) writers {
	out := writers{}
	for changed := true; changed; {
		changed = false
		for _, fn := range functions {
			for _, block := range fn.Blocks {
				for _, instr := range block.Instrs {
					for _, target := range t.containerWrites(instr, out) {
						index := parameterIndex(target)
						if index < 0 || out[fn][index] {
							continue
						}
						if out[fn] == nil {
							out[fn] = map[int]bool{}
						}
						out[fn][index], changed = true, true
					}
				}
			}
		}
	}
	return out
}

// parameterIndex returns the parameter a container is, or -1.
func parameterIndex(v ssa.Value) int {
	switch v := v.(type) {
	case *ssa.Parameter:
		return slices.Index(v.Parent().Params, v)
	case *ssa.Phi:
		for _, edge := range v.Edges {
			if p, ok := edge.(*ssa.Parameter); ok {
				return slices.Index(p.Parent().Params, p)
			}
		}
	}
	return -1
}

// changes lists what a function writes into refusals and their facts.
func (t *tracer) changes(fn *ssa.Function, written writers) []change {
	var out []change
	for _, block := range fn.Blocks {
		for _, instr := range block.Instrs {
			if store, ok := instr.(*ssa.Store); ok {
				if field, _, ok := t.factField(store.Addr); ok {
					out = append(out, change{at: instr, pos: store.Pos(), target: field.X, aspect: refusal})
				} else if t.holdsRefusal(store.Addr) {
					out = append(out, change{at: instr, pos: store.Pos(), target: store.Addr, aspect: refusal})
				} else if base := t.memberStructBase(store.Addr); base != nil {
					out = append(out, change{at: instr, pos: store.Pos(), target: base, aspect: container})
				}
			}
			for _, target := range t.containerWrites(instr, written) {
				out = append(out, change{at: instr, pos: instr.Pos(), target: target, aspect: container})
			}
			call, ok := instr.(ssa.CallInstruction)
			if !ok {
				continue
			}
			if callees, _ := t.callees(call.Common()); len(callees) > 0 && !t.hasUnbuiltLocalCallee(callees) {
				continue
			}
			if _, builtin := call.Common().Value.(*ssa.Builtin); builtin {
				continue
			}
			for _, arg := range call.Common().Args {
				if isContainer(arg.Type()) {
					out = append(out, change{at: instr, pos: instr.Pos(), target: arg, aspect: container, through: "and gave to " + calleeName(call.Common())})
				}
			}
		}
	}
	return out
}

func (t *tracer) hasUnbuiltLocalCallee(callees []*ssa.Function) bool {
	if t.modulePrefix == "" {
		return false
	}
	for _, callee := range callees {
		if callee.Pkg != nil && callee.Pkg.Pkg != nil && strings.HasPrefix(callee.Pkg.Pkg.Path(), t.modulePrefix) && len(callee.Blocks) == 0 {
			return true
		}
	}
	return false
}

func (t *tracer) memberStructBase(address ssa.Value) ssa.Value {
	base := address
	if field, ok := address.(*ssa.FieldAddr); ok {
		base = field.X
	}
	if _, local := base.(*ssa.Alloc); local || !t.isMemberStruct(base.Type()) {
		return nil
	}
	return base
}
