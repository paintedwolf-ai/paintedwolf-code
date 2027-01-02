package gotreesitter

import (
	"bytes"
	"strings"
	"unicode"
	"unicode/utf8"
)

func conflictPolicyChoice(lang *Language, tok Token, currentState StateID, actions []ParseAction) (ParseAction, bool) {
	return conflictPolicyChoiceForContextAndCompactFrontier(lang, nil, false, tok, currentState, actions, 0, false)
}

func conflictPolicyChoiceForDispatch(lang *Language, stack *glrStack, tok Token, currentState StateID, actions []ParseAction) (ParseAction, bool) {
	return conflictPolicyChoiceForContextAndCompactFrontier(lang, stack, true, tok, currentState, actions, 0, false)
}

func conflictPolicyChoiceForCompact(lang *Language, tok Token, currentState StateID, actions []ParseAction, frontierHeaders int) (ParseAction, bool) {
	return conflictPolicyChoiceForContextAndCompactFrontier(lang, nil, false, tok, currentState, actions, frontierHeaders, true)
}

func conflictPolicyChoiceForContextAndCompactFrontier(lang *Language, stack *glrStack, allowRecovered bool, tok Token, currentState StateID, actions []ParseAction, frontierHeaders int, compact bool) (ParseAction, bool) {
	if lang == nil || len(lang.ConflictPolicies) == 0 {
		return ParseAction{}, false
	}
	for i := range lang.ConflictPolicies {
		policy := &lang.ConflictPolicies[i]
		if policy.State != currentState && policy.State != ConflictPolicyAnyState {
			continue
		}
		if policy.Lookahead != tok.Symbol && policy.Lookahead != ConflictPolicyAnyLookahead {
			continue
		}
		if policy.CompactOnly && !compact {
			continue
		}
		if compact && int(policy.CompactMinFrontierHeaders) > frontierHeaders {
			continue
		}
		if policy.Kind == ConflictPolicyRecoveredRepetitionReduce {
			if !allowRecovered || stack == nil || !stack.cEverErrored ||
				stack.cRec != nil || stack.cPaused || stack.cRecoverMissingGroup != nil ||
				len(policy.ReduceSymbols) == 0 || !conflictPolicyReducesMatch(policy, actions) {
				continue
			}
			if chosen, ok := singleReduceAgainstRepetitionShiftConflictChoice(actions); ok {
				return chosen, true
			}
			continue
		}
		if chosen, ok := conflictPolicyChoiceForPolicy(lang, policy, actions); ok {
			return chosen, true
		}
	}
	return ParseAction{}, false
}

// declaredReduceReduceConflictPolicyChoice scans only for
// ConflictPolicyDeclaredReduceReduceHighestSymbol rows, independent of the
// general ConflictPolicies dispatch above. It is safe to call regardless of
// stack or reuse context: the fold reads nothing but the row's own action
// list, so it always reproduces the choice a fresh parse would make at this
// exact (state, lookahead).
func declaredReduceReduceConflictPolicyChoice(lang *Language, currentState StateID, tok Token, actions []ParseAction) (ParseAction, bool) {
	if lang == nil || len(lang.ConflictPolicies) == 0 {
		return ParseAction{}, false
	}
	for i := range lang.ConflictPolicies {
		policy := &lang.ConflictPolicies[i]
		if policy.Kind != ConflictPolicyDeclaredReduceReduceHighestSymbol {
			continue
		}
		if policy.State != currentState && policy.State != ConflictPolicyAnyState {
			continue
		}
		if policy.Lookahead != tok.Symbol && policy.Lookahead != ConflictPolicyAnyLookahead {
			continue
		}
		if chosen, ok := conflictPolicyChoiceForPolicy(lang, policy, actions); ok {
			return chosen, true
		}
	}
	return ParseAction{}, false
}

