// Command codegen-reader-facts generates the prompts tables, and the fact lists in
// two skill references, from the bundled reader-fact and reader-free template
// catalogs. It imports only the catalog
// shapes, never the prompts package it writes, so it runs on a tree whose
// generated tables are stale or missing.
package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
)

func main() {
	root := flag.String("root", ".", "lycaon module root (contains config/)")
	check := flag.Bool("check", false, "exit 1 if a generated prompts table or fact list is stale")
	flag.Parse()

	moduleRoot, err := filepath.Abs(*root)
	if err != nil {
		fatal(err)
	}
	promptsDir := filepath.Join(moduleRoot, "internal", "prompts")
	if err := syncReaderFacts(moduleRoot, filepath.Join(promptsDir, "reader_facts.generated.go"), *check); err != nil {
		fatal(err)
	}
	if err := syncReaderFreeTemplates(moduleRoot, filepath.Join(promptsDir, "reader_free_templates.generated.go"), *check); err != nil {
		fatal(err)
	}
	skillsDir := filepath.Join(moduleRoot, "config", "packs", "painted-wolf", "platform", "skills")
	if err := syncReaderFactLists(moduleRoot, skillsDir, *check); err != nil {
		fatal(err)
	}
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, err)
	os.Exit(1)
}
