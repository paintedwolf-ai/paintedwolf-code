package vocabsets

import (
	"fmt"
	"net/url"
	"path"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/paintedwolf-ai/snib"
	"gopkg.in/yaml.v3"
)

const stockPacks = "lycaon/config/packs/painted-wolf/"
const (
	platformTools  = stockPacks + "platform/tools/"
	verdictMembers = stockPacks + "platform/host/verdict-members.yaml"
)
const securityHost = stockPacks + "security/host/"
const detectorRules = securityHost + "detection-packs/"

// A verdict and a worker report are different outer records. Both
// assessments must use the fields the worker report actually requires.
func assessmentFields(r *invariants.Run, sets []LiteralSet) {
	var doc struct {
		Components struct {
			Schemas map[string]struct {
				Required []string `yaml:"required"`
			} `yaml:"schemas"`
		} `yaml:"components"`
	}
	if err := yaml.Unmarshal(r.Bytes("docs/openapi/components/schemas/worker.yaml"), &doc); err != nil {
		r.Fatalf("assessment fields: %v", err)
	}
	want := invariants.SortedMembers(doc.Components.Schemas["CoverageAssessment"].Required)
	for i := range sets {
		s := &sets[i]
		if s.File == platformTools+"schemas/complete_leg.yaml" && s.Location == "/schema/properties/coverage_review/properties/assessments/items/required" ||
			s.File == verdictMembers && s.Location == "/members/coverage_review/properties/assessments/items/required" {
			if slices.Equal(s.Members, want) {
				s.NonSet = "required wire assessment fields"
			}
		}
	}
}

// A profile may restrict the offered conditions further. Recognize only
// complete schema projections and the complete snapshot-independent subset.
// Any other choice remains visible for review, including new restrictions.
func conditionProfiles(r *invariants.Run, sets []LiteralSet) {
	var kinds = map[string]bool{}
	for _, tool := range []string{"wait", "watch"} {
		var doc struct {
			Kinds map[string]struct {
				Snapshot bool `yaml:"coordinator_snapshot"`
			} `yaml:"x-paintedwolf-condition-kinds"`
		}
		if err := yaml.Unmarshal(r.Bytes(platformTools+"schemas/"+tool+".yaml"), &doc); err != nil {
			r.Fatalf("condition kinds: %v", err)
		}
		for id, spec := range doc.Kinds {
			kinds[id] = spec.Snapshot
		}
	}
	for _, tool := range []string{"wait", "watch"} {
		var full, independent []string
		for _, s := range sets {
			if s.File == platformTools+"schemas/"+tool+".yaml" && s.Location == "/schema/properties/conditions/items/properties/kind/enum" {
				full = s.Members
			}
		}
		for _, id := range full {
			snapshot, ok := kinds[id]
			if !ok {
				independent = nil
				break
			}
			if !snapshot {
				independent = append(independent, id)
			}
		}
		if len(independent) == 0 {
			continue
		}
		for i := range sets {
			s := &sets[i]
			profile, _ := path.Match(stockPacks+"*/tools/profiles/*.yaml", s.File)
			if !profile || s.Location != "/"+tool+"_conditions" {
				continue
			}
			want := independent
			if s.File == platformTools+"profiles/coordinator.yaml" {
				want = full
			}
			if slices.Equal(s.Members, want) {
				s.NonSet = "declared condition projection by snapshot reach"
			}
		}
	}
}

// Only root citations and rule annotations carry metadata. The same strings
// in a Sigma selection are operands, including nested selections.
func detectorMetadata(s LiteralSet) bool {
	rule, _ := path.Match(detectorRules+"*/rules/*.yml", s.File)
	if !rule {
		return false
	}
	switch s.Location {
	case "/references":
		for _, value := range s.Members {
			u, err := url.ParseRequestURI(value)
			if err != nil || u.Host == "" || u.Scheme != "https" {
				return false
			}
		}
	case "/tags":
		for _, value := range s.Members {
			if !strings.HasPrefix(value, "attack.") && !strings.HasPrefix(value, "lycaon.effect.") {
				return false
			}
		}
	default:
		return false
	}
	return true
}

type selectorPath struct{ file, key string }

// Both delete rules recognize managed clusters at the same command-line
// operand. The transfer detector consumes exactly the target scopes its
// structured action mapping can emit.
func detectionPairs(r *invariants.Run, sets []LiteralSet) []setIssue {
	const semantics = securityHost + "detection-action-semantics.yaml"
	var doc struct {
		Mappings []struct {
			ID string `yaml:"id"`
		} `yaml:"mappings"`
	}
	if err := yaml.Unmarshal(r.Bytes(semantics), &doc); err != nil {
		r.Fatalf("transfer semantics: %v", err)
	}
	index := slices.IndexFunc(doc.Mappings, func(m struct {
		ID string `yaml:"id"`
	}) bool {
		return m.ID == "structured-ownership-transfer"
	})
	const managed = "/detection/selection_managed_endpoint/CommandLine|contains"
	const cluster = detectorRules + "search-cluster/rules/"
	var issues []setIssue
	for _, pair := range [][2]selectorPath{
		{{cluster + "cluster-wipe.yml", managed}, {cluster + "index-delete.yml", managed}},
		{{semantics, fmt.Sprintf("/mappings/%d/target_scopes", index)}, {detectorRules + "structured-action-outcomes/rules/ownership-transfer.yml", "/detection/selection_scope/TargetScope"}},
	} {
		var first, second *LiteralSet
		for i := range sets {
			s := &sets[i]
			switch (selectorPath{s.File, s.Location}) {
			case pair[0]:
				first = s
			case pair[1]:
				second = s
			}
		}
		if first == nil || second == nil || !slices.Equal(first.Members, second.Members) {
			site := snib.InputSite{File: pair[0].file, Key: pair[0].key}
			if first != nil {
				site.Line = first.Line
			}
			issues = append(issues, setIssue{site, fmt.Sprintf("missing or inconsistent detection selectors %v", pair)})
			continue
		}
		first.NonSet = "verified related detection selectors"
		second.NonSet = first.NonSet
	}
	return issues
}
