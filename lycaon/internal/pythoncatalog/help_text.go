package pythoncatalog

import (
	"fmt"
	"strings"
	"sync"

	"github.com/flosch/pongo2/v6"
	"gopkg.in/yaml.v3"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/pongoplain"
)

// helpPage is one page of help as a template over host facts.
type helpPage struct{ template *pongo2.Template }

func (p *helpPage) UnmarshalYAML(node *yaml.Node) error {
	if node.ShortTag() != "!!str" || strings.TrimSpace(node.Value) == "" {
		return fmt.Errorf("line %d: a help page needs text", node.Line)
	}
	template, err := pongoplain.Compile(node.Value)
	if err != nil {
		return fmt.Errorf("line %d: %w", node.Line, err)
	}
	p.template = template
	return nil
}

func (p helpPage) render(facts map[string]any) string {
	text, err := pongoplain.ExecuteDetached(p.template, facts)
	if err != nil {
		panic(fmt.Errorf("python help page: %w", err))
	}
	return text
}

// helpText is the text about packages that the pack declares.
type helpText struct {
	guidance distributionGuidance
	examples []CapabilityExample
}

var cachedHelpText struct {
	sync.Mutex
	loaded     bool
	generation uint64
	value      helpText
	err        error
}

// loadHelpText reads the pack once per configuration source.
func loadHelpText() (helpText, error) {
	generation := config.SourceGeneration()
	cachedHelpText.Lock()
	defer cachedHelpText.Unlock()
	if !cachedHelpText.loaded || cachedHelpText.generation != generation {
		cachedHelpText.value, cachedHelpText.err = readHelpText()
		cachedHelpText.generation = generation
		cachedHelpText.loaded = true
	}
	return cachedHelpText.value, cachedHelpText.err
}

func readHelpText() (helpText, error) {
	raw, err := config.Read(config.PythonGuidance)
	if err != nil {
		return helpText{}, fmt.Errorf("read distribution guidance: %w", err)
	}
	guidance, err := parseDistributionGuidance(raw)
	if err != nil {
		return helpText{}, err
	}
	raw, err = config.Read(config.PythonExamples)
	if err != nil {
		return helpText{}, fmt.Errorf("read python examples: %w", err)
	}
	examples, err := parseExamples(raw)
	if err != nil {
		return helpText{}, err
	}
	return helpText{guidance: guidance, examples: examples}, nil
}

// mustHelpText returns the bundled text. The package tests validate it, so a
// load failure is a build defect.
func mustHelpText() helpText {
	text, err := loadHelpText()
	if err != nil {
		panic(err)
	}
	return text
}
