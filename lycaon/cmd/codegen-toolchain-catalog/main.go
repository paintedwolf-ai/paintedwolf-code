// Command codegen-toolchain-catalog compiles internal/toolchain/catalog.yaml
// into internal/toolchain/catalog.generated.go, refusing an inconsistent
// declaration.
package main

import (
	"bytes"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

const (
	catalogSource = "internal/toolchain/catalog.yaml"
	catalogOutput = "internal/toolchain/catalog.generated.go"
)

func main() {
	root := flag.String("root", ".", "lycaon module root")
	check := flag.Bool("check", false, "exit 1 if the generated catalog is stale")
	flag.Parse()
	if err := run(*root, *check); err != nil {
		fmt.Fprintln(os.Stderr, "codegen-toolchain-catalog:", err)
		os.Exit(1)
	}
}

func run(root string, check bool) error {
	module := os.DirFS(root)
	source, err := fs.ReadFile(module, catalogSource)
	if err != nil {
		return err
	}
	entries, err := compile(source)
	if err != nil {
		return err
	}
	content, err := render(entries)
	if err != nil {
		return err
	}
	out := filepath.Join(root, catalogOutput)
	if !check {
		return os.WriteFile(out, content, 0o600)
	}
	existing, err := fs.ReadFile(module, catalogOutput)
	if err != nil || !bytes.Equal(existing, content) {
		return fmt.Errorf("%s is stale: run ./task codegen:toolchain-catalog", catalogOutput)
	}
	return nil
}
