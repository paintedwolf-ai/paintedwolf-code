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
func IndexRuleSetConsumers(rs *RuleSet, env *oarcore.Environment) ShippedConsumerIndex {
	factSets := make(map[string]map[FactConsumer]bool)
	fnSets := make(map[string]map[FactConsumer]bool)

	record := func(name string, consumer FactConsumer) {
		name = strings.TrimSpace(name)
		if name == "" {
			return
		}
		if env != nil {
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
		}
		if factSets[name] == nil {
			factSets[name] = make(map[FactConsumer]bool)
		}
		factSets[name][consumer] = true
	}

	if rs != nil {
		for _, r := range rs.All() {
			if r == nil {
				continue
			}
			id := r.Qualified()
			indexCompiledRule(r, id, record)
		}
		for _, h := range rs.Hints() {
			if h == nil {
				continue
			}
			id := oarcore.Identity(h.Namespace, h.ID)
			for _, ref := range hintCopyRefs(h) {
				record(ref, FactConsumer{Kind: ConsumerHintCopy, ID: id})
			}
		}
	}

	return ShippedConsumerIndex{
		Facts:     flattenConsumerSets(factSets),
		Functions: flattenConsumerSets(fnSets),
	}
}

func indexCompiledRule(r *Rule, id string, record func(name string, consumer FactConsumer)) {
	copySet := make(map[string]bool)
	for _, name := range copyRefs(r.Copy) {
		copySet[name] = true
		record(name, FactConsumer{Kind: ConsumerRuleCopy, ID: id})
	}

	condRefs := make(map[string]bool)
	for _, name := range conditionExprRefs(r.When) {
		condRefs[name] = true
	}
	for _, step := range r.Flow {
		for _, name := range conditionExprRefs(step) {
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
		for _, name := range nextStepsRefs(r.NextSteps.Steps) {
			record(name, FactConsumer{Kind: ConsumerRuleNextSteps, ID: id})
		}
	}
}

func conditionExprRefs(expr string) []string {
	if strings.TrimSpace(expr) == "" {
		return nil
	}
	refs, err := oarcore.ConditionReferences(expr)
	if err != nil {
		return nil
	}
	return refs
}

func nextStepsRefs(steps []NextStep) []string {
	var out []string
	var walk func(items []NextStep)
	walk = func(items []NextStep) {
		for _, step := range items {
			out = append(out, conditionExprRefs(step.When)...)
			for _, text := range []string{step.Say, step.Otherwise} {
				if strings.TrimSpace(text) == "" {
					continue
				}
				bindings, err := oarcore.ParseCopy(text)
				if err != nil {
					continue
				}
				for _, b := range bindings {
					out = append(out, b.Name)
				}
			}
			if len(step.Or) > 0 {
				walk(step.Or)
			}
		}
	}
	walk(steps)
	return out
}

func hintCopyRefs(h *oarcore.Hint) []string {
	if h == nil || len(h.Copy) == 0 {
		return nil
	}
	var out []string
	keys := make([]string, 0, len(h.Copy))
	for k := range h.Copy {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		text := h.Copy[k]
		if strings.TrimSpace(text) == "" {
			continue
		}
		bindings, err := oarcore.ParseCopy(text)
		if err != nil {
			continue
		}
		for _, b := range bindings {
			out = append(out, b.Name)
		}
	}
	return out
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
	if decl == nil {
		decl = InstalledEngineDeclaration()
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
	var rs *RuleSet
	if eff != nil {
		rs, err = loader.LoadEffectivePolicyWithCatalog(eff)
	} else {
		rs, err = loader.LoadEffectivePolicy()
	}
	if err != nil {
		return ShippedConsumerIndex{}, err
	}
	return IndexRuleSetConsumers(rs, env), nil
}
