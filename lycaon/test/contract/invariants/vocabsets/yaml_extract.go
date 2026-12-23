package vocabsets

import (
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/oarcopy"
	"github.com/lycaon/lycaon/internal/usernotice"
	"github.com/lycaon/lycaon/test/contract/invariants"
	"gopkg.in/yaml.v3"
)

func extractYAMLSets(r *invariants.Run) []LiteralSet {
	files := r.Tree("lycaon/config", ".yaml", ".yml")
	r.Expect(len(files), "YAML files under lycaon/config")
	dependencies := dependencyReads(r)
	validateNativeSelections(r)
	var out []LiteralSet
	for _, f := range files {
		rel := "lycaon/config/" + f.Rel
		var doc yaml.Node
		if err := yaml.Unmarshal(f.Bytes(), &doc); err != nil {
			r.Fatalf("parse %s: %v", rel, err)
		}
		first := len(out)
		walkYAMLNode(&doc, rel, "", "", &out)
		bindCatalogSelections(r, rel, &doc, out[first:])
		orderedGateFeedback(rel, &doc, out[first:])
	}
	noticeTemplates(r, out)
	assessmentFields(r, out)
	conditionProfiles(r, out)
	for i, set := range out {
		if detectorMetadata(set) {
			out[i].NonSet = "rule provenance or annotation"
		}
		if set.Location == "/requires_facts" && dependencies.proved[set.File] {
			out[i].NonSet = "compiler-checked policy reads"
		}
	}
	return out
}

func walkYAMLNode(node *yaml.Node, rel, parentKey, location string, out *[]LiteralSet) {
	if node == nil {
		return
	}
	if node.Kind == yaml.MappingNode {
		for i := 0; i+1 < len(node.Content); i += 2 {
			key := node.Content[i].Value
			walkYAMLNode(node.Content[i+1], rel, key, invariants.YAMLChild(location, key), out)
		}
		return
	}
	if node.Kind == yaml.SequenceNode && len(node.Content) >= 2 {
		raw := make([]string, 0, len(node.Content))
		allStrings := true
		for _, child := range node.Content {
			if child.Kind != yaml.ScalarNode || child.Tag != "!!str" {
				allStrings = false
				break
			}
			raw = append(raw, child.Value)
		}
		if allStrings {
			members := invariants.SortedMembers(raw)
			if len(members) >= 2 {
				*out = append(*out, LiteralSet{
					File:     rel,
					Location: location,
					Domain:   yamlBinding(node, parentKey),
					NonSet:   yamlOrder(rel, location),
					Line:     node.Line,
					Lang:     "yaml",
					Shape:    "sequence",
					Members:  members,
				})
			}
		}
	}
	for i, child := range node.Content {
		loc := location
		if node.Kind == yaml.SequenceNode {
			loc += fmt.Sprintf("/%d", i)
		}
		walkYAMLNode(child, rel, "", loc, out)
	}
}

// Only schema markers supplied by the vocabulary generator identify a
// domain. A matching list elsewhere remains an independent candidate.
func yamlBinding(node *yaml.Node, key string) string {
	if key != "enum" {
		return ""
	}
	name, found := strings.CutPrefix(strings.TrimSpace(strings.TrimPrefix(node.LineComment, "#")), "codegen:")
	if !found {
		return ""
	}
	return strings.TrimSpace(name)
}

var stepWords = regexp.MustCompile(`^/steps/[0-9]+(/or/[0-9]+)*/(program|probe)$`)

// A scenario writes a call fact as its argument vector, or as a list of them.
var scenarioCall = regexp.MustCompile(`^/x-paintedwolf-scenarios/[0-9]+/vars/([a-z_]+)(?:/[0-9]+)?$`)

// NextStep.Program and Probe are rendered word by word and dispatched in
// order. A key with the same spelling in another schema is not evidence.
func yamlOrder(rel, location string) string {
	if m := scenarioCall.FindStringSubmatch(location); len(m) > 1 && oarcopy.IsExecutable(m[1]) {
		return "ordered words of an example call"
	}
	match, _ := path.Match("lycaon/config/packs/*/*/host/next-steps/*.yaml", rel)
	if match && stepWords.MatchString(location) {
		return "native step words"
	}
	return ""
}

// The production loader validates rendered actions for every scenario and
// host context. Only treat a sequence as a template when varying the
// actual host context changes the ordered output. Static choices stay visible.
func noticeTemplates(r *invariants.Run, sets []LiteralSet) {
	const notices = stockPacks + "platform/host/user-notices/"
	cfg, err := usernotice.LoadNoticeDir(r.Path(notices))
	r.Must(err)
	for i, s := range sets {
		if s.Location != "/actions" || path.Dir(s.File)+"/" != notices {
			continue
		}
		code := strings.TrimSuffix(path.Base(s.File), path.Ext(s.File))
		entry, ok := cfg.UserNotices[code]
		if !ok || !slices.Equal(s.Members, invariants.SortedMembers(entry.Actions)) {
			continue
		}
		actions := func(progress string) []string {
			return usernotice.RenderCopy(entry, map[string]any{usernotice.ContextTurnProgress: progress}).Actions
		}
		if !slices.Equal(actions(usernotice.TurnProgressNone), actions(usernotice.TurnProgressMade)) {
			sets[i].NonSet = "validated conditional notice actions"
		}
	}
}