func conflictPolicyChoiceForPolicy(lang *Language, policy *ConflictPolicy, actions []ParseAction) (ParseAction, bool) {
	if lang == nil || policy == nil {
		return ParseAction{}, false
	}
	if !conflictPolicyReducesMatch(policy, actions) {
		return ParseAction{}, false
	}
	switch policy.Kind {
	case ConflictPolicyRepetitionShift:
		return repetitionShiftConflictChoice(actions)
	case ConflictPolicyShift:
		if len(policy.ReduceSymbols) == 0 {
			return ParseAction{}, false
		}
		return singleShiftConflictChoice(actions)
	case ConflictPolicyRepetitionReduce:
		if len(policy.ReduceSymbols) == 0 {
			return ParseAction{}, false
		}
		return singleReduceAgainstRepetitionShiftConflictChoice(actions)
	case ConflictPolicyDeclaredReduceReduceHighestSymbol:
		if len(policy.ReduceSymbols) < 2 {
			return ParseAction{}, false
		}
		return declaredReduceReduceHighestSymbolConflictChoice(actions)
	default:
		return ParseAction{}, false
	}
}

// declaredReduceReduceHighestSymbolConflictChoice folds a row whose actions
// are all plain REDUCE (no shift, no extra, no repetition) by keeping the
// action that reduces the highest-numbered symbol, and only when every
// competing action already carries equal dynamic precedence. A grammar
// author's explicit prec.dynamic() difference must keep deciding through the
// existing dynamic-precedence tie-break; this fold only replaces the
// otherwise-arbitrary default for rows where the table carries no
// precedence signal at all. See ConflictPolicyDeclaredReduceReduceHighestSymbol
// for the C mechanism this reproduces.
func declaredReduceReduceHighestSymbolConflictChoice(actions []ParseAction) (ParseAction, bool) {
	if len(actions) < 2 {
		return ParseAction{}, false
	}
	best := -1
	for i := range actions {
		act := actions[i]
		if act.Type != ParseActionReduce || act.Extra || act.Repetition {
			return ParseAction{}, false
		}
		if act.DynamicPrecedence != actions[0].DynamicPrecedence {
			return ParseAction{}, false
		}
		if best < 0 || act.Symbol > actions[best].Symbol {
			best = i
		}
	}
	return actions[best], true
}

func conflictPolicyReducesMatch(policy *ConflictPolicy, actions []ParseAction) bool {
	if policy == nil || len(policy.ReduceSymbols) == 0 {
		return true
	}
	foundReduce := false
	for _, act := range actions {
		if act.Type != ParseActionReduce {
			continue
		}
		foundReduce = true
		if !conflictPolicySymbolAllowed(policy.ReduceSymbols, act.Symbol) {
			return false
		}
	}
	return foundReduce
}

func conflictPolicySymbolAllowed(allowed []Symbol, sym Symbol) bool {
	for _, candidate := range allowed {
		if candidate == sym {
			return true
		}
	}
	return false
}

func singleShiftConflictChoice(actions []ParseAction) (ParseAction, bool) {
	if len(actions) < 2 {
		return ParseAction{}, false
	}
	var shift ParseAction
	shiftFound := false
	reduceFound := false
	for _, act := range actions {
		switch act.Type {
		case ParseActionShift:
			if act.Extra || act.Repetition {
				return ParseAction{}, false
			}
			if shiftFound {
				return ParseAction{}, false
			}
			shift = act
			shiftFound = true
		case ParseActionReduce:
			reduceFound = true
		default:
			return ParseAction{}, false
		}
	}
	if !shiftFound || !reduceFound {
		return ParseAction{}, false
	}
	return shift, true
}

