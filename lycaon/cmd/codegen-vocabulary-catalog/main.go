// Command codegen-vocabulary-catalog regenerates the committed workflow
// vocabulary catalog snapshot at schemas/workflow_vocabulary.json and the
// denied workflow term table of internal/vocabulary.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/lycaon/lycaon/internal/vocabulary"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fatal(err)
	}
}

func run(args []string) error {
	flags := flag.NewFlagSet("codegen-vocabulary-catalog", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	out := flags.String("out", "", "output path for schemas/workflow_vocabulary.json")
	denialsPath := flags.String("denials", "", "path to internal/vocabulary/denied_terms.yaml")
	retirementsPath := flags.String("retirements", "", "path to schemas/agent-public-retirements.json")
	outDenials := flags.String("out-denials-go", "", "output path for denied_terms.generated.go")
	check := flags.Bool("check", false, "exit 1 if any output is stale")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *out == "" || *denialsPath == "" || *retirementsPath == "" || *outDenials == "" {
		return fmt.Errorf("--out, --denials, --retirements and --out-denials-go are required")
	}
	catalog, err := loadDenials(*denialsPath)
	if err != nil {
		return err
	}
	retired, err := loadRetiredWorkflowTerms(*retirementsPath)
	if err != nil {
		return err
	}
	denials, err := renderDenials(catalog, retired)
	if err != nil {
		return err
	}
	outputs := []struct{ path, body string }{{*out, render()}, {*outDenials, denials}}
	for _, output := range outputs {
		if *check {
			// #nosec G304 -- output paths are explicit command inputs.
			current, err := os.ReadFile(output.path)
			if err != nil || string(current) != output.body {
				return fmt.Errorf("%s is stale — run ./task codegen:vocabulary-catalog", output.path)
			}
			continue
		}
		if err := os.WriteFile(output.path, []byte(output.body), 0o600); err != nil {
			return err
		}
	}
	return nil
}

func render() string {
	doc := map[string]any{
		"$schema": "./workflow_vocabulary.schema.json",
		"entries": vocabulary.ExportCatalog(),
	}
	b, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		fatal(err)
	}
	return string(b) + "\n"
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, err)
	os.Exit(1)
}
