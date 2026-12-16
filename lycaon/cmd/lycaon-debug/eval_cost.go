package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"

	"github.com/lycaon/lycaon/internal/eval/episode"
)

func runEvalCost(args []string) error {
	flags := flag.NewFlagSet("eval cost", flag.ContinueOnError)
	ledger := flags.String("ledger", "", "closed application ledger")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *ledger == "" || flags.NArg() != 0 {
		return fmt.Errorf("eval cost requires --ledger")
	}
	result, err := episode.ReadCost(context.Background(), *ledger)
	if err != nil {
		return err
	}
	return json.NewEncoder(os.Stdout).Encode(result)
}
