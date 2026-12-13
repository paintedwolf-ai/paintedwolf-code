package oar

import (
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/oarcore"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

func hasDeclaredToolPropertyFacts(decl *EngineDeclaration) bool {
	if decl == nil {
		return false
	}
	for _, f := range decl.HostFacts {
		if strings.TrimSpace(f.ToolProperty) != "" {
			return true
		}
	}
	return false
}

// toolPropertyRegistrations builds HF01 typed bindings from the tool/catalog domain
// package's ToolPropertyBindings() without duplicating definitions in internal/oar.
func toolPropertyRegistrations(decl *EngineDeclaration, env *oarcore.Environment) ([]BindingRegistration, error) {
	if !hasDeclaredToolPropertyFacts(decl) {
		return nil, nil
	}
	declaredByProp := make(map[string]HostFactDecl)
	for _, f := range decl.HostFacts {
		prop := strings.TrimSpace(f.ToolProperty)
		if prop == "" {
			continue
		}
		if prev, dup := declaredByProp[prop]; dup {
			return nil, fmt.Errorf("oar host bindings: duplicate tool_property %q on %s and %s", prop, prev.Name, f.Name)
		}
		declaredByProp[prop] = f
	}
	domainBindings := toolcontract.ToolPropertyBindings()
	out := make([]BindingRegistration, 0, len(domainBindings))
	for _, b := range domainBindings {
		if b.Read == nil {
			return nil, fmt.Errorf("oar host bindings: tool property %q (%s) has nil reader", b.Property, b.FactName)
		}
		if f, ok := declaredByProp[b.Property]; ok && f.Name != b.FactName {
			return nil, fmt.Errorf("oar host bindings: tool_property %q declared on %s, domain binds %s", b.Property, f.Name, b.FactName)
		}
		if _, ok := env.Facts[b.FactName]; !ok {
			return nil, fmt.Errorf("oar host bindings: tool property fact %s missing from environment", b.FactName)
		}
		out = append(out, ScalarBinding(
			NewFactKey[bool](b.FactName, oarcore.TypeBool),
			FactSource{
				Symbol:      b.SourceSymbol,
				Kind:        SourceCatalogProperty,
				Description: b.Description,
			},
			FactApplicability{AllApplicableAnchors: true},
			CaptureOccurrence,
			AbsenceZeroDefault,
			AuthorityAuthoritative,
		))
	}
	return out, nil
}

func computeReservedToolPropertyFactNames(decl *EngineDeclaration) map[string]bool {
	if decl == nil {
		return nil
	}
	out := make(map[string]bool)
	for _, f := range decl.HostFacts {
		if strings.TrimSpace(f.ToolProperty) != "" {
			out[f.Name] = true
		}
	}
	return out
}

func reservedToolPropertyFactNames(decl *EngineDeclaration) map[string]bool {
	if decl == nil {
		return nil
	}
	return decl.resolvedHostBindings().reservedToolProperty
}

func defaultDeclaredAnchor(decl *EngineDeclaration) string {
	if decl == nil {
		return ""
	}
	if local := strings.TrimSpace(decl.ProfileMap.Core[CoreAnchorToolPreInvoke]); local != "" {
		return local
	}
	for _, local := range decl.HostAnchors {
		if trimmed := strings.TrimSpace(local); trimmed != "" {
			return trimmed
		}
	}
	for _, local := range decl.ProfileMap.Core {
		if trimmed := strings.TrimSpace(local); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

// publishTypedToolPropertyFacts enforces the closed publication boundary for catalog-derived
// tool-property OAR facts using the evaluation's captured EngineDeclaration:
//   - Any preexisting or generic value for a reserved tool-property fact is unconditionally cleared.
//   - Production occurrences compute values directly from toolcontract.InvocationClassesOf and
//     publish every property through HF01's source-scoped typed FactPublisher.
//   - Scenario/conformance fixtures with explicit tool-property overrides route through the same
//     typed publisher so type and binding validation apply uniformly.
func publishTypedToolPropertyFacts(gc *GuardContext, decl *EngineDeclaration, reserved map[string]bool, out map[string]any) error {
	if gc == nil {
		return nil
	}
	for name := range reserved {
		delete(out, name)
	}
	if len(reserved) == 0 {
		return nil
	}
	if decl == nil {
		return fmt.Errorf("oar tool-property binding: nil captured engine declaration")
	}
	bindings, err := decl.HostBindingSet()
	if err != nil {
		return fmt.Errorf("oar tool-property binding: %w", err)
	}
	anchor := strings.TrimSpace(gc.Anchor)
	if anchor == "" {
		anchor = defaultDeclaredAnchor(decl)
	}
	pub, err := bindings.NewPublisher(EvaluationContext{
		Anchor:      anchor,
		SessionRole: gc.Session.Role,
		Guard:       gc,
	})
	if err != nil {
		return fmt.Errorf("oar tool-property binding: %w", err)
	}
	srcPub, err := pub.ForSource(toolcontract.ToolPropertySourceSymbol)
	if err != nil {
		return fmt.Errorf("oar tool-property binding: %w", err)
	}
	classes := toolcontract.InvocationClassesOf(gc.Invocation.Tool)
	for _, b := range toolcontract.ToolPropertyBindings() {
		if !reserved[b.FactName] {
			continue
		}
		if gc.toolPropertyOverrides != nil {
			if raw, hasOverride := gc.toolPropertyOverrides[b.FactName]; hasOverride {
				if err := pub.publishBoundValue(b.FactName, raw, srcPub.sourceSymbol); err != nil {
					return fmt.Errorf("oar tool-property binding: %w", err)
				}
				continue
			}
		}
		key := NewFactKey[bool](b.FactName, oarcore.TypeBool)
		if err := PublishFact(srcPub, key, b.Read(classes)); err != nil {
			return fmt.Errorf("oar tool-property binding: %w", err)
		}
	}
	for name, val := range pub.Project() {
		out[name] = val
	}
	return nil
}
