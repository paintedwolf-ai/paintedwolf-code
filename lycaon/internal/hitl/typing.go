package hitl

import (
	"maps"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/ptyinput"
)

// HeldTyping is the unfinished line a terminal holds between two calls.
type HeldTyping struct {
	Line commandsurface.TypedLine
	// Review is a person's answer for exactly this line.
	Review *CurrentActionReview
}

// TypedAction is one call's input together with the line it continues.
type TypedAction struct {
	// Args are the call's arguments with the joined line as input. Rules, the
	// card and the approval's identity read these.
	Args map[string]any
	// Earlier are the call's arguments with only the held line as input.
	Earlier map[string]any
	// RunsChanged reports that the call ends a line whose text only the program
	// knows. A shell would run it unread.
	RunsChanged bool
	// Settled holds the lines of Args that ran in an earlier call, or that this
	// call runs under Review. Their commands are not judged again.
	Settled string
	// Shown is the joined text for a person, and Before the start of it that
	// earlier calls typed.
	Shown, Before string
	// Next is what the terminal holds once the input is sent.
	Next HeldTyping
	// Review covers a call that adds no text to an approved line.
	Review *CurrentActionReview
}

// Continue joins a call's input to the held line. arg names the input argument.
func (h HeldTyping) Continue(arg string, args map[string]any) TypedAction {
	input, _ := args[arg].(string)
	held := h.Line.Before + h.Line.Text
	joined := h.Line.Input(input)
	if len(ptyinput.DecodeLines(joined)) > 0 {
		// Enter runs a line without changing what it says.
		joined = trimEnter(joined)
	}
	out := TypedAction{Args: maps.Clone(args), Settled: h.Line.Before, Next: HeldTyping{Line: h.Line.Type(input)}}
	out.Args[arg] = joined
	out.Earlier = maps.Clone(args)
	out.Earlier[arg] = h.Line.Input("")

	rendering := ptyinput.Render(h.Line.Line, input)
	out.RunsChanged = slices.ContainsFunc(rendering.Finished, func(line ptyinput.Line) bool { return line.Changed })
	lines := append(slices.Clone(rendering.Finished), rendering.Unfinished)
	if h.Review != nil && !rendering.Interrupted && sameText(lines[0].Text, h.Line.Text) {
		if !slices.ContainsFunc(lines[1:], func(line ptyinput.Line) bool { return !sameText(line.Text, "") }) {
			out.Review = h.Review
		}
		if len(rendering.Finished) > 0 {
			out.Settled = held + "\n"
		}
	}

	var shown strings.Builder
	shown.WriteString(h.Line.Before)
	for i, line := range lines {
		if i > 0 {
			shown.WriteByte('\n')
		}
		shown.WriteString(line.Text)
	}
	out.Shown = strings.TrimRight(shown.String(), " \n")
	known := 0
	for i, r := range out.Shown {
		if !strings.HasPrefix(held[min(i, len(held)):], string(r)) {
			break
		}
		known = i + utf8.RuneLen(r)
	}
	out.Before = out.Shown[:known]
	return out
}

func sameText(a, b string) bool {
	return strings.TrimRight(a, " ") == strings.TrimRight(b, " ")
}

func trimEnter(input string) string {
	for {
		trimmed := strings.TrimSuffix(strings.TrimRight(input, "\r\n"), "{Enter}")
		if trimmed == input {
			return input
		}
		input = trimmed
	}
}