// cRepetitionSkipOptOut lists languages excluded from the global C
// repetition-skip fold (cRepetitionSkipConflictChoice). The list starts
// empty by design: C applies the rule to every grammar, so an entry here
// requires concrete evidence (a failing shape test or a C-oracle parity
// divergence), cited in a comment next to the entry.
var cRepetitionSkipOptOut = map[string]bool{
	// dart: correctness-cap language whose SELECTED trees are cap-sensitive.
	// A/B on the dart corpus (wave-2b, 2026-07-07): with the fold on,
	// dev/a11y_assessments/lib/use_cases/back_button.dart drops from 75/88
	// C-oracle-matching shape chunks to 62/88 (tree-sitter CLI oracle,
	// dart-81638dbbdb76) — pre-error fold choices reshape the downstream
	// recovery wreckage that dart's capped branch selection depends on.
	// dart's error-free giant-list wins (e.g.
	// generated_material_localizations.dart 4.4s->0.9s) are forfeited until
	// dart's selection fidelity is C-clean; re-test before removing.
	"dart": true,
	// c: error-dense real corpus (12/15 spot files carry ERROR) whose
	// recovered shapes are sensitive to pre-error stack layout. A/B
	// (wave-2b, 2026-07-07): with the fold on, archive.c drops from
	// 1354/2040 to 1061/2040 C-oracle-matching shape chunks (tree-sitter
	// CLI oracle, c-ae19b676b13b) even with the legacy c helper restored —
	// eager folds before the first error leave a different stack for
	// recovery to chew on. Clean-lineage-only wins don't outweigh the
	// recovery-shape regression; revisit when c recovery is C-clean.
	"c": true,
	// haskell: the engine-wide fold KILLS a previously clean parse — A/B
	// (wave-2b, 2026-07-07) flips SetupHooks.hs (Cabal-hooks) from
	// accepted/error-free (151ms) to no_stacks_alive at byte ~17k. At another
	// Haskell state, the repetition shift is not reachable after the fold.
	// The exact conflict-policy rows keep the proven subset.
	// The memory-budget wins from the global fold (LicenseId.hs and
	// Licenses.hs ~1.9s->~0.1s) are forfeited until the offending state is
	// isolated.
	"haskell": true,
	// c_sharp: the fold flips a clean parse to ERROR — A/B (wave-2b,
	// 2026-07-07): DeployCommandTests.cs (Bicep) goes from accepted/clean
	// (5.7s, legacy kind-scoped shift helper) to accepted WITH error
	// (0.45s) under the fold. Same failure family as haskell: a fold at
	// some state outside the helper's block/declaration_list kinds is not
	// lossless on this table. c_sharp keeps its kind-scoped helper
	// (csharpRepetitionShiftConflictChoice) and the forest fast path it
	// already dispatches to by default.
	"c_sharp": true,
}

// cRecoveredRepetitionSkipOptOut lists languages whose current recovery
// selection still depends on retaining the repetition-shift arm during or
// after recovery. Clean lineages continue to use C's repetition fold.
var cRecoveredRepetitionSkipOptOut = map[string]bool{
	// PHP's recovered Symfony TransportResponseTrait and TwigExtensionTest
	// witnesses change from their C-matching clean result to ERROR when the
	// fold is applied after recovery. Keep the exception recovery-scoped so
	// clean PHP lists retain the linear C path.
	"php": true,
}

// cRepetitionSkipConflictChoice is C tree-sitter's dispatch rule for
// {repetition SHIFT, REDUCE} conflicts, applied engine-wide. C's action loop
// (parser-repos/tree-sitter/lib/src/parser.c:1625, ts_parser__advance)
// executes `if (action.shift.repetition) break;` — the repetition shift is
// NEVER taken at a conflict entry. Every REDUCE runs (each spawning a stack
// version), and when there is exactly one REDUCE the surviving version is
// renumbered onto the current one and the SAME lookahead re-dispatches from
// the folded state: a deterministic fold, no fork at all. The fold is
// lossless because a repetition-marked shift is by construction re-reachable
// from the post-reduce goto state — after folding, the same lookahead either
// shifts as the list continuation or closes the list, so both futures
// survive. Forking instead (our previous default) builds an O(n) flat spine
// plus a per-boundary frontier refold — O(n^2) on any long repeated list.
//
// Scope: exactly-1 REDUCE + exactly-1 repetition SHIFT (the shape where C's
// semantics are a deterministic fold; with 2+ REDUCEs C itself forks the
// reduce versions, which our GLR fork approximates). The C rule also applies
// while a version is recovering. Languages with a confirmed Go recovery-
// selection counterexample are held out by cRecoveredRepetitionSkipOptOut;
// exact recovered-lineage exceptions are handled by
// conflictPolicyChoiceForDispatch before this global rule.
func (p *Parser) cRepetitionSkipConflictChoice(s *glrStack, actions []ParseAction) (ParseAction, bool) {
	if p == nil || p.language == nil || cRepetitionSkipOptOut[p.language.Name] {
		return ParseAction{}, false
	}
	if s == nil {
		return ParseAction{}, false
	}
	if cRecoveredRepetitionSkipOptOut[p.language.Name] &&
		(s.cRec != nil || s.cPaused || s.cRecoverMissingGroup != nil || s.cEverErrored) {
		return ParseAction{}, false
	}
	return singleReduceAgainstRepetitionShiftConflictChoice(actions)
}

func (p *Parser) cRepetitionSkipForestConflictChoice(recoverActive bool, actions []ParseAction) (ParseAction, bool) {
	if p == nil || p.language == nil || cRepetitionSkipOptOut[p.language.Name] || recoverActive {
		return ParseAction{}, false
	}
	return singleReduceAgainstRepetitionShiftConflictChoice(actions)
}

