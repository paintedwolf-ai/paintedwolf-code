package forbiddencalls

import (
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"strings"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

// valueOrigin is a text in source that can become the value of a field.
type valueOrigin struct {
	file    *invariants.GoFile
	pos     token.Pos
	reaches structField
	// through names the variables, fields, parameters and results between them.
	through string
}

// originSearch follows the values of fields back to where they come from,
// through every package. The result of a call depends on the arguments of that
// call only, so a helper that many callers share does not mix their values.
//
// A field that holds one text describes something of its own, such as a grant
// or a target, and is mostly filled by a lookup. From there on the search still
// follows variables, fields, parameters and calls without arguments, but no
// function of this module that is given arguments.
//
// The search does not see a value from outside the program, such as the
// environment or the database, an iterator that this module declares, a
// parameter of a function that a library calls, a field of a library's type, a
// method of this module called through a library's interface, text held as
// bytes, or what a function puts into a slice that it was given.
type originSearch struct {
	fixed    func(text string) bool
	found    func(valueOrigin)
	copies   map[types.Object][]valueCopy
	calls    *callTargets
	frames   map[originPlace]*originFrame
	seen     map[originState]bool
	pending  []originStep
	reported map[token.Pos]bool
}

// originPlace is a variable, field, parameter or result, or the keys of the
// map that it holds.
type originPlace struct {
	obj  types.Object
	keys bool
}

// originState is a place within the function that computes one result. Without
// a frame, a parameter takes its value from every caller.
type originState struct {
	frame *originFrame
	place originPlace
}

type originStep struct {
	originState
	trail *originTrail
}

type originTrail struct {
	obj     types.Object
	next    *originTrail
	reaches structField
}

// originFrame computes what one result depends on. inputs are the parameters
// found so far, and every site supplies them from its own arguments.
type originFrame struct {
	result originPlace
	sig    *types.Signature
	params map[types.Object]int
	inputs []originPlace
	sites  []originSite
}

// originSite is one use of a frame's result: a call, or a signature through
// which the function is called.
type originSite struct {
	caller  *originFrame
	call    *ast.CallExpr
	info    *types.Info
	file    *invariants.GoFile
	through *types.Signature
	trail   *originTrail
}

// findOrigins reports each text in source that fixed accepts and that can
// become the value of one of fields.
func findOrigins(pkgs []*invariants.TypedPackage, fields []structField, fixed func(text string) bool, found func(valueOrigin)) {
	search := &originSearch{
		fixed:    fixed,
		found:    found,
		copies:   map[types.Object][]valueCopy{},
		calls:    newCallTargets(),
		frames:   map[originPlace]*originFrame{},
		seen:     map[originState]bool{},
		reported: map[token.Pos]bool{},
	}
	text := map[types.Type]bool{}
	for _, pkg := range pkgs {
		eachValueCopy(pkg, func(c valueCopy) { search.readCopy(c, text) })
		for _, file := range pkg.Files {
			search.calls.readTypes(pkg.Info, file.Syntax())
		}
	}
	for _, field := range fields {
		search.reach(nil, originPlace{obj: field.object}, &originTrail{reaches: field})
	}
	for len(search.pending) > 0 {
		step := search.pending[len(search.pending)-1]
		search.pending = search.pending[:len(search.pending)-1]
		search.expand(step)
	}
}

// readCopy indexes a copy by its target. What a function writes through a
// pointer, map or channel also changes its argument, so that one is a target
// too.
func (s *originSearch) readCopy(c valueCopy, text map[types.Type]bool) {
	s.calls.connect(elementSignature(c.to.Type()), elementSignature(c.info.TypeOf(c.from)))
	if !holdsText(c.to.Type(), text) {
		return
	}
	s.copies[c.to] = append(s.copies[c.to], c)
	switch c.to.Type().Underlying().(type) {
	case *types.Pointer, *types.Map, *types.Chan:
		from := ast.Unparen(c.from)
		ref, isRef := from.(*ast.UnaryExpr)
		if isRef && ref.Op == token.AND {
			from = ref.X
		}
		if to, _ := target(c.info, from); to != nil && to != c.to && (isRef || c.call != nil) {
			s.copies[to] = append(s.copies[to], valueCopy{info: c.info, file: c.file, to: c.to, call: c.call, element: true})
		}
	}
}

func (s *originSearch) reach(frame *originFrame, place originPlace, trail *originTrail) {
	v, ok := place.obj.(*types.Var)
	if !ok {
		return
	}
	place.obj = v.Origin()
	if v.IsField() || v.Pkg() != nil && v.Parent() == v.Pkg().Scope() {
		frame = nil
	}
	state := originState{frame, place}
	if s.seen[state] {
		return
	}
	s.seen[state] = true
	s.pending = append(s.pending, originStep{state, &originTrail{obj: v, next: trail, reaches: trail.reaches}})
}

func (s *originSearch) expand(step originStep) {
	frame, place := step.frame, step.place
	if holdsOneText(place.obj) {
		s.followOwn(place, map[originPlace]bool{}, step.trail)
		return
	}
	input := false
	if frame != nil {
		_, input = frame.params[place.obj]
		if input && place != frame.result {
			frame.inputs = append(frame.inputs, place)
			for _, site := range frame.sites {
				s.supply(frame, site, place)
			}
		}
		if place == frame.result {
			for _, body := range s.calls.bodies(frame.sig) {
				if result, ok := counterpart(frame.sig, body, place.obj); ok {
					s.enter(originPlace{result, place.keys}, body, originSite{caller: frame, through: frame.sig, trail: step.trail})
				}
			}
		}
	}
	if !input {
		for _, through := range s.calls.throughs(place.obj) {
			s.reach(nil, originPlace{through, place.keys}, step.trail)
		}
	}
	for _, c := range s.copies[place.obj] {
		switch {
		case c.from == nil: // place is the argument that c.to can change
			if c.call == nil {
				s.reach(frame, originPlace{c.to, place.keys}, step.trail)
			} else {
				sig := calledSignature(c.info, c.call)
				s.enter(originPlace{c.to, place.keys}, sig, originSite{caller: frame, call: c.call, info: c.info, file: c.file, trail: step.trail})
			}
		case c.call != nil && input: // supplied by the sites of the frame
		case c.toKeys != place.keys && (c.toKeys || c.element && isMap(place.obj.Type())):
		case c.call != nil:
			s.follow(nil, c.info, c.file, pathPart{c.from, place.keys}, c.index, step.trail)
		default:
			keys := c.fromKeys || place.keys && !c.toKeys
			s.follow(frame, c.info, c.file, pathPart{c.from, keys}, c.index, step.trail)
		}
	}
}

// enter asks for a result of the function that sig declares, or for what it
// writes into a parameter.
func (s *originSearch) enter(result originPlace, sig *types.Signature, site originSite) {
	frame := s.frames[result]
	if frame == nil {
		frame = &originFrame{result: result, sig: sig, params: map[types.Object]int{}}
		for i, param := range parametersOf(sig) {
			frame.params[param] = i
		}
		s.frames[result] = frame
	}
	for _, known := range frame.sites {
		if known.caller == site.caller && known.call == site.call && known.through == site.through {
			return
		}
	}
	frame.sites = append(frame.sites, site)
	for _, input := range frame.inputs {
		s.supply(frame, site, input)
	}
	s.reach(frame, result, site.trail)
}

// supply follows what site gives to a parameter of frame.
func (s *originSearch) supply(frame *originFrame, site originSite, place originPlace) {
	trail := &originTrail{obj: place.obj, next: site.trail, reaches: site.trail.reaches}
	i := frame.params[place.obj]
	if site.through != nil {
		if params := parametersOf(site.through); i < len(params) {
			s.reach(site.caller, originPlace{params[i], place.keys}, trail)
		}
		return
	}
	args, index, _ := argumentsFor(site.info, frame.sig, site.call, i)
	for _, arg := range args {
		s.follow(site.caller, site.info, site.file, pathPart{arg, place.keys}, index, trail)
	}
}

func (s *originSearch) follow(frame *originFrame, info *types.Info, file *invariants.GoFile, part pathPart, index int, trail *originTrail) {
	part.expr = ast.Unparen(part.expr)
	if s.constant(info, file, part.expr, trail) {
		return
	}
	switch e := part.expr.(type) {
	case *ast.Ident:
		s.reach(frame, originPlace{info.ObjectOf(e), part.keys}, trail)
		return
	case *ast.SelectorExpr:
		s.reach(frame, originPlace{info.ObjectOf(e.Sel), part.keys}, trail)
		return
	}
	if parts, known := pathParts(info, file, part); known {
		for _, inner := range parts {
			s.follow(frame, info, file, inner, 0, trail)
		}
		return
	}
	if call, ok := part.expr.(*ast.CallExpr); ok {
		if sig := calledSignature(info, call); sig != nil && index < sig.Results().Len() {
			result := originPlace{origin(sig.Results().At(index)), part.keys}
			s.enter(result, sig, originSite{caller: frame, call: call, info: info, file: file, trail: trail})
		}
	}
}

func holdsOneText(obj types.Object) bool {
	field, ok := obj.(*types.Var)
	if !ok || !field.IsField() {
		return false
	}
	_, basic := field.Type().Underlying().(*types.Basic)
	return basic
}

// followOwn follows place where one text decides it: through variables, fields,
// parameters and calls without arguments.
func (s *originSearch) followOwn(place originPlace, seen map[originPlace]bool, trail *originTrail) {
	v, ok := place.obj.(*types.Var)
	if !ok {
		return
	}
	place.obj = v.Origin()
	if seen[place] {
		return
	}
	seen[place] = true
	trail = &originTrail{obj: v, next: trail, reaches: trail.reaches}
	for _, through := range s.calls.throughs(place.obj) {
		s.followOwn(originPlace{through, place.keys}, seen, trail)
	}
	for _, c := range s.copies[place.obj] {
		if c.from != nil && (c.toKeys == place.keys || !c.toKeys && !(c.element && isMap(v.Type()))) {
			s.followOwnPart(c.info, c.file, pathPart{c.from, c.fromKeys || place.keys && !c.toKeys}, c.index, seen, trail)
		}
	}
}

func (s *originSearch) followOwnPart(info *types.Info, file *invariants.GoFile, part pathPart, index int, seen map[originPlace]bool, trail *originTrail) {
	part.expr = ast.Unparen(part.expr)
	if s.constant(info, file, part.expr, trail) {
		return
	}
	switch e := part.expr.(type) {
	case *ast.Ident:
		s.followOwn(originPlace{info.ObjectOf(e), part.keys}, seen, trail)
		return
	case *ast.SelectorExpr:
		s.followOwn(originPlace{info.ObjectOf(e.Sel), part.keys}, seen, trail)
		return
	}
	if parts, known := pathParts(info, file, part); known {
		for _, inner := range parts {
			s.followOwnPart(info, file, inner, 0, seen, trail)
		}
		return
	}
	call, ok := part.expr.(*ast.CallExpr)
	if !ok || len(call.Args) > 0 {
		return
	}
	if sig := calledSignature(info, call); sig != nil && index < sig.Results().Len() {
		result := origin(sig.Results().At(index))
		s.followOwn(originPlace{result, part.keys}, seen, trail)
		for _, body := range s.calls.bodies(sig) {
			if own, ok := counterpart(sig, body, result); ok {
				s.followOwn(originPlace{own, part.keys}, seen, trail)
			}
		}
	}
}

// constant reports whether expr is constant, and its text where fixed accepts it.
func (s *originSearch) constant(info *types.Info, file *invariants.GoFile, expr ast.Expr, trail *originTrail) bool {
	value := info.Types[expr].Value
	if value == nil {
		return false
	}
	if value.Kind() == constant.String && s.fixed(constant.StringVal(value)) && !s.reported[expr.Pos()] {
		s.reported[expr.Pos()] = true
		s.found(valueOrigin{file: file, pos: expr.Pos(), reaches: trail.reaches, through: trail.String()})
	}
	return true
}

func (trail *originTrail) String() string {
	var names []string
	for ; trail != nil; trail = trail.next {
		if trail.obj != nil && trail.obj.Name() != "" {
			names = append(names, trail.obj.Name())
		}
	}
	return strings.Join(names, ", ")
}

// holdsText reports whether a text, or a list of texts, fits into typ.
func holdsText(typ types.Type, memo map[types.Type]bool) bool {
	if known, ok := memo[typ]; ok {
		return known
	}
	memo[typ] = true
	holds := true
	if named, ok := types.Unalias(typ).(*types.Named); ok && !inModule(named.Obj()) {
		// A list, a map or a struct of a library, such as a strings.Builder.
		contract, isInterface := named.Underlying().(*types.Interface)
		memo[typ] = !isInterface || contract.NumMethods() == 0
		return memo[typ]
	}
	switch t := typ.Underlying().(type) {
	case *types.Basic:
		holds = t.Info()&types.IsString != 0
	case *types.Slice:
		holds = holdsText(t.Elem(), memo)
	case *types.Array:
		holds = holdsText(t.Elem(), memo)
	case *types.Pointer:
		holds = holdsText(t.Elem(), memo)
	case *types.Chan:
		holds = holdsText(t.Elem(), memo)
	case *types.Map:
		holds = holdsText(t.Key(), memo) || holdsText(t.Elem(), memo)
	case *types.Struct, *types.Signature:
		holds = false // its fields and results are followed on their own
	}
	memo[typ] = holds
	return holds
}
