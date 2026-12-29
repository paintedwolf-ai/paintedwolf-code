package summarize

import (
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"
)

// ActionArguments is directly accepted by the named tool.
type ActionArguments struct {
	Command string   `json:"command,omitempty"`
	Path    string   `json:"path,omitempty"`
	Paths   []string `json:"paths,omitempty"`
	Task    string   `json:"task,omitempty"`
	Pattern string   `json:"pattern,omitempty"`
	Cursor  string   `json:"cursor,omitempty"`
	Offset  int      `json:"offset,omitempty"`
	Limit   int      `json:"limit,omitempty"`
}

type actionWire struct {
	Tool   string          `json:"tool"`
	Args   ActionArguments `json:"args"`
	Kind   string          `json:"kind"`
	Reason string          `json:"reason"`
}

func (a NextAction) MarshalJSON() ([]byte, error) {
	args := ActionArguments{Path: a.Path, Paths: a.Paths, Task: a.Task, Pattern: a.Pattern, Cursor: a.Cursor, Command: a.Command}
	if a.Tool == "read" && a.Lines != "" {
		var last int
		if _, err := fmt.Sscanf(a.Lines, "%d-%d", &args.Offset, &last); err != nil || args.Offset < 1 || last < args.Offset || a.Lines != fmt.Sprintf("%d-%d", args.Offset, last) {
			return nil, fmt.Errorf("invalid source range %q", a.Lines)
		}
		args.Limit = last - args.Offset + 1
	}
	kind := "inspect"
	if a.Cursor != "" || a.Continue {
		kind = "continue"
	}
	return json.Marshal(actionWire{Tool: a.Tool, Args: args, Kind: kind, Reason: a.Why})
}

func (a *NextAction) UnmarshalJSON(raw []byte) error {
	var wire actionWire
	if err := json.Unmarshal(raw, &wire); err != nil {
		return err
	}
	*a = NextAction{Tool: wire.Tool, Path: wire.Args.Path, Paths: wire.Args.Paths, Task: wire.Args.Task,
		Pattern: wire.Args.Pattern, Cursor: wire.Args.Cursor, Why: wire.Reason, Command: wire.Args.Command, Continue: wire.Kind == "continue"}

	if wire.Args.Offset > 0 && wire.Args.Limit > 0 {
		a.Lines = fmt.Sprintf("%d-%d", wire.Args.Offset, wire.Args.Offset+wire.Args.Limit-1)
	}
	return nil
}

// CommandFollowup projects a routed action onto the callable command interface.
func (a NextAction) CommandFollowup() (NextAction, error) {
	switch a.Tool {
	case "read", "grep", "find", "list_dir", "summarize":
		var command string
		switch a.Tool {
		case "read":
			path, err := quoteActionOperand(a.Path)
			if err != nil {
				return NextAction{}, err
			}
			if a.Lines == "" {
				command = "cat -- " + path
			} else {
				var first, last int
				if _, err := fmt.Sscanf(a.Lines, "%d-%d", &first, &last); err != nil || first < 1 || last < first || a.Lines != fmt.Sprintf("%d-%d", first, last) {
					return NextAction{}, fmt.Errorf("invalid source range %q", a.Lines)
				}
				command = fmt.Sprintf("sed -n '%d,%dp' -- %s", first, last, path)
			}
		case "grep":
			path, err := quoteActionOperand(a.Path)
			if err != nil {
				return NextAction{}, err
			}
			pattern, err := quoteActionOperand(a.Pattern)
			if err != nil {
				return NextAction{}, err
			}
			command = "rg -n -e " + pattern + " -- " + path
		case "find":
			path, err := quoteActionOperand(a.Path)
			if err != nil {
				return NextAction{}, err
			}
			command = "find -- " + path
		case "list_dir":
			path, err := quoteActionOperand(a.Path)
			if err != nil {
				return NextAction{}, err
			}
			command = "ls -a -- " + path
		case "summarize":
			var paths []string
			if a.Path != "" {
				paths = append(paths, a.Path)
			}
			for _, p := range a.Paths {
				if p != "" {
					paths = append(paths, p)
				}
			}
			if len(paths) == 0 {
				return NextAction{}, fmt.Errorf("native summary follow-up requires at least one path")
			}
			command = "summarize"
			for _, rawPath := range paths {
				quoted, err := quoteActionOperand(rawPath)
				if err != nil {
					return NextAction{}, err
				}
				command += " --path " + quoted
			}
			for _, option := range []struct{ name, value string }{
				{"--focus", a.Task},
				{"--pattern", a.Pattern},
				{"--cursor", a.Cursor},
			} {
				if option.value == "" {
					continue
				}
				quoted, err := quoteActionOperand(option.value)
				if err != nil {
					return NextAction{}, err
				}
				command += " " + option.name + " " + quoted
			}
		}
		a.Continue = a.Cursor != "" || a.Continue
		a.Tool = "command"
		a.Command = command
		a.Path = ""
		a.Paths = nil
		a.Task = ""
		a.Pattern = ""
		a.Cursor = ""
		a.Lines = ""
	}
	return a, nil
}

// A source unit is UTF-8 without NUL. Single-quoted operands preserve literal
// bytes, including dollar signs, substitutions, backslashes and embedded LF.
func quoteActionOperand(value string) (string, error) {
	if !utf8.ValidString(value) || strings.ContainsRune(value, 0) {
		return "", fmt.Errorf("command action operand cannot be represented in a UTF-8 source unit")
	}
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'", nil
}