func (p *Parser) deterministicConflictChoiceForDispatch(source []byte, s *glrStack, tok Token, currentState StateID, actions []ParseAction, maxStacksSeen int, reuse *reuseCursor) (ParseAction, bool) {
	if p == nil || p.language == nil {
		return ParseAction{}, false
	}
	if p.language.Name == "gomod" {
		// go.mod's certified require-list rows apply even during incremental
		// reuse dispatch (unlike the general ConflictPolicies path below,
		// gated off during reuse): go.mod files are small enough that reuse
		// dispatch still benefits from folding the list continuation, and this
		// predates the reuse gate below. See grammars/runtime_profiles.go for
		// the certified rows that replaced gomodRepetitionShiftConflictChoice.
		if next, ok := conflictPolicyChoice(p.language, tok, currentState, actions); ok {
			return next, true
		}
	}
	// ConflictPolicyDeclaredReduceReduceHighestSymbol applies even during
	// incremental reuse dispatch (unlike the general ConflictPolicies path
	// below, gated off during reuse): the fold is a pure function of the
	// table row's own actions (every candidate is a plain REDUCE, tied on
	// dynamic precedence), never of stack or reuse state, so replaying it at
	// a reuse-forced re-dispatch point reaches the exact symbol a fresh
	// parse would reach at the same position. Declared-conflict rows are
	// always marked fragile (table_entry.action_count > 1), so the old
	// subtree at this exact position can never be the one reuse recycles —
	// this is the only choice available once reuse forces a re-dispatch
	// here, not an override of a reuse decision.
	if chosen, ok := declaredReduceReduceConflictPolicyChoice(p.language, currentState, tok, actions); ok {
		return chosen, true
	}
	if reuse == nil {
		if chosen, ok := conflictPolicyChoiceForDispatch(p.language, s, tok, currentState, actions); ok {
			return chosen, true
		}
	}
	// C's global repetition-skip fold. Runs after explicit generated
	// ConflictPolicies (per-state directives outrank the default) but before
	// the grammargen repeat-boundary veto and the per-language arms: the veto
	// exists to keep hand-written SHIFT-preferring shortcuts away from
	// grammars they were never tuned for, whereas this fold is C's own
	// dispatch semantics and applies to every grammar whose tables carry
	// repetition-marked shifts. Unlike language-scoped compatibility choices,
	// the C fold is also valid while dispatching around reused subtrees.
	if next, ok := p.cRepetitionSkipConflictChoice(s, actions); ok {
		return next, true
	}
	if reuse != nil {
		return ParseAction{}, false
	}
	if chosen, ok := swiftConflictChoice(p.language, source, s, tok, actions); ok {
		return chosen, true
	}
	if generatedRepeatBoundaryConflict(p.language, actions) {
		return ParseAction{}, false
	}
	if p.language.GeneratedByGrammargen {
		return ParseAction{}, false
	}
	// The old per-language repetition-boundary shortcuts are gone:
	// cRepetitionSkipConflictChoice above makes the C-faithful choice for their
	// exact {1 repetition-SHIFT + 1 REDUCE} shape. Prior table-shape analysis
	// showed those states carry only that shape. On clean
	// lineages the global fold therefore shadows them completely; on wreckage
	// lineages (cEverErrored and friends), the correct behavior is the GLR fork
	// feeding recovery cost competition, not an unconditional deterministic
	// commitment. Arms that survive below are not retired repetition-boundary
	// policies (or, for gomod above, run where the global fold does not).
	//
	// dart and c are also in cRepetitionSkipOptOut (the engine-wide fold is
	// unsafe for both — see the opt-out entries) but each still has a
	// certified narrow subset in ConflictPolicies (grammars/runtime_profiles.go),
	// checked above by conflictPolicyChoiceForDispatch
	// before this switch is reached, INCLUDING on wreckage lineages: those
	// rows carry no recovery gating, matching the retired
	// dartRepetitionShiftConflictChoice / cRepetitionShiftConflictChoice
	// helpers they replaced.
	var chosen ParseAction
	var ok bool
	switch p.language.Name {
	case "java":
		// Non-repetition: `case A ->` switch-label disambiguation via a
		// goto/action-table probe on the reduce's landing state.
		chosen, ok = p.javaSwitchArrowConflictChoice(s, tok, actions)
	case "c_sharp":
		// KEPT, and c_sharp is also in cRepetitionSkipOptOut: the
		// engine-wide fold flips DeployCommandTests.cs from clean to ERROR
		// (see the opt-out entry), so c_sharp keeps the kind-scoped
		// block/declaration_list repetition shift that the designer-block
		// boundedness tests were built around.
		chosen, ok = csharpRepetitionShiftConflictChoice(p.language, tok, actions)
	case "kotlin":
		// Non-repetition: suppresses the bundled table's spurious bodiless
		// object_literal reduction (issue #93).
		chosen, ok = kotlinObjectLiteralConflictChoice(p.language, actions)
	case "erlang":
		// Non-repetition: macro invocation args shift (explicitly excludes
		// repetition shifts).
		chosen, ok = erlangMacroCallExprConflictChoice(p.language, actions)
	}
	return chosen, ok
}

