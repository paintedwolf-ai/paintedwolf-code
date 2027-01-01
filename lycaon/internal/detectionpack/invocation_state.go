package detectionpack

import (
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/toolcontract"
)

// shellStateCommands change the directory or environment of later stages.
var shellStateCommands = map[string]struct{}{
	"cd": {}, "pushd": {}, "popd": {}, "export": {}, "unset": {}, "source": {}, ".": {},
	"eval": {}, "declare": {}, "typeset": {}, "readonly": {}, "alias": {},
}

// environmentKeepingWrappers start a program with the environment they were given.
var environmentKeepingWrappers = map[string]struct{}{
	"env": {}, "command": {}, "exec": {}, "nohup": {}, "time": {}, "nice": {},
}

func changesDirectoryOnly(cmd string) bool {
	stages := resolveStages(cmd)
	return len(stages) > 0 && !slices.ContainsFunc(stages, func(stage resolvedStage) bool {
		_, navigates := navigationImages[stage.image]
		return !navigates
	})
}

// stateBefore describes what the earlier stages of an invocation leave for the
// first stage that runs a given program.
type stateBefore struct {
	dir string
	// dirKnown and envKnown are false once a stage may have changed them in a way
	// the text does not settle.
	dirKnown, envKnown bool
	// onlyNavigates is false once a stage ran that may have changed files.
	onlyNavigates bool
}

func stateBeforeProgram(tool string, args map[string]any, projectDir string, runs func(resolvedStage) bool) stateBefore {
	state := stateBefore{dir: commandBaseDir(args, projectDir), envKnown: true, onlyNavigates: true}
	state.dirKnown = state.dir != ""
	if contract, ok := toolcontract.Lookup(strings.TrimSpace(tool)); ok && contract.KeystrokeArg != "" {
		// A terminal keeps whatever its earlier commands left.
		return stateBefore{}
	}
	reached := false
	for _, tokens := range splitStages(strings.Join(strings.Fields(CommandTextForTool(tool, args)), " ")) {
		stage := resolveOneStage(tokens)
		if len(stage.argv) == 0 {
			// Assignments alone change variables that are already exported.
			state.envKnown = false
			continue
		}
		if stage.image == "cd" && len(stage.argv) == 2 && !reached {
			dir, ok := resolveTargetPath(stage.argv[1], state.dir)
			state.dir, state.dirKnown = dir, state.dirKnown && ok
			continue
		}
		if slices.ContainsFunc(tokens, func(token string) bool {
			_, changes := shellStateCommands[strings.TrimLeft(token, "({")]
			return changes
		}) {
			state.dirKnown, state.envKnown = false, false
		}
		if runs(stage) {
			reached = true
		} else if !reached {
			state.onlyNavigates = false
		}
	}
	if !reached {
		// The program runs inside a script that the stages do not show.
		return stateBefore{}
	}
	return state
}

// commandEnvironment returns the variables a single stage starts with. known is
// false when a wrapper may replace them.
func commandEnvironment(cmd string, args map[string]any) (env map[string]string, known bool) {
	env = argEnvironment(args)
	stages := splitStages(strings.Join(strings.Fields(cmd), " "))
	if len(stages) != 1 {
		return env, false
	}
	program := resolveOneStage(stages[0]).argv
	for _, token := range stages[0][:max(0, len(stages[0])-len(program))] {
		token = stripQuotes(token)
		if name, value, ok := strings.Cut(token, "="); ok && isEnvAssignment(token) {
			env[name] = stripQuotes(value)
			continue
		}
		if _, keeps := environmentKeepingWrappers[token]; !keeps {
			return env, false
		}
	}
	return env, true
}

func argEnvironment(args map[string]any) map[string]string {
	out := map[string]string{}
	switch env := args["env"].(type) {
	case map[string]any:
		for name, value := range env {
			if text, ok := value.(string); ok {
				out[name] = strings.TrimSpace(text)
			}
		}
	case map[string]string:
		for name, value := range env {
			out[name] = strings.TrimSpace(value)
		}
	}
	// An installed stage records the actual environment as parallel arrays.
	names, _ := args["environment_names"].([]string)
	values, _ := args["environment_values"].([]string)
	for i := min(len(names), len(values)) - 1; i >= 0; i-- {
		out[names[i]] = strings.TrimSpace(values[i])
	}
	return out
}

// resolveEnvironmentEndpointReach classifies the endpoint a program takes from
// its environment.
func resolveEnvironmentEndpointReach(declared []environmentEndpoint, tool, cmd string, args map[string]any, roots []string) (string, bool) {
	stages := resolveStages(cmd)
	if len(stages) != 1 {
		return "", false
	}
	program := stages[0]
	env, known := commandEnvironment(cmd, args)
	if !known || !stateBeforeProgram(tool, args, "", func(stage resolvedStage) bool { return stage.image == program.image }).envKnown {
		return "", false
	}
	for _, endpoint := range declared {
		if !slices.Contains(endpoint.Programs, program.image) {
			continue
		}
		if disabled := env[endpoint.DisabledBy]; disabled != "" && !strings.EqualFold(disabled, "false") {
			continue
		}
		values := environmentEndpointValues(endpoint, program, env)
		if len(values) == 0 {
			continue
		}
		for i, value := range values {
			if value != "" && !strings.Contains(value, "://") {
				values[i] = "http://" + value
			}
		}
		return destinationsReach(values, roots), true
	}
	return "", false
}

// environmentEndpointValues returns the values that may apply: the called
// service's own, or else the general one with those of services the command's
// name does not rule out.
func environmentEndpointValues(endpoint environmentEndpoint, program resolvedStage, env map[string]string) []string {
	general := env[endpoint.Variable]
	if !endpoint.PerService {
		if general == "" {
			return nil
		}
		return []string{general}
	}
	service := ""
	if positionals := awsCommandPositionals(program.argv[1:]); len(positionals) > 0 {
		service = serviceKey(positionals[0])
	}
	var matching, others []string
	for name, value := range env {
		suffix, ok := strings.CutPrefix(name, endpoint.Variable+"_")
		if !ok || value == "" {
			continue
		}
		if service != "" && serviceKey(suffix) == service {
			matching = append(matching, value)
			continue
		}
		others = append(others, value)
	}
	if len(matching) > 0 {
		return matching
	}
	if general == "" && len(others) == 0 {
		return nil
	}
	// Without a general endpoint, the empty value stands for the public service.
	return append(others, general)
}

// serviceKey compares a command's service name with a variable's suffix.
func serviceKey(name string) string {
	key := strings.NewReplacer("_", "", "-", "").Replace(strings.ToLower(name))
	if key == "s3api" {
		return "s3"
	}
	return key
}
