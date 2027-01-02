package commandsurface

import (
	"errors"
	"strings"

	"github.com/lycaon/lycaon/internal/argv"
	"github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/secretmatch"
)

var (
	// ErrArgvRequired reports a call without a command.
	ErrArgvRequired = errors.New("missing command argument")
	// ErrDirectoryChangeCommand reports `cd` run as a program.
	ErrDirectoryChangeCommand = errors.New("`cd` changes only its own process; pass cwd")
	// ErrSequenceUnsupported reports sequences on single-process surfaces.
	ErrSequenceUnsupported = errors.New("this surface runs one program; `&&`, `||`, and `;` run several")
)

// shellBuiltinRedirects maps builtins whose effects cannot escape a child process.
var shellBuiltinRedirects = map[string]error{
	"cd":     ErrDirectoryChangeCommand,
	"export": argv.ErrEnvAssignmentCommand,
}

// Plan is a parsed command and the streams it reads and writes. Parsing never
// mutates the arguments it reads.
type Plan struct {
	Stages []exec.Stage
	// Cwd is the caller's working directory; redirection paths resolve under it.
	Cwd string
}

// RedirectPath is one inline redirection file.
type RedirectPath struct {
	// Written is the path as the stage names it, relative to the process directory.
	Written string
	// Path is the project path: Written resolved under the call's cwd.
	Path string
}

// InlineWrites lists the files stage redirections write, in plan order.
func (p Plan) InlineWrites() []RedirectPath {
	var out []RedirectPath
	seen := map[string]bool{}
	for _, stage := range p.Stages {
		for _, written := range stage.Streams.WritePaths() {
			if !seen[written] {
				seen[written] = true
				out = append(out, RedirectPath{Written: written, Path: joinCwd(p.Cwd, written)})
			}
		}
	}
	return out
}

// InlineReads lists the files stage redirections read, in plan order.
func (p Plan) InlineReads() []RedirectPath {
	var out []RedirectPath
	seen := map[string]bool{}
	for _, stage := range p.Stages {
		written := stage.Streams.Stdin.Path
		if written != "" && !seen[written] {
			seen[written] = true
			out = append(out, RedirectPath{Written: written, Path: joinCwd(p.Cwd, written)})
		}
	}
	return out
}

// WritePaths names every file the call writes, as project paths.
func (p Plan) WritePaths() []string {
	var out []string
	for _, inline := range p.InlineWrites() {
		out = append(out, inline.Path)
	}
	return out
}

// ReadPaths names every file the call reads as a stream, as project paths.
func (p Plan) ReadPaths() []string {
	var out []string
	for _, inline := range p.InlineReads() {
		out = append(out, inline.Path)
	}
	return out
}

// ParsePlan parses the command argument and its redirections.
func ParsePlan(args map[string]any) (Plan, error) {
	stages, err := parseStages(args)
	if err != nil {
		return Plan{}, err
	}
	return Plan{Stages: stages, Cwd: strings.TrimSpace(stringArg(args, "cwd"))}, nil
}

// ResolvePlan inserts opaque values into an already parsed command plan.
func ResolvePlan(args map[string]any, substitute func(string) (string, error)) (Plan, error) {
	plan, err := ParsePlan(args)
	if err != nil {
		return Plan{}, err
	}
	for i := range plan.Stages {
		stage := &plan.Stages[i]
		stage.Canonical = stage.CommandLine()
		substituteInput := func(field string) (string, error) {
			if secretmatch.ContainsReferenceToken(field) {
				stage.CanonicalInputs = append(stage.CanonicalInputs, field)
			}
			return substitute(field)
		}
		stage.Name, err = substituteInput(stage.Name)
		if err != nil {
			return Plan{}, err
		}
		for j := range stage.Args {
			stage.Args[j], err = substituteInput(stage.Args[j])
			if err != nil {
				return Plan{}, err
			}
		}
		if len(stage.Env) > 0 {
			subEnv := make(map[string]string, len(stage.Env))
			for k, v := range stage.Env {
				subV, err := substituteInput(v)
				if err != nil {
					return Plan{}, err
				}
				subEnv[k] = subV
			}
			stage.Env = subEnv
		}
	}
	return plan, nil
}

func parseStages(args map[string]any) ([]exec.Stage, error) {
	command := strings.TrimSpace(stringArg(args, "command"))
	if command == "" {
		return nil, ErrArgvRequired
	}
	stages, err := exec.StagesFromCommandLine(command)
	if err != nil {
		return nil, err
	}
	stages, err = foldExportStages(stages)
	if err != nil {
		return nil, err
	}
	if err := validatePlan(stages); err != nil {
		return nil, err
	}
	return stages, exec.ValidateStreams(stages)
}

