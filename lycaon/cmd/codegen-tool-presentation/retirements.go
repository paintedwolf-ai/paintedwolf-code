package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/pkg/api"
)

// toolRetirement is one tools entry in schemas/agent-public-retirements.json:
// a successor name list or a content contract reference.
type toolRetirement struct {
	Successors      []string
	ContentContract string
}

func (r *toolRetirement) UnmarshalJSON(raw []byte) error {
	trimmed := bytes.TrimSpace(raw)
	switch {
	case bytes.HasPrefix(trimmed, []byte("[")):
		return json.Unmarshal(trimmed, &r.Successors)
	case bytes.HasPrefix(trimmed, []byte("{")):
		var ref struct {
			ContentContract string `json:"content_contract"`
		}
		if err := json.Unmarshal(trimmed, &ref); err != nil {
			return err
		}
		r.ContentContract = ref.ContentContract
		return nil
	}
	return fmt.Errorf("retirement successor must be a name list or a content contract object")
}

func defaultRetirementsPath(root string) string {
	return filepath.Join(root, "..", "schemas", "agent-public-retirements.json")
}

func loadToolRetirements(path string) (map[string]toolRetirement, error) {
	raw, err := os.ReadFile(path) // #nosec G304 -- path from Taskfile
	if err != nil {
		return nil, fmt.Errorf("read retirements: %w", err)
	}
	var doc struct {
		Vocabularies struct {
			Tools map[string]toolRetirement `json:"tools"`
		} `json:"vocabularies"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("decode retirements: %w", err)
	}
	for name, retirement := range doc.Vocabularies.Tools {
		if len(retirement.Successors) == 0 && retirement.ContentContract == "" {
			return nil, fmt.Errorf("retired tool %s records no successor", name)
		}
	}
	return doc.Vocabularies.Tools, nil
}

// ownsRetiredEntry reports whether a retired tool needs its own entry: it has
// no successor tool, or its first successor is a form tool, whose entry
// presents the program rather than what the old call did.
func (c Config) ownsRetiredEntry(retirement toolRetirement) bool {
	return len(retirement.Successors) == 0 ||
		c.Tools[retirement.Successors[0]].ProgramActivity == ProgramActivityForm
}

// RetiredSuccessors maps each retired tool that its first successor presents
// to that successor. Live tools that also appear in the retirement catalog keep
// their own entries and are excluded.
func (c Config) RetiredSuccessors(retirements map[string]toolRetirement) map[string]string {
	out := map[string]string{}
	for name, retirement := range retirements {
		if _, live := c.Tools[name]; live {
			continue
		}
		if c.ownsRetiredEntry(retirement) {
			continue
		}
		out[name] = retirement.Successors[0]
	}
	return out
}

func (c Config) validateRetirements(retirements map[string]toolRetirement) []string {
	var problems []string
	for _, name := range sortedKeys(retirements) {
		if _, live := c.Tools[name]; live {
			continue
		}
		retirement := retirements[name]
		if len(retirement.Successors) > 0 {
			first := retirement.Successors[0]
			if _, ok := c.Tools[first]; !ok {
				problems = append(problems, fmt.Sprintf(
					"retired tool %q: first successor %q has no tools entry", name, first))
			}
		}
		_, declared := c.RetiredTools[name]
		switch owns := c.ownsRetiredEntry(retirement); {
		case declared && !owns:
			problems = append(problems, fmt.Sprintf(
				"retired_tools: %q has successor %q and must resolve through retirements, not declare its own entry", name, retirement.Successors[0]))
		case owns && !declared:
			problems = append(problems, fmt.Sprintf(
				"retired tool %q has no successor that presents it and requires a retired_tools entry", name))
		}
	}
	for _, name := range sortedKeys(c.RetiredTools) {
		if _, live := c.Tools[name]; live {
			problems = append(problems, fmt.Sprintf("retired_tools: %q is a live tool", name))
			continue
		}
		retirement, retired := retirements[name]
		if !retired {
			problems = append(problems, fmt.Sprintf(
				"retired_tools: %q is not listed in schemas/agent-public-retirements.json", name))
			continue
		}
		if !c.ownsRetiredEntry(retirement) {
			continue
		}
		entry := c.RetiredTools[name]
		problems = append(problems, validateBaseEntry("retired_tools "+name, entry)...)
		if entry.ProgramActivity != "" && !validProgramActivity[entry.ProgramActivity] {
			problems = append(problems, fmt.Sprintf("retired_tools %s: unknown program_activity %q", name, entry.ProgramActivity))
		}
		if entry.PathEntry != "" && !slices.Contains(api.AllNavigationEntryKindValues(), entry.PathEntry) {
			problems = append(problems, fmt.Sprintf("retired_tools %s: unknown path_entry %q", name, entry.PathEntry))
		}
	}
	return problems
}

func validateBaseEntry(label string, entry Entry) []string {
	var problems []string
	kind := entry.Kind
	if kind == "" {
		kind = KindGeneric
	}
	if !validKind[kind] {
		problems = append(problems, fmt.Sprintf("%s: unknown kind %q", label, kind))
	}
	switch {
	case strings.TrimSpace(entry.Label) == "":
		problems = append(problems, fmt.Sprintf("%s: label is required", label))
	case entry.Label != strings.TrimSpace(entry.Label):
		problems = append(problems, fmt.Sprintf("%s: label %q has surrounding whitespace", label, entry.Label))
	}
	if entry.RunningLabel != "" && strings.TrimSpace(entry.RunningLabel) == "" {
		problems = append(problems, fmt.Sprintf("%s: blank running_label", label))
	}
	if entry.Activity.Headline == "" {
		problems = append(problems, fmt.Sprintf("%s: activity.headline is required", label))
	} else if entry.Activity.Headline != strings.TrimSpace(entry.Activity.Headline) {
		problems = append(problems, fmt.Sprintf(
			"%s: activity.headline %q has surrounding whitespace", label, entry.Activity.Headline))
	}
	if _, ok := activitySalienceWeights[entry.Activity.Salience]; !ok {
		problems = append(problems, fmt.Sprintf(
			"%s: unknown activity.salience %q", label, entry.Activity.Salience))
	}
	if _, known := activityRoleTiers[entry.Activity.Role]; entry.Activity.Role != "" && !known {
		problems = append(problems, fmt.Sprintf(
			"%s: unknown activity.role %q", label, entry.Activity.Role))
	}
	return problems
}

func sortedMapKeys[K ~string, V any](m map[K]V) []K {
	out := make([]K, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}
