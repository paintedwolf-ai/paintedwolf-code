package sqlshape

import (
	"fmt"
	"slices"
	"strings"
)

const refusalCodeUnwatchable = "WATCH_QUERY_UNWATCHABLE"

type refusalCollector struct {
	best *Refusal
}

func (c *refusalCollector) add(r Refusal) {
	r.Code = refusalCodeUnwatchable
	if c.best == nil {
		cp := r
		c.best = &cp
		return
	}
	if RefusalRank(r.Reason) < RefusalRank(c.best.Reason) {
		cp := r
		c.best = &cp
	}
}

func (c *refusalCollector) has(reason RefusalReason) bool {
	return c.best != nil && c.best.Reason == reason
}

// Analyze runs the three separate admission judgments (May it run?, Is it
// observable?, Is the mode supported?) and returns either an admitted Analysis
// or a single highest-precedence Refusal.
func Analyze(req AnalyzeRequest, catalog CatalogView, auth AuthorizerFacts) (*Analysis, *Refusal) {
	if req.Mode == "" {
		req.Mode = ModeSatisfied
	}
	if req.Mode == ModeOccurrence && req.Since == "" {
		req.Since = SinceStart
	}

	// Judgment 1a: compilation must succeed first.
	if !auth.Compiled {
		return nil, &Refusal{
			Code:   refusalCodeUnwatchable,
			Reason: RefusalInvalidSQL,
			Detail: auth.CompileError,
		}
	}

	tokens, lexErr := Lex(req.SQL)
	if lexErr != nil {
		return nil, &Refusal{
			Code:   refusalCodeUnwatchable,
			Reason: RefusalInvalidSQL,
			Detail: lexErr.Error(),
		}
	}

	var rc refusalCollector
	hasClockKW := tokensHaveClockKeyword(tokens)
	if hasClockKW {
		rc.add(Refusal{Reason: RefusalClockDependent, Detail: "current-time keywords are not allowed; use elapsed, calendar, or process_details.quiet_ms"})
	}

	// Parameter count check.
	expectedParams := CountParamPlaceholders(tokens)
	if req.ExpectedParams > 0 {
		expectedParams = req.ExpectedParams
	}
	if expectedParams != len(req.Params) {
		rc.add(Refusal{
			Reason: RefusalParameters,
			Detail: fmt.Sprintf("statement has %d parameter placeholder(s), got %d --param value(s)", expectedParams, len(req.Params)),
		})
	}

	// Authorizer structural checks.
	if len(auth.Removed) > 0 {
		rc.add(Refusal{Reason: RefusalRelationRemoved, Relation: auth.Removed[0]})
	}
	if len(auth.TempObjects) > 0 {
		rc.add(Refusal{Reason: RefusalTempObject, Relation: auth.TempObjects[0]})
	}
	for _, sc := range auth.Schemas {
		low := strings.ToLower(sc)
		if low == "" || low == "main" || low == "temp" {
			continue
		}
		if _, ok := req.Attached[sc]; !ok {
			if _, okLow := req.Attached[low]; !okLow {
				rc.add(Refusal{Reason: RefusalCrossDatabase, Relation: sc})
			}
		}
	}
	if len(auth.Withheld) > 0 {
		rc.add(Refusal{
			Reason:        RefusalRelationNotWatchable,
			Relation:      auth.Withheld[0],
			CatalogReason: NonWatchableWithheld,
		})
	}

	// Build read set from authorizer SQLITE_READ + watchfunctions Reads.
	readCols := map[string]map[string]bool{}
	readSchemas := map[string]string{}
	var readOrder []string
	addRead := func(schema, rel, col string) {
		key := strings.ToLower(rel)
		if _, exists := readCols[key]; !exists {
			readCols[key] = map[string]bool{}
			readSchemas[key] = strings.ToLower(schema)
			readOrder = append(readOrder, key)
		}
		if col != "" {
			readCols[key][strings.ToLower(col)] = true
		}
	}
	for _, rd := range auth.Reads {
		addRead(rd.Schema, rd.Relation, rd.Column)
	}

	// Check authorizer functions against watchfunctions catalog.
	hasTemporalFunc := false
	for _, fnName := range auth.Functions {
		spec, ok := LookupFunction(fnName)
		if !ok {
			rc.add(Refusal{Reason: RefusalUndeclaredFunction, Function: fnName})
			continue
		}
		switch spec.Class {
		case FuncNondeterministic:
			rc.add(Refusal{Reason: RefusalNondeterministic, Function: fnName})
		case FuncClockDependent:
			rc.add(Refusal{Reason: RefusalClockDependent, Function: fnName})
		case FuncTemporal:
			hasTemporalFunc = true
		}
		for _, extraRel := range spec.Reads {
			addRead("main", extraRel, "")
		}
	}

	if len(readOrder) == 0 {
		// SD21 §4: empty read set with clock_dependent use reports clock_dependent.
		if !hasClockKW && !hasTemporalFunc {
			rc.add(Refusal{Reason: RefusalNoChangeSource})
		}
	}

	// Resolve catalog specs for every read relation.
	specs := map[string]RelationSpec{}
	allImmutable := len(readOrder) > 0
	hasClockRel := false
	hasGeneratedRel := false
	hasObservedInput := false
	for _, rel := range readOrder {
		if catalog == nil {
			rc.add(Refusal{Reason: RefusalRelationNotWatchable, Relation: rel, CatalogReason: NonWatchableUndeclared})
			allImmutable = false
			continue
		}
		spec, ok := catalog.LookupRelation(readSchemas[rel], rel)
		if !ok {
			if req.ReAdmission {
				rc.add(Refusal{Reason: RefusalRelationRemoved, Relation: rel})
			} else {
				rc.add(Refusal{Reason: RefusalRelationNotWatchable, Relation: rel, CatalogReason: NonWatchableUndeclared})
			}
			allImmutable = false
			continue
		}
		specs[rel] = spec
		if spec.PreviewSource {
			rc.add(Refusal{Reason: RefusalPreviewSource, Relation: rel})
		}
		if !spec.Watchable {
			rc.add(Refusal{
				Reason:        RefusalRelationNotWatchable,
				Relation:      rel,
				CatalogReason: spec.NonWatchableReason,
				Suggestion:    spec.Alternative,
			})
		}
		if req.Standing && spec.RevisionScope != ScopeProject {
			rc.add(Refusal{Reason: RefusalScopeOutlivesRelation, Relation: rel})
		}
		if !spec.Immutable {
			allImmutable = false
		}
		if len(spec.ClockColumns) > 0 {
			hasClockRel = true
		}
		if spec.Generated {
			hasGeneratedRel = true
		}
		for _, inp := range spec.RevisionInputs {
			if inp.Contract == ContractObserved {
				hasObservedInput = true
			}
		}
	}
	if allImmutable && len(readOrder) > 0 {
		rc.add(Refusal{Reason: RefusalImmutableSource, Relation: readOrder[0]})
	}

	// Try strict-grammar parse.
	ast, strictErr := ParseStrict(tokens)
	needsStrict := req.Mode == ModeOccurrence ||
		len(req.Keys) > 0 ||
		slices.Contains(req.On, TransitionUpdated) ||
		hasClockRel || hasGeneratedRel || hasTemporalFunc

	if needsStrict && strictErr != nil {
		if req.Mode == ModeOccurrence {
			rc.add(Refusal{Reason: RefusalOccurrenceShape, Detail: strictErr.Error()})
		} else {
			rc.add(Refusal{Reason: RefusalUnprovable, Detail: strictErr.Error()})
		}
	}

	analysis := &Analysis{
		NormalizedSQL:    NormalizeSQL(tokens),
		EvaluatedSQL:     req.SQL,
		Mode:             req.Mode,
		StrictTier:       needsStrict,
		ReadRelations:    readOrder,
		ReadColumns:      map[string][]string{},
		FixedKinds:       map[string][]string{},
		BoundTargets:     map[string][]ParamValue{},
		BoundIDs:         map[string][]ParamValue{},
		HasClockInput:    hasClockRel || hasGeneratedRel,
		HasObservedInput: hasObservedInput,
		Transitions:      normalizeTransitions(req),
	}
	for rel, cols := range readCols {
		list := make([]string, 0, len(cols))
		for c := range cols {
			list = append(list, c)
		}
		slices.Sort(list)
		analysis.ReadColumns[rel] = list
	}

	// Run AST-based observability and mode checks when parsed.
	if ast != nil {
		checkAST(req, ast, specs, catalog, analysis, &rc)
	} else {
		// Full-SQL mode: validate snapshot_scoped columns, question kinds,
		// delivery effects, and change-mode LIMIT order from tokens/authorizer.
		checkFullSQL(req, tokens, specs, catalog, readCols, analysis, &rc)
	}

	// Static direct feedback check against destination delivery_effects.
	if catalog != nil && req.Destination != "" {
		checkDeliveryEffects(req.Destination, readOrder, analysis.FixedKinds, catalog, &rc)
	}

	// Special precedence rule (SD21 §4): empty read set + clock_dependent -> clock_dependent.
	if rc.best != nil {
		return nil, rc.best
	}

	// Assemble revision inputs from resolved specs (or fixed kinds for question relations).
	analysis.RevisionInputs = collectRevisionInputs(readOrder, specs, analysis.FixedKinds)
	for _, inp := range analysis.RevisionInputs {
		if inp.Contract == ContractObserved {
			analysis.HasObservedInput = true
		}
	}
	return analysis, nil
}