// swiftConflictChoice settles the conflicts that Swift's own rules decide from
// the text around them.
func swiftConflictChoice(lang *Language, source []byte, s *glrStack, tok Token, actions []ParseAction) (ParseAction, bool) {
	if lang.Name != "swift" || len(actions) < 2 {
		return ParseAction{}, false
	}
	if chosen, ok := swiftOwnershipWordChoice(lang, source, s, tok, actions); ok {
		return chosen, true
	}
	if chosen, ok := swiftNameConflictChoice(lang, source, s, tok, actions); ok {
		return chosen, true
	}
	return swiftTrailingClosureConflictChoice(lang, source, s, tok, actions)
}

// swiftOwnershipWordChoice decides whether consume, copy or unsafe begins an
// expression or is an ordinary name. It begins one when a word follows; before a
// bracket or an operator it is a name, as in copy(x). Behind unsafe and a space
// any expression may follow, as in unsafe -x, but not a binary operator.
func swiftOwnershipWordChoice(lang *Language, source []byte, s *glrStack, tok Token, actions []ParseAction) (ParseAction, bool) {
	var shift, name ParseAction
	shifts, names := 0, 0
	for _, action := range actions {
		switch {
		case action.Type == ParseActionShift:
			shift = action
			shifts++
		case action.Type == ParseActionReduce && symbolHasName(lang, action.Symbol, "_contextual_simple_identifier"):
			name = action
			names++
		default:
			return ParseAction{}, false
		}
	}
	if shifts != 1 || names != 1 {
		return ParseAction{}, false
	}
	word := stackEntryNodeSymbol(s.top())
	if !symbolHasName(lang, word, "consume") && !symbolHasName(lang, word, "copy") && !symbolHasName(lang, word, "unsafe") {
		return ParseAction{}, false
	}
	rest := source[min(int(tok.StartByte), len(source)):]
	first, _ := utf8.DecodeRune(rest)
	if symbolHasName(lang, word, "unsafe") && tok.StartByte > s.byteOffset {
		operand := bytes.TrimLeftFunc(rest, func(r rune) bool {
			return strings.ContainsRune("/-!*%&?.", r) || unicode.IsSymbol(r)
		})
		if next, _ := utf8.DecodeRune(operand); !unicode.IsSpace(next) {
			return shift, true
		}
	}
	if first == '_' || first == '`' || first == '"' || first == '$' || unicode.IsLetter(first) || unicode.IsDigit(first) {
		return shift, true
	}
	return name, true
}

// swiftNameConflictChoice decides whether a name is read as a type or a value
// where both readings accept the same text. Without it the readings double with
// every name, and which one the tree shows depends on the text around it.
// Before a dot the name is the type of a member access, one access per dot.
// Before a call or a closure it is the called value, and after a leading dot a
// member: .a.b is (.a).b.
func swiftNameConflictChoice(lang *Language, source []byte, s *glrStack, tok Token, actions []ParseAction) (ParseAction, bool) {
	if len(actions) != 2 {
		return ParseAction{}, false
	}
	first, second := actions[0], actions[1]
	if first.Type == ParseActionShift {
		first, second = second, first
	}
	if first.Type != ParseActionReduce {
		return ParseAction{}, false
	}
	beforeDot := symbolHasName(lang, tok.Symbol, ".")
	implicitMember := beforeDot && swiftImplicitMember(lang, s)
	if second.Type == ParseActionShift {
		ok := beforeDot && symbolHasName(lang, first.Symbol, "_navigable_type_expression") &&
			symbolHasName(lang, stackEntryNodeSymbol(s.top()), "user_type") && !swiftGenericTypeFollows(source, tok.EndByte)
		return first, ok
	}
	if symbolHasName(lang, first.Symbol, "_expression") {
		first, second = second, first
	}
	if second.Type != ParseActionReduce || !symbolHasName(lang, first.Symbol, "_simple_user_type") || !symbolHasName(lang, second.Symbol, "_expression") {
		return ParseAction{}, false
	}
	if beforeDot && !implicitMember {
		return first, true
	}
	return second, implicitMember || symbolHasName(lang, tok.Symbol, "(") || symbolHasName(lang, tok.Symbol, "{")
}

