package commandprogram

import "strings"

// PythonExecutionMode classifies how a bound python/python3 invocation obtains
// its program source without pulling runtime packages into commandprogram.
type PythonExecutionMode string

const (
	PythonModeCode   PythonExecutionMode = "code"
	PythonModeScript PythonExecutionMode = "script"
	PythonModeModule PythonExecutionMode = "module"
	PythonModeStdin  PythonExecutionMode = "stdin"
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
	Mode                        PythonExecutionMode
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
			out.Mode = PythonModeStdin
			out.Args = append([]string(nil), argv[i+1:]...)
			return out, nil
		}
		if !endOfOptions && strings.HasPrefix(word, "-") {
			if strings.HasPrefix(word, "--") {
				switch word {
				case "--version":
					out.Version = true
					return out, nil
				case "--help":
					out.Help = true
					return out, nil
				case "--check-hash-based-pycs":
					markUnsupportedPythonOption(&out, word)
					i += 2
				default:
					markUnsupportedPythonOption(&out, word)
					i++
				}
				continue
			}
			next, done, err := parsePythonShortCluster(&out, argv, i)
			if err != nil {
				return BoundPythonInvocation{}, err
			}
			if done {
				return out, nil
			}
			i = next
			continue
		}
		// Script operand: everything after it is preserved verbatim as sys.argv[1:].
		out.Mode = PythonModeScript
		out.Script = word
		out.Args = append([]string(nil), argv[i+1:]...)
		return out, nil
	}
	// Bare `python` or `python3` with no script/module reads program source from stdin.
	out.Mode = PythonModeStdin
	return out, nil
}

func markUnsupportedPythonOption(out *BoundPythonInvocation, opt string) {
	if !out.HasUnsupportedBundledOption {
		out.HasUnsupportedBundledOption = true
		out.UnsupportedOption = opt
	}
}

func parsePythonShortCluster(out *BoundPythonInvocation, argv []string, i int) (next int, done bool, err error) {
	word := argv[i]
	body := word[1:]
	for j := 0; j < len(body); j++ {
		switch ch := body[j]; ch {
		case 'u', 'B', 'I', 'E', 's', 'S', 'O', 'q':
			out.InterpreterFlags = append(out.InterpreterFlags, "-"+string(ch))
		case 'V':
			out.Version = true
			if j+1 < len(body) && body[j+1] == 'V' {
				out.VersionVerbose = true
			}
			return i + 1, true, nil
		case 'h', '?':
			out.Help = true
			return i + 1, true, nil
		case 'c':
			if rest := body[j+1:]; rest != "" {
				out.Mode = PythonModeCode
				out.Code = rest
				out.Args = append([]string(nil), argv[i+1:]...)
				return len(argv), true, nil
			}
			if i+1 >= len(argv) {
				return 0, false, &PythonArgvError{Code: "COMMAND_OPERAND_INVALID", Command: out.Command, Option: "-c", Reason: "-c requires a program string"}
			}
			out.Mode = PythonModeCode
			out.Code = argv[i+1]
			out.Args = append([]string(nil), argv[i+2:]...)
			return len(argv), true, nil
		case 'm':
			if rest := body[j+1:]; rest != "" {
				out.Mode = PythonModeModule
				out.Module = rest
				out.Args = append([]string(nil), argv[i+1:]...)
				return len(argv), true, nil
			}
			if i+1 >= len(argv) || strings.TrimSpace(argv[i+1]) == "" {
				return 0, false, &PythonArgvError{Code: "COMMAND_OPERAND_INVALID", Command: out.Command, Option: "-m", Reason: "-m requires a module name"}
			}
			out.Mode = PythonModeModule
			out.Module = argv[i+1]
			out.Args = append([]string(nil), argv[i+2:]...)
			return len(argv), true, nil
		case 'W', 'X':
			markUnsupportedPythonOption(out, "-"+string(ch))
			if body[j+1:] != "" {
				return i + 1, false, nil
			}
			return i + 2, false, nil
		default:
			markUnsupportedPythonOption(out, "-"+string(ch))
		}
	}
	return i + 1, false, nil
}
