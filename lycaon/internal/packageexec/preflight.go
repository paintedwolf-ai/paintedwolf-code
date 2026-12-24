package packageexec

import (
	"context"
	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/sensitivepath"
	"maps"
	"slices"
	"strings"
)

// Preflight resolves identity for recognized package actions.
func (s *Service) Preflight(ctx context.Context, args map[string]any, folder, projectDir string) (*Execution, error) {
	if s == nil || s.catalog == nil {
		return nil, nil
	}
	execution, ok := s.classifyArgs(args)
	if !ok {
		return nil, nil
	}
	return s.resolveExecution(ctx, execution, folder, projectDir)
}

// PreflightStages consumes already bound argv without parsing display strings.
func (s *Service) PreflightStages(ctx context.Context, stages []exec.Stage, folder, projectDir string) (*Execution, error) {
	if s == nil || s.catalog == nil {
		return nil, nil
	}
	execution, ok := s.catalog.classify(stages, s.launchVariables()...)
	if !ok {
		return nil, nil
	}
	return s.resolveExecution(ctx, execution, folder, projectDir)
}

func (s *Service) resolveExecution(ctx context.Context, execution *Execution, folder, projectDir string) (*Execution, error) {
	if folder == "" {
		folder = projectDir
	}
	places := registryPlaces{home: s.home, folder: folder, project: projectDir}
	for _, entry := range s.launchEnvironment() {
		if name, value, _ := strings.Cut(entry, "="); name == "XDG_CONFIG_HOME" {
			places.config = value
		}
	}
	registries := map[string]string{}
	for _, match := range execution.matches {
		settings, refusal := readRegistrySettings(match.manager, match.rule, places)
		var private map[string]string
		var environment []string
		if refusal == nil {
			private, environment, refusal = match.settleRegistries(settings)
		}
		if refusal != nil {
			execution.RegistryRefusal = refusal
			return execution, nil
		}
		for name, address := range private {
			registries[match.manager.System+" "+name] = address
		}
		execution.Environment = append(execution.Environment, environment...)
	}
	for i := range execution.Packages {
		pkg := &execution.Packages[i]
		if address := registries[pkg.System+" "+pkg.Name]; address != "" {
			pkg.fromPrivateRegistry(address)
			continue
		}
		s.resolve(ctx, pkg)
	}
	public := slices.DeleteFunc(slices.Clone(execution.Packages), func(pkg Package) bool { return registries[pkg.System+" "+pkg.Name] != "" })
	execution.AllowedHosts = normalizedStrings(append(execution.AllowedHosts, registryHosts(public)...))
	execution.SensitiveReads = normalizedStrings(append(
		s.sensitive.ProtectedPathRoots(sensitivepath.ModeRead),
		s.sensitiveProjectReads(projectDir)...,
	))
	return execution, nil
}

// classifyArgs accepts command plans parsed by the command boundary.
func (s *Service) classifyArgs(args map[string]any) (*Execution, bool) {
	plan, err := commandsurface.ParsePlan(args)
	if err != nil {
		return nil, false
	}
	stages := slices.Clone(plan.Stages)
	if env, ok := args["env"].(map[string]any); ok {
		for i := range stages {
			merged := maps.Clone(stages[i].Env)
			if merged == nil {
				merged = map[string]string{}
			}
			for name, value := range env {
				merged[name], _ = value.(string)
			}
			stages[i].Env = merged
		}
	}
	return s.catalog.classify(stages, s.launchVariables()...)
}

// ClassifyTerminalInput identifies package execution in PTY input.
func (s *Service) ClassifyTerminalInput(input string) (*Execution, bool) {
	if s == nil || s.catalog == nil {
		return nil, false
	}
	normalized := strings.ReplaceAll(input, "{Enter}", "\n")
	normalized = strings.ReplaceAll(normalized, "\r", "\n")
	for _, line := range strings.Split(normalized, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		plan, err := commandsurface.ParsePlan(map[string]any{"command": line})
		if err != nil {
			continue
		}
		if execution, ok := s.catalog.classify(plan.Stages); ok {
			return execution, true
		}
	}
	return nil, false
}

// launchEnvironment is what every agent command inherits, as its launch builds it.
func (s *Service) launchEnvironment() []string {
	if s.environment == nil {
		return nil
	}
	return s.environment()
}

func (s *Service) launchVariables() []string {
	var names []string
	for _, entry := range s.launchEnvironment() {
		name, _, _ := strings.Cut(entry, "=")
		names = append(names, name)
	}
	return names
}