// swiftGenericTypeFollows reports whether the dotted name at start runs directly
// into an angle bracket, as in Outer.Inner<Int>(). Only a type can hold that.
func swiftGenericTypeFollows(source []byte, start uint32) bool {
	for _, r := range string(source[min(int(start), len(source)):min(int(start)+256, len(source))]) {
		if r == '<' {
			return true
		}
		if r != '.' && !swiftNameRune(r) {
			return false
		}
	}
	return false
}

// swiftTrailingClosureConflictChoice decides whether an opening brace after an
// expression starts a trailing closure or the body of the enclosing statement.
// Swift reads it as the body in the header of if, while, for, switch and catch,
// outside brackets. The table cannot tell the two apart: its states do not
// record the header. A fork would keep the closure reading alive until the
// enclosing body lacks its brace, so nested statements would double the stacks.
func swiftTrailingClosureConflictChoice(lang *Language, source []byte, s *glrStack, tok Token, actions []ParseAction) (ParseAction, bool) {
	if !symbolHasName(lang, tok.Symbol, "{") {
		return ParseAction{}, false
	}
	var closure, body ParseAction
	closures, bodies := 0, 0
	for _, action := range actions {
		switch action.Type {
		case ParseActionShift:
			closure = action
			closures++
		case ParseActionReduce:
			body = action
			bodies++
		default:
			return ParseAction{}, false
		}
	}
	if swiftStackInStatementHeader(lang, s) || swiftObserversFollow(source, tok.EndByte) {
		return body, bodies == 1
	}
	return closure, closures == 1
}

// swiftObserversFollow reports whether the block at start holds the observers of
// a stored property, as in var x = a + b { didSet {} }.
func swiftObserversFollow(source []byte, start uint32) bool {
	rest := source[min(int(start), len(source)):]
	for {
		rest = bytes.TrimLeftFunc(rest, unicode.IsSpace)
		after, ok := swiftSkipComment(rest)
		if !ok {
			after, ok = swiftSkipAttribute(rest)
		}
		if !ok {
			word := rest[:len(rest)-len(bytes.TrimLeftFunc(rest, swiftNameRune))]
			return string(word) == "willSet" || string(word) == "didSet"
		}
		rest = after
	}
}

// swiftSkipComment returns the text after the comment that text begins with.
func swiftSkipComment(text []byte) ([]byte, bool) {
	if bytes.HasPrefix(text, []byte("//")) {
		_, rest, _ := bytes.Cut(text, []byte("\n"))
		return rest, true
	}
	if !bytes.HasPrefix(text, []byte("/*")) {
		return text, false
	}
	for depth, i := 1, 2; i+1 < len(text); i++ {
		switch string(text[i : i+2]) {
		case "/*":
			depth++
			i++
		case "*/":
			depth--
			i++
		}
		if depth == 0 {
			return text[i+1:], true
		}
	}
	return nil, true
}

// swiftSkipAttribute returns the text after the attribute that text begins with,
// its arguments included.
func swiftSkipAttribute(text []byte) ([]byte, bool) {
	if !bytes.HasPrefix(text, []byte("@")) {
		return text, false
	}
	text = bytes.TrimLeftFunc(text[1:], func(r rune) bool { return r == '.' || swiftNameRune(r) })
	if !bytes.HasPrefix(text, []byte("(")) {
		return text, true
	}
	for depth, i := 0, 0; i < len(text); i++ {
		switch text[i] {
		case '(':
			depth++
		case ')':
			depth--
		}
		if depth == 0 {
			return text[i+1:], true
		}
	}
	return nil, true
}

