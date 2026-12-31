package catalogload

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/paintedwolf-ai/snib"

	"github.com/lycaon/lycaon/internal/coordinator/surfacecatalog"
	"github.com/lycaon/lycaon/internal/executionmode"
	"github.com/lycaon/lycaon/test/contract/invariants"
	"gopkg.in/yaml.v3"
)

// skillFrontmatterKeys are the documented top-level SKILL.md keys.
var skillFrontmatterKeys = []string{"name", "description", "license", "compatibility", "metadata", "allowed-tools"}

const surfaceFile = "lycaon/config/packs/painted-wolf/platform/host/coordinator-surfaces.yaml"

// Read labels before the display loader trims them.
func surfaceLabels(r *invariants.Run) map[string]string {
	var rows map[string]struct {
		Label string `yaml:"activity_label"`
	}
	r.Must(yaml.Unmarshal(r.Bytes(surfaceFile), &rows))
	r.Expect(len(rows), "coordinator surfaces")
	out := map[string]string{}
	for id, row := range rows {
		out[id] = row.Label
	}
	return out
}

func surfaceSite(r *invariants.Run, id string) snib.InputSite {
	return snib.InputSite{File: surfaceFile, Line: invariants.YAML(r, surfaceFile).Child(r, id).Node.Line, Key: id}
}

