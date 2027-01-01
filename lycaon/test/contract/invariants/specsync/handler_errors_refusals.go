package specsync

import (
	"fmt"
	"go/constant"
	"go/types"
	"maps"

	"golang.org/x/tools/go/ssa"
)

// refusedType is the concrete refusal a conversion hands to a responder. A
// refusal's code belongs to its type, so it is emitted where the value becomes
// a Refusal and never where the interface is read.
func (p *handlerErrorProgram) refusedType(instr ssa.Instruction) (*ssa.MakeInterface, bool) {
	conversion, ok := instr.(*ssa.MakeInterface)
	if !ok || !p.isRefusal(conversion.Type()) {
		return nil, false
	}
	return conversion, true
}

func (p *handlerErrorProgram) isRefusal(t types.Type) bool {
	return p.tree.refusal != "" && types.TypeString(t, nil) == p.tree.refusal
}

// readsRefusal reports a method call on the Refusal interface.
func (p *handlerErrorProgram) readsRefusal(common *ssa.CallCommon) bool {
	return common.IsInvoke() && p.isRefusal(common.Value.Type())
}

func (p *handlerErrorProgram) refusalMethod(t types.Type, name string) *ssa.Function {
	for _, recv := range []types.Type{t, types.NewPointer(t)} {
		if sel := p.prog.MethodSets.MethodSet(recv).Lookup(nil, name); sel != nil {
			return p.prog.MethodValue(sel)
		}
	}
	return nil
}

func (p *handlerErrorProgram) refusalCodes(conversion *ssa.MakeInterface, fn *ssa.Function) *codeSet {
	out := newCodeSet()
	code := p.refusalMethod(conversion.X.Type(), "Code")
	if code == nil || len(code.Blocks) == 0 {
		out.unresolved[p.site(conversion, fn)] = true
		return out
	}
	for _, block := range code.Blocks {
		if ret, ok := block.Instrs[len(block.Instrs)-1].(*ssa.Return); ok {
			out.merge(p.resolve(ret.Results[0], code))
		}
	}
	return out
}

// refusalFact is one fact of a refusal type: the field it is read from and
// whether the type sends it always.
type refusalFact struct {
	key      string
	field    int
	required bool
}

func (p *handlerErrorProgram) refusalFacts(t types.Type) []refusalFact {
	facts := p.refusalMethod(t, "Facts")
	if facts == nil {
		return nil
	}
	var out []refusalFact
	for i, block := range facts.Blocks {
		for _, instr := range block.Instrs {
			update, ok := instr.(*ssa.MapUpdate)
			if !ok {
				continue
			}
			key, isConst := update.Key.(*ssa.Const)
			field, isField := readField(update.Value)
			if isConst && isField {
				out = append(out, refusalFact{key: constant.StringVal(key.Value), field: field, required: i == 0})
			}
		}
	}
	return out
}

func readField(v ssa.Value) (int, bool) {
	switch value := v.(type) {
	case *ssa.MakeInterface:
		return readField(value.X)
	case *ssa.ChangeInterface:
		return readField(value.X)
	case *ssa.UnOp:
		return readField(value.X)
	case *ssa.FieldAddr:
		return value.Field, true
	case *ssa.Field:
		return value.Field, true
	}
	return 0, false
}

// refusalPair is the error body a refusal becomes: its code and the facts the
// function gives it. A required fact left out would be said as an empty word.
func (p *handlerErrorProgram) refusalPair(conversion *ssa.MakeInterface, fn *ssa.Function) detailPair {
	pair := newDetailPair()
	pair.codes = p.refusalCodes(conversion, fn).codes
	stored := storedFields(conversion.X)
	for _, fact := range p.refusalFacts(conversion.X.Type()) {
		switch {
		case stored[fact.field]:
			pair.keys[fact.key] = true
		case fact.required:
			site := p.site(conversion, fn)
			site.message = fmt.Sprintf("%s, which leaves out the required fact %s,", site.message, fact.key)
			pair.unresolved[site] = true
		}
	}
	return pair
}

// storedFields is the fields written into the struct v is read from.
func storedFields(v ssa.Value) map[int]bool {
	out := map[int]bool{}
	load, ok := v.(*ssa.UnOp)
	if !ok {
		return out
	}
	refs := load.X.Referrers()
	if refs == nil {
		return out
	}
	for _, ref := range *refs {
		switch use := ref.(type) {
		case *ssa.FieldAddr:
			for _, write := range *use.Referrers() {
				if store, ok := write.(*ssa.Store); ok && store.Addr == use {
					out[use.Field] = true
				}
			}
		case *ssa.Store:
			// The variable starts as a copy of a literal.
			if use.Addr == load.X {
				maps.Copy(out, storedFields(use.Val))
			}
		}
	}
	return out
}
