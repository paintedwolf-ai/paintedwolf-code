package sqlshape

import (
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

// Analyze runs the three separate admission judgments (May it run?, Is it
// observable?, Is the mode supported?) and returns either an admitted Analysis
// or a single highest-precedence structured Refusal with no inline prose.
func Analyze(req AnalyzeRequest, catalog CatalogView, auth AuthorizerFacts) (*Analysis, *Refusal) {
	if req.Mode == "" {
		req.Mode = ModeSatisfied
	}
	if req.Mode == ModeOccurrence && req.Since == "" {
		req.Since = SinceStart
	}

	// Judgment 1a: SQLite compilation must succeed first.
	if !auth.Compiled {
		return nil, &Refusal{
			Code:   refusalCodeUnwatchable,
			Reason: RefusalInvalidSQL,
		}
	}

	tokens, lexErr := Lex(req.SQL)
	if lexErr != nil {
		return nil, &Refusal{
			Code:   refusalCodeUnwatchable,
			Reason: RefusalInvalidSQL,
		}
	}

	var rc refusalCollector
	hasClockKW := tokensHaveClockKeyword(tokens)
	if hasClockKW {
		rc.add(Refusal{Reason: RefusalClockDependent})
	}

	// Parameter count check.
	expectedParams := CountParamPlaceholders(tokens)
	if req.ExpectedParams > 0 {
		expectedParams = req.ExpectedParams
	}
	if expectedParams != len(req.Params) {
		rc.add(Refusal{
			Reason:         RefusalParameters,
			ExpectedParams: expectedParams,
			GotParams:      len(req.Params),
		})
	}

	// Authorizer structural checks (Judgment 1b).
	checkAuthorizerStructure(req, auth, &rc)

	// Build read set from authorizer SQLITE_READ + watchfunctions Reads,
	// preserving database/schema identity so main.t and attached.t never collide.
	readCols := map[string]map[string]bool{}
	readSchemas := map[string]string{}
	readRelNames := map[string]string{}
	var readOrder []string
	addRead := func(schema, rel, col string) {
		normSchema := normalizeSchemaName(schema)
		normRel := strings.ToLower(strings.TrimSpace(rel))
		key := qualifiedReadKey(normSchema, normRel)
		if _, exists := readCols[key]; !exists {
			readCols[key] = map[string]bool{}
			readSchemas[key] = normSchema
			readRelNames[key] = normRel
			readOrder = append(readOrder, key)
		}
		if col != "" {
			readCols[key][strings.ToLower(col)] = true
		}
	}
	for _, rd := range auth.Reads {
		addRead(rd.Schema, rd.Relation, rd.Column)
	}

	// Single function-semantics owner connected to SQLite authorizer functions.
	hasTemporalFunc := classifyAuthorizerFunctions(auth.Functions, addRead, &rc)

	if len(readOrder) == 0 && !hasClockKW && !hasTemporalFunc {
		rc.add(Refusal{Reason: RefusalNoChangeSource})
	}

	// Resolve catalog specs for every read relation (preserving schema identity).
	specs, hasClockRel, hasGeneratedRel, hasObservedInput := resolveCatalogSpecs(req, readOrder, readSchemas, readRelNames, catalog, &rc)

	// Strict-grammar parse for keyed, occurrence, or clock/temporal statements.
	ast, strictErr := ParseStrict(tokens)
	needsStrict := req.Mode == ModeOccurrence ||
		len(req.Keys) > 0 ||
		slices.Contains(req.On, TransitionUpdated) ||
		hasClockRel || hasGeneratedRel || hasTemporalFunc

	if needsStrict && strictErr != nil {
		if req.Mode == ModeOccurrence {
			rc.add(Refusal{Reason: RefusalOccurrenceShape})
		} else {
			rc.add(Refusal{Reason: RefusalUnprovable})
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

	// Judgments 2 & 3: Observability and mode shape checks.
	if ast != nil {
		checkAST(req, ast, specs, catalog, analysis, &rc)
	} else {
		checkFullSQL(req, tokens, specs, readCols, analysis, &rc)
	}

	// Static direct feedback check against destination delivery_effects.
	if catalog != nil && req.Destination != "" {
		checkDeliveryEffects(req.Destination, readOrder, analysis.FixedKinds, catalog, &rc)
	}

	if rc.best != nil {
		return nil, rc.best
	}

	analysis.RevisionInputs = collectRevisionInputs(req, readOrder, readSchemas, specs, analysis.FixedKinds)
	for _, inp := range analysis.RevisionInputs {
		if inp.Contract == ContractObserved {
			analysis.HasObservedInput = true
		}
	}
	return analysis, nil
}

func checkAuthorizerStructure(req AnalyzeRequest, auth AuthorizerFacts, rc *refusalCollector) {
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
}

func classifyAuthorizerFunctions(funcs []string, addRead func(schema, rel, col string), rc *refusalCollector) bool {
	hasTemporal := false
	for _, fnName := range funcs {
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
			hasTemporal = true
		}
		for _, extraRel := range spec.Reads {
			addRead("main", extraRel, "")
		}
	}
	return hasTemporal
}

func normalizeSchemaName(schema string) string {
	s := strings.ToLower(strings.TrimSpace(schema))
	if s == "" {
		return "main"
	}
	return s
}

func qualifiedReadKey(schema, rel string) string {
	s := normalizeSchemaName(schema)
	r := strings.ToLower(strings.TrimSpace(rel))
	if s == "main" {
		return r
	}
	return s + "." + r
}

func databaseIdentityForSchema(req AnalyzeRequest, schema string) string {
	s := normalizeSchemaName(schema)
	if s == "main" {
		return req.Database
	}
	for alias, dbOp := range req.Attached {
		if strings.EqualFold(alias, s) && dbOp != "" {
			return dbOp
		}
	}
	return s
}

func resolveCatalogSpecs(
	req AnalyzeRequest,
	readOrder []string,
	readSchemas map[string]string,
	readRelNames map[string]string,
	catalog CatalogView,
	rc *refusalCollector,
) (map[string]RelationSpec, bool, bool, bool) {
	specs := map[string]RelationSpec{}
	allImmutable := len(readOrder) > 0
	hasClockRel := false
	hasGeneratedRel := false
	hasObservedInput := false

	for _, key := range readOrder {
		rel := readRelNames[key]
		if rel == "" {
			rel = key
		}
		if catalog == nil {
			rc.add(Refusal{Reason: RefusalRelationNotWatchable, Relation: key, CatalogReason: NonWatchableUndeclared})
			allImmutable = false
			continue
		}
		spec, ok := catalog.LookupRelation(readSchemas[key], rel)
		if !ok {
			if req.ReAdmission {
				rc.add(Refusal{Reason: RefusalRelationRemoved, Relation: key})
			} else {
				rc.add(Refusal{Reason: RefusalRelationNotWatchable, Relation: key, CatalogReason: NonWatchableUndeclared})
			}
			allImmutable = false
			continue
		}
		specs[key] = spec
		if spec.PreviewSource {
			rc.add(Refusal{Reason: RefusalPreviewSource, Relation: key})
		}
		if !spec.Watchable {
			rc.add(Refusal{
				Reason:        RefusalRelationNotWatchable,
				Relation:      key,
				CatalogReason: spec.NonWatchableReason,
				Suggestion:    spec.Alternative,
			})
		}
		if req.Standing && spec.RevisionScope != ScopeProject {
			rc.add(Refusal{Reason: RefusalScopeOutlivesRelation, Relation: key})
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
	return specs, hasClockRel, hasGeneratedRel, hasObservedInput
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
					rc.add(Refusal{Reason: RefusalFeedsOwnDelivery, Relation: rel, Kind: k})
					return
				}
			}
		}
	}
}

func collectRevisionInputs(req AnalyzeRequest, readOrder []string, readSchemas map[string]string, specs map[string]RelationSpec, fixedKinds map[string][]string) []RevisionInput {
	seen := map[RevisionInput]bool{}
	var out []RevisionInput
	add := func(dbID string, inp RevisionInput) {
		if inp.Database == "" {
			inp.Database = dbID
		}
		if !seen[inp] {
			seen[inp] = true
			out = append(out, inp)
		}
	}
	for _, key := range readOrder {
		spec, ok := specs[key]
		if !ok {
			continue
		}
		dbID := databaseIdentityForSchema(req, readSchemas[key])
		if spec.QuestionRelation && len(fixedKinds[key]) > 0 {
			for _, k := range fixedKinds[key] {
				if ks, exists := spec.Kinds[k]; exists {
					for _, inp := range ks.RevisionInputs {
						add(dbID, inp)
					}
				}
			}
			continue
		}
		for _, inp := range spec.RevisionInputs {
			add(dbID, inp)
		}
	}
	return out
}
