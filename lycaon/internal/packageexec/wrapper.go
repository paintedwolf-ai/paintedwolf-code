package packageexec

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"slices"
	"strings"
	"unicode/utf16"

	"github.com/lycaon/lycaon/internal/argv"
	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/exec"
)

// How a wrapper names what it starts.
const (
	// wrapperCommand is a command after the wrapper's own words.
	wrapperCommand = "command_after_options"
	// wrapperModule is a module of an interpreter.
	wrapperModule = "module_command"
	// wrapperShell is the text that follows a flag.
	wrapperShell = "shell_command"
	// wrapperPOSIXShell is the first operand, where a switch says it is a text.
	wrapperPOSIXShell = "posix_shell_command"
	// wrapperExpression is a command inside each action of an expression.
	wrapperExpression = "command_in_expression"
	// wrapperWritten is a text that all of the wrapper's words make up.
	wrapperWritten = "written_command"
)

// started are the programs that args have the wrapper start. unread says that it
// starts a command which args do not name, such as one a variable holds.
func (w wrapper) started(args []string) (stages []exec.Stage, unread bool) {
	switch w.Mode {
	case wrapperExpression:
		return w.expressionCommands(args), false
	case wrapperWritten:
		return writtenCommands(strings.Join(args, " "))
	case wrapperPOSIXShell:
		return writtenCommands(w.shellText(args))
	}
	operands, ended := w.Operands, false
	for len(args) > 0 {
		word := args[0]
		rest := args[1:]
		switch {
		case !ended && word == "--":
			ended = true
		case !ended && strings.HasPrefix(word, "-"):
			flag, value, joined := w.flag(word)
			if slices.Contains(w.NoCommandFlags, flag) {
				return nil, false
			}
			encoded := slices.Contains(w.EncodedFlags, flag)
			command := slices.Contains(w.CommandFlags, flag)
			words := slices.Contains(w.WordsFlags, flag)
			if !joined && (command || encoded || words || slices.Contains(w.ValueFlags, flag)) {
				if len(rest) == 0 {
					return nil, false
				}
				value, rest = rest[0], rest[1:]
			}
			switch {
			case encoded:
				return encodedCommands(value)
			case command && w.Mode == wrapperShell:
				if value == "-" {
					return nil, true // from its input
				}
				return writtenCommands(strings.Join(append([]string{value}, rest...), " "))
			case command:
				return []exec.Stage{{Name: value, Args: slices.Clone(rest)}}, false
			case words:
				_, _, more, err := argv.SplitCommandLine(w.Executable + " " + value)
				if err != nil {
					return nil, true
				}
				rest = slices.Concat(more, rest)
			case w.Mode == wrapperShell && !slices.Contains(w.ValueFlags, flag) && !slices.Contains(w.Switches, flag):
				return nil, true
			}
		case w.Mode != wrapperCommand:
			// The interpreter's script; the words after it are the script's.
			return nil, false
		case w.Assignments && strings.Contains(word, "="):
		case operands > 0:
			operands--
		default:
			return []exec.Stage{{Name: word, Args: slices.Clone(rest)}}, false
		}
		args = rest
	}
	return nil, false
}

// flag is the option in word that takes the text after it, with that text when
// it is joined to it, or the word itself.
func (w wrapper) flag(word string) (flag, value string, joined bool) {
	if w.Mode == wrapperShell {
		// PowerShell takes one dash or two.
		return "-" + strings.ToLower(strings.TrimLeft(word, "-")), "", false
	}
	if name, value, joined := strings.Cut(word, "="); joined && strings.HasPrefix(word, "--") {
		return name, value, true
	}
	known := slices.Concat(w.CommandFlags, w.ValueFlags, w.WordsFlags, w.NoCommandFlags)
	if slices.Contains(known, word) || strings.HasPrefix(word, "--") {
		return word, "", false
	}
	for i := 1; i < len(word); i++ {
		if flag := "-" + word[i:i+1]; slices.Contains(known, flag) {
			return flag, word[i+1:], i+1 < len(word)
		}
	}
	return word, "", false
}

// shellText is the text a POSIX shell runs instead of a script.
func (w wrapper) shellText(args []string) string {
	text := false
	for len(args) > 0 && len(args[0]) > 1 && args[0] != "--" && (args[0][0] == '-' || args[0][0] == '+') {
		word := args[0]
		args = args[1:]
		if strings.HasPrefix(word, "--") {
			if slices.Contains(w.ValueFlags, word) && len(args) > 0 {
				args = args[1:]
			}
			continue
		}
		for _, letter := range word[1:] {
			switch flag := "-" + string(letter); {
			case word[0] == '-' && slices.Contains(w.CommandFlags, flag):
				text = true
			case slices.Contains(w.ValueFlags, flag) && len(args) > 0:
				args = args[1:]
			}
		}
	}
	if len(args) > 0 && (args[0] == "--" || args[0] == "-") {
		args = args[1:]
	}
	if !text || len(args) == 0 {
		return ""
	}
	return args[0]
}

// expressionCommands are the commands of the expression's actions, each from its
// flag to ";", or to a "+" behind "{}".
func (w wrapper) expressionCommands(args []string) []exec.Stage {
	var out []exec.Stage
	for i := 0; i < len(args); i++ {
		if !slices.Contains(w.CommandFlags, args[i]) {
			continue
		}
		start := i + 1
		for i = start; i < len(args) && args[i] != ";" && (args[i] != "+" || args[i-1] != "{}"); i++ {
		}
		if start < i {
			out = append(out, exec.Stage{Name: args[start], Args: slices.Clone(args[start+1 : i])})
		}
	}
	return out
}

// writtenCommands are the commands that a shell text in memory names.
//
//nolint:contextcheck,nolintlint // A canceled reading would pass for an unreadable command.
func writtenCommands(text string) (stages []exec.Stage, unread bool) {
	stages, unread, err := commandsurface.WrittenCommands(context.Background(), text)
	return stages, unread || err != nil
}

// encodedCommands are the commands of a text in base64 of UTF-16, lowest byte first.
func encodedCommands(value string) (stages []exec.Stage, unread bool) {
	raw, err := base64.StdEncoding.DecodeString(value)
	if err != nil || len(raw)%2 != 0 {
		return nil, true
	}
	units := make([]uint16, len(raw)/2)
	for i := range units {
		units[i] = binary.LittleEndian.Uint16(raw[2*i:])
	}
	return writtenCommands(string(utf16.Decode(units)))
}
