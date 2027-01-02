package catalogload

import (
	"go/ast"
	"path"
	"regexp"
	"strings"

	"github.com/paintedwolf-ai/snib"
	"gopkg.in/yaml.v3"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"

	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/oarcopy"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/test/contract/invariants"
)

var templateVar = regexp.MustCompile(`{{\s*(\w+(?:\.\w+)*)\s*}}`)

// kickTriggerClasses are the structural causes a coordinator kick may fire on.
var kickTriggerClasses = []string{"manifest_on_reenter", "phase_on_enter", "tool_rejection", "host_api", "wait_trigger", "observed_history", "workflow_event", "overlay_state"}

var rejectTemplates = []invariants.Invariant{{
	Name:    "reject-template-vars-are-supplied",
	Claim:   "Unconditional rejection variables must come from facts supplied at each applicable emission.",
	Anchors: []invariants.Anchor{invariants.Func("internal/toolrejection", "CompleteFailureMetadata"), invariants.Func("internal/oarcopy", "FactsFromData")},
	Exempt: []invariants.Exemption{
		{Call: "check", Finding: "violation", Key: "TOOL_OUTPUT_SPILL_UNAVAILABLE:internal/coordinator/promptloop/git_output.go", Reason: "output delivery refuses with this code and adds the execution outcome"},
		{Call: "check", Finding: "violation", Key: "SUBMIT_VERDICT_INVALID:internal/workflow/review/review_questions.go", Reason: "the verdict row relays this repair with review facts and the expected call"},
	},
	Check: func(r *invariants.Run) {
		type site struct {
			rel  string
			keys map[string]bool
		}
		emissions := map[string][]site{}
		for _, f := range r.GoFiles(invariants.Production, "internal") {
			ast.Inspect(f.Syntax(), func(n ast.Node) bool {
				lit, ok := n.(*ast.CompositeLit)
				if !ok || invariants.TypeName(lit.Type) != "ToolReject" {
					return true
				}
				var code string
				var data ast.Expr
				for _, elt := range lit.Elts {
					if kv, ok := elt.(*ast.KeyValueExpr); ok {
						switch invariants.TypeName(kv.Key) {
						case "Code":
							code, _ = invariants.PolicyCodeID(r, f, kv.Value)
						case "Data":
							data = kv.Value
						}
					}
				}
				keys := map[string]bool{}
				if dm, ok := data.(*ast.CompositeLit); ok {
					for _, elt := range dm.Elts {
						if kv, ok := elt.(*ast.KeyValueExpr); ok {
							if k, ok := invariants.LiteralString(kv.Key); ok {
								keys[k] = true
							}
						}
					}
				} else if data != nil {
					return true // data held in a variable cannot be resolved statically
				}
				if code != "" {
					emissions[code] = append(emissions[code], site{rel: f.Rel, keys: keys})
				}
				return true
			})
		}
		r.Expect(len(emissions), "ToolReject literals with a resolved code")
		checked := 0
		for _, rel := range r.Glob("lycaon/config/packs/*/*/policy/*.yaml") {
			raw := r.Text(rel)
			code := strings.TrimSuffix(path.Base(rel), ".yaml")
			sites := emissions[code]
			// Control flow may bind or render variables conditionally.
			if strings.Contains(raw, "{%") || len(sites) == 0 {
				continue
			}
			required := map[string]int{}
			for _, m := range templateVar.FindAllStringSubmatchIndex(raw, -1) {
				required[raw[m[2]:m[3]]] = m[2]
			}
			delete(required, oar.NextStepsFact)
			if len(required) == 0 {
				continue
			}
			checked++
			for _, s := range sites {
				if r.Exempt(invariants.ID{Call: "check", Finding: "violation", Key: code + ":" + s.rel}) {
					continue
				}
				data := map[string]any{}
				for key := range s.keys {
					data[key] = "observed"
				}
				facts := oarcopy.FactsFromData(toolrejection.CompleteFailureMetadata(&toolrejection.ToolReject{Data: data}, "invoked_tool", "native").Data)
				for v, pos := range required {
					if _, ok := facts[v]; !ok {
						r.ReportInput(invariants.TextSite(rel, raw, pos, v), invariants.ID{Call: "check", Finding: "violation", Key: v}, "%s: {{ %s }} is not supplied by every emission of %s", rel, v, code)
					}
				}
			}
		}
		r.Expect(checked, "policy templates with literal emission sites")
	},
}, {
	Name:    "kick-trigger-classes-are-structural",
	Claim:   "Kick triggers must have a structural class.",
	Anchors: []invariants.Anchor{invariants.File("lycaon/config/packs/painted-wolf/platform/host/anchors/catalog.yaml")},
	Check: func(r *invariants.Run) {
		kicks := 0
		for _, file := range r.Glob(packRoot + "/*/host/bindings/*.yaml") {
			var b struct {
				Effect, Render string
				Invariants     anchor.BindingInvariants
			}
			r.Must(yaml.Unmarshal(r.Bytes(file), &b))
			if !strings.EqualFold(strings.TrimSpace(b.Effect), "inform") || !strings.HasPrefix(b.Render, "coordinator-") {
				continue
			}
			kicks++
			id := strings.TrimPrefix(b.Render, "coordinator-")
			site := snib.InputSite{File: file, Line: invariants.YAML(r, file).Node.Line, Key: id}
			class := strings.TrimSpace(b.Invariants.TriggerClass)
			if !contains(kickTriggerClasses, class) {
				r.ReportInput(site, invariants.ID{Call: "check", Finding: "violation", Key: site.Key}, "kick %s has trigger_class %q, not a structural cause", id, class)
			}
			fires := strings.ToLower(strings.Join(b.Invariants.FiresIn, " "))
			for _, banned := range []string{"user message contains", "strings.contains", "phrase list", "chat yes", "lgtm", "nl intent"} {
				if strings.Contains(fires, banned) {
					r.ReportInput(site, invariants.ID{Call: "check", Finding: "violation", Key: site.Key}, "kick %s fires_in names natural-language intent (%s)", id, banned)
				}
			}
		}
		r.Expect(kicks, "coordinator kicks")
	},
}}
