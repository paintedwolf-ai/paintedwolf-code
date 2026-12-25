package oar

import (
	"fmt"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/oarcore"
)

// FactConsumerKind identifies how a shipped OAR document references a fact or function.
type FactConsumerKind string

const (
	ConsumerRuleCondition FactConsumerKind = "rule"
	ConsumerRuleCopy      FactConsumerKind = "rule_copy"
	ConsumerRuleNextSteps FactConsumerKind = "rule_next_steps"
	ConsumerHintCopy      FactConsumerKind = "hint_copy"
)

// FactConsumer records one parsed reference from a compiled rule or hint document.
type FactConsumer struct {
	Kind FactConsumerKind
	ID   string
}

// String renders a stable, searchable consumer tag.
func (c FactConsumer) String() string {
	switch c.Kind {
	case ConsumerRuleCondition:
		return c.ID
	case ConsumerRuleCopy:
		return c.ID + " (copy)"
	case ConsumerRuleNextSteps:
		return c.ID + " (next-steps)"
	case ConsumerHintCopy:
		return c.ID + " (hint copy)"
	default:
		return c.ID
	}
}

// ShippedConsumerIndex maps declared OAR fact and observation-function names
// to the compiled shipped rules and hints that reference them.
type ShippedConsumerIndex struct {
	Facts     map[string][]FactConsumer
	Functions map[string][]FactConsumer
}

// ConsumersForFact returns the sorted shipped consumers referencing name.
func (idx ShippedConsumerIndex) ConsumersForFact(name string) []FactConsumer {
	return append([]FactConsumer(nil), idx.Facts[name]...)
}

// ConsumersForFunction returns the sorted shipped consumers calling name.
func (idx ShippedConsumerIndex) ConsumersForFunction(name string) []FactConsumer {
	return append([]FactConsumer(nil), idx.Functions[name]...)
}

// IndexRuleSetConsumers extracts parsed fact and function references from every
// compiled rule and hint in rs against env. It never scans prose or source text.
func IndexRuleSetConsumers(rs *RuleSet, env *oarcore.Environment) (ShippedConsumerIndex, error) {
	if rs == nil {
		return ShippedConsumerIndex{}, fmt.Errorf("oar consumer index: nil rule set")
	}
	if env == nil {
		return ShippedConsumerIndex{}, fmt.Errorf("oar consumer index: nil environment")
	}
	factSets := make(map[string]map[FactConsumer]bool)
	fnSets := make(map[string]map[FactConsumer]bool)

	record := func(name string, consumer FactConsumer) {
		name = strings.TrimSpace(name)
		if name == "" {
			return
		}
		if _, isFn := env.Functions[name]; isFn {
			if fnSets[name] == nil {
				fnSets[name] = make(map[FactConsumer]bool)
			}
			fnSets[name][consumer] = true
			return
		}
		if _, isFact := env.Facts[name]; !isFact {
			return
		}
		if factSets[name] == nil {
			factSets[name] = make(map[FactConsumer]bool)
		}
		factSets[name][consumer] = true
	}

	for _, r := range rs.All() {
		if r == nil {
			continue
		}
		if err := indexCompiledRule(r, r.Qualified(), record); err != nil {
			return ShippedConsumerIndex{}, err
		}
	}
	for _, h := range rs.Hints() {
		if h == nil {
			continue
		}
		id := oarcore.Identity(h.Namespace, h.ID)
		refs, err := hintCopyRefs(h)
		if err != nil {
			return ShippedConsumerIndex{}, fmt.Errorf("oar consumer index hint %s: %w", id, err)
		}
		for _, ref := range refs {
			record(ref, FactConsumer{Kind: ConsumerHintCopy, ID: id})
		}
	}

	return ShippedConsumerIndex{
		Facts:     flattenConsumerSets(factSets),
		Functions: flattenConsumerSets(fnSets),
	}, nil
}

