// Command arch-lint finds structural defects the compiler accepts: code no
// shipped program reaches, forwarders, dropped fields, test-support imports and
// unreferenced commands and scripts.
//
//	arch-lint reach [flags] <main packages>   whole-program reachability, JSON
//	arch-lint vet [flags] <packages>           per-package analyzers, JSON
//	arch-lint refs -root <repo>               commands and scripts nothing references, JSON
package main

import (
	"fmt"
	"os"
	"runtime/debug"
)

const defaultGCPercent = 50

func configureGC() int {
	if _, ok := os.LookupEnv("GOGC"); ok {
		return -1
	}
	return debug.SetGCPercent(defaultGCPercent)
}

func main() {
	configureGC()
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: arch-lint reach|vet|refs ...")
		os.Exit(2)
	}
	cmd, args := os.Args[1], os.Args[2:]
	var err error
	switch cmd {
	case "reach":
		err = runReach(args, os.Stdout)
	case "vet":
		err = runVet(args, os.Stdout)
	case "refs":
		err = runRefs(args, os.Stdin, os.Stdout)
	default:
		err = fmt.Errorf("unknown subcommand %q", cmd)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "arch-lint:", err)
		os.Exit(2)
	}
}
