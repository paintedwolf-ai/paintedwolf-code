package invocation

import (
	"fmt"
	"maps"
	"path"
	"slices"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/nativemanifest"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/pkg/api"
)

// Phase is the typed fold and headline key; group is its display name.
// process marks an external process launch so folding, subjects, and row
// targets never compare display labels.
type activityRule struct {
	role, group, label string
	subject            nativemanifest.ActivitySubject
	phase              api.CommandActivityPhase
	headlineTier       int
	process            bool
	// database marks a step on one of the host's databases, whose label says what
	// it did.
	database bool
}

func ruleOf(entry nativemanifest.ActivityEntry) activityRule {
	subject, _ := entry.SubjectFormat()
	return activityRule{
		role:         entry.RowRole(),
		group:        entry.Group,
		label:        entry.Label,
		phase:        entry.Phase,
		headlineTier: entry.HeadlineTier,
		subject:      subject,
		process:      entry.Process,
	}
}

var backgroundOperation = toolcontract.ProgramConstructOperation(toolcontract.ConstructBackground)

// activityDeclarations are the activity entries the command language catalog
// declares per command and native-operations.yaml per operation, with the
// entries of retired forms, the operations' owners and the declared fact
// presentations.
type activityDeclarations struct {
	commands   map[string][]nativemanifest.ActivityEntry
	operations map[string][]nativemanifest.ActivityEntry
	owners     map[string]string
	defaults   map[string]nativemanifest.ActivityEntry
}

var loadActivityDeclarations = sync.OnceValues(func() (activityDeclarations, error) {
	catalog, err := toolcontract.ReadOnlyLanguageV1()
	if err != nil {
		return activityDeclarations{}, err
	}
	manifest, err := nativemanifest.Load()
	if err != nil {
		return activityDeclarations{}, err
	}
	if err := manifest.ValidateCommandActivity(manifest.KnownTool); err != nil {
		return activityDeclarations{}, err
	}
	retired := manifest.CommandActivity.Retired
	out := activityDeclarations{commands: map[string][]nativemanifest.ActivityEntry{}, operations: maps.Clone(manifest.CommandActivity.Operations), owners: maps.Clone(manifest.Owner), defaults: manifest.CommandActivity.Defaults}
	for _, spec := range catalog.Commands {
		for _, name := range append([]string{spec.Name}, spec.Aliases...) {
			if _, history := retired.Commands[name]; history {
				return activityDeclarations{}, fmt.Errorf("activity of live command %q is declared as retired", name)
			}
			if len(spec.Activity) > 0 {
				out.commands[name] = spec.Activity
			}
		}
	}
	maps.Copy(out.commands, retired.Commands)
	for operation, history := range retired.Operations {
		out.operations[operation] = history.Entries
		if history.Owner != "" {
			out.owners[operation] = history.Owner
		}
	}
	for operation := range out.operations {
		if _, declared := out.commands[operation]; declared {
			return activityDeclarations{}, fmt.Errorf("activity of %q is declared by both the command catalog and the operation manifest", operation)
		}
	}
	return out, nil
})

// activityEntries returns the entries presenting the execution: its
// operation's, followed by its native command's, when the receipt's owner is
// the operation's owner or, with no owner recorded, no catalog command
// presents it; else its native command's, else the command its operation
// names.
func activityEntries(declared activityDeclarations, input activityInput) []nativemanifest.ActivityEntry {
	receipt := input.receipt
	if entries, ok := declared.operations[input.operation]; ok {
		command, presented := declared.commands[receipt.NativeCommand]
		if (receipt.Owner != "" && receipt.Owner == declared.owners[input.operation]) || (receipt.Owner == "" && !presented) {
			return slices.Concat(entries, command)
		}
	}
	if receipt.NativeCommand != "" {
		return declared.commands[receipt.NativeCommand]
	}
	return declared.commands[input.operation]
}

// activityPresentationWith applies the declared entries in their stages, then
// the declared presentation of the execution's typed effect facts.
func activityPresentationWith(declared activityDeclarations, input activityInput) activityRule {
	defaults := declared.defaults
	switch {
	case input.step != nil:
		return *input.step
	case input.operation == backgroundOperation:
		return ruleOf(defaults[nativemanifest.ActivityDefaultBackgroundJob])
	case toolcontract.IsProgramConstructOperation(input.operation):
		return ruleOf(defaults[nativemanifest.ActivityDefaultConstruct])
	}
	receipt := input.receipt
	readOnly := receipt.Lifecycle == nativemanifest.LifecycleReadOnly || hasActivityClass(receipt, toolcontract.CommandReadOnly)
	mutation := hasActivityClass(receipt, toolcontract.CommandMutation)
	reads := len(activityPaths(input.arguments).Reads) > 0
	entries := activityEntries(declared, input)
	match := func(stage func(string) bool) (activityRule, bool) {
		for _, entry := range entries {
			if stage(entry.When) && (!entry.NeedsReads || reads) && (!entry.Standalone || !input.pipeline) {
				return ruleOf(entry), true
			}
		}
		return activityRule{}, false
	}
	if rule, ok := match(func(when string) bool {
		return when == nativemanifest.ActivityAlways || (when == nativemanifest.ActivityReadOnly && readOnly) || (when == nativemanifest.ActivityNotReadOnly && !readOnly)
	}); ok {
		return rule
	}
	if mutation {
		if rule, ok := match(func(when string) bool { return when == nativemanifest.ActivityMutation }); ok {
			return rule
		}
		rule := ruleOf(defaults[nativemanifest.ActivityDefaultMutation])
		if len(activityPaths(input.arguments).Writes) == 0 {
			// A producer whose only mutation is its redirect supports the write that names the file.
			rule.role = nativemanifest.ActivityRoleSupport
		}
		return rule
	}
	if hasActivityClass(receipt, toolcontract.CommandNetworkEgress) {
		return ruleOf(defaults[nativemanifest.ActivityDefaultNetwork])
	}
	if rule, ok := match(func(when string) bool { return when == nativemanifest.ActivityOtherwise }); ok {
		return rule
	}
	switch {
	case readOnly && reads:
		return ruleOf(defaults[nativemanifest.ActivityDefaultRead])
	case readOnly:
		rule := ruleOf(defaults[nativemanifest.ActivityDefaultFilter])
		if input.pipeline || !reads {
			rule.role = nativemanifest.ActivityRoleSupport
		}
		return rule
	}
	return ruleOf(defaults[nativemanifest.ActivityDefaultRun])
}

