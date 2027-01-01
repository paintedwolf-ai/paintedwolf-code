package commandprogram

import (
	"regexp"
	"strings"

	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// textSource is where a statement that only saves a text states that text.
type textSource uint8

const (
	noText textSource = iota
	documentSource
	wordSource
)

// savedText reports a statement whose only effect is to save one text it states
// itself into one file: cat of one here-document or here-string, echo or printf.
func savedText(statement commandsurface.Statement) textSource {
	simple, ok := statement.Command.(commandsurface.SimpleCommand)
	if !ok || len(simple.Words) == 0 {
		return noText
	}
	for _, assigned := range simple.Assignments {
		if _, literal := plainWord(assigned.Value); !literal || len(assigned.Array) > 0 {
			return noText
		}
	}
	name, literal := plainWord(simple.Words[0])
	if !literal {
		return noText
	}
	source, documents := wordSource, 0
	switch name {
	case "echo", "printf":
	case "cat":
		source, documents = documentSource, 1
		if len(simple.Words) > 2 {
			return noText
		}
		if len(simple.Words) == 2 {
			if operand, literal := plainWord(simple.Words[1]); !literal || operand != "-" {
				return noText
			}
		}
	default:
		return noText
	}
	var inputs, outputs int
	for _, r := range statement.Redirects {
		switch r.Operator {
		case "<<", "<<-", "<<<":
			if redirectDescriptor(r) != 0 {
				return noText
			}
			inputs++
		case ">", ">>", "&>", "&>>":
			if takesText(r) {
				outputs++
			}
		case ">&":
			if redirectDescriptor(r) != 2 || copiedDescriptor(r) != 1 {
				return noText
			}
		default:
			return noText
		}
	}
	if inputs != documents || outputs != 1 {
		return noText
	}
	return source
}

// takesText reports a redirect to a file that receives standard output.
func takesText(r commandsurface.ProgramRedirect) bool {
	switch r.Operator {
	case "&>", "&>>":
		return true
	case ">", ">>":
		return redirectDescriptor(r) == 1
	default:
		return false
	}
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

// checkStatedText refuses a text holding a reference the program did not state,
// such as one in a file that a substitution read.
func (f *frame) checkStatedText(at toolcontract.SourceSpan, written []commandsurface.DeferredWord, text string) error {
	stated := statedReferences{frame: f, counts: map[string]int{}}
	for _, word := range written {
		stated.add(word.Parts)
	}
	for _, id := range f.e.ports.SecretReferences(text) {
		if stated.counts[id]--; stated.counts[id] < 0 {
			return &ExpansionError{
				Code:        policycode.SecretReferenceOutsideSink,
				Span:        at,
				Expected:    "a text whose secret references come from the program itself",
				SecretPlace: "found_text",
				SecretPart:  stated.other,
			}
		}
	}
	return nil
}

// documentWord is the word a here-document or here-string expands.
func documentWord(r commandsurface.ProgramRedirect) []commandsurface.DeferredWord {
	if r.Operator != "<<<" && r.HereDocument != nil {
		return []commandsurface.DeferredWord{*r.HereDocument}
	}
	return []commandsurface.DeferredWord{r.Target}
}

var printfConversion = regexp.MustCompile(`%[-+ #0]*(\*|[0-9]*)(\.(?:\*|[0-9]*))?([a-zA-Z%])`)

// measuringConversion is the printf conversion that would print a secret
// reference by its length or characters. Only a plain %s prints it whole.
func (f *frame) measuringConversion(format string, operands Fields) string {
	// By operand of one pass, the conversion that takes it, and "" for plain %s.
	var takes []string
	for _, c := range printfConversion.FindAllStringSubmatch(format, -1) {
		whole, width, precision, verb := c[0], c[1], c[2], c[3]
		if verb == "%" {
			continue
		}
		if width == "*" {
			takes = append(takes, whole)
		}
		if precision == ".*" {
			takes = append(takes, whole)
		}
		if verb == "s" && width == "" && precision == "" {
			whole = ""
		}
		takes = append(takes, whole)
	}
	for i, operand := range operands {
		if len(takes) > 0 && takes[i%len(takes)] != "" && len(f.e.ports.SecretReferences(operand.Value)) > 0 {
			return takes[i%len(takes)]
		}
	}
	return ""
}

// placeWordSecrets admits the secrets that the words of echo or printf place
// in the file their output goes to.
func (s *descriptorScope) placeWordSecrets(f *frame, c commandsurface.SimpleCommand, fields Fields) error {
	if s.text != wordSource {
		return nil
	}
	text := strings.Join(fields[1:].Values(), "\n")
	ids := f.e.ports.SecretReferences(text)
	if len(ids) == 0 {
		return nil
	}
	if err := f.checkStatedText(c.Span, c.Words[1:], text); err != nil {
		return err
	}
	if words := fields[1:]; fields[0].Value == "printf" {
		if words[0].Value == "--" && len(words) > 1 {
			words = words[1:]
		}
		if conversion := f.measuringConversion(words[0].Value, words[1:]); conversion != "" {
			return opaqueSecretError(c.Span, "", "printf "+conversion)
		}
	}
	s.secretIDs = ids
	return nil
}

// secretsFor are the secrets that the file of this redirect receives.
func (s *descriptorScope) secretsFor(r commandsurface.ProgramRedirect) []string {
	if !takesText(r) {
		return nil
	}
	return s.secretIDs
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
