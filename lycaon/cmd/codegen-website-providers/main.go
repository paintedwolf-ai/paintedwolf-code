// Command codegen-website-providers merges the bundled provider catalog with
// paintedwolf-www's data/providers.overlay.yaml into its data/providers.yaml.
package main

import (
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/lycaon/lycaon/internal/website"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	flags := flag.NewFlagSet("codegen-website-providers", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	overlay := flags.String("overlay", "", "path to data/providers.overlay.yaml")
	out := flags.String("out", "", "output path for data/providers.yaml")
	check := flags.Bool("check", false, "fail if the output is stale")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *overlay == "" || *out == "" {
		return fmt.Errorf("--overlay and --out are required")
	}
	body, err := website.RenderProvidersYAML(*overlay)
	if err != nil {
		return err
	}
	return website.Emit(*out, body, *check)
}
