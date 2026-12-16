// Command promptcache-qualify judges a candidate's recorded host wire captures
// against base captures of the same cells.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/test/wiring/promptcache/qualify"
)

func main() {
	base := flag.String("base", "", "directory of base captures")
	candidate := flag.String("candidate", "", "directory of candidate captures")
	negative := flag.String("negative", "", "directory of negative captures, each replacing one candidate cell")
	out := flag.String("out", "", "optional path for the JSON report")
	slack := flag.String("efficiency-slack", "", "fraction of ideal reuse a step may miss; empty reports only")
	flag.Parse()
	if *base == "" || *candidate == "" {
		fmt.Fprintln(os.Stderr, "usage: promptcache-qualify -base DIR -candidate DIR [-negative DIR] [-out FILE]")
		os.Exit(2)
	}
	opts := qualify.Options{CellCostLimit: big.NewRat(105, 100)}
	if *slack != "" {
		r, ok := new(big.Rat).SetString(*slack)
		if !ok || r.Sign() < 0 || r.Cmp(big.NewRat(1, 1)) >= 0 {
			fmt.Fprintf(os.Stderr, "invalid -efficiency-slack %q\n", *slack)
			os.Exit(2)
		}
		opts.EfficiencySlack = r
	}
	rep, err := qualify.Run(*base, *candidate, *negative, opts)
	if err != nil {
		fmt.Fprintln(os.Stderr, "promptcache-qualify:", err)
		os.Exit(2)
	}
	if *out != "" {
		raw, err := json.MarshalIndent(rep, "", "  ")
		if err == nil {
			err = os.MkdirAll(filepath.Dir(*out), 0o755)
		}
		if err == nil {
			err = os.WriteFile(*out, append(raw, '\n'), 0o600)
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, "promptcache-qualify: write report:", err)
			os.Exit(2)
		}
	}
	printReport(rep)
	if !rep.Passed {
		os.Exit(1)
	}
}

func printReport(rep qualify.Report) {
	fmt.Println("CELL | BASE | CANDIDATE | RATIO | MAX WINDOW | NOTICE STEPS | FAILURES")
	for _, c := range rep.Cells {
		printCell(c)
	}
	for _, d := range []struct {
		name string
		d    qualify.Distribution
	}{
		{"base", rep.BaseEfficiency}, {"base same-session", *rep.BaseEfficiency.SameSession}, {"base cross-session", *rep.BaseEfficiency.CrossSession},
		{"candidate", rep.Efficiency}, {"candidate same-session", *rep.Efficiency.SameSession}, {"candidate cross-session", *rep.Efficiency.CrossSession},
	} {
		fmt.Printf("\n%s placement efficiency over %d steps: min %.4f p01 %.4f p05 %.4f p10 %.4f median %.4f min by route %v\n",
			d.name, d.d.Steps, d.d.Min, d.d.P01, d.d.P05, d.d.P10, d.d.Median, d.d.ByRoute)
		for _, l := range d.d.Lowest {
			fmt.Println("  " + l)
		}
	}
	fmt.Printf("\nsuite cost base %s candidate %s saving %s%% floor passed %v\n",
		rep.BaseTotal, rep.CandidateTotal, rep.SavingsPercent, rep.SuiteFloorPassed)
	for _, n := range rep.Negatives {
		fmt.Printf("\nnegative %s rejected=%v\n", n.File, n.Rejected)
		printCell(n.Cell)
	}
	fmt.Printf("\npassed=%v failures=%d\n", rep.Passed, len(rep.Failures))
	for _, f := range rep.Failures {
		fmt.Println("  " + f)
	}
}

func printCell(c qualify.CellReport) {
	var steps []string
	for s, n := range c.Completions.NoticeSteps {
		steps = append(steps, fmt.Sprintf("%d:%d", s, n))
	}
	sort.Strings(steps)
	fmt.Printf("%s | %s | %s | %s | %.3f | %s once=%v one_per_send=%v | %s\n",
		c.Cell, c.BaseCost, c.CandidateCost, c.CostRatio, c.MaxWindowUse,
		strings.Join(steps, ","), c.Completions.ExactlyOnce, c.Completions.OnePerSend,
		strings.Join(c.Failures, "; "))
}
