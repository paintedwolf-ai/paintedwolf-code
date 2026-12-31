package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/releasecontract"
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
			Tools json.RawMessage `json:"tools"`
		} `json:"vocabularies"`
	}
	if err := releasecontract.DecodeUniqueJSON(raw, &doc); err != nil {
		return nil, fmt.Errorf("decode retirements: %w", err)
	}
	tools, err := decodeUniqueToolRetirements(doc.Vocabularies.Tools)
	if err != nil {
		return nil, fmt.Errorf("decode retirements: %w", err)
	}
	for name, retirement := range tools {
		if len(retirement.Successors) == 0 && retirement.ContentContract == "" {
			return nil, fmt.Errorf("retired tool %s records no successor", name)
		}
	}
	return tools, nil
}

func decodeUniqueToolRetirements(raw json.RawMessage) (map[string]toolRetirement, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, nil
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	if delim, ok := tok.(json.Delim); !ok || delim != '{' {
		return nil, fmt.Errorf("vocabularies.tools must be a JSON object")
	}
	out := map[string]toolRetirement{}
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		name, ok := keyTok.(string)
		if !ok {
			return nil, fmt.Errorf("vocabularies.tools key must be a string")
		}
		if _, dup := out[name]; dup {
			return nil, fmt.Errorf("duplicate retired tool %q", name)
		}
		var retirement toolRetirement
		if err := dec.Decode(&retirement); err != nil {
			return nil, err
		}
		out[name] = retirement
	}
	if _, err := dec.Token(); err != nil {
		return nil, err
	}
	return out, nil
}

// RetiredSuccessors maps each retired tool to the successor that presents its
// saved calls. A tool with an entry of its own, live or retired, is excluded.
func (c Config) RetiredSuccessors(retirements map[string]toolRetirement) map[string]string {
	out := map[string]string{}
	for name, retirement := range retirements {
		if _, live := c.Tools[name]; live {
			continue
		}
		if _, declared := c.RetiredTools[name]; declared || len(retirement.Successors) == 0 {
			continue
		}
		out[name] = retirement.Successors[0]
	}
	return out
}

// validateRetirements lets a retired tool that a program tool replaced declare
// its own entry, because "Run command" does not say what its saved calls did.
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
			_, declared := c.RetiredTools[name]
			if declared && c.Tools[first].ProgramActivity != ProgramActivityForm {
				problems = append(problems, fmt.Sprintf(
					"retired_tools: %q has successor %q and must resolve through retirements, not declare its own entry", name, first))
			}
			continue
		}
		if _, declared := c.RetiredTools[name]; !declared {
			problems = append(problems, fmt.Sprintf(
				"retired tool %q has no successor tool and requires a retired_tools entry", name))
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
		if len(retirement.Successors) > 0 && c.Tools[retirement.Successors[0]].ProgramActivity != ProgramActivityForm {
			continue
		}
		problems = append(problems, validateBaseEntry("retired_tools "+name, c.RetiredTools[name])...)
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
	if entry.ProgramActivity != "" && !validProgramActivity[entry.ProgramActivity] {
		problems = append(problems, fmt.Sprintf(
			"%s: unknown program_activity %q", label, entry.ProgramActivity))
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
