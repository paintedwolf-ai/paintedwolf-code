package command

import (
	"fmt"
	"maps"
	"slices"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// Session commands need live jobs or program state to run. The same tables
// supply their names at startup and bind their implementations at entry.
var sessionBuiltins = map[string]func(*SessionJobs, toolcontract.CommandSpecification, commandprogram.Clock) commandprogram.OperationDispatcher{
	"jobs": func(jobs *SessionJobs, spec toolcontract.CommandSpecification, _ commandprogram.Clock) commandprogram.OperationDispatcher {
		return listJobsBuiltin(jobs, spec)
	},
	"ps": func(jobs *SessionJobs, spec toolcontract.CommandSpecification, _ commandprogram.Clock) commandprogram.OperationDispatcher {
		return psBuiltin(jobs, spec)
	},
	"wait": func(jobs *SessionJobs, _ toolcontract.CommandSpecification, _ commandprogram.Clock) commandprogram.OperationDispatcher {
		return waitBuiltin(jobs)
	},
	"timeout": func(_ *SessionJobs, spec toolcontract.CommandSpecification, clock commandprogram.Clock) commandprogram.OperationDispatcher {
		return timeoutBuiltin(spec, clock)
	},
}

var sessionNatives = map[string]func(*programRun, listenerInspection, toolcontract.CommandSpecification) NativeOperation{
	"kill": func(_ *programRun, listeners listenerInspection, spec toolcontract.CommandSpecification) NativeOperation {
		return killOperation(listeners.jobs, spec)
	},
	"lsof": func(_ *programRun, listeners listenerInspection, spec toolcontract.CommandSpecification) NativeOperation {
		return listeners.operation(spec)
	},
	"pgrep": func(_ *programRun, listeners listenerInspection, spec toolcontract.CommandSpecification) NativeOperation {
		return pgrepOperation(listeners.jobs, spec)
	},
	"pkill": func(_ *programRun, listeners listenerInspection, spec toolcontract.CommandSpecification) NativeOperation {
		return pkillOperation(listeners.jobs, spec)
	},
	"sleep": func(_ *programRun, _ listenerInspection, spec toolcontract.CommandSpecification) NativeOperation {
		return sleepOperation(spec)
	},
	"pytest": func(run *programRun, _ listenerInspection, spec toolcontract.CommandSpecification) NativeOperation {
		return pytestNativeOperation(spec, run.pythonRunner, run)
	},
	"markdown-it": func(run *programRun, _ listenerInspection, spec toolcontract.CommandSpecification) NativeOperation {
		return markdownItNativeOperation(spec, run.pythonRunner)
	},
	"nohup": func(_ *programRun, _ listenerInspection, spec toolcontract.CommandSpecification) NativeOperation {
		return nohupOperation(spec)
	},
}

func duplicateCommand(name string) error {
	return fmt.Errorf("command %q is already registered", name)
}

// CheckCommandFamilies checks dispatch names before the host accepts programs.
// Several commands may use the same structured tool for admission.
func CheckCommandFamilies(families ...[]string) error {
	index, err := compiledCommandIndex()
	if err != nil {
		return err
	}
	families = append(families, slices.Collect(maps.Keys(sessionBuiltins)), slices.Collect(maps.Keys(sessionNatives)))
	taken := make(map[string]bool)
	for _, family := range families {
		for _, name := range family {
			spec, ok := index[name]
			if !ok || spec.Name != name {
				return fmt.Errorf("command %q has no primary catalog entry", name)
			}
			if taken[name] || commandprogram.EvaluatorBuiltin(name) || spec.PathFrame != "" || spec.ProgramSelector {
				return duplicateCommand(name)
			}
			taken[name] = true
		}
	}
	return nil
}