func normalizeTransitions(req AnalyzeRequest) []Transition {
	if req.Mode != ModeChange {
		return nil
	}
	if len(req.On) > 0 {
		out := make([]Transition, len(req.On))
		copy(out, req.On)
		return out
	}
	if len(req.Keys) > 0 {
		return slices.Clone(AllTransitions)
	}
	return slices.Clone(DefaultKeylessTransitions)
}

func tokensHaveClockKeyword(tokens []Token) bool {
	for _, tok := range tokens {
		if tok.Kind == TokIdent && isClockKeyword(tok.Upper) {
			return true
		}
	}
	return false
}

func checkDeliveryEffects(dest string, readOrder []string, fixedKinds map[string][]string, catalog CatalogView, rc *refusalCollector) {
	effects := catalog.DeliveryEffects(dest)
	if len(effects) == 0 {
		return
	}
	for _, rel := range readOrder {
		for _, eff := range effects {
			if !strings.EqualFold(eff.Relation, rel) {
				continue
			}
			if eff.Kind == "" {
				rc.add(Refusal{Reason: RefusalFeedsOwnDelivery, Relation: rel})
				return
			}
			for _, k := range fixedKinds[rel] {
				if strings.EqualFold(k, eff.Kind) {
					rc.add(Refusal{Reason: RefusalFeedsOwnDelivery, Relation: rel, Detail: "kind " + k})
					return
				}
			}
		}
	}
}

func collectRevisionInputs(readOrder []string, specs map[string]RelationSpec, fixedKinds map[string][]string) []RevisionInput {
	seen := map[RevisionInput]bool{}
	var out []RevisionInput
	add := func(inp RevisionInput) {
		if !seen[inp] {
			seen[inp] = true
			out = append(out, inp)
		}
	}
	for _, rel := range readOrder {
		spec, ok := specs[rel]
		if !ok {
			continue
		}
		if spec.QuestionRelation && len(fixedKinds[rel]) > 0 {
			for _, k := range fixedKinds[rel] {
				if ks, exists := spec.Kinds[k]; exists {
					for _, inp := range ks.RevisionInputs {
						add(inp)
					}
				}
			}
			continue
		}
		for _, inp := range spec.RevisionInputs {
			add(inp)
		}
	}
	return out
}
