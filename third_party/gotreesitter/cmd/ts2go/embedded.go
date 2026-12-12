package main

import (
	"fmt"
	"strings"

	"github.com/odvcencio/gotreesitter"
)

// BuildLanguage materializes a runtime language directly from extracted parser data.
func BuildLanguage(g *ExtractedGrammar) (*gotreesitter.Language, error) {
	if g == nil {
		return nil, fmt.Errorf("grammar is nil")
	}
	symbolCount, err := checkedUint32("symbol_count", g.SymbolCount)
	if err != nil {
		return nil, err
	}
	tokenCount, err := checkedUint32("token_count", g.TokenCount)
	if err != nil {
		return nil, err
	}
	externalTokenCount, err := checkedUint32("external_token_count", g.ExternalTokenCount)
	if err != nil {
		return nil, err
	}
	stateCount, err := checkedUint32("state_count", g.StateCount)
	if err != nil {
		return nil, err
	}
	largeStateCount, err := checkedUint32("large_state_count", g.LargeStateCount)
	if err != nil {
		return nil, err
	}
	fieldCount, err := checkedUint32("field_count", g.FieldCount)
	if err != nil {
		return nil, err
	}
	productionIDCount, err := checkedUint32("production_id_count", g.ProductionIDCount)
	if err != nil {
		return nil, err
	}
	lang := &gotreesitter.Language{
		Name:                                     g.Name,
		SymbolCount:                              symbolCount,
		TokenCount:                               tokenCount,
		ExternalTokenCount:                       externalTokenCount,
		StateCount:                               stateCount,
		LargeStateCount:                          largeStateCount,
		FieldCount:                               fieldCount,
		ProductionIDCount:                        productionIDCount,
		InitialState:                             1,
		CRecoveryCostCompetitionCapable:          g.CRecoveryCostCompetitionCapable,
		CRecoveryCostCompetitionEnabledByDefault: g.CRecoveryCostCompetitionEnabledByDefault,
	}

	if len(g.SymbolNames) > 0 {
		lang.SymbolNames = append([]string(nil), g.SymbolNames...)
	}

	if len(g.SymbolMetadata) > 0 {
		lang.SymbolMetadata = make([]gotreesitter.SymbolMetadata, len(g.SymbolMetadata))
		for i, m := range g.SymbolMetadata {
			name := ""
			if i < len(g.SymbolNames) {
				name = g.SymbolNames[i]
			}
			lang.SymbolMetadata[i] = gotreesitter.SymbolMetadata{
				Name:      name,
				Visible:   m.Visible,
				Named:     m.Named,
				Supertype: m.Supertype,
			}
		}
	}

	if len(g.FieldNames) > 0 {
		lang.FieldNames = append([]string(nil), g.FieldNames...)
	}

	if len(g.FieldMapSlices) > 0 {
		lang.FieldMapSlices = append([][2]uint16(nil), g.FieldMapSlices...)
	}

	if len(g.FieldMapEntries) > 0 {
		lang.FieldMapEntries = make([]gotreesitter.FieldMapEntry, len(g.FieldMapEntries))
		for i, e := range g.FieldMapEntries {
			fieldID, err := checkedUint16(fmt.Sprintf("field_map_entries[%d].field_id", i), e.FieldID)
			if err != nil {
				return nil, err
			}
			childIndex, err := checkedUint8(fmt.Sprintf("field_map_entries[%d].child_index", i), e.ChildIndex)
			if err != nil {
				return nil, err
			}
			lang.FieldMapEntries[i] = gotreesitter.FieldMapEntry{
				FieldID:    gotreesitter.FieldID(fieldID),
				ChildIndex: childIndex,
				Inherited:  e.Inherited,
			}
		}
	}

	if len(g.AliasSequences) > 0 {
		lang.AliasSequences = make([][]gotreesitter.Symbol, len(g.AliasSequences))
		for i, seq := range g.AliasSequences {
			row := make([]gotreesitter.Symbol, len(seq))
			for j, sym := range seq {
				row[j] = gotreesitter.Symbol(sym)
			}
			lang.AliasSequences[i] = row
		}
	}
	if len(g.NonTerminalAliasMap) > 0 {
		lang.NonTerminalAliasMap = make([][]gotreesitter.Symbol, len(g.NonTerminalAliasMap))
		for i, seq := range g.NonTerminalAliasMap {
			if len(seq) == 0 {
				continue
			}
			row := make([]gotreesitter.Symbol, len(seq))
			for j, sym := range seq {
				row[j] = gotreesitter.Symbol(sym)
			}
			lang.NonTerminalAliasMap[i] = row
		}
	}

	if len(g.ParseTable) > 0 {
		lang.ParseTable = make([][]uint16, len(g.ParseTable))
		for i, row := range g.ParseTable {
			lang.ParseTable[i] = append([]uint16(nil), row...)
		}
	}

	if len(g.SmallParseTable) > 0 {
		lang.SmallParseTable = append([]uint16(nil), g.SmallParseTable...)
	}
	if len(g.SmallParseTableMap) > 0 {
		lang.SmallParseTableMap = append([]uint32(nil), g.SmallParseTableMap...)
	}

	parseActions, err := buildParseActions(g.ParseActions)
	if err != nil {
		return nil, err
	}
	lang.ParseActions = parseActions

	if len(g.LexModes) > 0 {
		lang.LexModes = make([]gotreesitter.LexMode, len(g.LexModes))
		for i, lm := range g.LexModes {
			lexState, err := checkedUint16(fmt.Sprintf("lex_modes[%d].lex_state", i), lm.LexState)
			if err != nil {
				return nil, err
			}
			extLexState, err := checkedUint16(fmt.Sprintf("lex_modes[%d].external_lex_state", i), lm.ExternalLexState)
			if err != nil {
				return nil, err
			}
			reservedWordSetID, err := checkedUint16(fmt.Sprintf("lex_modes[%d].reserved_word_set_id", i), lm.ReservedWordSetID)
			if err != nil {
				return nil, err
			}
			lang.LexModes[i] = gotreesitter.LexMode{
				LexState:          lexState,
				ExternalLexState:  extLexState,
				ReservedWordSetID: reservedWordSetID,
			}
		}
	}

	if len(g.LexStates) > 0 {
		lang.LexStates = convertLexStates(g.LexStates)
	}
	if len(g.KeywordLexStates) > 0 {
		lang.KeywordLexStates = convertLexStates(g.KeywordLexStates)
	}
	if g.KeywordCaptureToken != 0 {
		kwSym, err := checkedUint16("keyword_capture_token", g.KeywordCaptureToken)
		if err != nil {
			return nil, err
		}
		lang.KeywordCaptureToken = gotreesitter.Symbol(kwSym)
	}

	if len(g.ExternalSymbols) > 0 {
		lang.ExternalSymbols = make([]gotreesitter.Symbol, len(g.ExternalSymbols))
		for i, sym := range g.ExternalSymbols {
			lang.ExternalSymbols[i] = gotreesitter.Symbol(sym)
		}
	}
	if len(g.ExternalLexStates) > 0 {
		lang.ExternalLexStates = make([][]bool, len(g.ExternalLexStates))
		for i, row := range g.ExternalLexStates {
			lang.ExternalLexStates[i] = append([]bool(nil), row...)
		}
	}

	// ABI 15: reserved words
	if g.MaxReservedWordSetSize != 0 {
		maxReservedWordSetSize, err := checkedUint16("max_reserved_word_set_size", g.MaxReservedWordSetSize)
		if err != nil {
			return nil, err
		}
		lang.MaxReservedWordSetSize = maxReservedWordSetSize
		if len(g.ReservedWords) > 0 {
			lang.ReservedWords = make([]gotreesitter.Symbol, len(g.ReservedWords))
			for i, rw := range g.ReservedWords {
				lang.ReservedWords[i] = gotreesitter.Symbol(rw)
			}
		}
	}

	// ABI 15: supertype hierarchy
	if g.SupertypeCount > 0 {
		if len(g.SupertypeSymbols) > 0 {
			lang.SupertypeSymbols = make([]gotreesitter.Symbol, len(g.SupertypeSymbols))
			for i, sym := range g.SupertypeSymbols {
				lang.SupertypeSymbols[i] = gotreesitter.Symbol(sym)
			}
		}
		if len(g.SupertypeMapSlices) > 0 {
			lang.SupertypeMapSlices = append([][2]uint16(nil), g.SupertypeMapSlices...)
		}
		if len(g.SupertypeMapEntries) > 0 {
			lang.SupertypeMapEntries = make([]gotreesitter.Symbol, len(g.SupertypeMapEntries))
			for i, sym := range g.SupertypeMapEntries {
				lang.SupertypeMapEntries[i] = gotreesitter.Symbol(sym)
			}
		}
	}

	// ABI 15: language metadata (grammar semantic version)
	if g.LanguageMetadataMajor != 0 || g.LanguageMetadataMinor != 0 || g.LanguageMetadataPatch != 0 {
		major, err := checkedUint8("metadata.major_version", g.LanguageMetadataMajor)
		if err != nil {
			return nil, err
		}
		minor, err := checkedUint8("metadata.minor_version", g.LanguageMetadataMinor)
		if err != nil {
			return nil, err
		}
		patch, err := checkedUint8("metadata.patch_version", g.LanguageMetadataPatch)
		if err != nil {
			return nil, err
		}
		lang.Metadata = gotreesitter.LanguageMetadata{
			MajorVersion: major,
			MinorVersion: minor,
			PatchVersion: patch,
		}
	}

	gotreesitter.InferGeneratedRepeatAuxMetadata(lang)
	policies, err := buildConflictPolicies(g, lang)
	if err != nil {
		return nil, err
	}
	lang.ConflictPolicies = policies

	return lang, nil
}

