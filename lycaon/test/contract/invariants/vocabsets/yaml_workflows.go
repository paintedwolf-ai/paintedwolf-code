package vocabsets

import (
	"path"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"gopkg.in/yaml.v3"
)

// Workflow archives are immutable. Charge identical controls to the live
// workflow at that exact path. If the live declaration moves, changes or
// disappears, keep the archived control visible. This applies only to
// cross-file duplication, never to declared vocabulary checks.
func workflowMirrors(r *invariants.Run, sets []LiteralSet) {
	live := map[selectorPath][]string{}
	declared := map[string]bool{}
	workflow := func(file, id, version string) bool {
		if ok, seen := declared[file]; seen {
			return ok
		}
		var header struct{ ID, Version string }
		ok := yaml.Unmarshal(r.Bytes(file), &header) == nil && header.ID == id && header.Version != "" && (version == "" || version == header.Version)
		declared[file] = ok
		return ok
	}
	for _, s := range sets {
		if ok, _ := path.Match(stockPacks+"*/workflows/*/workflow.yaml", s.File); ok && workflow(s.File, path.Base(path.Dir(s.File)), "") {
			live[selectorPath{s.File, s.Location}] = s.Members
		}
	}
	for i, s := range sets {
		if ok, _ := path.Match(stockPacks+"*/archive/*/*/workflow.yaml", s.File); !ok {
			continue
		}
		parts := strings.Split(strings.TrimPrefix(s.File, stockPacks), "/")
		current := stockPacks + parts[0] + "/workflows/" + parts[2] + "/workflow.yaml"
		if workflow(s.File, parts[2], parts[3]) && slices.Equal(s.Members, live[selectorPath{current, s.Location}]) {
			sets[i].NonSet = "archived workflow control identical to live declaration"
		}
	}
}

// renderGateFeedbackSatisfy renders the selected arm in source order. Only
// the declared string sequences of a named gate belong to this contract.
func orderedGateFeedback(file string, doc *yaml.Node, sets []LiteralSet) {
	live, _ := path.Match(stockPacks+"*/guidance/gate-feedback/*.yaml", file)
	archive, _ := path.Match(stockPacks+"*/archive/*/*/guidance/gate-feedback/*.yaml", file)
	if !live && !archive {
		return
	}
	var gate struct {
		ID, Purpose string
		Satisfy     []string
		Auto        []string `yaml:"satisfy_auto"`
		Coordinator []string `yaml:"satisfy_coordinator"`
	}
	if err := doc.Decode(&gate); err != nil || gate.ID+".yaml" != path.Base(file) || strings.TrimSpace(gate.Purpose) == "" {
		return
	}
	for i, s := range sets {
		var steps []string
		switch s.Location {
		case "/satisfy":
			steps = gate.Satisfy
		case "/satisfy_auto":
			steps = gate.Auto
		case "/satisfy_coordinator":
			steps = gate.Coordinator
		}
		if len(steps) > 0 && slices.Equal(s.Members, invariants.SortedMembers(steps)) {
			sets[i].NonSet = "ordered gate feedback steps"
		}
	}
}
