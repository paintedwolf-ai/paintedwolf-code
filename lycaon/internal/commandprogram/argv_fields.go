package commandprogram

import "github.com/lycaon/lycaon/internal/toolcontract"

// FieldPart is a contiguous span of an expanded Field. Literal spans leave
// Substitution nil; process-substitution spans carry the Substitution handle
// that produced Value.
type FieldPart struct {
	Value        string
	Substitution *ProcessSubstitution
}

// UnsetExpansion records an unset variable expansion that contributed an empty
// string at byte Offset within an expanded Field.
type UnsetExpansion struct {
	Name   string
	Span   toolcontract.SourceSpan
	Offset int
}

// Field is one expanded argv word with the span of the source word it came from.
// Substitution is set when the field (or sliced option value) is a single
// process substitution; parts holds the span decomposition when one or more
// process substitutions are embedded in a larger word (such as --file=<(...)).
type Field struct {
	Value        string
	Span         toolcontract.SourceSpan
	Substitution *ProcessSubstitution
	unset        *[]UnsetExpansion
	parts        *[]FieldPart
	wordIndex    int
	wordCount    int
	slicedFrom   string
	sliceOffset  int
}

// SlicedPrefix returns the prefix of the original expanded word that was
// stripped off by SliceFrom, or "" if the field was not sliced.
func (f Field) SlicedPrefix() string {
	if f.sliceOffset <= 0 {
		return ""
	}
	return f.slicedFrom[:f.sliceOffset]
}

// UnsetExpansions returns any unset variable expansions that contributed an
// empty string to f, or nil when none occurred.
func (f Field) UnsetExpansions() []UnsetExpansion {
	if f.unset == nil {
		return nil
	}
	return *f.unset
}

func unsetPointer(unset []UnsetExpansion) *[]UnsetExpansion {
	if len(unset) == 0 {
		return nil
	}
	copied := append([]UnsetExpansion(nil), unset...)
	return &copied
}

// NewFieldWithParts constructs a Field from contiguous literal and
// process-substitution spans.
func NewFieldWithParts(value string, span toolcontract.SourceSpan, parts []FieldPart) Field {
	var coalesced []FieldPart
	hasSubst := false
	for _, part := range parts {
		if part.Value == "" && part.Substitution == nil {
			continue
		}
		if part.Substitution != nil {
			hasSubst = true
			coalesced = append(coalesced, part)
			continue
		}
		if len(coalesced) > 0 && coalesced[len(coalesced)-1].Substitution == nil {
			coalesced[len(coalesced)-1].Value += part.Value
			continue
		}
		coalesced = append(coalesced, FieldPart{Value: part.Value})
	}
	if !hasSubst {
		return Field{Value: value, Span: span}
	}
	if len(coalesced) == 1 && coalesced[0].Substitution != nil && coalesced[0].Value == value {
		return Field{Value: value, Span: span, Substitution: coalesced[0].Substitution}
	}
	return Field{Value: value, Span: span, parts: &coalesced}
}

// ProcessSubstitution returns the substitution stream when this Field is a
// single process-substitution operand or option value.
func (f Field) ProcessSubstitution() *ProcessSubstitution {
	if f.Substitution != nil {
		return f.Substitution
	}
	if f.parts != nil && len(*f.parts) == 1 && (*f.parts)[0].Substitution != nil {
		return (*f.parts)[0].Substitution
	}
	return nil
}

// Parts returns the contiguous literal and process-substitution spans of f,
// or nil when f contains no process substitutions.
func (f Field) Parts() []FieldPart {
	if f.parts != nil {
		return *f.parts
	}
	if f.Substitution != nil {
		return []FieldPart{{Value: f.Value, Substitution: f.Substitution}}
	}
	return nil
}

// SliceFrom returns the suffix of f starting at byte offset, preserving any
// process-substitution attachments, unset-expansion provenance, and the
// original word and split point it was cut from.
func (f Field) SliceFrom(offset int) Field {
	if offset <= 0 {
		return f
	}
	slicedFrom := f.slicedFrom
	sliceOffset := f.sliceOffset
	if slicedFrom == "" {
		slicedFrom = f.Value
	}
	sliceOffset = min(sliceOffset+offset, len(slicedFrom))
	slicedUnset := unsetPointer(sliceUnsetFrom(f.UnsetExpansions(), offset))
	if offset >= len(f.Value) {
		out := f
		out.Value = ""
		out.Substitution = nil
		out.parts = nil
		out.unset = slicedUnset
		out.slicedFrom = slicedFrom
		out.sliceOffset = sliceOffset
		return out
	}
	suffix := f.Value[offset:]
	parts := f.Parts()
	if len(parts) == 0 {
		out := f
		out.Value = suffix
		out.Substitution = nil
		out.parts = nil
		out.unset = slicedUnset
		out.slicedFrom = slicedFrom
		out.sliceOffset = sliceOffset
		return out
	}
	remaining := offset
	var sliced []FieldPart
	for _, part := range parts {
		if remaining >= len(part.Value) {
			remaining -= len(part.Value)
			continue
		}
		if remaining > 0 {
			sliced = append(sliced, FieldPart{Value: part.Value[remaining:]})
			remaining = 0
			continue
		}
		sliced = append(sliced, part)
	}
	out := NewFieldWithParts(suffix, f.Span, sliced)
	out.unset = slicedUnset
	out.wordIndex, out.wordCount = f.wordIndex, f.wordCount
	out.slicedFrom, out.sliceOffset = slicedFrom, sliceOffset
	return out
}

func sliceUnsetFrom(unset []UnsetExpansion, offset int) []UnsetExpansion {
	if len(unset) == 0 {
		return nil
	}
	var out []UnsetExpansion
	for _, u := range unset {
		if u.Offset >= offset {
			u.Offset -= offset
			out = append(out, u)
		}
	}
	return out
}

// Fields is an ordered argv. Values never reparse or rejoin the words.
type Fields []Field

func (f Fields) Values() []string {
	out := make([]string, len(f))
	for i, field := range f {
		out[i] = field.Value
	}
	return out
}

