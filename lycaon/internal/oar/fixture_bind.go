package oar

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

// RuleRef identifies one rule referenced by a conformance fixture.
type RuleRef struct {
	Namespace string
	ID        string
}

func (ref RuleRef) String() string {
	if ref.Namespace != "" {
		return ref.Namespace + ":" + ref.ID
	}
	return ref.ID
}

// FixtureRuleRefs extracts every rule identity referenced by fx.Rule in
// declared order, supporting both single-object and multi-rule array forms.
func FixtureRuleRefs(fx ConformanceFixture) ([]RuleRef, error) {
	docs, err := fixtureRuleDocuments(fx.Rule)
	if err != nil {
		return nil, fmt.Errorf("fixture %s: decode rule reference: %w", fixtureName(fx), err)
	}
	if len(docs) == 0 {
		return nil, fmt.Errorf("fixture %s: orphan fixture declares no rule identity", fixtureName(fx))
	}
	refs := make([]RuleRef, 0, len(docs))
	seen := make(map[RuleRef]bool, len(docs))
	for i, raw := range docs {
		var meta struct {
			ID        string `json:"id"`
			Namespace string `json:"namespace"`
		}
		if err := json.Unmarshal(raw, &meta); err != nil {
			return nil, fmt.Errorf("fixture %s: rule[%d]: %w", fixtureName(fx), i, err)
		}
		ref := RuleRef{
			Namespace: strings.TrimSpace(meta.Namespace),
			ID:        strings.TrimSpace(meta.ID),
		}
		if ref.ID == "" {
			return nil, fmt.Errorf("fixture %s: orphan rule[%d] has empty id", fixtureName(fx), i)
		}
		if seen[ref] {
			return nil, fmt.Errorf("fixture %s: duplicate rule reference %q", fixtureName(fx), ref.String())
		}
		seen[ref] = true
		refs = append(refs, ref)
	}
	return refs, nil
}

// ValidateUniqueFixtureIDs rejects duplicate fixture IDs within one conformance
// fixture set.
func ValidateUniqueFixtureIDs(fixtures []ConformanceFixture) error {
	seen := make(map[string]bool, len(fixtures))
	var dups []string
	for _, fx := range fixtures {
		id := strings.TrimSpace(fx.ID)
		if id == "" {
			return fmt.Errorf("conformance fixture has empty id")
		}
		if seen[id] {
			dups = append(dups, id)
			continue
		}
		seen[id] = true
	}
	if len(dups) > 0 {
		sort.Strings(dups)
		return fmt.Errorf("duplicate conformance fixture id(s): %s", strings.Join(dups, ", "))
	}
	return nil
}

// AdmittedRuleIndex indexes admitted YAML rules by qualified and bare identity
// so conformance fixtures bind directly to the admitted rule set.
type AdmittedRuleIndex struct {
	byQualified map[RuleRef]*Rule
	byBareID    map[string][]*Rule
}

// NewAdmittedRuleIndex builds an identity index over admitted rules, rejecting
// empty or duplicate qualified identities.
func NewAdmittedRuleIndex(admitted []*Rule) (*AdmittedRuleIndex, error) {
	idx := &AdmittedRuleIndex{
		byQualified: make(map[RuleRef]*Rule, len(admitted)),
		byBareID:    make(map[string][]*Rule, len(admitted)),
	}
	for _, r := range admitted {
		if r == nil {
			continue
		}
		ref := RuleRef{
			Namespace: strings.TrimSpace(r.Namespace),
			ID:        strings.TrimSpace(r.ID),
		}
		if ref.ID == "" {
			return nil, fmt.Errorf("admitted rule has empty id")
		}
		if _, exists := idx.byQualified[ref]; exists {
			return nil, fmt.Errorf("duplicate admitted rule identity %q", ref.String())
		}
		idx.byQualified[ref] = r
		idx.byBareID[ref.ID] = append(idx.byBareID[ref.ID], r)
	}
	return idx, nil
}

func (idx *AdmittedRuleIndex) resolve(ref RuleRef) (*Rule, error) {
	if ref.Namespace != "" {
		r, ok := idx.byQualified[ref]
		if !ok {
			return nil, fmt.Errorf("missing admitted rule %q", ref.String())
		}
		return r, nil
	}
	matches := idx.byBareID[ref.ID]
	switch len(matches) {
	case 0:
		return nil, fmt.Errorf("missing admitted rule %q", ref.ID)
	case 1:
		return matches[0], nil
	default:
		names := make([]string, 0, len(matches))
		for _, m := range matches {
			names = append(names, RuleRef{Namespace: m.Namespace, ID: m.ID}.String())
		}
		sort.Strings(names)
		return nil, fmt.Errorf("ambiguous rule identity %q matches %s", ref.ID, strings.Join(names, ", "))
	}
}

// BindFixture replaces fx.Rule with the admitted YAML rule document(s) matching
// the fixture's referenced rule identities in declared order.
func (idx *AdmittedRuleIndex) BindFixture(fx ConformanceFixture) (ConformanceFixture, []*Rule, error) {
	refs, err := FixtureRuleRefs(fx)
	if err != nil {
		return ConformanceFixture{}, nil, err
	}
	docs := make([]json.RawMessage, 0, len(refs))
	rules := make([]*Rule, 0, len(refs))
	seenRules := make(map[*Rule]bool, len(refs))
	for _, ref := range refs {
		rule, err := idx.resolve(ref)
		if err != nil {
			return ConformanceFixture{}, nil, fmt.Errorf("fixture %s: %w", fixtureName(fx), err)
		}
		if seenRules[rule] {
			resolvedRef := RuleRef{Namespace: strings.TrimSpace(rule.Namespace), ID: strings.TrimSpace(rule.ID)}
			return ConformanceFixture{}, nil, fmt.Errorf("fixture %s: duplicate resolved rule %q", fixtureName(fx), resolvedRef.String())
		}
		seenRules[rule] = true
		raw, err := rule.RawJSON()
		if err != nil {
			return ConformanceFixture{}, nil, fmt.Errorf("fixture %s: %w", fixtureName(fx), err)
		}
		docs = append(docs, raw)
		rules = append(rules, rule)
	}
	bound := fx
	if len(docs) == 1 {
		bound.Rule = docs[0]
	} else {
		encoded, err := json.Marshal(docs)
		if err != nil {
			return ConformanceFixture{}, nil, fmt.Errorf("fixture %s: encode bound rules: %w", fixtureName(fx), err)
		}
		bound.Rule = encoded
	}
	return bound, rules, nil
}
