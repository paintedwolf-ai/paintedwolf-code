package forbiddencalls

import (
	"fmt"
	"slices"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/paintedwolf-ai/snib"
)

const signalLintConfig = "lycaon/.golangci.yml"

var processSignals = []invariants.Invariant{{
	Name:  "raw-process-signals-stay-in-platform-adapters",
	Claim: "Platform adapters isolate raw process signals so portable callers retain platform semantics.",
	Anchors: []invariants.Anchor{
		invariants.Package("internal/osprocess"),
		invariants.File(signalLintConfig),
	},
	Exempt: rawSignalAdapters,
	Check: func(r *invariants.Run) {
		checkSignalLintConfig(r)
		targets := []invariants.Identity{
			{Pkg: "syscall", Name: "Kill"},
			{Pkg: "golang.org/x/sys/unix", Name: "Kill"},
			{Pkg: "golang.org/x/sys/unix", Name: "Killpg"},
			{Pkg: "golang.org/x/sys/unix", Name: "PidfdSendSignal"},
			{Pkg: "os", Name: "FindProcess"},
		}
		for _, f := range r.GoFiles(invariants.Production, "internal", "cmd") {
			r.RefsTo(f, f.Syntax(), func(ref invariants.Reference) {
				key := f.Site(ref.Pos)
				for _, adapter := range rawSignalAdapters {
					if invariants.Under(f, adapter.Key) {
						key = adapter.Key
						break
					}
				}
				r.ReportAt(ref.Pos, invariants.ID{Call: "check", Finding: "violation", Key: key}, "raw %s outside a process adapter; use osprocess", ref.Object)
			}, targets...)
		}
	},
}}

var rawSignalAdapters = []invariants.Exemption{
	{Call: "check", Finding: "violation", Key: "internal/exec/internal/procsignal", Reason: "sends the signals of internal/exec, the one package that can import it"},
	{Call: "check", Finding: "violation", Key: "internal/osprocess", Reason: "owns typed process identity and signaling"},
	{Call: "check", Finding: "violation", Key: "internal/hostprocess", Reason: "owns platform process handles"},
	{Call: "check", Finding: "violation", Key: "internal/launchguard", Reason: "owns raw launch guardian process handles"},
	{Call: "check", Finding: "violation", Key: "internal/confine/linuxsandbox", Reason: "owns namespace relay and target handles"},
	{Call: "check", Finding: "violation", Key: "internal/exec/supervisor_linux.go", Reason: "process supervisor mirrors the child's exit signal"},
	{Call: "check", Finding: "violation", Key: "internal/exec/relay_linux.go", Reason: "process supervisor relays signals to its child"},
	{Call: "check", Finding: "violation", Key: "cmd/opengrep-conformance/process_unix.go", Reason: "signals the session of the evaluation it started and has not reaped"},
}

func checkSignalLintConfig(r *invariants.Run) {
	var config struct {
		Linters struct {
			Enable   []string
			Settings struct {
				Forbidigo struct {
					Forbid []struct{ Pattern string }
				}
			}
		}
	}
	doc := invariants.YAML(r, signalLintConfig)
	if err := doc.Node.Decode(&config); err != nil {
		r.Fatal(fmt.Errorf("decode %s: %w", signalLintConfig, err))
	}
	if !slices.Contains(config.Linters.Enable, "forbidigo") {
		r.ReportInput(snib.InputSite{File: doc.File, Line: doc.Node.Line, Key: "forbidigo"}, invariants.ID{Call: "check", Finding: "violation", Key: "forbidigo"}, "%s must enable forbidigo", signalLintConfig)
	}
	for _, pattern := range []string{
		`^syscall\.Kill$`,
		`^(golang\.org/x/sys/)?unix\.(Kill|Killpg|PidfdSendSignal)$`,
		`^os\.FindProcess$`,
	} {
		if !slices.ContainsFunc(config.Linters.Settings.Forbidigo.Forbid, func(rule struct{ Pattern string }) bool {
			return rule.Pattern == pattern
		}) {
			r.ReportInput(snib.InputSite{File: doc.File, Line: doc.Node.Line, Key: pattern}, invariants.ID{Call: "check", Finding: "violation", Key: pattern}, "%s is missing forbidigo pattern %q", signalLintConfig, pattern)
		}
	}
}