func buildConflictPolicies(g *ExtractedGrammar, lang *gotreesitter.Language) ([]gotreesitter.ConflictPolicy, error) {
	if g == nil || lang == nil || len(g.ConflictPolicies) == 0 {
		return nil, nil
	}
	policies := make([]gotreesitter.ConflictPolicy, 0, len(g.ConflictPolicies))
	for i, policy := range g.ConflictPolicies {
		if policy.Kind != "repetition_shift" || policy.State < 0 || policy.Lookahead < 0 {
			continue
		}
		stateID, err := checkedUint16(fmt.Sprintf("conflict_policies[%d].state", i), policy.State)
		if err != nil {
			return nil, err
		}
		lookaheadSym, err := checkedUint16(fmt.Sprintf("conflict_policies[%d].lookahead", i), policy.Lookahead)
		if err != nil {
			return nil, err
		}
		reduceSymbols := make([]gotreesitter.Symbol, 0, len(policy.ReduceSymbols))
		reject := false
		for j, sym := range policy.ReduceSymbols {
			if sym < 0 {
				reject = true
				break
			}
			checkedSym, err := checkedUint16(fmt.Sprintf("conflict_policies[%d].reduce_symbols[%d]", i, j), sym)
			if err != nil {
				return nil, err
			}
			runtimeSym := gotreesitter.Symbol(checkedSym)
			if languageSymbolIsGeneratedRepeatAux(lang, runtimeSym) {
				reject = true
				break
			}
			reduceSymbols = append(reduceSymbols, runtimeSym)
		}
		if reject {
			continue
		}
		policies = append(policies, gotreesitter.ConflictPolicy{
			State:         gotreesitter.StateID(stateID),
			Lookahead:     gotreesitter.Symbol(lookaheadSym),
			Kind:          gotreesitter.ConflictPolicyRepetitionShift,
			ReduceSymbols: reduceSymbols,
		})
	}
	return policies, nil
}

