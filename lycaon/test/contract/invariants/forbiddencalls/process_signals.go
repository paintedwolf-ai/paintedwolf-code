package forbiddencalls

import (
	"fmt"
	"slices"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"gopkg.in/yaml.v3"
)

const signalLintConfig = "lycaon/.golangci.yml"

var processSignals = []invariants.Invariant{{
	Name: "raw-process-signals-stay-in-platform-adapters",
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
				if !exemptAdapter(r, f, rawSignalAdapters) {
					r.ReportAt(ref.Pos, "raw %s outside a process adapter; use osprocess", ref.Object)
				}
			}, targets...)
		}
	},
}, {
	Name:    "only-osprocess-says-that-a-process-has-ended",
	Anchors: []invariants.Anchor{invariants.Package("internal/osprocess")},
	Exempt:  processErrorAdapters,
	Check: func(r *invariants.Run) {
		targets := []invariants.Identity{
			{Pkg: "syscall", Name: "ESRCH"},
			{Pkg: "golang.org/x/sys/unix", Name: "ESRCH"},
		}
		for _, f := range r.GoFiles(invariants.Production, "internal", "cmd") {
			r.RefsTo(f, f.Syntax(), func(ref invariants.Reference) {
				if !exemptAdapter(r, f, processErrorAdapters) {
					r.ReportAt(ref.Pos, "%s read as the end of a process; ask osprocess, which answers os.ErrProcessDone only on proof", ref.Object)
				}
			}, targets...)
		}
	},
}}

var processErrorAdapters = []invariants.Exemption{
	{Key: "internal/osprocess", Reason: "decides from the kernel's answers whether a process has ended"},
	{Key: "internal/launchguard", Reason: "holds a pidfd, for which the kernel's answer is about that one process"},
	{Key: "internal/confine/linuxsandbox", Reason: "answers system calls and scans the namespace it created"},
}

var rawSignalAdapters = []invariants.Exemption{
	{Key: "internal/osprocess", Reason: "owns typed process identity and signaling"},
	{Key: "internal/hostprocess", Reason: "owns platform process handles"},
	{Key: "internal/launchguard", Reason: "owns raw launch guardian process handles"},
	{Key: "internal/confine/linuxsandbox", Reason: "owns namespace relay and target handles"},
	{Key: "internal/exec/supervisor_linux.go", Reason: "process supervisor mirrors the child's exit signal"},
	{Key: "internal/exec/supervisor_tree_linux.go", Reason: "process supervisor signals identified descendants"},
	{Key: "internal/exec/relay_linux.go", Reason: "process supervisor relays signals to its child"},
}

func exemptAdapter(r *invariants.Run, f *invariants.GoFile, adapters []invariants.Exemption) bool {
	for _, adapter := range adapters {
		if invariants.Under(f, adapter.Key) {
			return r.Exempt(adapter.Key)
		}
	}
	return false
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
	if err := yaml.Unmarshal(r.Bytes(signalLintConfig), &config); err != nil {
		r.Fatal(fmt.Errorf("decode %s: %w", signalLintConfig, err))
	}
	if !slices.Contains(config.Linters.Enable, "forbidigo") {
		r.Report("%s must enable forbidigo", signalLintConfig)
	}
	for _, pattern := range []string{
		`^syscall\.Kill$`,
		`^(golang\.org/x/sys/)?unix\.(Kill|Killpg|PidfdSendSignal)$`,
		`^os\.FindProcess$`,
	} {
		if !slices.ContainsFunc(config.Linters.Settings.Forbidigo.Forbid, func(rule struct{ Pattern string }) bool {
			return rule.Pattern == pattern
		}) {
			r.Report("%s is missing forbidigo pattern %q", signalLintConfig, pattern)
		}
	}
}