var surfaces = []invariants.Invariant{{
	Name:    "coordinator-surfaces-declare-activity-labels",
	Claim:   "Each coordinator surface needs a unique display label within the composition limits.",
	Anchors: []invariants.Anchor{invariants.Func("internal/coordinator/surface", "LoadCoordinatorSurfaceActivityLabel")},
	Exempt: []invariants.Exemption{{Call: "check", Finding: "violation", Key: surfacecatalog.NoFolderAllowlistID,
		Reason: "The rootless tool allowlist intersects a selected surface. It is never a selectable surface itself.",
	}},
	Check: func(r *invariants.Run) {
		seen := map[string]string{}
		for id, label := range surfaceLabels(r) {
			site := surfaceSite(r, id)
			first, _ := utf8.DecodeRuneInString(label)
			switch {
			case strings.TrimSpace(label) == "":
				r.ReportInput(site, invariants.ID{Call: "check", Finding: "violation", Key: site.Key}, "surface %s has no activity_label", id)
				continue
			case label != strings.TrimSpace(label):
				r.ReportInput(site, invariants.ID{Call: "check", Finding: "violation", Key: site.Key}, "surface %s activity_label %q has surrounding whitespace", id, label)
			case strings.HasSuffix(label, ".") || strings.HasSuffix(label, "…"):
				r.ReportInput(site, invariants.ID{Call: "check", Finding: "violation", Key: site.Key}, "surface %s activity_label %q ends in its own punctuation", id, label)
			case utf8.RuneCountInString(label) > 48:
				r.ReportInput(site, invariants.ID{Call: "check", Finding: "violation", Key: site.Key}, "surface %s activity_label exceeds the 48 runes the composer lane shows", id)
			case !unicode.IsUpper(first):
				r.ReportInput(site, invariants.ID{Call: "check", Finding: "violation", Key: site.Key}, "surface %s activity_label %q does not start with a capital", id, label)
			}
			if prev, dup := seen[label]; dup {
				r.ReportInput(site, invariants.ID{Call: "check", Finding: "violation", Key: site.Key}, "surfaces %s and %s share activity_label %q", prev, id, label)
			}
			seen[label] = id
		}
	},
}, {
	Name:    "batch-phase-labels-twin-their-surfaces",
	Claim:   "A batch phase is labelled as the coordinator surface that works on it.",
	Anchors: []invariants.Anchor{invariants.File("docs/openapi/vocab/CoordinatorBatchPhase.yaml")},
	Exempt:  []invariants.Exemption{{Call: "check", Finding: "violation", Key: "closed", Reason: "a closed batch is not activity, so no surface shows it and Den filters it out"}},
	Check: func(r *invariants.Run) {
		var doc struct {
			Values []struct {
				ID    string `yaml:"id"`
				Label string `yaml:"label"`
			} `yaml:"values"`
		}
		r.Must(yaml.Unmarshal(r.Bytes("docs/openapi/vocab/CoordinatorBatchPhase.yaml"), &doc))
		labels := map[string]string{}
		lines := map[string]int{}
		const phases = "docs/openapi/vocab/CoordinatorBatchPhase.yaml"
		rows := invariants.YAML(r, phases).Child(r, "values")
		for i, v := range doc.Values {
			lines[v.ID] = rows.Node.Content[i].Line
			labels[v.ID] = v.Label
		}
		surfaces := surfaceLabels(r)
		phaseSurface := map[string]string{
			"dispatch":   "implement_dispatch",
			"integrate":  "implement_overlay_promote",
			"synthesize": "implement_synthesis",
		}
		r.Expect(len(labels), "batch phases")
		for phase, label := range labels {
			wantSurface, mapped := phaseSurface[phase]
			if !mapped {
				if label == "" {
					r.ReportInput(snib.InputSite{File: phases, Line: lines[phase], Key: phase}, invariants.ID{Call: "check", Finding: "violation", Key: phase}, "batch phase %s has no label", phase)
				} else {
					r.ReportInput(snib.InputSite{File: phases, Line: lines[phase], Key: phase}, invariants.ID{Call: "check", Finding: "violation", Key: phase}, "batch phase %s is labelled %q, which maps to no declared coordinator surface", phase, label)
				}
				continue
			}
			wantLabel := surfaces[wantSurface]
			if label == "" || label != wantLabel {
				r.ReportInput(snib.InputSite{File: phases, Line: lines[phase], Key: phase}, invariants.ID{Call: "check", Finding: "violation", Key: phase}, "batch phase %s is labelled %q, want surface %s activity_label %q", phase, label, wantSurface, wantLabel)
			}
		}
	},
}, {
	Name:    "implement-surfaces-map-to-an-execution-mode-family",
	Claim:   "Implementation surfaces must declare a supported execution mode family.",
	Anchors: []invariants.Anchor{invariants.File("lycaon/config/packs/painted-wolf/platform/host/coordinator-surfaces.yaml")},
	Check: func(r *invariants.Run) {
		var all map[string]struct {
			ExecutionMode string `yaml:"execution_mode"`
		}
		r.Must(yaml.Unmarshal(r.Bytes("lycaon/config/packs/painted-wolf/platform/host/coordinator-surfaces.yaml"), &all))
		implement := 0
		for id, row := range all {
			if strings.HasPrefix(id, "implement_") {
				implement++
				if !executionmode.Known(row.ExecutionMode) {
					r.ReportInput(surfaceSite(r, id), invariants.ID{Call: "check", Finding: "violation", Key: surfaceSite(r, id).Key}, "surface %s maps to no execution-mode family", id)
				}
			}
		}
		r.Expect(implement, "implement surfaces")
	},
}, {
	Name:    "stock-skill-frontmatter-is-documented",
	Claim:   "Each stock skill frontmatter key must be documented.",
	Anchors: []invariants.Anchor{invariants.Dir("lycaon/config/packs")},
	Check: func(r *invariants.Run) {
		skills := 0
		for _, f := range r.Tree("lycaon/config/packs", ".md") {
			if !strings.HasSuffix(f.Rel, "/SKILL.md") {
				continue
			}
			skills++
			keys, err := frontmatterKeys(f.Text())
			if err != nil {
				r.ReportInput(snib.InputSite{File: "lycaon/config/packs/" + f.Rel, Line: 1, Key: "frontmatter"}, invariants.ID{Call: "check", Finding: "violation", Key: "frontmatter"}, "%s: %v", f.Rel, err)
				continue
			}
			for key, line := range keys {
				if !contains(skillFrontmatterKeys, key) {
					r.ReportInput(snib.InputSite{File: "lycaon/config/packs/" + f.Rel, Line: line, Key: key}, invariants.ID{Call: "check", Finding: "violation", Key: key}, "%s: undocumented frontmatter key %q", f.Rel, key)
				}
			}
		}
		r.Expect(skills, "stock skills")
	},
}, {
	Name:    "wait-roles-publish-readiness-conditions",
	Claim:   "Wait profiles must declare both HTTP and port readiness conditions.",
	Anchors: []invariants.Anchor{invariants.Func("internal/sandbox", "LoadToolProfiles")},
	Check: func(r *invariants.Run) {
		for file, p := range invariants.ProfileFiles(r) {
			if p.ToolAllowed("wait") && (!contains(p.WaitConditions, "http_ready") || !contains(p.WaitConditions, "port_ready")) {
				r.ReportInput(snib.InputSite{File: file, Line: invariants.YAML(r, file).Node.Line, Key: p.ID}, invariants.ID{Call: "check", Finding: "violation", Key: p.ID}, "wait profile %s conditions %v lack http_ready or port_ready", p.ID, p.WaitConditions)
			}
		}
	},
}, {
	Name:    "conditional-notices-carry-scenarios",
	Claim:   "Conditional notices must declare scenarios.",
	Anchors: []invariants.Anchor{invariants.Dir(noticesDir)},
	Check: func(r *invariants.Run) {
		for code, entry := range notices(r).UserNotices {
			blob := strings.Join([]string{entry.Title, entry.Message, entry.SuggestedAction}, "\n")
			conditional := strings.Contains(blob, "{% if") || strings.Contains(blob, "{%- if")
			if !entry.UsesDefaults() && entry.IsUserVisible() && conditional && len(entry.Scenarios) == 0 {
				r.ReportInput(NoticeSite(r, code), invariants.ID{Call: "check", Finding: "violation", Key: NoticeSite(r, code).Key}, "notice %s has conditional copy and no scenarios", code)
			}
		}
	},
}}

func frontmatterKeys(raw string) (map[string]int, error) {
	trimmed := strings.TrimSpace(raw)
	if !strings.HasPrefix(trimmed, "---") {
		return nil, fmt.Errorf("missing frontmatter")
	}
	rest := trimmed[3:]
	end := strings.Index(rest, "\n---")
	if end < 0 {
		return nil, fmt.Errorf("unterminated frontmatter")
	}
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(rest[:end]), &doc); err != nil {
		return nil, err
	}
	if len(doc.Content) != 1 || doc.Content[0].Kind != yaml.MappingNode {
		return nil, fmt.Errorf("expected frontmatter mapping")
	}
	keys := map[string]int{}
	offset := strings.Count(raw[:len(raw)-len(strings.TrimLeftFunc(raw, unicode.IsSpace))], "\n")
	for i := 0; i < len(doc.Content[0].Content); i += 2 {
		key := doc.Content[0].Content[i]
		keys[key.Value] = offset + key.Line
	}
	return keys, nil
}
