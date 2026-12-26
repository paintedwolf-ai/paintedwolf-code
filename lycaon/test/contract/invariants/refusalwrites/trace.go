package refusalwrites

import (
	"fmt"
	"go/token"
	"go/types"
	"slices"
	"strings"

	"golang.org/x/tools/go/ssa"
)

// aspect is what is asked of a value.
type aspect int

const (
	// refusal asks where a refusal, or the one an error carries, comes from.
	refusal aspect = iota
	// facts asks where the map a refusal keeps its facts in comes from.
	facts
	// container asks where a map or a list comes from.
	container
)

type kind int

const (
	made kind = iota
	// param stands for a parameter until a caller fills it in.
	param
	held
	unfollowed
	// foreign is a map or list with no known relation to a refusal.
	foreign
)

// origin is one place a value can come from.
type origin struct {
	kind   kind
	aspect aspect
	owner  *ssa.Function
	index  int
	why    string
	// shallow reports that the outer container was copied here (such as with
	// maps.Clone or slices.Clone) while nested values may still be shared.
	shallow bool
	// nested reports that this origin was reached by stepping into an element
	// of a container.
	nested bool
}

func (o origin) isViolation() bool {
	return o.kind != made && o.kind != foreign && !(o.kind == param && o.aspect == container)
}

func (o origin) String() string {
	switch o.kind {
	case param:
		return "it was given"
	case held:
		return o.why
	case unfollowed:
		return "that cannot be followed: " + o.why
	case foreign:
		return "whose facts it did not make"
	case made:
		return "it made"
	}
	return "it made"
}

type origins map[origin]bool

func one(o origin) origins      { return origins{o: true} }
func keptIn(why string) origins { return one(origin{kind: held, why: "kept in " + why}) }
func lost(why string) origins   { return one(origin{kind: unfollowed, why: why}) }

func (o origins) add(other origins) {
	for k := range other {
		o[k] = true
	}
}

// question asks for one result of a function.
type question struct {
	fn     *ssa.Function
	result int
	aspect aspect
}

type visit struct {
	value  ssa.Value
	aspect aspect
	at     ssa.Instruction
}

// tracer follows values through one program. What a function returns is
// answered from summaries that grow until none changes.
type tracer struct {
	reject        *types.Named
	modulePrefix  string
	memberStructs map[*types.Struct]bool
	summaries     map[question]origins
	closures      map[*ssa.Function][]*ssa.MakeClosure
	// assigned are the statements of each function that replace a refusal or
	// the whole map of its facts.
	assigned map[*ssa.Function][]*ssa.Store
	methods  map[string][]*ssa.Function
	changed  bool
}

// callees returns the functions a call can reach, and what it gives to their
// parameters. It returns none for a function value.
func (t *tracer) callees(call *ssa.CallCommon) ([]*ssa.Function, []ssa.Value) {
	if fn := call.StaticCallee(); fn != nil {
		return []*ssa.Function{fn}, call.Args
	}
	if !call.IsInvoke() {
		return nil, nil
	}
	contract := call.Value.Type().Underlying().(*types.Interface)
	var out []*ssa.Function
	for _, method := range t.methods[call.Method.Name()] {
		if types.Implements(method.Signature.Recv().Type(), contract) {
			out = append(out, method)
		}
	}
	return out, append([]ssa.Value{call.Value}, call.Args...)
}

func (t *tracer) isRefusal(typ types.Type) bool {
	if p, ok := types.Unalias(typ).(*types.Pointer); ok {
		typ = p.Elem()
	}
	named, ok := types.Unalias(typ).(*types.Named)
	return ok && named.Obj() == t.reject.Obj()
}

func pointsTo(v ssa.Value) types.Type {
	p, ok := v.Type().Underlying().(*types.Pointer)
	if !ok {
		return nil
	}
	return p.Elem()
}

// holdsRefusal reports that the address is one of a refusal itself, not of a
// variable that points to one.
func (t *tracer) holdsRefusal(address ssa.Value) bool {
	elem := pointsTo(address)
	if elem == nil {
		return false
	}
	_, pointer := types.Unalias(elem).(*types.Pointer)
	return !pointer && t.isRefusal(elem)
}

