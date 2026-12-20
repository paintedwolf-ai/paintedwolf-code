package pythoncatalog

import (
	"fmt"
	"slices"
	"strings"
)

// ExecutionMode identifies how a Python invocation enters __main__.
type ExecutionMode string

const (
	ModeCode   ExecutionMode = "code"
	ModeScript ExecutionMode = "script"
	ModeModule ExecutionMode = "module"
	ModeStdin  ExecutionMode = "stdin"
)

// DirectToolRequest is the validated argument payload for the direct `python` tool.
type DirectToolRequest struct {
	Mode   ExecutionMode
	Code   string
	Script string
	Module string
	Cwd    string
	Args   []string
}

// Modules the service answers from the verified package manifest without starting CPython.
// They read no project files, so they need no working directory unless one is given.
const (
	ModulePip         = "pip"
	ModulePackageHelp = "portablepython.help"
)

var manifestModules = []string{ModulePip, ModulePackageHelp}

// ManifestModules lists the modules that RunsFromManifest accepts.
func ManifestModules() []string { return slices.Clone(manifestModules) }

// RunsFromManifest reports whether r is answered from the package manifest.
func (r DirectToolRequest) RunsFromManifest() bool {
	return r.Mode == ModeModule && slices.Contains(manifestModules, strings.TrimSpace(r.Module))
}

var allowedDirectToolKeys = map[string]bool{
	"code":    true,
	"script":  true,
	"module":  true,
	"purpose": true,
	"cwd":     true,
	"args":    true,
}

// ValidateDirectToolArgs validates arguments for the direct `python` tool schema.
// Exactly one of code, script, or module must be provided as a non-empty string.
// cwd and args are optional; args entries are preserved verbatim without shell interpolation.
func ValidateDirectToolArgs(raw map[string]any) (DirectToolRequest, error) {
	if raw == nil {
		return DirectToolRequest{}, fmt.Errorf("python tool requires exactly one of code, script, or module")
	}
	for k := range raw {
		if !allowedDirectToolKeys[k] {
			return DirectToolRequest{}, fmt.Errorf("python tool received unknown argument %q", k)
		}
	}
	var req DirectToolRequest
	modes := 0
	if v, ok := raw["code"]; ok && v != nil {
		s, ok := v.(string)
		if !ok || strings.TrimSpace(s) == "" {
			return DirectToolRequest{}, fmt.Errorf("python tool argument code must be a non-empty string")
		}
		req.Code = s
		req.Mode = ModeCode
		modes++
	}
	if v, ok := raw["script"]; ok && v != nil {
		s, ok := v.(string)
		if !ok || strings.TrimSpace(s) == "" {
			return DirectToolRequest{}, fmt.Errorf("python tool argument script must be a non-empty string")
		}
		req.Script = s
		req.Mode = ModeScript
		modes++
	}
	if v, ok := raw["module"]; ok && v != nil {
		s, ok := v.(string)
		if !ok || strings.TrimSpace(s) == "" {
			return DirectToolRequest{}, fmt.Errorf("python tool argument module must be a non-empty string")
		}
		req.Module = s
		req.Mode = ModeModule
		modes++
	}
	if modes != 1 {
		return DirectToolRequest{}, fmt.Errorf("python tool requires exactly one of code, script, or module (got %d)", modes)
	}
	if v, ok := raw["purpose"]; ok && v != nil {
		if _, ok := v.(string); !ok {
			return DirectToolRequest{}, fmt.Errorf("python tool argument purpose must be a string")
		}
	}
	if v, ok := raw["cwd"]; ok && v != nil {
		s, ok := v.(string)
		if !ok {
			return DirectToolRequest{}, fmt.Errorf("python tool argument cwd must be a string")
		}
		req.Cwd = s
	}
	if v, ok := raw["args"]; ok && v != nil {
		args, err := parseStringSlice(v)
		if err != nil {
			return DirectToolRequest{}, err
		}
		req.Args = args
	}
	return req, nil
}

func parseStringSlice(v any) ([]string, error) {
	switch typed := v.(type) {
	case []string:
		return append([]string(nil), typed...), nil
	case []any:
		out := make([]string, len(typed))
		for i, item := range typed {
			s, ok := item.(string)
			if !ok {
				return nil, fmt.Errorf("python tool argument args[%d] must be a string", i)
			}
			out[i] = s
		}
		return out, nil
	default:
		return nil, fmt.Errorf("python tool argument args must be an array of strings")
	}
}
