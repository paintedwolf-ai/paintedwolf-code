// Package fzfprogram runs the bundled fzf as a program of its own: the engine
// binary started with helperprocess.Fzf as its first argument.
package fzfprogram

import (
	"fmt"
	"os"

	fzfassets "github.com/junegunn/fzf"
	fzf "github.com/junegunn/fzf/src"

	"github.com/lycaon/lycaon/internal/helperprocess"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

func init() {
	if len(os.Args) > 1 && os.Args[1] == helperprocess.Fzf {
		os.Exit(run(os.Args[2:]))
	}
}

// Command returns the program and arguments that start fzf with args.
func Command(args []string) (string, []string, error) {
	self, err := os.Executable()
	if err != nil {
		return "", nil, fmt.Errorf("fzf executable: %w", err)
	}
	return self, append([]string{helperprocess.Fzf}, args...), nil
}

func run(args []string) int {
	opts, err := fzf.ParseOptions(true, args)
	if err != nil {
		return exitCode(fzf.ExitError, err)
	}
	switch {
	case opts.Bash:
		_, _ = fmt.Fprint(os.Stdout, fzfassets.BashScript())
	case opts.Zsh:
		_, _ = fmt.Fprint(os.Stdout, fzfassets.ZshScript())
	case opts.Fish:
		_, _ = fmt.Fprint(os.Stdout, fzfassets.FishScript())
	case opts.Nushell:
		_, _ = fmt.Fprint(os.Stdout, fzfassets.NushellScript())
	case opts.Help:
		_, _ = fmt.Fprintln(os.Stdout, catalogHelp())
	case opts.Version:
		_, _ = fmt.Fprintln(os.Stdout, fzf.HostVersion())
	default:
		return exitCode(fzf.Run(opts))
	}
	return fzf.ExitOk
}

func catalogHelp() string {
	catalog, err := toolcontract.LanguageV1()
	if err == nil {
		for _, command := range catalog.Commands {
			if command.Name == "fzf" {
				return command.Help()
			}
		}
	}
	return fzf.Usage
}

func exitCode(code int, err error) int {
	if code == fzf.ExitError && err != nil {
		fmt.Fprintln(os.Stderr, err.Error())
	}
	return code
}