func collectMemberStructs(reject *types.Named, modulePrefix string) map[*types.Struct]bool {
	members := map[*types.Struct]bool{}
	seen := map[types.Type]bool{}
	var walk func(types.Type)
	walk = func(typ types.Type) {
		typ = types.Unalias(typ)
		if typ == nil || seen[typ] {
			return
		}
		seen[typ] = true
		switch typ := typ.(type) {
		case *types.Pointer:
			walk(typ.Elem())
		case *types.Slice:
			walk(typ.Elem())
		case *types.Array:
			walk(typ.Elem())
		case *types.Map:
			walk(typ.Elem())
		case *types.Named:
			if typ.Obj() == reject.Obj() {
				return
			}
			if modulePrefix != "" {
				pkg := typ.Obj().Pkg()
				if pkg == nil || !strings.HasPrefix(pkg.Path(), modulePrefix) {
					return
				}
			}
			if st, ok := typ.Underlying().(*types.Struct); ok {
				members[st] = true
			}
			walk(typ.Underlying())
		case *types.Struct:
			for i := range typ.NumFields() {
				walk(typ.Field(i).Type())
			}
		}
	}
	if st, ok := reject.Underlying().(*types.Struct); ok {
		walk(st)
	}
	return members
}

func (t *tracer) isMemberStruct(typ types.Type) bool {
	if p, ok := types.Unalias(typ).(*types.Pointer); ok {
		typ = p.Elem()
	}
	st, ok := typ.Underlying().(*types.Struct)
	return ok && t.memberStructs[st]
}

func (t *tracer) holdsMemberStruct(address ssa.Value) bool {
	elem := pointsTo(address)
	if elem == nil {
		return false
	}
	_, pointer := types.Unalias(elem).(*types.Pointer)
	return !pointer && t.isMemberStruct(elem)
}

func isMutableType(typ types.Type) bool {
	if p, ok := types.Unalias(typ).(*types.Pointer); ok {
		typ = p.Elem()
	}
	switch typ.Underlying().(type) {
	case *types.Map, *types.Slice, *types.Pointer:
		return true
	}
	return false
}

// factField returns the refusal and the field the address belongs to.
func (t *tracer) factField(address ssa.Value) (*ssa.FieldAddr, string, bool) {
	field, ok := address.(*ssa.FieldAddr)
	if !ok || !t.isRefusal(field.X.Type()) {
		return nil, "", false
	}
	return field, fieldName(field.X.Type(), field.Field), true
}

func fieldName(owner types.Type, index int) string {
	if p, ok := owner.Underlying().(*types.Pointer); ok {
		owner = p.Elem()
	}
	return owner.Underlying().(*types.Struct).Field(index).Name()
}

func (t *tracer) ask(v ssa.Value, a aspect, at ssa.Instruction) origins {
	return t.trace(v, a, at, map[visit]bool{})
}

func (t *tracer) trace(v ssa.Value, a aspect, at ssa.Instruction, seen map[visit]bool) origins {
	key := visit{v, a, at}
	if seen[key] {
		return origins{}
	}
	seen[key] = true
	out := origins{}
	if a == facts {
		var settled bool
		if out, settled = t.storedFacts(v, "", at, seen); settled {
			return out
		}
	}
	out.add(t.initial(v, a, at, seen))
	return out
}