func languageSymbolIsGeneratedRepeatAux(lang *gotreesitter.Language, sym gotreesitter.Symbol) bool {
	return lang != nil && int(sym) >= 0 && int(sym) < len(lang.SymbolMetadata) && lang.SymbolMetadata[sym].GeneratedRepeatAux
}

func buildParseActions(groups []ActionGroup) ([]gotreesitter.ParseActionEntry, error) {
	if len(groups) == 0 {
		return nil, nil
	}

	maxIdx := 0
	for _, ag := range groups {
		if ag.Index < 0 {
			return nil, fmt.Errorf("%w: parse_actions.index value %d is negative", errValueOutOfRange, ag.Index)
		}
		if ag.Index > maxIdx {
			maxIdx = ag.Index
		}
	}

	groupMap := make(map[int]*ActionGroup, len(groups))
	for i := range groups {
		groupMap[groups[i].Index] = &groups[i]
	}

	entries := make([]gotreesitter.ParseActionEntry, maxIdx+1)
	for i := 0; i <= maxIdx; i++ {
		ag, ok := groupMap[i]
		if !ok {
			continue
		}

		dst := gotreesitter.ParseActionEntry{
			Reusable: ag.Reusable,
		}
		if len(ag.Actions) > 0 {
			dst.Actions = make([]gotreesitter.ParseAction, len(ag.Actions))
			for j, a := range ag.Actions {
				stateID, err := checkedUint16(fmt.Sprintf("parse_actions[%d][%d].state", i, j), a.State)
				if err != nil {
					return nil, err
				}
				symID, err := checkedUint16(fmt.Sprintf("parse_actions[%d][%d].symbol", i, j), a.Symbol)
				if err != nil {
					return nil, err
				}
				childCount, err := checkedUint8(fmt.Sprintf("parse_actions[%d][%d].child_count", i, j), a.ChildCount)
				if err != nil {
					return nil, err
				}
				precedence, err := checkedInt16(fmt.Sprintf("parse_actions[%d][%d].precedence", i, j), a.Precedence)
				if err != nil {
					return nil, err
				}
				prodID, err := checkedUint16(fmt.Sprintf("parse_actions[%d][%d].production_id", i, j), a.ProductionID)
				if err != nil {
					return nil, err
				}
				action := gotreesitter.ParseAction{
					State:             gotreesitter.StateID(stateID),
					Symbol:            gotreesitter.Symbol(symID),
					ChildCount:        childCount,
					DynamicPrecedence: precedence,
					ProductionID:      prodID,
					Extra:             a.Extra,
					Repetition:        a.Repetition,
				}
				switch a.Type {
				case "shift":
					action.Type = gotreesitter.ParseActionShift
				case "reduce":
					action.Type = gotreesitter.ParseActionReduce
				case "accept":
					action.Type = gotreesitter.ParseActionAccept
				case "recover":
					action.Type = gotreesitter.ParseActionRecover
				default:
					action.Type = gotreesitter.ParseActionRecover
				}
				dst.Actions[j] = action
			}
		}
		entries[i] = dst
	}
	return entries, nil
}

