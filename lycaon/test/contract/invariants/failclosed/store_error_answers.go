package failclosed

import (
	"go/token"

	"golang.org/x/tools/go/ssa"
)

// silence is how a function answers although a store call failed.
type silence string

const (
	answersEmpty    silence = "answers empty"
	answersConstant silence = "answers a constant"
	answersOther    silence = "answers another value"
	goesOn          silence = "goes on"
	unreadValue     silence = "takes the value without the error"
	droppedAct      silence = "drops the error"
)

// silenceOf reports how a call's error is lost, or "" when it is passed on or
// answered as an error.
func (p *storeProgram) silenceOf(site *errorSite) silence {
	fate := p.fateOf(site)
	if fate.passedOn() {
		return ""
	}
	if len(fate.compared) == 0 && len(fate.matched) == 0 {
		if takesValue(site.instr) {
			return unreadValue
		}
		return droppedAct
	}
	recognized := map[*ssa.BasicBlock]bool{}
	for _, match := range fate.matched {
		for _, edge := range branches(match, false) {
			recognized[edge.whenTrue()] = true
		}
	}
	var out silence
	judge := func(found silence, answered bool) bool {
		if answered {
			return false
		}
		if out == "" {
			out = found
		}
		return true
	}
	for _, compare := range fate.compared {
		if usedAsValue(compare) {
			if compare.Op == token.NEQ || !judge(answersEmpty, false) {
				return ""
			}
			continue
		}
		for _, edge := range branches(compare, compare.Op == token.EQL) {
			if !judge(answerAfter(edge.from, edge.whenTrue(), recognized)) {
				return ""
			}
		}
	}
	if len(fate.compared) == 0 {
		for _, match := range fate.matched {
			for _, edge := range branches(match, true) {
				if !judge(answerAfter(edge.from, edge.whenTrue(), nil)) {
					return ""
				}
			}
		}
	}
	return out
}

// takesValue reports a call whose results other than the error are used.
func takesValue(instr ssa.CallInstruction) bool {
	call, ok := instr.(*ssa.Call)
	if !ok || call.Common().Signature().Results().Len() < 2 {
		return false
	}
	for _, ref := range *call.Referrers() {
		if extract, ok := ref.(*ssa.Extract); ok && len(*extract.Referrers()) > 0 {
			return true
		}
	}
	return false
}

// branch is an If on a condition, inverted when the condition is.
type branch struct {
	from     *ssa.BasicBlock
	inverted bool
}

func (b branch) whenTrue() *ssa.BasicBlock {
	if b.inverted {
		return b.from.Succs[1]
	}
	return b.from.Succs[0]
}

func branches(cond ssa.Value, inverted bool) []branch {
	var out []branch
	for _, ref := range *cond.Referrers() {
		switch ref := ref.(type) {
		case *ssa.If:
			out = append(out, branch{from: ref.Block(), inverted: inverted})
		case *ssa.UnOp:
			if ref.Op == token.NOT {
				out = append(out, branches(ref, !inverted)...)
			}
		}
	}
	return out
}

func usedAsValue(cond ssa.Value) bool {
	for _, ref := range *cond.Referrers() {
		switch ref := ref.(type) {
		case *ssa.If:
		case *ssa.UnOp:
			if usedAsValue(ref) {
				return true
			}
		default:
			return true
		}
	}
	return false
}

// answerAfter judges the blocks a failure alone leads to. It is answered when
// one way out of them returns an error, ends the program or records something.
func answerAfter(from, start *ssa.BasicBlock, recognized map[*ssa.BasicBlock]bool) (silence, bool) {
	if len(start.Preds) > 1 && !sharesBody(start) {
		return leaves(from, start, nil)
	}
	var region []*ssa.BasicBlock
	inside := map[*ssa.BasicBlock]bool{}
	var collect func(*ssa.BasicBlock)
	collect = func(b *ssa.BasicBlock) {
		if recognized[b] && b != start {
			return
		}
		inside[b] = true
		region = append(region, b)
		for _, child := range b.Dominees() {
			collect(child)
		}
	}
	collect(start)
	var out silence
	exits := 0
	for _, block := range region {
		for _, instr := range block.Instrs {
			if records(instr) {
				return "", true
			}
		}
		if ret, ok := block.Instrs[len(block.Instrs)-1].(*ssa.Return); ok {
			exits++
			found, answered := returnAnswer(ret, inside)
			if answered {
				return "", true
			}
			if out == "" {
				out = found
			}
			continue
		}
		for _, next := range block.Succs {
			if inside[next] || recognized[next] {
				continue
			}
			exits++
			found, answered := leaves(block, next, inside)
			if answered {
				return "", true
			}
			if out == "" {
				out = found
			}
		}
	}
	return out, exits == 0
}