func (t *tracer) initial(v ssa.Value, a aspect, at ssa.Instruction, seen map[visit]bool) origins {
	switch v := v.(type) {
	case *ssa.Const, *ssa.Function, *ssa.MakeClosure, *ssa.Builtin:
		return origins{}
	case *ssa.Parameter:
		return one(origin{kind: param, aspect: a, owner: v.Parent(), index: slices.Index(v.Parent().Params, v)})
	case *ssa.Alloc:
		return t.allocated(v, a, seen)
	case *ssa.FieldAddr:
		return t.embedded(v, a)
	case *ssa.MakeMap:
		if a == container {
			return t.madeMap(v, seen)
		}
		return one(origin{kind: made})
	case *ssa.MakeSlice:
		return one(origin{kind: made})
	case *ssa.Phi:
		out := origins{}
		for _, edge := range v.Edges {
			out.add(t.trace(edge, a, at, seen))
		}
		return out
	case *ssa.MakeInterface:
		return t.trace(v.X, a, at, seen)
	case *ssa.ChangeInterface:
		return t.trace(v.X, a, at, seen)
	case *ssa.ChangeType:
		return t.trace(v.X, a, at, seen)
	case *ssa.TypeAssert:
		return t.trace(v.X, a, at, seen)
	case *ssa.Slice:
		return t.trace(v.X, a, at, seen)
	case *ssa.IndexAddr:
		return t.found(v.X, a, at, seen)
	case *ssa.Extract:
		return t.extracted(v, a, at, seen)
	case *ssa.Lookup:
		return t.found(v.X, a, at, seen)
	case *ssa.Call:
		return t.result(v, 0, a, seen)
	case *ssa.FreeVar:
		return t.captured(v, a, seen)
	case *ssa.Field:
		return t.kept("the field "+fieldName(v.X.Type(), v.Field), a)
	case *ssa.UnOp:
		if v.Op == token.MUL {
			return t.loaded(v, a, at, seen)
		}
	}
	return t.unknown(fmt.Sprintf("read through %T", v), a)
}

func (t *tracer) unknown(why string, a aspect) origins {
	if a == container {
		return one(origin{kind: foreign})
	}
	return lost(why)
}

func (t *tracer) kept(where string, a aspect) origins {
	if a == container {
		return one(origin{kind: foreign})
	}
	return keptIn(where)
}

func (t *tracer) extracted(v *ssa.Extract, a aspect, at ssa.Instruction, seen map[visit]bool) origins {
	switch tuple := v.Tuple.(type) {
	case *ssa.Call:
		return t.result(tuple, v.Index, a, seen)
	case *ssa.TypeAssert:
		return t.trace(tuple.X, a, at, seen)
	case *ssa.Lookup:
		return t.found(tuple.X, a, at, seen)
	case *ssa.Next:
		if over, ok := tuple.Iter.(*ssa.Range); ok {
			return t.found(over.X, a, at, seen)
		}
	}
	return t.unknown(fmt.Sprintf("read through %T", v.Tuple), a)
}

// stepInto maps a container's origin to the origin of a value taken out of it.
// A shallow copy still shares its nested values; stepping into a parameter
// marks the origin as nested so callers distinguish nested from outer writes.
func stepInto(o origin) origin {
	switch {
	case o.kind == made && o.shallow:
		return origin{kind: held, why: "whose nested values were not copied with Clone"}
	case o.kind == param:
		o.shallow = false
		o.nested = true
		return o
	}
	return o
}

// found asks for a value taken out of a map or a list. What lies inside the
// facts of a refusal is its own only after a full copy.
func (t *tracer) found(outer ssa.Value, a aspect, at ssa.Instruction, seen map[visit]bool) origins {
	if a != container {
		return keptIn("a map or a list")
	}
	out := origins{}
	for o := range t.trace(outer, container, at, seen) {
		out[stepInto(o)] = true
	}
	return out
}

func (t *tracer) traceField(ownerX ssa.Value, name string, at ssa.Instruction, seen map[visit]bool) origins {
	out, settled := t.storedFacts(ownerX, name, at, seen)
	if settled {
		return out
	}
	out.add(t.trace(ownerX, facts, at, seen))
	return out
}

// shallowOrigin marks an origin as a new outer container whose nested values
// may still be shared with o (as produced by maps.Clone, slices.Clone, or
// append).
func shallowOrigin(o origin) origin {
	switch {
	case o.kind == param && o.aspect == container:
		o.shallow = true
		return o
	case o.isViolation() || (o.kind == made && o.shallow):
		return origin{kind: made, shallow: true}
	default:
		return origin{kind: made}
	}
}