func swiftNameRune(r rune) bool {
	return r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r)
}

// swiftStackInStatementHeader reports whether the innermost unclosed token on
// the stack is a keyword whose statement body follows its header. The while that
// ends a repeat follows the brace of its body and has none of its own.
func swiftStackInStatementHeader(lang *Language, s *glrStack) bool {
	header := false
	visitStackSymbolNames(lang, s, func(name string) bool {
		if header {
			header = name != "}"
			return false
		}
		switch name {
		case "if", "while", "for", "switch", "catch_keyword":
			header = true
			return name == "while"
		case "{", "(", "[", "guard":
			return false
		}
		return true
	})
	return header
}

// swiftImplicitMember reports whether the name on top of the stack follows the
// leading dot of an implicit member expression.
func swiftImplicitMember(lang *Language, s *glrStack) bool {
	depth, member := 0, false
	visitStackSymbolNames(lang, s, func(name string) bool {
		depth++
		member = depth == 2 && (name == "_dot" || name == ".")
		return depth < 2
	})
	return member
}

// visitStackSymbolNames passes the symbol names of the nodes on a stack to
// visit, top first, until it returns false.
func visitStackSymbolNames(lang *Language, s *glrStack, visit func(name string) bool) {
	if s == nil {
		return
	}
	more := func(entry stackEntry) bool {
		if !stackEntryHasNode(entry) {
			return true
		}
		symbol := stackEntryNodeSymbol(entry)
		return int(symbol) >= len(lang.SymbolNames) || visit(lang.SymbolNames[symbol])
	}
	if s.gss.head != nil {
		for n := s.gss.head; n != nil && more(n.entry); n = n.prev {
		}
		return
	}
	for i := len(s.entries) - 1; i >= 0 && more(s.entries[i]); i-- {
	}
}

func generatedRepeatBoundaryConflict(lang *Language, actions []ParseAction) bool {
	if lang == nil || len(actions) < 2 {
		return false
	}
	// The repeat-boundary rejection exists so grammargen-generated grammars
	// without an explicit ConflictPolicy fork instead of trusting hand-written
	// per-language shortcuts that were never tuned for them. Embedded blobs
	// (c_sharp, java, c, ...) get GeneratedRepeatAux retrofitted by
	// InferGeneratedRepeatAuxMetadata (load_language.go / embedded_loader.go),
	// but their repeat-boundary conflicts are exactly what the per-language
	// deterministic choices below were written for; rejecting here disables
	// those choices and the GLR loop forks on every repetition boundary
	// (C# designer-style blocks grew live stacks linearly with input size:
	// MaxStacksSeen 2064 at 300 statements, arena exhaustion, never accepts).
	// Scope the rejection to languages that actually rely on generated
	// policies. For grammargen languages this is a no-op: both call sites
	// (deterministicConflictChoiceForDispatch below, forestResolveConflict in
	// parser.go) check GeneratedByGrammargen immediately after this predicate
	// and bail out identically. Recovery-only certified rows do not activate
	// this veto for otherwise unprofiled embedded grammars.
	if !languageHasGeneratorConflictPolicy(lang) {
		return false
	}
	shiftFound := false
	generatedReduceFound := false
	for _, act := range actions {
		switch act.Type {
		case ParseActionShift:
			if !act.Repetition || act.Extra || shiftFound {
				return false
			}
			shiftFound = true
		case ParseActionReduce:
			if languageSymbolIsGeneratedRepeatAux(lang, act.Symbol) {
				generatedReduceFound = true
			}
		default:
			return false
		}
	}
	return shiftFound && generatedReduceFound
}

func languageHasGeneratorConflictPolicy(lang *Language) bool {
	if lang == nil {
		return false
	}
	if lang.GeneratedByGrammargen {
		return true
	}
	for i := range lang.ConflictPolicies {
		switch lang.ConflictPolicies[i].Kind {
		case ConflictPolicyRepetitionShift, ConflictPolicyShift:
			return true
		}
	}
	return false
}

func languageSymbolIsGeneratedRepeatAux(lang *Language, sym Symbol) bool {
	if lang == nil {
		return false
	}
	idx := int(sym)
	if idx < 0 || idx >= len(lang.SymbolMetadata) {
		return false
	}
	return lang.SymbolMetadata[idx].GeneratedRepeatAux
}
