// Command codegen-website-sdk projects the engine extension vocabularies and
// paintedwolf-www's data/sdk.overlay.yaml into its data/sdk.yaml.
package main

import (
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/website"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	flags := flag.NewFlagSet("codegen-website-sdk", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	root := flags.String("root", ".", "lycaon module root (contains config/)")
	overlay := flags.String("overlay", "", "path to data/sdk.overlay.yaml")
	out := flags.String("out", "", "output path for data/sdk.yaml")
	check := flags.Bool("check", false, "fail if the output is stale")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *overlay == "" || *out == "" {
		return fmt.Errorf("--overlay and --out are required")
	}
	absRoot, err := filepath.Abs(*root)
	if err != nil {
		return err
	}
	body, err := website.RenderSDKYAML(absRoot, *overlay)
	if err != nil {
		return err
	}
	return website.Emit(*out, body, *check)
}
