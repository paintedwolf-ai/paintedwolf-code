package oar

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/oarcopy"
	"github.com/lycaon/lycaon/internal/oarcore"
)

// publishTypedDomainBindings executes every applicable typed domain binding through
// its own SourcePublisher. There is no second write list and no silent skipping of
// missing sources or unregistered bindings.
func publishTypedDomainBindings(pub *FactPublisher, gc *GuardContext, decl *EngineDeclaration) error {
	env := pub.set.Environment()
	paintedWolfHost := isPaintedWolfHost(decl)
	sourcePubs := make(map[string]*SourcePublisher, 24)
	for _, b := range hostTypedDomainBindings {
		if !b.appliesToEnv(env, paintedWolfHost) {
			continue
		}
		if !matchesEvaluationContext(b.registration.Applicability, pub.evalCtx) {
			continue
		}
		sp, ok := sourcePubs[b.registration.Source.Symbol]
		if !ok {
			var err error
			sp, err = pub.ForSource(b.registration.Source.Symbol)
			if err != nil {
				return fmt.Errorf("oar typed domain %s: %w", b.registration.Name, err)
			}
			sourcePubs[b.registration.Source.Symbol] = sp
		}
		if err := b.publish(sp, gc); err != nil {
			return fmt.Errorf("oar typed domain %s: %w", b.registration.Name, err)
		}
	}
	return nil
}

var (
	keyCommandOperationReachable     = NewFactKey[bool]("paintedwolf.command_operation_reachable", oarcore.TypeBool)
	keyCommandExternalReachable      = NewFactKey[bool]("paintedwolf.command_external_reachable", oarcore.TypeBool)
	keyAdmittedProcessCapFields      = NewFactKey[[]string]("paintedwolf.admitted_process_capability_fields", oarcore.TypeListString)
	keyCommandLoadableWithoutSchema  = NewFactKey[bool]("paintedwolf.command_loadable_without_schema", oarcore.TypeBool)
	keyAdmittedCommandForms          = NewFactKey[[]string]("paintedwolf.admitted_command_forms", oarcore.TypeListString)
	keyAskUserSecretAllowed          = NewFactKey[bool]("paintedwolf.ask_user_secret_allowed", oarcore.TypeBool)
	keyAskUserLoadableWithoutSchema  = NewFactKey[bool]("paintedwolf.ask_user_loadable_without_schema", oarcore.TypeBool)
	keyTaskCallable                  = NewFactKey[bool]("paintedwolf.task_callable", oarcore.TypeBool)
	keySurfaceSnapshotHandles        = NewFactKey[[]string]("paintedwolf.surface_snapshot_handles", oarcore.TypeListString)
)

func publishRecoveryToolDefaultsAndLazy(pub *FactPublisher, gc *GuardContext, decl *EngineDeclaration) error {
	if !isPaintedWolfHost(decl) {
		return nil
	}
	sp, err := pub.ForSource(RecoveryToolsSourceSymbol)
	if err != nil {
		return fmt.Errorf("oar recovery defaults: %w", err)
	}
	for _, fn := range []func() error{
		func() error { return PublishFact(sp, keyCommandOperationReachable, false) },
		func() error { return PublishFact(sp, keyCommandExternalReachable, false) },
		func() error { return PublishFact(sp, keyAdmittedProcessCapFields, []string{}) },
		func() error { return PublishFact(sp, keyCommandLoadableWithoutSchema, false) },
		func() error { return PublishFact(sp, keyAdmittedCommandForms, []string{}) },
		func() error { return PublishFact(sp, keyAskUserSecretAllowed, false) },
		func() error { return PublishFact(sp, keyAskUserLoadableWithoutSchema, false) },
		func() error { return PublishFact(sp, keyTaskCallable, false) },
		func() error { return PublishFact(sp, keySurfaceSnapshotHandles, []string{}) },
	} {
		if err := fn(); err != nil {
			return fmt.Errorf("oar recovery defaults: %w", err)
		}
	}
	lazyObs := gc.snapshotLazyObservations()
	if len(lazyObs) == 0 {
		return nil
	}
	names := make([]string, 0, len(lazyObs))
	for name := range lazyObs {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		obs := lazyObs[name]
		obsPub, err := pub.ForSource(obs.sourceSymbol)
		if err != nil {
			return fmt.Errorf("oar lazy observation %s: %w", name, err)
		}
		if err := pub.publishBoundValue(name, obs.value, obsPub.sourceSymbol); err != nil {
			return fmt.Errorf("oar lazy observation %s: %w", name, err)
		}
	}
	return nil
}