// appendArgs describes the two sides of a builtin append call: dst is the
// slice argument, src holds the appended elements, and writesDst reports
// whether append can write into dst's backing array.
func appendArgs(common *ssa.CallCommon) (dst, src ssa.Value, writesDst, ok bool) {
	builtin, isBuiltin := common.Value.(*ssa.Builtin)
	if !isBuiltin || builtin.Name() != "append" || len(common.Args) == 0 {
		return nil, nil, false, false
	}
	dst = common.Args[0]
	if len(common.Args) > 1 {
		src = common.Args[1]
	}
	return dst, src, appendWritesDst(dst), true
}

// appendWritesDst reports whether append(dst, ...) can write into dst's
// backing array. A nil slice or a three-index slice whose high and max indices
// match (such as list[:0:0] or list[:n:n]) has zero spare capacity, so any
// appended element allocates a new backing array.
func appendWritesDst(dst ssa.Value) bool {
	if c, ok := dst.(*ssa.Const); ok && c.IsNil() {
		return false
	}
	sl, ok := dst.(*ssa.Slice)
	if !ok || sl.Max == nil || sl.High == nil {
		return true
	}
	if sl.High == sl.Max {
		return false
	}
	hi, okH := sl.High.(*ssa.Const)
	ma, okM := sl.Max.(*ssa.Const)
	if okH && okM && hi.Value != nil && ma.Value != nil && hi.Int64() == ma.Int64() {
		return false
	}
	return true
}

func isEmptySlice(v ssa.Value) bool {
	if c, ok := v.(*ssa.Const); ok && c.IsNil() {
		return true
	}
	sl, ok := v.(*ssa.Slice)
	if !ok || sl.High == nil {
		return false
	}
	hi, ok := sl.High.(*ssa.Const)
	return ok && hi.Value != nil && hi.Int64() == 0
}

func (t *tracer) madeMap(v *ssa.MakeMap, seen map[visit]bool) origins {
	out := one(origin{kind: made})
	for _, ref := range *v.Referrers() {
		upd, ok := ref.(*ssa.MapUpdate)
		if !ok || upd.Map != v {
			continue
		}
		for o := range t.trace(upd.Value, container, upd, seen) {
			out[shallowOrigin(o)] = true
		}
	}
	return out
}

func (t *tracer) shallowCopyOrigins(src ssa.Value, at ssa.Instruction, seen map[visit]bool) origins {
	out := origins{}
	for o := range t.trace(src, container, at, seen) {
		out[shallowOrigin(o)] = true
	}
	if len(out) == 0 {
		return one(origin{kind: made})
	}
	return out
}

func (t *tracer) allocated(v *ssa.Alloc, a aspect, seen map[visit]bool) origins {
	switch {
	case a == container && t.isMemberStruct(v.Type()):
		if out := t.variable(v, container, seen); len(out) > 0 {
			return out
		}
		return one(origin{kind: made})
	case a == container:
		out := origins{}
		for _, ref := range *v.Referrers() {
			switch addr := ref.(type) {
			case *ssa.IndexAddr:
				for _, store := range storesTo(addr) {
					for o := range t.trace(store.Val, container, store, seen) {
						out[shallowOrigin(o)] = true
					}
				}
			case *ssa.FieldAddr:
				for _, store := range storesTo(addr) {
					for o := range t.trace(store.Val, container, store, seen) {
						out[shallowOrigin(o)] = true
					}
				}
			}
		}
		if len(out) > 0 {
			return out
		}
		return one(origin{kind: made})
	case t.holdsRefusal(v) && a == facts:
		return origins{}
	case t.holdsRefusal(v):
		return one(origin{kind: made})
	}
	// Another error made here carries what is stored in its fields.
	out := origins{}
	for _, ref := range *v.Referrers() {
		field, ok := ref.(*ssa.FieldAddr)
		if !ok {
			continue
		}
		for _, store := range storesTo(field) {
			if t.carries(store.Val.Type()) {
				out.add(t.trace(store.Val, a, store, seen))
			}
		}
	}
	return out
}

