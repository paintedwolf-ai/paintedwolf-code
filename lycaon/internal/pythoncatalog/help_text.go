package pythoncatalog

import (
	"fmt"
	"sync"

	"github.com/lycaon/lycaon/config"
)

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
