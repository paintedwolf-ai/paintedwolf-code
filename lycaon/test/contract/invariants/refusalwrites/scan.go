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
	depth   writeDepth
	through string
}

type writeDepth uint8

const (
	writeOuter writeDepth = 1 << iota
	writeNested
)

type containerWrite struct {
	target ssa.Value
	depth  writeDepth
}

type writers map[*ssa.Function]map[int]writeDepth

// Scan lists the writes into refusals of the type that their function neither
// made nor cloned, and those it cannot follow.
func Scan(prog *ssa.Program, reject *types.Named, modulePrefix string) []Write {
	t := &tracer{
		reject: reject, modulePrefix: modulePrefix,
		memberStructs: collectMemberStructs(reject, modulePrefix),
		summaries:     map[question]origins{},
		closures:      map[*ssa.Function][]*ssa.MakeClosure{}, assigned: map[*ssa.Function][]*ssa.Store{},
		methods: map[string][]*ssa.Function{},
	}
	var functions []*ssa.Function
	seenFn := map[*ssa.Function]bool{}
	var addFn func(*ssa.Function)
	addFn = func(fn *ssa.Function) {
		if fn == nil || seenFn[fn] || fn.Blocks == nil || fn.Synthetic != "" && fn.Origin() == nil {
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
	for _, pkg := range prog.AllPackages() {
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
	for {
		for _, c := range changes {
			t.ask(c.target, c.aspect, c.at)
		}
		if !t.changed {
			break
		}
		t.settle()
	}
	found := map[Write]bool{}
	for _, c := range changes {
		for raw := range t.ask(c.target, c.aspect, c.at) {
			for o := range applyWriteDepth(raw, c.depth) {
				if o.isViolation() {
					found[Write{Pos: c.pos, Func: origin0(c.at.Parent()).String(), Origin: strings.TrimSpace(o.String() + " " + c.through)}] = true
				}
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

// containerWrites lists the maps and lists an instruction changes, and whether
// each write changes the outer container, something nested inside it, or both.
func (t *tracer) containerWrites(instr ssa.Instruction, written writers) []containerWrite {
	switch instr := instr.(type) {
	case *ssa.MapUpdate:
		return []containerWrite{{target: instr.Map, depth: writeOuter}}
	case *ssa.Store:
		if place, ok := instr.Addr.(*ssa.IndexAddr); ok {
			return []containerWrite{{target: place.X, depth: writeOuter}}
		}
		if base := t.memberStructBase(instr.Addr); base != nil {
			return []containerWrite{{target: base, depth: writeOuter}}
		}
	case ssa.CallInstruction:
		common := instr.Common()
		if dst, _, writesDst, ok := appendArgs(common); ok {
			if !writesDst {
				return nil
			}
			return []containerWrite{{target: dst, depth: writeOuter}}
		}
		if builtin, ok := common.Value.(*ssa.Builtin); ok {
			if slices.Contains([]string{"delete", "clear", "copy"}, builtin.Name()) {
				return []containerWrite{{target: common.Args[0], depth: writeOuter}}
			}
			return nil
		}
		if isStandard(common, "maps", "Copy", "DeleteFunc", "Insert") ||
			isStandard(common, "slices", "Sort", "SortFunc", "SortStableFunc", "Reverse", "Delete", "DeleteFunc", "Compact", "CompactFunc", "Replace", "Insert") {
			return []containerWrite{{target: common.Args[0], depth: writeOuter}}
		}
		var out []containerWrite
		callees, given := t.callees(common)
		for _, callee := range callees {
			for index, depth := range written[callee] {
				if depth != 0 && index >= 0 && index < len(given) {
					out = append(out, containerWrite{target: given[index], depth: depth})
				}
			}
		}
		return out
	}
	return nil
}

func applyWriteDepth(o origin, depth writeDepth) origins {
	if depth == 0 || depth == writeOuter {
		return one(o)
	}
	out := origins{}
	if depth&writeOuter != 0 {
		out[o] = true
	}
	if depth&writeNested != 0 {
		out[stepInto(o)] = true
	}
	return out
}

func isContainer(typ types.Type) bool {
	switch typ.Underlying().(type) {
	case *types.Map, *types.Slice:
		return true
	}
	return false
}

// parameterWriters finds the container parameters each function changes for its
// callers, recording whether each parameter writes the outer container,
// something nested inside it, or both.
func (t *tracer) parameterWriters(functions []*ssa.Function) writers {
	out := writers{}
	for changed := true; changed; {
		changed = false
		for _, fn := range functions {
			for _, block := range fn.Blocks {
				for _, instr := range block.Instrs {
					for _, cw := range t.containerWrites(instr, out) {
						for raw := range t.ask(cw.target, container, instr) {
							for o := range applyWriteDepth(raw, cw.depth) {
								if o.kind != param || o.aspect != container || o.shallow || o.owner == nil || o.index < 0 || o.index >= len(o.owner.Params) {
									continue
								}
								d := writeOuter
								if o.nested {
									d = writeNested
								}
								if out[o.owner][o.index]&d == d {
									continue
								}
								if out[o.owner] == nil {
									out[o.owner] = map[int]writeDepth{}
								}
								out[o.owner][o.index] |= d
								changed = true
							}
						}
					}
				}
			}
		}
		if t.changed {
			t.settle()
			changed = true
		}
	}
	return out
}

// changes lists what a function writes into refusals and their facts.
func (t *tracer) changes(fn *ssa.Function, written writers) []change {
	var out []change
	for _, block := range fn.Blocks {
		for _, instr := range block.Instrs {
			if store, ok := instr.(*ssa.Store); ok {
				if field, _, ok := t.factField(store.Addr); ok {
					out = append(out, change{at: instr, pos: store.Pos(), target: field.X, aspect: refusal, depth: writeOuter})
				} else if t.holdsRefusal(store.Addr) {
					out = append(out, change{at: instr, pos: store.Pos(), target: store.Addr, aspect: refusal, depth: writeOuter})
				}
			}
			for _, cw := range t.containerWrites(instr, written) {
				out = append(out, change{at: instr, pos: instr.Pos(), target: cw.target, aspect: container, depth: cw.depth})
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
					out = append(out, change{at: instr, pos: instr.Pos(), target: arg, aspect: container, depth: writeOuter | writeNested, through: "and gave to " + calleeName(call.Common())})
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