// embedded covers a refusal that is a field of another value.
func (t *tracer) embedded(v *ssa.FieldAddr, a aspect) origins {
	outer := v.X
	for {
		field, ok := outer.(*ssa.FieldAddr)
		if !ok {
			break
		}
		outer = field.X
	}
	if _, local := outer.(*ssa.Alloc); local && t.holdsRefusal(v) {
		if a == facts {
			return origins{}
		}
		return one(origin{kind: made})
	}
	return t.kept("the field "+fieldName(v.X.Type(), v.Field), a)
}

func storesTo(address ssa.Value) []*ssa.Store {
	var out []*ssa.Store
	for _, use := range *address.Referrers() {
		if store, ok := use.(*ssa.Store); ok && store.Addr == address {
			out = append(out, store)
		}
	}
	return out
}

var errorType = types.Universe.Lookup("error").Type().Underlying().(*types.Interface)

// carries reports that a value of the type can hold a refusal.
func (t *tracer) carries(typ types.Type) bool {
	return t.isRefusal(typ) || types.Implements(typ, errorType) || types.Implements(types.NewPointer(typ), errorType)
}

// loaded follows a value read from memory.
func (t *tracer) loaded(v *ssa.UnOp, a aspect, at ssa.Instruction, seen map[visit]bool) origins {
	if t.holdsRefusal(v.X) {
		return t.trace(v.X, a, v, seen)
	}
	if a == container && t.holdsMemberStruct(v.X) {
		return t.trace(v.X, a, v, seen)
	}
	switch address := v.X.(type) {
	case *ssa.Alloc:
		return t.variable(address, a, seen)
	case *ssa.FreeVar:
		return t.captured(address, a, seen)
	case *ssa.FieldAddr:
		if owner, name, ok := t.factField(address); ok {
			if a == container {
				return t.traceField(owner.X, name, v, seen)
			}
			return t.kept("a refusal", a)
		}
		if local, ok := address.X.(*ssa.Alloc); ok {
			if out, found := t.localField(local, address.Field, a, seen); found {
				return out
			}
		}
		if a == container && t.isMemberStruct(address.X.Type()) {
			return t.trace(address.X, container, v, seen)
		}
		return t.kept("the field "+fieldName(address.X.Type(), address.Field), a)
	case *ssa.Global:
		return t.kept("the variable "+address.Name(), a)
	case *ssa.IndexAddr:
		return t.found(address.X, a, at, seen)
	}
	return t.unknown(fmt.Sprintf("read through %T", v.X), a)
}

// localField reads a field of a struct that only this function touches.
func (t *tracer) localField(local *ssa.Alloc, index int, a aspect, seen map[visit]bool) (origins, bool) {
	out, found := origins{}, false
	for _, ref := range *local.Referrers() {
		switch ref := ref.(type) {
		case *ssa.FieldAddr:
			if ref.Field != index {
				continue
			}
			for _, store := range storesTo(ref) {
				out.add(t.trace(store.Val, a, store, seen))
				found = true
			}
		case *ssa.UnOp, *ssa.DebugRef:
		default:
			return nil, false
		}
	}
	return out, found
}

// variable collects what is stored in a variable, by the function that
// declares it and by its closures.
func (t *tracer) variable(address ssa.Value, a aspect, seen map[visit]bool) origins {
	out := origins{}
	for _, ref := range *address.Referrers() {
		switch ref := ref.(type) {
		case *ssa.Store:
			if ref.Addr == address {
				out.add(t.trace(ref.Val, a, ref, seen))
			}
		case *ssa.MakeClosure:
			for i, binding := range ref.Bindings {
				if binding == address {
					out.add(t.variable(ref.Fn.(*ssa.Function).FreeVars[i], a, seen))
				}
			}
		case *ssa.MakeInterface:
			out.add(t.filled(ref, a, seen))
		case ssa.CallInstruction:
			out.add(t.unknown("set by "+calleeName(ref.Common()), a))
		}
	}
	return out
}

