// Command promptcache-qualify judges a candidate's recorded host wire captures
// against base captures of the same cells.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/test/wiring/promptcache/qualify"
)

func main() {
	base := flag.String("base", "", "directory of base captures")
	candidate := flag.String("candidate", "", "directory of candidate captures")
	negative := flag.String("negative", "", "directory of captures that must be rejected, each replacing one candidate cell")
	out := flag.String("out", "", "optional path for the JSON report")
	flag.Parse()
	if *base == "" || *candidate == "" {
		fmt.Fprintln(os.Stderr, "usage: promptcache-qualify -base DIR -candidate DIR [-negative DIR] [-out FILE]")
		os.Exit(2)
	}
	rep, err := qualify.Run(*base, *candidate, *negative)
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
	printReport(os.Stdout, rep)
	if !rep.Passed {
		os.Exit(1)
	}
}

func printReport(w io.Writer, rep qualify.Report) {
	fmt.Fprintln(w, "CELL | BASE | CANDIDATE | RATIO | MAX WINDOW | FAILURES")
	for _, c := range rep.Cells {
		printCell(w, c)
	}
	for _, d := range []struct {
		name string
		d    qualify.Distribution
	}{
		{"base", rep.BaseEfficiency}, {"base same-session", *rep.BaseEfficiency.SameSession}, {"base cross-session", *rep.BaseEfficiency.CrossSession},
		{"candidate", rep.Efficiency}, {"candidate same-session", *rep.Efficiency.SameSession}, {"candidate cross-session", *rep.Efficiency.CrossSession},
	} {
		fmt.Fprintf(w, "\n%s placement efficiency over %d steps: min %.4f p01 %.4f p05 %.4f p10 %.4f median %.4f min by route %v\n",
			d.name, d.d.Steps, d.d.Min, d.d.P01, d.d.P05, d.d.P10, d.d.Median, d.d.ByRoute)
		for _, l := range d.d.Lowest {
			fmt.Fprintln(w, "  "+l)
		}
	}
	fmt.Fprintf(w, "\nsuite cost base %s candidate %s saving %s%% floor passed %v\n",
		rep.BaseTotal, rep.CandidateTotal, rep.SavingsPercent, rep.SuiteFloorPassed)
	for _, n := range rep.Negatives {
		fmt.Fprintf(w, "\nnegative %s rejected=%v\n", n.File, n.Rejected)
		printCell(w, n.Cell)
	}
	fmt.Fprintf(w, "\npassed=%v failures=%d\n", rep.Passed, len(rep.Failures))
	for _, f := range rep.Failures {
		fmt.Fprintf(w, "  [%s] %s\n", f.Check, f.Detail)
	}
}

func printCell(w io.Writer, c qualify.CellReport) {
	var details []string
	for _, f := range c.Failures {
		details = append(details, f.Detail)
	}
	fmt.Fprintf(w, "%s | %s | %s | %s | %.3f | %s\n",
		c.Cell, c.BaseCost, c.CandidateCost, c.CostRatio, c.MaxWindowUse, strings.Join(details, "; "))
}
