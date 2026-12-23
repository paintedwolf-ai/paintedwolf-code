package modelcall

import (
	"crypto/sha256"
	"encoding/json"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/toolschema"
)

// ToolAuthority identifies the decision that admitted or withheld an offer.
type ToolAuthority string

const (
	ToolSurface        ToolAuthority = "surface"
	ToolActivation     ToolAuthority = "activation"
	ToolResource       ToolAuthority = "live_resource"
	ToolWorkers        ToolAuthority = "worker_roster"
	ToolWorkflow       ToolAuthority = "workflow"
	ToolBinding        ToolAuthority = "provider_binding"
	ToolDeferred       ToolAuthority = "deferred"
	ToolExcluded       ToolAuthority = "excluded"
	ToolCloseout       ToolAuthority = "closeout"
	ToolSpend          ToolAuthority = "spend"
	ToolSpawnScope     ToolAuthority = "spawn_scope"
	ToolVerdict        ToolAuthority = "phase_verdict"
	ToolProgress       ToolAuthority = "progress"
	ToolCommandEffects ToolAuthority = "command_effects"
	ToolPythonSecrets  ToolAuthority = toolschema.PythonSecretClause
	ToolSaveAs         ToolAuthority = toolschema.SaveAsArgument
)

// IsAdmittedSchemaAuthority reports whether a is an admitted schema-projection
// authority for a surviving tool definition change.
func IsAdmittedSchemaAuthority(a ToolAuthority) bool {
	switch a {
	case ToolSpawnScope, ToolVerdict, ToolProgress, ToolCommandEffects, ToolPythonSecrets, ToolSaveAs:
		return true
	default:
		return false
	}
}

// ToolDecision retains identities only, including the schema before projection.
type ToolDecision struct {
	Authority ToolAuthority
	Schema    ToolAuthority
	Input     [sha256.Size]byte
	Option    [sha256.Size]byte
	Binding   [sha256.Size]byte
	Offered   [sha256.Size]byte
}

// ToolSelection contains the decisions for one request, before any adapter rewrites.
type ToolSelection map[string]ToolDecision

func toolSourceID(name string) string { return "tool:" + name }

// Decide records the effective offer and its projection inputs.
func (s ToolSelection) Decide(input, offer tools.ToolMeta, authority, schema ToolAuthority, option any) {
	binding, ok := input.BindingIdentity()
	if !ok || input.Name != offer.Name {
		return
	}
	data, err := json.Marshal(option)
	if err != nil {
		return
	}
	before, n := toolMetaDigest(input)
	after, m := toolMetaDigest(offer)
	if n == 0 || m == 0 {
		return
	}
	s[toolSourceID(input.Name)] = ToolDecision{
		Authority: authority, Schema: schema, Input: before, Offered: after,
		Option: sha256.Sum256(data), Binding: sha256.Sum256([]byte(binding)),
	}
}

// Reproject records a projection applied after the offer was decided, so the
// decision names the schema the request carries.
func (s ToolSelection) Reproject(offer tools.ToolMeta, schema ToolAuthority, option any) {
	id := toolSourceID(offer.Name)
	decision, decided := s[id]
	if !decided || decision.Offered == [sha256.Size]byte{} {
		return
	}
	data, err := json.Marshal(option)
	if err != nil {
		return
	}
	offered, n := toolMetaDigest(offer)
	if n == 0 {
		return
	}
	decision.Offered, decision.Schema, decision.Option = offered, schema, sha256.Sum256(data)
	s[id] = decision
}

// Withhold records a negative decision even when no schema reaches the request.
func (s ToolSelection) Withhold(name string, why ToolAuthority) {
	s[toolSourceID(name)] = ToolDecision{Authority: why}
}

func (d ToolDecision) matches(src PromptSourceEntry) bool {
	if src.SourceID == "" {
		switch d.Authority {
		case ToolDeferred, ToolExcluded, ToolCloseout, ToolSpend, ToolSpawnScope:
			return d.Offered == [sha256.Size]byte{}
		default:
			return false
		}
	}
	switch d.Authority {
	case ToolSurface, ToolActivation, ToolResource, ToolWorkers, ToolWorkflow, ToolBinding:
		return src.Tier == PromptSourceTierTools && d.Offered == src.ContentDigest && d.Offered != [sha256.Size]byte{}
	default:
		return false
	}
}

// TransitionReceipts binds decisions to the two actual dispatches. A computed
// plan that never reached a provider cannot advance the comparison baseline.
func (s ToolSelection) TransitionReceipts(previous ToolSelection, before map[string]PromptSourceEntry, after []PromptSourceEntry) []PromptChangeReceipt {
	if len(previous) == 0 || len(s) == 0 {
		return nil
	}
	current := make(map[string]PromptSourceEntry)
	var revision string
	for _, entry := range after {
		if entry.Tier == PromptSourceTierTools {
			revision = entry.Revision
			current[entry.SourceID] = entry
		}
	}
	var out []PromptChangeReceipt
	for id, next := range s {
		old, prior, now := previous[id], before[id], current[id]
		if !old.matches(prior) || !next.matches(now) || old.Offered == next.Offered {
			continue
		}
		reason := next.Authority
		if prior.SourceID != "" && now.SourceID != "" {
			// A new binding cannot justify editing the schema of a surviving source.
			if old.Binding != next.Binding || old.Input != next.Input || old.Schema != next.Schema || old.Option == next.Option {
				continue
			}
			if !IsAdmittedSchemaAuthority(next.Schema) {
				continue
			}
			reason = next.Schema
		}
		out = append(out, PromptChangeReceipt{
			Kind: ReceiptToolSurfaceChange, Tier: PromptSourceTierTools, SourceID: id,
			Revision: revision, Reason: string(reason),
		})
	}
	slices.SortFunc(out, func(a, b PromptChangeReceipt) int { return strings.Compare(a.SourceID, b.SourceID) })
	return out
}
