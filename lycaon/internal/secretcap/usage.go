package secretcap

import (
	"fmt"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/config"
)

// UsageText holds the sentences that tell the model how to use a managed secret.
type UsageText struct {
	AnyTool string `yaml:"any_tool"`
	// Tools holds the sentence of each native tool that takes a secret.
	Tools          map[string]string `yaml:"tools"`
	ConnectedTools string            `yaml:"connected_tools"`
	Closing        string            `yaml:"closing"`
	NoTool         string            `yaml:"no_tool"`
}

var loadUsage = sync.OnceValue(func() UsageText {
	raw, err := config.Read(config.SecretUsage)
	if err != nil {
		panic(fmt.Errorf("read secret-usage.yaml: %w", err))
	}
	var text UsageText
	if err := config.DecodeYAML(raw, &text); err != nil {
		panic(fmt.Errorf("parse secret-usage.yaml: %w", err))
	}
	sentences := map[string]string{
		"any_tool": text.AnyTool, "connected_tools": text.ConnectedTools, "closing": text.Closing, "no_tool": text.NoTool,
	}
	for tool, sentence := range text.Tools {
		sentences["tools."+tool] = sentence
	}
	for key, sentence := range sentences {
		if strings.TrimSpace(sentence) == "" {
			panic(fmt.Errorf("secret-usage.yaml declares no %s", key))
		}
	}
	return text
})

// UsageAnywhere tells how to use the secret where the offered tools are not known.
func UsageAnywhere(variable string) string {
	return withVariable(loadUsage().AnyTool, variable)
}

// UsageIn tells how to use the secret in the offered native tools, and in
// connected tools when connected holds.
func UsageIn(variable string, offered []string, connected bool) string {
	text := loadUsage()
	var sentences []string
	for _, tool := range offered {
		if sentence, ok := text.Tools[tool]; ok {
			sentences = append(sentences, sentence)
		}
	}
	if connected {
		sentences = append(sentences, text.ConnectedTools)
	}
	if len(sentences) == 0 {
		return text.NoTool
	}
	return withVariable(strings.Join(append(sentences, text.Closing), " "), variable)
}

func withVariable(text, variable string) string {
	return strings.ReplaceAll(text, "{variable}", variable)
}