// Steps read as actions: label with subject when the operation has one.
func activityStepLabel(g activityGroup) string {
	rule := g.rule
	if subject := activitySubjectForRule(g.input, rule); subject != "" {
		return boundedActivityText(rule.label + " · " + subject)
	}
	if command := g.input.receipt.Command; command != "" {
		return boundedActivityText(command)
	}
	return rule.label
}

func hasActivityClass(receipt api.CommandExecutionReceipt, class toolcontract.CommandEffectClass) bool {
	return slices.Contains(receipt.EffectClasses, string(class))
}

func stringArgument(arguments map[string]any, name string) string {
	value, _ := arguments[name].(string)
	return value
}

func activityPaths(arguments map[string]any) toolcontract.CommandPaths {
	paths, _ := toolcontract.CommandPathsFrom(arguments)
	if len(paths.Reads) == 0 {
		if path := stringArgument(arguments, "path"); path != "" {
			paths.Reads = []string{path}
		}
	}
	return paths
}

func activitySubjectForRule(input activityInput, rule activityRule) string {
	if input.operation == backgroundOperation {
		return ""
	}
	if format := rule.subject; format.Argument != "" {
		value := stringArgument(input.arguments, format.Argument)
		if value == "" && format.Fallback != "" {
			value = stringArgument(input.arguments, format.Fallback)
		}
		paths := pathSummary(activityPaths(input.arguments).Reads)
		switch {
		case paths != "" && value != "":
			return boundedActivityText(paths + format.Separator + value)
		case paths != "":
			return boundedActivityText(paths)
		case value != "":
			return boundedActivityText(value)
		}
	}
	if query := stringArgument(input.arguments, "query"); query != "" {
		return boundedActivityText(query)
	}
	if pattern := stringArgument(input.arguments, "pattern"); pattern != "" {
		return boundedActivityText(pattern)
	}
	if url := stringArgument(input.arguments, "url"); url != "" {
		return boundedActivityText(url)
	}
	if message := stringArgument(input.arguments, "message"); message != "" {
		return boundedActivityText(message)
	}
	if rule.process {
		if command := stringArgument(input.arguments, "command"); command != "" {
			return boundedActivityText(command)
		}
	}
	targets := activityPaths(input.arguments)
	for _, paths := range [][]string{targets.Writes, targets.Reads} {
		if len(paths) > 0 {
			return boundedActivityText(pathSummary(paths))
		}
	}
	return boundedActivityText(input.receipt.Command)
}

// pathSummary names one path, or the first of many.
func pathSummary(paths []string) string {
	if len(paths) == 0 {
		return ""
	}
	if len(paths) == 1 {
		return paths[0]
	}
	return fmt.Sprintf("%s · multiple paths", paths[0])
}

func boundedActivityText(value string) string {
	const maximum = 256
	runes := []rune(value)
	if len(runes) > maximum {
		return string(runes[:maximum]) + "…"
	}
	return value
}

// activityProcessTarget returns the screened one-line command for an external
// process or background launch, shortening a leading unquoted executable path
// to its last element without parsing the command text.
func activityProcessTarget(input activityInput) string {
	command := stringArgument(input.arguments, "command")
	if command == "" {
		command = input.receipt.Command
	}
	command = oneLineActivityText(command)
	if command == "" {
		return ""
	}
	if executable := stringArgument(input.arguments, "executable"); executable != "" {
		if shortened, ok := shortenExecutablePrefix(command, executable); ok {
			command = shortened
		}
	}
	return boundedActivityText(command)
}

// oneLineActivityText puts command text on one line by replacing line breaks
// and tabs with a single space while preserving ordinary interior spaces.
func oneLineActivityText(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(value))
	inBreak := false
	for _, r := range value {
		if r == '\r' || r == '\n' || r == '\t' {
			if !inBreak {
				b.WriteByte(' ')
				inBreak = true
			}
			continue
		}
		inBreak = false
		b.WriteRune(r)
	}
	return b.String()
}

func shortenExecutablePrefix(command, executable string) (string, bool) {
	if !strings.ContainsAny(executable, "/\\") {
		return "", false
	}
	rest, ok := strings.CutPrefix(command, executable)
	if !ok || (rest != "" && rest[0] != ' ') {
		return "", false
	}
	base := path.Base(strings.ReplaceAll(executable, "\\", "/"))
	if base == "" || base == "." || base == ".." || base == "/" {
		return "", false
	}
	return base + rest, true
}