func indexCompiledRule(r *Rule, id string, record func(name string, consumer FactConsumer)) error {
	copySet := make(map[string]bool)
	for _, name := range copyRefs(r.Copy) {
		copySet[name] = true
		record(name, FactConsumer{Kind: ConsumerRuleCopy, ID: id})
	}
	words, err := wordReferences(r)
	if err != nil {
		return fmt.Errorf("oar consumer index rule %s words: %w", id, err)
	}
	for _, name := range words {
		if !copySet[name] {
			copySet[name] = true
			record(name, FactConsumer{Kind: ConsumerRuleCopy, ID: id})
		}
	}

	condRefs := make(map[string]bool)
	for _, expr := range append([]string{r.When}, r.Flow...) {
		refs, err := conditionExprRefs(expr)
		if err != nil {
			return fmt.Errorf("oar consumer index rule %s condition: %w", id, err)
		}
		for _, name := range refs {
			condRefs[name] = true
		}
	}
	if len(r.Selector["tools"]) > 0 {
		condRefs["tool"] = true
	}
	if len(r.OnFire) > 0 {
		condRefs["fire_count"] = true
		condRefs["breaker_count"] = true
	}
	for _, name := range r.RequiresFacts {
		if !copySet[name] {
			condRefs[name] = true
		}
	}
	if r.document != nil {
		for name := range r.document.Refs {
			if !copySet[name] {
				condRefs[name] = true
			}
		}
	}
	for name := range condRefs {
		record(name, FactConsumer{Kind: ConsumerRuleCondition, ID: id})
	}

	if r.NextSteps != nil {
		refs, err := nextStepsRefs(r.NextSteps.Steps)
		if err != nil {
			return fmt.Errorf("oar consumer index rule %s next_steps: %w", id, err)
		}
		for _, name := range refs {
			record(name, FactConsumer{Kind: ConsumerRuleNextSteps, ID: id})
		}
	}
	return nil
}

func conditionExprRefs(expr string) ([]string, error) {
	if strings.TrimSpace(expr) == "" {
		return nil, nil
	}
	return oarcore.ConditionReferences(expr)
}

func nextStepsRefs(steps []NextStep) ([]string, error) {
	var out []string
	var walk func(items []NextStep) error
	walk = func(items []NextStep) error {
		for _, step := range items {
			// FactReferences captures When facts plus Say, Otherwise, Program, Probe,
			// Args, and Pick fact dependencies using the runtime checker's semantics.
			stepRefs, err := step.FactReferences()
			if err != nil {
				return err
			}
			out = append(out, stepRefs...)
			// Also retain any observation function or non-catalogue fact refs in step.When.
			whenRefs, err := conditionExprRefs(step.When)
			if err != nil {
				return err
			}
			out = append(out, whenRefs...)
			if len(step.Or) > 0 {
				if err := walk(step.Or); err != nil {
					return err
				}
			}
		}
		return nil
	}
	if err := walk(steps); err != nil {
		return nil, err
	}
	return out, nil
}

func hintCopyRefs(h *oarcore.Hint) ([]string, error) {
	if h == nil || len(h.Copy) == 0 {
		return nil, nil
	}
	keys := make([]string, 0, len(h.Copy))
	for k := range h.Copy {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var out []string
	for _, k := range keys {
		text := h.Copy[k]
		if strings.TrimSpace(text) == "" {
			continue
		}
		bindings, err := oarcore.ParseCopy(text)
		if err != nil {
			return nil, err
		}
		for _, b := range bindings {
			out = append(out, b.Name)
		}
	}
	return out, nil
}

func flattenConsumerSets(in map[string]map[FactConsumer]bool) map[string][]FactConsumer {
	out := make(map[string][]FactConsumer, len(in))
	for name, set := range in {
		items := make([]FactConsumer, 0, len(set))
		for c := range set {
			items = append(items, c)
		}
		sort.Slice(items, func(i, j int) bool {
			if items[i].ID != items[j].ID {
				return items[i].ID < items[j].ID
			}
			return items[i].Kind < items[j].Kind
		})
		out[name] = items
	}
	return out
}

// IndexEffectiveConsumers compiles shipped policy units from eff against decl
// and returns the parsed consumer index for its resolved environment.
func IndexEffectiveConsumers(
	eff *extpacks.EffectiveCatalog,
	schemaDir string,
	decl *EngineDeclaration,
) (ShippedConsumerIndex, error) {
	if eff == nil {
		return ShippedConsumerIndex{}, fmt.Errorf("oar consumer index: nil effective catalog")
	}
	if decl == nil {
		return ShippedConsumerIndex{}, fmt.Errorf("oar consumer index: nil engine declaration")
	}
	env, err := decl.Environment()
	if err != nil {
		return ShippedConsumerIndex{}, err
	}
	loader, err := NewLoader(schemaDir)
	if err != nil {
		return ShippedConsumerIndex{}, err
	}
	loader.SetDeclaration(decl)
	rs, err := loader.LoadEffectivePolicyWithCatalog(eff)
	if err != nil {
		return ShippedConsumerIndex{}, err
	}
	return IndexRuleSetConsumers(rs, env)
}