// validatePlan checks every stage for ineffective child-process builtins and blocked env keys.
func validatePlan(stages []exec.Stage) error {
	for _, stage := range stages {
		if err, found := shellBuiltinRedirects[strings.ToLower(strings.TrimSpace(stage.Name))]; found {
			return err
		}
		if len(stage.Env) > 0 {
			if err := exec.ValidateInlineEnv(stage.Env); err != nil {
				return err
			}
		}
	}
	return nil
}

func stringArg(args map[string]any, key string) string {
	s, _ := args[key].(string)
	return s
}

// foldExportStages merges sequential export assignments into following command stages.
func foldExportStages(stages []exec.Stage) ([]exec.Stage, error) {
	if len(stages) == 0 {
		return stages, nil
	}
	hasExport := false
	for _, s := range stages {
		if strings.ToLower(strings.TrimSpace(s.Name)) == "export" {
			hasExport = true
			break
		}
	}
	if !hasExport {
		return stages, nil
	}

	var out []exec.Stage
	accumulatedEnv := make(map[string]string)

	for i, stage := range stages {
		if strings.ToLower(strings.TrimSpace(stage.Name)) == "export" {
			canFold := len(stage.Args) > 0 || len(stage.Env) > 0
			for _, arg := range stage.Args {
				k, v, ok := strings.Cut(arg, "=")
				if !ok || !argv.IsEnvIdentifier(k) {
					canFold = false
					break
				}
				accumulatedEnv[k] = v
			}
			for k, v := range stage.Env {
				accumulatedEnv[k] = v
			}
			if !canFold || i == len(stages)-1 {
				out = append(out, stage)
				continue
			}
			continue
		}

		if len(accumulatedEnv) > 0 {
			if stage.Env == nil {
				stage.Env = make(map[string]string, len(accumulatedEnv))
			}
			for k, v := range accumulatedEnv {
				if _, exists := stage.Env[k]; !exists {
					stage.Env[k] = v
				}
			}
			accumulatedEnv = make(map[string]string)
		}
		out = append(out, stage)
	}
	if len(out) > 0 && out[0].Connector != argv.ConnectorNone {
		out[0].Connector = argv.ConnectorNone
	}
	return out, nil
}

// PlanGroups returns each process group's stage lines from the executor's parse.
func PlanGroups(args map[string]any) ([][]string, bool) {
	stages, err := parseStages(args)
	if err != nil || len(stages) == 0 {
		return nil, false
	}
	groups := exec.GroupStages(stages)
	plan := make([][]string, 0, len(groups))
	for _, group := range groups {
		lines := make([]string, 0, group.Len())
		for i := group.Start; i < group.End; i++ {
			lines = append(lines, stages[i].CommandLine())
		}
		plan = append(plan, lines)
	}
	return plan, true
}

// PrimaryCommandLine returns the user-visible command line for reject hints.
func PrimaryCommandLine(args map[string]any, stages []exec.Stage) string {
	if cmd, _ := args["command"].(string); strings.TrimSpace(cmd) != "" {
		return strings.TrimSpace(cmd)
	}
	// Calls stored before commands took one line listed their stages.
	if lines := stringWords(args["pipeline"]); len(lines) > 0 {
		return strings.Join(lines, " | ")
	}
	// A program's hosted child carries its reached argv.
	if argv := stringWords(args["argv"]); len(argv) > 0 {
		return exec.Stage{Name: argv[0], Args: argv[1:]}.CommandLine()
	}
	if len(stages) > 0 {
		return stages[0].CommandLine()
	}
	return ""
}

func stringWords(raw any) []string {
	switch words := raw.(type) {
	case []string:
		return words
	case []any:
		out := make([]string, 0, len(words))
		for _, word := range words {
			text, ok := word.(string)
			if !ok {
				return nil
			}
			out = append(out, text)
		}
		return out
	}
	return nil
}

// RenderStages writes a plan's stages back as one command line that parses to them.
func RenderStages(stages []exec.Stage) string {
	var b strings.Builder
	for i, stage := range stages {
		if i > 0 {
			b.WriteString(" " + string(stage.Connector.OrPipe()) + " ")
		}
		b.WriteString(stage.CommandLine())
	}
	return b.String()
}

func joinCwd(cwd, p string) string {
	if strings.HasPrefix(p, "/") {
		return p
	}
	if cwd == "" || cwd == "." {
		if strings.HasPrefix(p, "@") {
			return "./" + p
		}
		return p
	}
	return strings.TrimSuffix(cwd, "/") + "/" + p
}
