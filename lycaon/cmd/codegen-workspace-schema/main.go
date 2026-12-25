// Command codegen-workspace-schema writes the workspace SQLite schema reference.
package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"

	"gopkg.in/yaml.v3"
)

// vocabulary is the part of a docs/openapi/vocab file the reference prints.
type vocabulary struct {
	Values []struct {
		ID      string `yaml:"id"`
		Comment string `yaml:"comment"`
	} `yaml:"values"`
}

func main() {
	root := flag.String("root", ".", "repository root")
	check := flag.Bool("check", false, "exit 1 if the committed reference is stale")
	flag.Parse()
	if err := run(*root, *check); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func run(root string, check bool) error {
	data, err := os.ReadFile(filepath.Join(root, "docs/openapi/vocab/UnresolvedCallReason.yaml")) // #nosec G304 -- repository path from flag
	if err != nil {
		return err
	}
	var reasons vocabulary
	if err := yaml.Unmarshal(data, &reasons); err != nil {
		return err
	}
	doc, err := reference(reasons)
	if err != nil {
		return err
	}
	out := filepath.Join(root, "lycaon/internal/howl/schema/README.md")
	if !check {
		return os.WriteFile(out, []byte(doc), 0o600) // #nosec G306 -- generated artifact
	}
	committed, err := os.ReadFile(out) // #nosec G304 -- repository path from flag
	if err != nil {
		return err
	}
	if string(committed) != doc {
		return fmt.Errorf("stale %s: run ./task codegen:workspace-schema", out)
	}
	return nil
}
