package conditions

import (
	"fmt"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/blueprintfile"
	"github.com/lycaon/lycaon/internal/pongoplain"
)

// PlanFieldValue is one member of a plan field's closed vocabulary.
type PlanFieldValue struct {
	ID string `yaml:"id"`
	// OpensResearch reports whether this value leaves the research phase work to do.
	OpensResearch bool `yaml:"opens_research"`
	// ChooseWhen completes the sentence that tells the agent when to write this value.
	ChooseWhen string `yaml:"choose_when"`
}

// PlanField is a structured field a plan blueprint declares in frontmatter.
type PlanField struct {
	Key    string           `yaml:"key"`
	Values []PlanFieldValue `yaml:"values"`
	prompt string
}

// ValueIDs returns the declared vocabulary in catalogue order.
func (f PlanField) ValueIDs() []string {
	out := make([]string, 0, len(f.Values))
	for _, v := range f.Values {
		out = append(out, v.ID)
	}
	return out
}

// Prompt names the field and its values the way the agent must write them.
func (f PlanField) Prompt() string { return f.prompt }

// Lookup resolves a written value by normalized equality: trimmed and lowercased,
// nothing else. A value outside the vocabulary is an unanswered field, not a near
// miss to interpret.
func (f PlanField) Lookup(written string) (PlanFieldValue, bool) {
	written = strings.ToLower(strings.TrimSpace(written))
	if written == "" {
		return PlanFieldValue{}, false
	}
	for _, v := range f.Values {
		if strings.ToLower(strings.TrimSpace(v.ID)) == written {
			return v, true
		}
	}
	return PlanFieldValue{}, false
}

// ResearchDepthFieldKey is the field whose declared value decides whether the
// research phase has anything to do.
const ResearchDepthFieldKey = "research_depth"

type planFieldsFile struct {
	Labels struct {
		Title string `yaml:"title"`
		Field string `yaml:"field"`
	} `yaml:"labels"`
	Fields []PlanField `yaml:"fields"`
}

var loadPlanFields = sync.OnceValues(readPlanFields)

func readPlanFields() (planFieldsFile, error) {
	var file planFieldsFile
	data, err := config.Read(config.PlanBlueprintFields)
	if err != nil {
		return file, fmt.Errorf("read plan blueprint fields: %w", err)
	}
	if err := config.DecodeYAML(data, &file); err != nil {
		return file, fmt.Errorf("parse plan blueprint fields: %w", err)
	}
	if strings.TrimSpace(file.Labels.Title) == "" {
		return file, fmt.Errorf("plan blueprint fields need a title label")
	}
	label, err := pongoplain.Compile(file.Labels.Field)
	if err != nil {
		return file, fmt.Errorf("plan blueprint field label: %w", err)
	}
	for i := range file.Fields {
		f := &file.Fields[i]
		if strings.TrimSpace(f.Key) == "" {
			return file, fmt.Errorf("plan blueprint field needs a key")
		}
		if len(f.Values) == 0 {
			return file, fmt.Errorf("plan blueprint field %q declares no values", f.Key)
		}
		for _, v := range f.Values {
			if strings.TrimSpace(v.ID) == "" || strings.TrimSpace(v.ChooseWhen) == "" {
				return file, fmt.Errorf("plan blueprint field %q has a value without an id or choose_when", f.Key)
			}
		}
		if f.prompt, err = pongoplain.ExecuteDetached(label, map[string]any{"key": f.Key, "values": f.ValueIDs()}); err != nil {
			return file, fmt.Errorf("plan blueprint field %q label: %w", f.Key, err)
		}
	}
	return file, nil
}

// PlanStubTitleLabel names the declared title the way the agent must write it.
func PlanStubTitleLabel() string {
	file, _ := loadPlanFields()
	return file.Labels.Title
}

// PlanBlueprintFields returns the declared fields a plan stub must carry, and the
// load error when the catalogue is unreadable.
func PlanBlueprintFields() ([]PlanField, error) {
	file, err := loadPlanFields()
	return append([]PlanField(nil), file.Fields...), err
}

// PlanBlueprintField returns the declared field for key.
func PlanBlueprintField(key string) (PlanField, bool) {
	file, err := loadPlanFields()
	if err != nil {
		return PlanField{}, false
	}
	for _, f := range file.Fields {
		if f.Key == key {
			return f, true
		}
	}
	return PlanField{}, false
}

// PlanFieldDeclared returns the vocabulary member a blueprint's frontmatter names
// for key. It reads the YAML fence only, so no wording in the body reaches a gate.
func PlanFieldDeclared(text, key string) (PlanFieldValue, bool) {
	field, ok := PlanBlueprintField(key)
	if !ok {
		return PlanFieldValue{}, false
	}
	meta, _ := blueprintfile.SplitMarkdownFrontmatter(text)
	raw, present := meta[key]
	if !present || raw == nil {
		return PlanFieldValue{}, false
	}
	return field.Lookup(fmt.Sprint(raw))
}
