package main

import (
	"bytes"
	"errors"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/toolschema"
)

type waitCondition struct {
	Kind         string `yaml:"kind"`
	Label        string `yaml:"label"`
	ActivityOnly bool   `yaml:"activity_only"`
}

// programWaits words what a parked command waits for.
type programWaits struct {
	Job     string `yaml:"job"`
	Records string `yaml:"records"`
	Time    string `yaml:"time"`
}

func (p programWaits) validate() error {
	for _, label := range []string{p.Job, p.Records, p.Time} {
		if strings.TrimSpace(label) == "" {
			return errors.New("program_waits: job, records and time each need a text")
		}
	}
	return nil
}

func (p programWaits) renderGo(b *bytes.Buffer) {
	fmt.Fprintf(b, "const (\n\tprogramWaitJob = %q\n\tprogramWaitRecords = %q\n\tprogramWaitTime = %q\n)\n", p.Job, p.Records, p.Time)
}

// releasedWaitKinds are the conditions a stored call of the released wait tool
// can hold.
func releasedWaitKinds(kinds []toolschema.ConditionKind) []string {
	var out []string
	for _, kind := range kinds {
		if kind.Wait {
			out = append(out, kind.Name)
		}
	}
	return out
}

func validateWaitConditions(conditions []waitCondition, kinds []string) error {
	remaining := make(map[string]bool, len(kinds))
	for _, kind := range kinds {
		remaining[kind] = true
	}
	for _, row := range conditions {
		if !remaining[row.Kind] || strings.TrimSpace(row.Label) == "" {
			return fmt.Errorf("wait_conditions: unknown, duplicate or unlabelled condition %q", row.Kind)
		}
		delete(remaining, row.Kind)
	}
	for _, kind := range kinds {
		if remaining[kind] {
			return fmt.Errorf("wait_conditions: missing presentation for %q", kind)
		}
	}
	return nil
}

func renderWaitTS(b *bytes.Buffer, conditions []waitCondition) {
	b.WriteString("export const WAIT_CONDITION_LABELS = {\n")
	for _, row := range conditions {
		fmt.Fprintf(b, "  %s: %q,\n", tsKey(row.Kind), row.Label)
	}
	b.WriteString("} as const;\n")
	for _, name := range []string{"WAIT_CONDITION_PRIORITY", "WAIT_CHICKLET_PRIORITY"} {
		fmt.Fprintf(b, "export const %s = [\n", name)
		for _, row := range conditions {
			if name == "WAIT_CHICKLET_PRIORITY" && row.ActivityOnly {
				continue
			}
			fmt.Fprintf(b, "  %q,\n", row.Kind)
		}
		b.WriteString("] as const;\n")
	}
	b.WriteString("\n")
}

func renderWaitGo(b *bytes.Buffer, conditions []waitCondition) {
	b.WriteString("var waitConditionPriority = []string{\n")
	for _, row := range conditions {
		if !row.ActivityOnly {
			fmt.Fprintf(b, "%q,\n", row.Kind)
		}
	}
	b.WriteString("}\nvar waitConditionLabels = map[string]string{\n")
	for _, row := range conditions {
		if !row.ActivityOnly {
			fmt.Fprintf(b, "%q: %q,\n", row.Kind, row.Label)
		}
	}
	b.WriteString("}\n")
}
