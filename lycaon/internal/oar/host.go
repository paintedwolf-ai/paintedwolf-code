package oar

import (
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/secretmatch"
)

// HostDetectors binds the implementations available in this host. A nil matcher
// permits document compilation; attempting observation without one raises.
func HostDetectors(matcher *secretmatch.Matcher) *DetectorRegistry {
	registry := NewDetectorRegistry()
	registry.Register(SecretMatchDetector{Matcher: matcher})
	return registry
}

// hostCoreAdapters maps each core anchor to the local anchor this host invokes
// and delivers at; a capability document must map core anchors the same way.
var hostCoreAdapters = map[string]string{
	CoreAnchorToolPreInvoke:   AnchorToolPreInvoke,
	CoreAnchorToolHandler:     AnchorToolHandler,
	CoreAnchorToolPostInvoke:  AnchorToolPost,
	CoreAnchorAgentPostTurn:   AnchorCoordinatorPostTurn,
	CoreAnchorAgentFinalize:   AnchorWorkerFinalize,
	CoreAnchorModelInput:      AnchorContentInput,
	CoreAnchorModelOutput:     AnchorContentOutput,
	CoreAnchorModelToolResult: AnchorContentToolResult,
}

func (p *EngineDeclaration) requireHostAdapters() error {
	native := map[string]bool{AnchorCoordinatorMidTurnNote: true, AnchorCoordinatorPreInvoke: true, AnchorSessionPreInvoke: true, AnchorCredentialAssignment: true, AnchorReferencePublication: true, AnchorToolRejected: true, AnchorWorkerReportCheck: true, AnchorCoordinatorCloseoutCheck: true}
	for core, local := range hostCoreAdapters {
		native[local] = true
		if declared, ok := p.ProfileMap.Core[core]; ok && declared != local {
			return fmt.Errorf("anchor %s requires host adapter %s, got %s", core, local, declared)
		}
	}
	for _, name := range p.HostAnchors {
		if !native[name] {
			return fmt.Errorf("no host adapter for anchor %s", name)
		}
	}
	// This engine provides the host facts and functions its bundled
	// declaration declares; another declaration may claim only those.
	provided := map[string]string{}
	for _, d := range factDecls {
		if d.tier == FactTierHost {
			provided[publishedName(d.name, d.tier)] = factTypeString(d.typ)
		}
	}
	for _, f := range observationFns {
		if f.tier == FactTierHost {
			provided[publishedName(f.name, f.tier)] = "(string) -> " + factTypeString(f.ret)
		}
	}
	for _, declared := range p.HostFacts {
		if provided[declared.Name] != strings.TrimSpace(declared.Type) {
			return fmt.Errorf("host_facts %s has no provider of type %s", declared.Name, declared.Type)
		}
	}
	registry := HostDetectors(nil)
	for _, ref := range p.Detectors {
		if registry.Lookup(ref) == nil {
			return fmt.Errorf("[OAR-OPS-10] no host detector %s", ref)
		}
	}
	return nil
}