func convertLexStates(src []LexStateEntry) []gotreesitter.LexState {
	dst := make([]gotreesitter.LexState, len(src))
	for i, s := range src {
		state := gotreesitter.LexState{
			AcceptToken: gotreesitter.Symbol(s.Accept),
			Skip:        false,
			Default:     -1,
			EOF:         s.EOF,
		}
		if len(s.Transitions) > 0 {
			state.Transitions = make([]gotreesitter.LexTransition, len(s.Transitions))
			for j, t := range s.Transitions {
				state.Transitions[j] = gotreesitter.LexTransition{
					Lo:        t.Lo,
					Hi:        t.Hi,
					NextState: t.Next,
					Skip:      t.Skip,
				}
			}
		}
		dst[i] = state
	}
	return dst
}

// EncodeLanguageBlob serializes a language using the shared deterministic
// runtime format, including the versioned LargeStateGotos trailer when needed.
func EncodeLanguageBlob(lang *gotreesitter.Language) ([]byte, error) {
	return gotreesitter.EncodeLanguageBlob(lang)
}

// GenerateEmbeddedGo produces a small wrapper that lazy-loads an embedded blob.
func GenerateEmbeddedGo(g *ExtractedGrammar, pkg string, blobName string) string {
	var buf strings.Builder

	buf.WriteString("// Code generated by ts2go. DO NOT EDIT.\n\n")
	fmt.Fprintf(&buf, "package %s\n\n", pkg)
	buf.WriteString("import \"github.com/odvcencio/gotreesitter\"\n\n")

	funcName := languageFuncName(g.Name)
	fmt.Fprintf(&buf, "// %s returns the %s language definition.\n", funcName, g.Name)
	fmt.Fprintf(&buf, "func %s() *gotreesitter.Language {\n", funcName)
	fmt.Fprintf(&buf, "\treturn loadEmbeddedLanguage(%q)\n", blobName)
	buf.WriteString("}\n")

	return buf.String()
}