func publishDiagnosticMetadata(pub *FactPublisher, gc *GuardContext, decl *EngineDeclaration, reservedReview map[string]bool) error {
	if gc == nil || len(gc.ObservationData) == 0 || !isPaintedWolfHost(decl) {
		return nil
	}
	diagPub, err := pub.Diagnostic(DiagnosticProjectionSourceSymbol)
	if err != nil {
		return err
	}
	raw := oarcopy.FactsFromData(gc.ObservationData)
	names := make([]string, 0, len(raw))
	for name := range raw {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if !strings.HasPrefix(name, oarcopy.HostFactNamespace+".") || occurrenceIdentityFacts[name] || reservedReview[name] || name == "paintedwolf.command_form" {
			continue
		}
		decl, ok := pub.set.Environment().Facts[name]
		if !ok {
			continue
		}
		val, ok := coerceDiagnosticBoundaryValue(decl.Type, raw[name])
		if !ok {
			continue
		}
		if err := pub.publishDiagnosticValue(name, val, diagPub.sourceSymbol); err != nil {
			// Diagnostic metadata cannot override engine-authority facts or publish into
			// anchor-inapplicable contexts; opaque diagnostic detail stays non-authoritative.
			continue
		}
	}
	return nil
}

func coerceDiagnosticBoundaryValue(typ oarcore.FactType, value any) (any, bool) {
	switch typ {
	case oarcore.TypeString:
		if value == nil {
			return "", true
		}
		if s, ok := value.(string); ok {
			return s, true
		}
		encoded, err := json.Marshal(value)
		if err != nil {
			return nil, false
		}
		return string(encoded), true
	case oarcore.TypeInt:
		switch n := value.(type) {
		case int:
			return int64(n), true
		case int64:
			return n, true
		case float64:
			if n == float64(int64(n)) {
				return int64(n), true
			}
		}
		return nil, false
	case oarcore.TypeListString:
		if value == nil {
			return []string{}, true
		}
		if list, ok := value.([]string); ok {
			return list, true
		}
		if list, ok := value.([]any); ok {
			out := make([]string, 0, len(list))
			for _, item := range list {
				if s, ok := item.(string); ok {
					out = append(out, s)
				}
			}
			return out, true
		}
		return nil, false
	default:
		return normalizeFactValue(typ, value)
	}
}

func publishAuthoritativeDerivations(pub *FactPublisher, gc *GuardContext, decl *EngineDeclaration) error {
	if !isPaintedWolfHost(decl) {
		return nil
	}
	invMap := map[string]any{}
	if schemaTool, ok := pub.values["paintedwolf.argument_schema_tool"]; ok {
		invMap["paintedwolf.argument_schema_tool"] = schemaTool
	}
	oarcopy.PublishInvocationRecovery(invMap, gc.Invocation.Tool, gc.Invocation.ToolArgs, gc.Invocation.CapabilityContract)
	narrowCapabilityRecoveryByProjectedSchema(invMap, gc.Reach, gc.Invocation.Tool)
	delete(invMap, "paintedwolf.argument_schema_tool")
	for name := range invMap {
		if strings.HasPrefix(name, "paintedwolf.supports_") && !declaredSupportsCapabilityFacts[name] {
			delete(invMap, name)
		}
	}
	if err := publishDerivedMap(pub, InvocationRecoverySourceSymbol, invMap); err != nil {
		return err
	}

	diagKnowledge := map[string]any{}
	oarcopy.PublishDiagnosticKnowledge(diagKnowledge, gc.ObservationData)
	if err := publishDerivedMap(pub, DiagnosticKnowledgeSourceSymbol, diagKnowledge); err != nil {
		return err
	}

	if len(gc.Refusals.RefusedSocketPaths) > 0 {
		sockMap := map[string]any{}
		oarcopy.PublishSocketReferences(sockMap, gc.Refusals.RefusedSocketPaths)
		if err := publishDerivedMap(pub, SocketReferencesSourceSymbol, sockMap); err != nil {
			return err
		}
	}
	if len(gc.Refusals.RefusedOwnSocketPaths) > 0 || len(gc.Refusals.OwnSocketReferences) > 0 {
		ownSockMap := map[string]any{}
		oarcopy.PublishOwnSocketReferences(ownSockMap, gc.Refusals.RefusedOwnSocketPaths, gc.Refusals.OwnSocketReferences)
		if err := publishDerivedMap(pub, SocketReferencesSourceSymbol, ownSockMap); err != nil {
			return err
		}
	}
	return nil
}

func publishDerivedMap(pub *FactPublisher, sourceSymbol string, m map[string]any) error {
	if len(m) == 0 {
		return nil
	}
	sp, err := pub.ForSource(sourceSymbol)
	if err != nil {
		return fmt.Errorf("oar derived %s: %w", sourceSymbol, err)
	}
	names := make([]string, 0, len(m))
	for name := range m {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if err := pub.publishBoundValue(name, m[name], sp.sourceSymbol); err != nil {
			return fmt.Errorf("oar derived %s: %w", name, err)
		}
	}
	return nil
}