// filled covers errors.As, which stores a part of an error in the variable.
func (t *tracer) filled(target *ssa.MakeInterface, a aspect, seen map[visit]bool) origins {
	out := origins{}
	for _, use := range *target.Referrers() {
		call, ok := use.(ssa.CallInstruction)
		if !ok {
			continue
		}
		if isStandard(call.Common(), "errors", "As") {
			out.add(t.trace(call.Common().Args[0], a, call, seen))
		} else {
			out.add(t.unknown("set by "+calleeName(call.Common()), a))
		}
	}
	return out
}

func (t *tracer) captured(v *ssa.FreeVar, a aspect, seen map[visit]bool) origins {
	index := slices.Index(v.Parent().FreeVars, v)
	out := origins{}
	for _, closure := range t.closures[v.Parent()] {
		switch bound := closure.Bindings[index].(type) {
		case *ssa.Alloc:
			if t.holdsRefusal(bound) {
				out.add(t.trace(bound, a, closure, seen))
			} else {
				out.add(t.variable(bound, a, seen))
			}
		case *ssa.FreeVar:
			out.add(t.captured(bound, a, seen))
		default:
			out.add(t.trace(bound, a, closure, seen))
		}
	}
	return out
}

func origin0(fn *ssa.Function) *ssa.Function {
	if fn != nil && fn.Origin() != nil {
		return fn.Origin()
	}
	return fn
}

func isStandard(call *ssa.CallCommon, pkg string, names ...string) bool {
	fn := origin0(call.StaticCallee())
	return fn != nil && fn.Object() != nil && fn.Object().Pkg() != nil && fn.Object().Pkg().Path() == pkg &&
		fn.Signature.Recv() == nil && slices.Contains(names, fn.Name())
}

func calleeName(call *ssa.CallCommon) string {
	switch {
	case call.IsInvoke():
		return "the interface method " + call.Method.Name()
	case call.StaticCallee() != nil:
		return call.StaticCallee().Name()
	}
	return "a function value"
}

// result follows one result of a call into the function it calls.
func (t *tracer) result(call *ssa.Call, index int, a aspect, seen map[visit]bool) origins {
	common := call.Common()
	if dst, src, writesDst, ok := appendArgs(common); ok {
		var out origins
		switch {
		case writesDst:
			out = t.trace(dst, a, call, seen)
		case a == container && !isEmptySlice(dst):
			out = t.shallowCopyOrigins(dst, call, seen)
		case a == container:
			out = one(origin{kind: made})
		default:
			out = origins{}
		}
		if a == container && src != nil {
			out.add(t.shallowCopyOrigins(src, call, seen))
		}
		return out
	}
	if _, ok := common.Value.(*ssa.Builtin); ok {
		return origins{}
	}
	fn := common.StaticCallee()
	switch {
	case fn == nil:
		return t.unknown("returned by "+calleeName(common), a)
	case t.isClone(fn):
		return one(origin{kind: made})
	case fn.Blocks == nil:
		return t.standard(call, a, seen)
	}
	out := origins{}
	for o := range t.summary(question{fn, index, a}) {
		if o.kind == param && o.owner == fn && o.index >= 0 && o.index < len(common.Args) {
			for sub := range t.trace(common.Args[o.index], o.aspect, call, seen) {
				if o.nested {
					sub = stepInto(sub)
				}
				if o.shallow {
					sub = shallowOrigin(sub)
				}
				out[sub] = true
			}
			continue
		}
		out[o] = true
	}
	return out
}

func (t *tracer) isClone(fn *ssa.Function) bool {
	recv := fn.Signature.Recv()
	return fn.Name() == "Clone" && recv != nil && t.isRefusal(recv.Type())
}

// standard covers functions whose source is not read. Of the values they
// return, only errors they were given can carry a refusal.
func (t *tracer) standard(call *ssa.Call, a aspect, seen map[visit]bool) origins {
	common := call.Common()
	if a == container {
		if (isStandard(common, "maps", "Clone") || isStandard(common, "slices", "Clone")) && len(common.Args) > 0 {
			return t.shallowCopyOrigins(common.Args[0], call, seen)
		}
		return one(origin{kind: foreign})
	}
	out := origins{}
	for _, arg := range common.Args {
		switch typ := arg.Type().Underlying().(type) {
		case *types.Signature:
			out.add(lost("returned by a function given to " + calleeName(common)))
		case *types.Slice:
			if _, boxed := typ.Elem().Underlying().(*types.Interface); boxed {
				out.add(t.elements(arg, a, seen))
			}
		default:
			if t.carries(arg.Type()) {
				out.add(t.trace(arg, a, call, seen))
			}
		}
	}
	return out
}

