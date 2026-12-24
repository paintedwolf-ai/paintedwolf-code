package packageexec

import (
	"fmt"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/pkgregistry"
)

// dependencyWork is one tool's launches that restore or build what a project
// already names.
type dependencyWork struct {
	Executable        string     `yaml:"executable"`
	Registries        []string   `yaml:"registries"`
	Verbs             [][]string `yaml:"verbs"`
	WithoutVerb       bool       `yaml:"without_verb"`
	Goals             bool       `yaml:"goals"`
	OperandSuffix     string     `yaml:"operand_suffix"`
	LeadingValueFlags []string   `yaml:"leading_value_flags"`
	LeadingSwitches   []string   `yaml:"leading_switches"`
}

func compileDependencyWork(entries []dependencyWork, registries *pkgregistry.Catalog) (map[string][]dependencyWork, error) {
	out := map[string][]dependencyWork{}
	for i, w := range entries {
		if w.Executable == "" || len(w.Registries) == 0 || (len(w.Verbs) == 0) != w.Goals {
			return nil, fmt.Errorf("package execution catalog: dependency work %d needs an executable, registries, and either verbs or goals", i)
		}
		if slices.ContainsFunc(w.Verbs, func(verb []string) bool { return len(verb) == 0 }) {
			return nil, fmt.Errorf("package execution catalog: dependency work of %s has an empty verb", w.Executable)
		}
		for _, id := range w.Registries {
			if _, ok := registries.ByID(id); !ok {
				return nil, fmt.Errorf("package execution catalog: dependency work of %s names unknown registry %q", w.Executable, id)
			}
		}
		out[w.Executable] = append(out[w.Executable], w)
	}
	return out, nil
}

// afterLeadingOptions drops the options a tool takes before its subcommand. An
// unknown one leaves args unchanged, because it could swallow the next word.
func (c *catalog) afterLeadingOptions(executable string, args []string) []string {
	for _, w := range c.work[executable] {
		if rest, ok := w.afterLeadingOptions(args); ok {
			return rest
		}
	}
	return args
}

func (w dependencyWork) afterLeadingOptions(args []string) ([]string, bool) {
	for len(args) > 0 && strings.HasPrefix(args[0], "-") && !w.startsVerb(args[0]) {
		key, _, inline := strings.Cut(args[0], "=")
		switch {
		case slices.Contains(w.LeadingSwitches, args[0]):
			args = args[1:]
		case slices.Contains(w.LeadingValueFlags, key) && inline:
			args = args[1:]
		case slices.Contains(w.LeadingValueFlags, key) && len(args) > 1:
			args = args[2:]
		default:
			return nil, false
		}
	}
	return args, true
}

func (w dependencyWork) startsVerb(arg string) bool {
	return slices.ContainsFunc(w.Verbs, func(verb []string) bool { return verb[0] == arg })
}

func (w dependencyWork) matches(args []string) bool {
	if w.Goals {
		return true
	}
	if w.WithoutVerb && onlyOptions(args) {
		return true
	}
	args, ok := w.afterLeadingOptions(args)
	if !ok {
		return false
	}
	if w.WithoutVerb && onlyOptions(args) {
		return true
	}
	for _, verb := range w.Verbs {
		if len(args) < len(verb) || !slices.Equal(args[:len(verb)], verb) {
			continue
		}
		rest := args[len(verb):]
		if w.OperandSuffix == "" || (len(rest) > 0 && !strings.HasPrefix(rest[0], "-") && strings.HasSuffix(rest[0], w.OperandSuffix)) {
			return true
		}
	}
	return false
}

func onlyOptions(args []string) bool {
	return !slices.ContainsFunc(args, func(arg string) bool { return !strings.HasPrefix(arg, "-") })
}

// explainedRegistries returns the registries this launch reaches as the
// project's own dependency work. Every stage has to be such work; one that is
// not could download anything under the same launch.
func (c *catalog) explainedRegistries(stages []exec.Stage, depth int) ([]string, bool) {
	if depth > 4 || len(stages) == 0 {
		return nil, false
	}
	var out []string
	for _, stage := range stages {
		found, ok := c.explainedStage(stage, depth)
		if !ok {
			return nil, false
		}
		out = append(out, found...)
	}
	return out, true
}

func (c *catalog) explainedStage(stage exec.Stage, depth int) ([]string, bool) {
	// The name counts as written: a path could name any program.
	for _, w := range c.work[stage.Name] {
		if w.matches(stage.Args) {
			return w.Registries, true
		}
	}
	inner, ok := unwrapDirectStage(c.wrappers[stage.Name], stage.Args)
	if !ok {
		return nil, false
	}
	return c.explainedRegistries(inner, depth+1)
}

// unwrapDirectStage unwraps only a wrapper whose arguments can start nothing
// but the inner command.
func unwrapDirectStage(w wrapper, args []string) ([]exec.Stage, bool) {
	switch w.Mode {
	case "shell_command":
		if len(args) != 2 || !slices.Contains(w.CommandFlags, args[0]) {
			return nil, false
		}
	case "module_command":
		if len(args) < 2 || !slices.Contains(w.CommandFlags, args[0]) {
			return nil, false
		}
	default:
		if len(args) == 0 || strings.HasPrefix(args[0], "-") {
			return nil, false
		}
	}
	return unwrapStage(w, args)
}

// UnexplainedRegistryHosts lists the public registries a launch may not reach
// without a question: all of them, except those its dependency work uses.
func (s *Service) UnexplainedRegistryHosts(stages []exec.Stage) []string {
	if s == nil || s.catalog == nil {
		return nil
	}
	explained, _ := s.catalog.explainedRegistries(stages, 0)
	var out []string
	for _, registry := range s.catalog.registries.Registries() {
		if !slices.Contains(explained, registry.ID) {
			out = append(out, registry.Hosts...)
		}
	}
	return out
}
