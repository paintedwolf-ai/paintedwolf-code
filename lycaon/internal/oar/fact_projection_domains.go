package oar

import (
	"fmt"
	"math"
	"sort"
	"strconv"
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
		if err := publishOneDomainBinding(pub, gc, b, sourcePubs); err != nil {
			return err
		}
	}
	return publishToolPropertyBindings(pub, gc, decl, sourcePubs)
}

func publishOneDomainBinding(pub *FactPublisher, gc *GuardContext, b domainFactBinding, sourcePubs map[string]*SourcePublisher) error {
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
	return nil
}

var (
	keyCommandOperationReachable    = NewFactKey[bool]("paintedwolf.command_operation_reachable", oarcore.TypeBool)
	keyCommandExternalReachable     = NewFactKey[bool]("paintedwolf.command_external_reachable", oarcore.TypeBool)
	keyAdmittedProcessCapFields     = NewFactKey[[]string]("paintedwolf.admitted_process_capability_fields", oarcore.TypeListString)
	keyCommandLoadableWithoutSchema = NewFactKey[bool]("paintedwolf.command_loadable_without_schema", oarcore.TypeBool)
	keyAdmittedCommandForms         = NewFactKey[[]string]("paintedwolf.admitted_command_forms", oarcore.TypeListString)
	keyAskUserSecretAllowed         = NewFactKey[bool]("paintedwolf.ask_user_secret_allowed", oarcore.TypeBool)
	keyAskUserLoadableWithoutSchema = NewFactKey[bool]("paintedwolf.ask_user_loadable_without_schema", oarcore.TypeBool)
	keyTaskCallable                 = NewFactKey[bool]("paintedwolf.task_callable", oarcore.TypeBool)
	keySurfaceSnapshotHandles       = NewFactKey[[]string]("paintedwolf.surface_snapshot_handles", oarcore.TypeListString)
)