// elements follows the errors in a list of arguments.
func (t *tracer) elements(list ssa.Value, a aspect, seen map[visit]bool) origins {
	if c, ok := list.(*ssa.Const); ok && c.IsNil() {
		return origins{}
	}
	slice, ok := list.(*ssa.Slice)
	if !ok {
		return keptIn("a list")
	}
	out := origins{}
	for _, ref := range *slice.X.Referrers() {
		place, ok := ref.(*ssa.IndexAddr)
		if !ok {
			continue
		}
		for _, store := range storesTo(place) {
			value := store.Val
			if boxed, ok := value.(*ssa.MakeInterface); ok {
				value = boxed.X
			}
			if t.carries(value.Type()) {
				out.add(t.trace(value, a, store, seen))
			}
		}
	}
	return out
}

func (t *tracer) summary(q question) origins {
	known, ok := t.summaries[q]
	if !ok {
		known = origins{}
		t.summaries[q], t.changed = known, true
	}
	return known
}

// settle answers every open question until no answer grows.
func (t *tracer) settle() {
	for t.changed {
		t.changed = false
		open := make([]question, 0, len(t.summaries))
		for q := range t.summaries {
			open = append(open, q)
		}
		for _, q := range open {
			known := t.summaries[q]
			before := len(known)
			for _, block := range q.fn.Blocks {
				if ret, ok := block.Instrs[len(block.Instrs)-1].(*ssa.Return); ok {
					known.add(t.ask(ret.Results[q.result], q.aspect, ret))
				}
			}
			t.changed = t.changed || len(known) != before
		}
	}
}

// storedFacts looks for assignments of a refusal field or whole refusal in this
// function. They settle the question once one of them happens on every way to the read.
func (t *tracer) storedFacts(value ssa.Value, fieldName string, at ssa.Instruction, seen map[visit]bool) (origins, bool) {
	out := origins{}
	var reaching []*ssa.Store
	settled := false
	for _, store := range t.assigned[at.Parent()] {
		target := store.Addr
		if field, name, ok := t.factField(target); ok {
			if fieldName == "" || name != fieldName {
				continue
			}
			target = field.X
		}
		if variableOf(target) == variableOf(value) && reaches(store, at) {
			reaching = append(reaching, store)
			settled = settled || dominates(store, at)
		}
	}
	for _, store := range reaching {
		if slices.ContainsFunc(reaching, func(later *ssa.Store) bool {
			return later != store && dominates(store, later) && dominates(later, at)
		}) {
			continue
		}
		if _, ok := store.Addr.(*ssa.FieldAddr); ok {
			out.add(t.trace(store.Val, container, store, seen))
		} else {
			out.add(t.trace(store.Val, facts, store, seen))
		}
	}
	return out, settled
}

// variableOf names what two reads of one variable have in common.
func variableOf(v ssa.Value) ssa.Value {
	if load, ok := v.(*ssa.UnOp); ok && load.Op == token.MUL {
		return load.X
	}
	return v
}

func position(instr ssa.Instruction) int { return slices.Index(instr.Block().Instrs, instr) }

func dominates(first, second ssa.Instruction) bool {
	if first.Block() == second.Block() {
		return position(first) < position(second)
	}
	return first.Block().Dominates(second.Block())
}

func reaches(first, second ssa.Instruction) bool {
	if first.Block() == second.Block() && position(first) < position(second) {
		return true
	}
	seen, next := map[*ssa.BasicBlock]bool{}, slices.Clone(first.Block().Succs)
	for len(next) > 0 {
		block := next[0]
		next = next[1:]
		if block == second.Block() {
			return true
		}
		if !seen[block] {
			seen[block] = true
			next = append(next, block.Succs...)
		}
	}
	return false
}
