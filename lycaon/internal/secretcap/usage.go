package secretcap

import (
	"fmt"
	"reflect"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/config"
)

// UsageText holds the sentences that tell the model how to use a managed secret.
type UsageText struct {
	AnyTool           string `yaml:"any_tool"`
	AnyToolNoVariable string `yaml:"any_tool_no_variable"`
	Programs          string `yaml:"programs"`
	TerminalOpen      string `yaml:"terminal_open"`
	TerminalSend      string `yaml:"terminal_send"`
	Arguments         string `yaml:"arguments"`
	Fallback          string `yaml:"fallback"`
	Closing           string `yaml:"closing"`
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
	fields := reflect.ValueOf(text)
	for i := range fields.NumField() {
		if strings.TrimSpace(fields.Field(i).String()) == "" {
			panic(fmt.Errorf("secret-usage.yaml declares no %s", fields.Type().Field(i).Tag.Get("yaml")))
		}
	}
	return text
})

// Usage returns the sentences with variable and tools filled in.
func Usage(variable string, tools []string) UsageText {
	text := loadUsage()
	fill := strings.NewReplacer("{variable}", variable, "{tools}", strings.Join(tools, " and ")).Replace
	fields := reflect.ValueOf(&text).Elem()
	for i := range fields.NumField() {
		fields.Field(i).SetString(fill(fields.Field(i).String()))
	}
	return text
}
