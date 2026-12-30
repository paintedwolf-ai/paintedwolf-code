package catalogload

import (
	"github.com/lycaon/lycaon/pkg/api"
	"reflect"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/paintedwolf-ai/snib"

	"github.com/lycaon/lycaon/internal/guidance/feedback"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/tooloutput"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/test/contract/invariants"
)

const sessionYAML = "lycaon/config/packs/painted-wolf/platform/host/session.yaml"

// derivedSessionLimits come from the true window, so session.yaml omits them.
var derivedSessionLimits = []string{"max_tool_result_bytes", "max_coordinator_loop_cycles"}

var sessionCatalog = []invariants.Invariant{{
	Name:    "catalog-spill-path-fixtures-are-relative",
	Claim:   "Scenario spill paths must be relative to the host data directory.",
	Anchors: []invariants.Anchor{invariants.Func("internal/tooloutput", "IsAgentWireSpillRel")},
	Check: func(r *invariants.Run) {
		for _, f := range r.Tree("lycaon/config/packs", ".yaml") {
			var doc any
			r.Must(yaml.Unmarshal(f.Bytes(), &doc))
			obj, _ := doc.(map[string]any)
			scenarios, _ := obj["scenarios"].([]any)
			for i, item := range scenarios {
				entry, _ := item.(map[string]any)
				data, _ := entry["data"].(map[string]any)
				if spill, _ := data["spill_path"].(string); spill != "" && !tooloutput.IsAgentWireSpillRel(spill) {
					file := "lycaon/config/packs/" + f.Rel
					node := invariants.YAML(r, file).Child(r, "scenarios", strconv.Itoa(i), "data", "spill_path")
					r.ReportInput(snib.InputSite{File: file, Key: "spill_path", Line: node.Node.Line}, invariants.ID{Call: "check", Finding: "violation", Key: "spill_path"}, "lycaon/config/packs/%s: spill_path %s is not host-data-relative", f.Rel, spill)
				}
			}
		}
	},
}, {
	Name:    "gate-feedback-satisfy-arms-are-selectable",
	Claim:   "Each gate feedback satisfy arm must match a phase advance policy.",
	Anchors: []invariants.Anchor{invariants.Func("internal/workflow/definition", "EffectiveAdvancePolicy")},
	Check: func(r *invariants.Run) {
		set := declarations(r)
		auto, coordinator := map[string]bool{}, map[string]bool{}
		for _, m := range set.resolved(r) {
			for _, def := range m.PhaseDefs {
				policy := workflowdef.EffectiveAdvancePolicy(m, def)
				for _, leaf := range def.Gates {
					auto[leaf] = auto[leaf] || policy == api.AdvanceWhenGateMetAuto
					coordinator[leaf] = coordinator[leaf] || policy == api.AdvanceWhenGateMetCoordinator
				}
			}
		}
		for _, file := range r.Glob(packRoot + "/*/guidance/gate-feedback/*.yaml") {
			var def feedback.GateFeedbackDef
			r.Must(yaml.Unmarshal(r.Bytes(file), &def))
			id := def.ID
			site := snib.InputSite{File: file, Line: invariants.YAML(r, file).Node.Line, Key: id}
			if len(def.SatisfyAuto) > 0 && !auto[id] {
				r.ReportInput(site, invariants.ID{Call: "check", Finding: "violation", Key: site.Key}, "gate %s has satisfy_auto but no bundled phase advances it automatically", id)
			}
			if len(def.SatisfyCoordinator) > 0 && !coordinator[id] {
				r.ReportInput(site, invariants.ID{Call: "check", Finding: "violation", Key: site.Key}, "gate %s has satisfy_coordinator but no bundled phase lets the coordinator advance it", id)
			}
		}
	},
}, {
	Name:    "session-yaml-keys-match-session-limits",
	Claim:   "Session defaults must declare exactly the non-derived limits.",
	Anchors: []invariants.Anchor{invariants.Decl("internal/settings", "SessionLimits"), invariants.File(sessionYAML)},
	Check: func(r *invariants.Run) {
		var raw map[string]any
		r.Must(yaml.Unmarshal(r.Bytes(sessionYAML), &raw))
		fields := map[string]bool{}
		typ := reflect.TypeOf(settings.SessionLimits{})
		for i := range typ.NumField() {
			if name, _, _ := strings.Cut(typ.Field(i).Tag.Get("yaml"), ","); name != "" && name != "-" {
				fields[name] = true
			}
		}
		doc := invariants.YAML(r, sessionYAML)
		for i := 0; i < len(doc.Node.Content); i += 2 {
			key := doc.Node.Content[i].Value
			site := snib.InputSite{File: sessionYAML, Line: doc.Node.Content[i].Line, Key: key}
			switch {
			case !fields[key]:
				r.ReportInput(site, invariants.ID{Call: "check", Finding: "violation", Key: site.Key}, "session.yaml key %s has no SessionLimits field", key)
			case contains(derivedSessionLimits, key):
				r.ReportInput(site, invariants.ID{Call: "check", Finding: "violation", Key: site.Key}, "session.yaml sets the derived limit %s", key)
			}
		}
		for key := range fields {
			if _, ok := raw[key]; !ok && !contains(derivedSessionLimits, key) {
				r.ReportAt(r.Declaration("internal/settings", "SessionLimits").Node.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: key}, "SessionLimits field %s is missing from session.yaml", key)
			}
		}
	},
}}
