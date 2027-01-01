package commandprogram

import (
	"strings"

	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/policycode"
)

// statesFileText reports a statement whose only effect is to save one text it
// states itself: cat of one here-document or here-string, into one file.
func (f *frame) statesFileText(statement commandsurface.Statement) bool {
	simple, ok := statement.Command.(commandsurface.SimpleCommand)
	if !ok || len(simple.Assignments) > 0 || len(simple.Words) == 0 || len(simple.Words) > 2 {
		return false
	}
	name, literal := plainWord(simple.Words[0])
	if _, declared := f.state.functions[name]; !literal || name != "cat" || declared {
		return false
	}
	if len(simple.Words) == 2 {
		if operand, literal := plainWord(simple.Words[1]); !literal || operand != "-" {
			return false
		}
	}
	var inputs, outputs int
	for _, r := range statement.Redirects {
		switch r.Operator {
		case "<<", "<<-", "<<<":
			if redirectDescriptor(r) != 0 {
				return false
			}
			inputs++
		case ">", ">>":
			if redirectDescriptor(r) != 1 {
				return false
			}
			outputs++
		default:
			return false
		}
	}
	return inputs == 1 && outputs == 1
}

// plainWord is a word written without an expansion.
func plainWord(word commandsurface.DeferredWord) (string, bool) {
	var text strings.Builder
	for _, part := range word.Parts {
		switch part := part.(type) {
		case commandsurface.LiteralPart:
			text.WriteString(part.Value)
		case commandsurface.SingleQuotedPart:
			text.WriteString(part.Value)
		case commandsurface.DoubleQuotedPart:
			inner, ok := plainWord(commandsurface.DeferredWord{Parts: part.Parts})
			if !ok {
				return "", false
			}
			text.WriteString(inner)
		default:
			return "", false
		}
	}
	return text.String(), true
}

// statedReferences counts the references a program states itself: typed in its
// source, or expanded from the secret variable they belong to.
type statedReferences struct {
	frame  *frame
	counts map[string]int
	// other is the part that brought a reference from somewhere else.
	other string
}

// checkStatedText refuses a document holding a reference the program did not
// state, such as one in a file that a substitution read.
func (f *frame) checkStatedText(r commandsurface.ProgramRedirect, text string) error {
	word := r.Target
	if r.Operator != "<<<" && r.HereDocument != nil {
		word = *r.HereDocument
	}
	stated := statedReferences{frame: f, counts: map[string]int{}}
	stated.add(word.Parts)
	for _, id := range f.e.ports.SecretReferences(text) {
		if stated.counts[id]--; stated.counts[id] < 0 {
			return &ExpansionError{
				Code:        policycode.SecretReferenceOutsideSink,
				Span:        r.Span,
				Expected:    "a text whose secret references come from the program itself",
				Field:       r.Operator,
				SecretPlace: "found_text",
				SecretPart:  stated.other,
			}
		}
	}
	return nil
}

func (s *statedReferences) text(text string) {
	for _, id := range s.frame.e.ports.SecretReferences(text) {
		s.counts[id]++
	}
}

func (s *statedReferences) add(parts []commandsurface.WordNode) {
	for _, part := range parts {
		switch part := part.(type) {
		case commandsurface.LiteralPart:
			s.text(part.Value)
		case commandsurface.SingleQuotedPart:
			s.text(part.Value)
		case commandsurface.DoubleQuotedPart:
			s.add(part.Parts)
		case commandsurface.ParameterPart:
			s.parameter(part)
		case commandsurface.SubstitutionPart:
			if s.other == "" {
				s.other = "$(…)"
			}
		}
	}
}

func (s *statedReferences) parameter(part commandsurface.ParameterPart) {
	value, set := s.frame.scope().Variable(part.Name)
	if set && len(s.frame.e.ports.SecretReferences(value)) > 0 {
		if bound, ok := s.frame.state.vars.secretBinding(part.Name); ok && bound == value {
			s.text(value)
		} else {
			s.other = "$" + part.Name
		}
	}
	if part.Argument != nil {
		s.add(part.Argument.Parts)
	}
}