// sharesBody reports a branch body that several conditions of one statement
// lead to, and not the code after the statement.
func sharesBody(block *ssa.BasicBlock) bool {
	return block.Comment == "if.then" || block.Comment == "if.else"
}

// leaves judges a way from the failure back into the function: it is answered
// when the failure alone sets a value.
func leaves(from, to *ssa.BasicBlock, inside map[*ssa.BasicBlock]bool) (silence, bool) {
	index := -1
	for i, pred := range to.Preds {
		if pred == from {
			index = i
		}
	}
	for _, instr := range to.Instrs {
		phi, ok := instr.(*ssa.Phi)
		if !ok {
			break
		}
		switch value := phi.Edges[index].(type) {
		case *ssa.Const:
			if !isEmpty(value) {
				return "", true
			}
		case ssa.Instruction:
			if inside[value.Block()] {
				return "", true
			}
		}
	}
	return goesOn, false
}

// records reports an instruction that keeps something for others to see.
func records(instr ssa.Instruction) bool {
	switch instr := instr.(type) {
	case *ssa.Panic, *ssa.Send, *ssa.MapUpdate:
		return true
	case *ssa.Store:
		if local, ok := addressRoot(instr.Addr).(*ssa.Alloc); ok && local.Comment == "varargs" {
			return false
		}
		value, constant := instr.Val.(*ssa.Const)
		return !constant || !isEmpty(value)
	case ssa.CallInstruction:
		return answersRequest(instr.Common())
	}
	return false
}

// answersRequest reports a call that ends the program or writes the response
// of a request.
func answersRequest(common *ssa.CallCommon) bool {
	if callee := common.StaticCallee(); callee != nil && callee.RelString(nil) == "os.Exit" {
		return true
	}
	params := common.Signature().Params()
	for i := range params.Len() {
		if named := namedOf(params.At(i).Type()); named != nil && named.Obj().Pkg() != nil && named.Obj().Pkg().Path() == "net/http" && named.Obj().Name() == "ResponseWriter" {
			return true
		}
	}
	return false
}

func returnAnswer(ret *ssa.Return, inside map[*ssa.BasicBlock]bool) (silence, bool) {
	if len(ret.Results) == 0 {
		return goesOn, false
	}
	index := errorResult(ret.Parent().Signature)
	out := answersEmpty
	for i, result := range ret.Results {
		if load, ok := result.(*ssa.UnOp); ok && load.Op == token.MUL {
			if cell, ok := load.X.(*ssa.Alloc); ok {
				result = lastStored(cell, ret.Block())
			}
		}
		constant, ok := result.(*ssa.Const)
		switch {
		case ok && isEmpty(constant):
		case i == index:
			return "", true
		case ok:
			if out == answersEmpty {
				out = answersConstant
			}
		default:
			out = answersOther
		}
	}
	return out, false
}

// lastStored is the value a result variable holds at the end of a block, or
// nil when another block decides it.
func lastStored(cell *ssa.Alloc, block *ssa.BasicBlock) ssa.Value {
	var out ssa.Value
	for _, instr := range block.Instrs {
		if store, ok := instr.(*ssa.Store); ok && store.Addr == cell {
			out = store.Val
		}
	}
	return out
}

func isEmpty(c *ssa.Const) bool {
	if c.Value == nil {
		return true
	}
	switch c.Value.ExactString() {
	case "false", "0", `""`:
		return true
	}
	return false
}