func publishRecoveryToolDefaultsAndLazy(pub *FactPublisher, gc *GuardContext, decl *EngineDeclaration) error {
	if !isPaintedWolfHost(decl) {
		return nil
	}
	env := pub.set.Environment()
	var sp *SourcePublisher
	publishDefault := func(name string, fn func(*SourcePublisher) error) error {
		if _, declared := env.Facts[name]; !declared {
			return nil
		}
		if sp == nil {
			var err error
			sp, err = pub.ForSource(RecoveryToolsSourceSymbol)
			if err != nil {
				return fmt.Errorf("oar recovery defaults: %w", err)
			}
		}
		if err := fn(sp); err != nil {
			return fmt.Errorf("oar recovery defaults: %w", err)
		}
		return nil
	}
	for _, item := range []struct {
		name string
		fn   func(*SourcePublisher) error
	}{
		{keyCommandOperationReachable.Name, func(p *SourcePublisher) error { return PublishFact(p, keyCommandOperationReachable, false) }},
		{keyCommandExternalReachable.Name, func(p *SourcePublisher) error { return PublishFact(p, keyCommandExternalReachable, false) }},
		{keyAdmittedProcessCapFields.Name, func(p *SourcePublisher) error { return PublishFact(p, keyAdmittedProcessCapFields, []string{}) }},
		{keyCommandLoadableWithoutSchema.Name, func(p *SourcePublisher) error { return PublishFact(p, keyCommandLoadableWithoutSchema, false) }},
		{keyAdmittedCommandForms.Name, func(p *SourcePublisher) error { return PublishFact(p, keyAdmittedCommandForms, []string{}) }},
		{keyAskUserSecretAllowed.Name, func(p *SourcePublisher) error { return PublishFact(p, keyAskUserSecretAllowed, false) }},
		{keyAskUserLoadableWithoutSchema.Name, func(p *SourcePublisher) error { return PublishFact(p, keyAskUserLoadableWithoutSchema, false) }},
		{keyTaskCallable.Name, func(p *SourcePublisher) error { return PublishFact(p, keyTaskCallable, false) }},
		{keySurfaceSnapshotHandles.Name, func(p *SourcePublisher) error { return PublishFact(p, keySurfaceSnapshotHandles, []string{}) }},
	} {
		if err := publishDefault(item.name, item.fn); err != nil {
			return err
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

func publishDiagnosticMetadata(pub *FactPublisher, gc *GuardContext, decl *EngineDeclaration) error {
	if gc == nil || len(gc.ObservationData) == 0 || !isPaintedWolfHost(decl) {
		return nil
	}
	raw := oarcopy.FactsFromData(gc.ObservationData)
	names := make([]string, 0, len(raw))
	for name := range raw {
		names = append(names, name)
	}
	sort.Strings(names)
	var diagPub *DiagnosticPublisher
	for _, name := range names {
		reg, err := pub.set.selectFactBinding(name, pub.evalCtx)
		if err != nil || reg.Authority != AuthorityDiagnostic || reg.Source.Kind != SourceDiagnostic || reg.Source.Symbol != DiagnosticProjectionSourceSymbol {
			continue
		}
		val, ok := coerceDiagnosticBoundaryValue(reg.FactType, raw[name])
		if !ok {
			continue
		}
		if diagPub == nil {
			diagPub, err = pub.Diagnostic(DiagnosticProjectionSourceSymbol)
			if err != nil {
				return err
			}
		}
		if err := pub.publishDiagnosticValue(name, val, diagPub.sourceSymbol); err != nil {
			return err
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
		switch v := value.(type) {
		case string:
			return v, true
		case int:
			return strconv.FormatInt(int64(v), 10), true
		case int8:
			return strconv.FormatInt(int64(v), 10), true
		case int16:
			return strconv.FormatInt(int64(v), 10), true
		case int32:
			return strconv.FormatInt(int64(v), 10), true
		case int64:
			return strconv.FormatInt(v, 10), true
		case uint:
			return strconv.FormatUint(uint64(v), 10), true
		case uint8:
			return strconv.FormatUint(uint64(v), 10), true
		case uint16:
			return strconv.FormatUint(uint64(v), 10), true
		case uint32:
			return strconv.FormatUint(uint64(v), 10), true
		case uint64:
			return strconv.FormatUint(v, 10), true
		default:
			return nil, false
		}
	case oarcore.TypeInt:
		switch n := value.(type) {
		case int:
			return int64(n), true
		case int8:
			return int64(n), true
		case int16:
			return int64(n), true
		case int32:
			return int64(n), true
		case int64:
			return n, true
		case uint:
			if uint64(n) <= math.MaxInt64 {
				return int64(n), true
			}
		case uint8:
			return int64(n), true
		case uint16:
			return int64(n), true
		case uint32:
			return int64(n), true
		case uint64:
			if n <= math.MaxInt64 {
				return int64(n), true
			}
		case float64:
			if n >= -0x1p63 && n < 0x1p63 && math.Trunc(n) == n {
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
				s, ok := item.(string)
				if !ok {
					return nil, false
				}
				out = append(out, s)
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
	envFacts := pub.set.Environment().Facts
	for name := range invMap {
		if strings.HasPrefix(name, "paintedwolf.supports_") {
			if _, declared := envFacts[name]; !declared {
				delete(invMap, name)
			}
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
	env := pub.set.Environment()
	names := make([]string, 0, len(m))
	for name := range m {
		if _, declared := env.Facts[name]; declared {
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		return nil
	}
	sp, err := pub.ForSource(sourceSymbol)
	if err != nil {
		return fmt.Errorf("oar derived %s: %w", sourceSymbol, err)
	}
	sort.Strings(names)
	for _, name := range names {
		if err := pub.publishBoundValue(name, m[name], sp.sourceSymbol); err != nil {
			return fmt.Errorf("oar derived %s: %w", name, err)
		}
	}
	return nil
}

// publishFixtureObservations routes conformance/scenario fixture inputs through the
// validated FactPublisher rather than overlaying raw gc.Published maps onto the output.
// Unknown keys are ignored, wrong types and inapplicable contexts fail with an error,
// engine-authority facts cannot be overridden, and precedence is derived strictly from
// presence and authority alone (never zero-value inspection or runtime-source impersonation).
func publishFixtureObservations(pub *FactPublisher, gc *GuardContext, decl *EngineDeclaration, reservedReview map[string]bool) error {
	if gc == nil || len(gc.fixtureInputs) == 0 {
		return nil
	}
	env := pub.set.Environment()
	customHostPrefix := ""
	if decl != nil && !isPaintedWolfHost(decl) && strings.TrimSpace(decl.Host) != "" {
		customHostPrefix = strings.TrimSpace(decl.Host) + "."
	}
	names := make([]string, 0, len(gc.fixtureInputs))
	for name := range gc.fixtureInputs {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if reservedReview[name] {
			return fmt.Errorf("oar fixture binding %s: reserved review fact must use ReviewObservation", name)
		}
		factDecl, declared := env.Facts[name]
		if !declared {
			continue
		}
		raw := gc.fixtureInputs[name]
		decoded := decodeFixtureFactValue(factDecl.Type, raw)
		normalized, ok := normalizeFactValue(factDecl.Type, decoded)
		if !ok {
			return fmt.Errorf("oar fixture binding %s: value of type %T does not match declared type %s", name, raw, factDecl.Type)
		}
		if customHostPrefix != "" && strings.HasPrefix(name, customHostPrefix) && len(pub.set.FactBindings(name)) == 0 {
			if err := pub.recordWrite(name, normalized, AuthorityAuthoritative, "oar.conformance.fixture"); err != nil {
				return fmt.Errorf("oar fixture binding %s: %w", name, err)
			}
			continue
		}
		reg, err := pub.set.selectFactBinding(name, pub.evalCtx)
		if err != nil {
			return fmt.Errorf("oar fixture binding %s: %w", name, err)
		}
		if reg.Authority == AuthorityEngine {
			continue
		}
		if pub.Present(name) && pub.authority[name] >= AuthorityAuthoritative {
			continue
		}
		if err := pub.recordWrite(name, normalized, reg.Authority, "oar.conformance.fixture"); err != nil {
			return fmt.Errorf("oar fixture binding %s: %w", name, err)
		}
	}
	return nil
}

func decodeFixtureFactValue(typ oarcore.FactType, raw any) any {
	switch typ {
	case oarcore.TypeInt:
		if f, ok := raw.(float64); ok && f >= -0x1p63 && f < 0x1p63 && math.Trunc(f) == f {
			return int64(f)
		}
	case oarcore.TypeDouble:
		switch n := raw.(type) {
		case int:
			return float64(n)
		case int64:
			return float64(n)
		}
	case oarcore.TypeListString:
		if list, ok := raw.([]any); ok {
			out := make([]string, 0, len(list))
			for _, item := range list {
				s, isStr := item.(string)
				if !isStr {
					return raw
				}
				out = append(out, s)
			}
			return out
		}
	case oarcore.TypeListMap:
		if list, ok := raw.([]any); ok {
			out := make([]map[string]any, 0, len(list))
			for _, item := range list {
				m, isMap := item.(map[string]any)
				if !isMap {
					return raw
				}
				out = append(out, m)
			}
			return out
		}
	case oarcore.TypeBool, oarcore.TypeString, oarcore.TypeMap:
		return raw
	}
	return raw
}
