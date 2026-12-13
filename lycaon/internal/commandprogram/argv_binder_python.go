package commandprogram

import (
	"strings"

	"github.com/lycaon/lycaon/internal/pythonruntime"
)

// PythonArgvError reports an invalid python/python3 argv form without pulling
// higher-level rejection packages into commandprogram.
type PythonArgvError struct {
	Code    string
	Command string
	Option  string
	Reason  string
}

func (e *PythonArgvError) Error() string { return e.Reason }

// BoundPythonInvocation is the catalog-bound form of a `python` or `python3`
// command stage before execution.
type BoundPythonInvocation struct {
	Command                     string
	Mode                        pythonruntime.ExecutionMode
	Code                        string
	Script                      string
	Module                      string
	Args                        []string
	InterpreterFlags            []string
	Version                     bool
	VersionVerbose              bool
	Help                        bool
	HasUnsupportedBundledOption bool
	UnsupportedOption           string
}

// BindPythonArgv binds a `python` or `python3` argv according to the catalog
// invocation grammar: `-c CODE [ARG...]`, `-m MODULE [ARG...]`, `- [ARG...]`,
// `SCRIPT [ARG...]`, `-V`/`--version`/`-VV`, `-h`/`--help`, or bare interpreter
// reading a program from stdin. Arguments after the source operand are preserved
// verbatim in Args.
func BindPythonArgv(argv []string) (BoundPythonInvocation, error) {
	if len(argv) == 0 {
		return BoundPythonInvocation{}, &PythonArgvError{Code: "COMMAND_OPERAND_INVALID", Reason: "python invocation requires a command name"}
	}
	cmd := argv[0]
	if cmd != "python" && cmd != "python3" {
		return BoundPythonInvocation{}, &PythonArgvError{Code: "COMMAND_OPERAND_INVALID", Command: cmd, Reason: "unsupported python interpreter spelling"}
	}
	out := BoundPythonInvocation{Command: cmd}
	i := 1
	endOfOptions := false
	for i < len(argv) {
		word := argv[i]
		if !endOfOptions && word == "--" {
			endOfOptions = true
			i++
			continue
		}
		if !endOfOptions && word == "-" {
			out.Mode = pythonruntime.ModeStdin
			out.Args = append([]string(nil), argv[i+1:]...)
			return out, nil
		}
		if !endOfOptions && strings.HasPrefix(word, "-") {
			switch {
			case word == "-V" || word == "--version":
				out.Version = true
				return out, nil
			case word == "-VV":
				out.Version = true
				out.VersionVerbose = true
				return out, nil
			case word == "-h" || word == "--help" || word == "-?":
				out.Help = true
				return out, nil
			case word == "-c":
				if i+1 >= len(argv) {
					return BoundPythonInvocation{}, &PythonArgvError{Code: "COMMAND_OPERAND_INVALID", Command: cmd, Option: "-c", Reason: "-c requires a program string"}
				}
				out.Mode = pythonruntime.ModeCode
				out.Code = argv[i+1]
				out.Args = append([]string(nil), argv[i+2:]...)
				return out, nil
			case strings.HasPrefix(word, "-c") && len(word) > 2:
				out.Mode = pythonruntime.ModeCode
				out.Code = word[2:]
				out.Args = append([]string(nil), argv[i+1:]...)
				return out, nil
			case word == "-m":
				if i+1 >= len(argv) || strings.TrimSpace(argv[i+1]) == "" {
					return BoundPythonInvocation{}, &PythonArgvError{Code: "COMMAND_OPERAND_INVALID", Command: cmd, Option: "-m", Reason: "-m requires a module name"}
				}
				out.Mode = pythonruntime.ModeModule
				out.Module = argv[i+1]
				out.Args = append([]string(nil), argv[i+2:]...)
				return out, nil
			case strings.HasPrefix(word, "-m") && len(word) > 2:
				out.Mode = pythonruntime.ModeModule
				out.Module = word[2:]
				out.Args = append([]string(nil), argv[i+1:]...)
				return out, nil
			case word == "-W" || word == "-X" || word == "--check-hash-based-pycs":
				if !out.HasUnsupportedBundledOption {
					out.HasUnsupportedBundledOption = true
					out.UnsupportedOption = word
				}
				i += 2
				continue
			case strings.HasPrefix(word, "-W") || strings.HasPrefix(word, "-X") || strings.HasPrefix(word, "--check-hash-based-pycs="):
				if !out.HasUnsupportedBundledOption {
					out.HasUnsupportedBundledOption = true
					out.UnsupportedOption = word
				}
				i++
				continue
			case isSupportedPythonShortFlags(word):
				for _, ch := range word[1:] {
					out.InterpreterFlags = append(out.InterpreterFlags, "-"+string(ch))
				}
				i++
				continue
			default:
				if !out.HasUnsupportedBundledOption {
					out.HasUnsupportedBundledOption = true
					out.UnsupportedOption = word
				}
				i++
				continue
			}
		}
		// Script operand: everything after it is preserved verbatim as sys.argv[1:].
		out.Mode = pythonruntime.ModeScript
		out.Script = word
		out.Args = append([]string(nil), argv[i+1:]...)
		return out, nil
	}
	// Bare `python` or `python3` with no script/module reads program source from stdin.
	out.Mode = pythonruntime.ModeStdin
	return out, nil
}

func isSupportedPythonShortFlags(word string) bool {
	if len(word) < 2 || word[0] != '-' || word[1] == '-' {
		return false
	}
	for _, ch := range word[1:] {
		switch ch {
		case 'u', 'B', 'I', 'E', 's', 'S', 'O', 'q':
		default:
			return false
		}
	}
	return true
}
