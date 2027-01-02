package commandprogram

import (
	"context"
	"errors"
	"strings"

	"github.com/lycaon/lycaon/internal/commandsurface"
)

func (r *expansionRun) field(value string, pieces []expansionPiece) Field {
	hasSubst := false
	var unset []UnsetExpansion
	offset := 0
	for _, piece := range pieces {
		if piece.subst != nil {
			hasSubst = true
		}
		if piece.unset != nil {
			u := *piece.unset
			u.Offset = offset
			unset = append(unset, u)
		}
		offset += len(piece.text)
	}
	if !hasSubst {
		return Field{Value: value, Span: r.span, unset: unsetPointer(unset)}
	}
	parts := make([]FieldPart, len(pieces))
	for i, piece := range pieces {
		parts[i] = FieldPart{Value: piece.text, Substitution: piece.subst}
	}
	f := NewFieldWithParts(value, r.span, parts)
	f.unset = unsetPointer(unset)
	return f
}

// fields materializes the assembled fields. A field with an active unquoted
// glob character is a pathname pattern over the logical-path view: sorted
// matches replace it, and a pattern with no match stays literal.
func (r *expansionRun) fields(ctx context.Context) (Fields, error) {
	limits := r.expander.limits
	out := make(Fields, 0, len(r.assembly.complete))
	var argv int64
	appendField := func(field Field) error {
		size := int64(len(field.Value))
		if size > limits.argumentBytes {
			return limits.exceeded("argument_bytes", size, r.span)
		}
		if argv += size; argv > limits.argvBytes {
			return limits.exceeded("argv_bytes", argv, r.span)
		}
		if int64(len(out)+1) > limits.fields {
			return limits.exceeded("expanded_fields", int64(len(out)+1), r.span)
		}
		out = append(out, field)
		return nil
	}
	for _, pieces := range r.assembly.complete {
		value, err := r.join(ctx, pieces, limits.argumentBytes, "argument_bytes")
		if err != nil {
			return nil, err
		}
		matches, err := r.glob(ctx, pieces)
		if err != nil {
			return nil, err
		}
		if len(matches) == 0 {
			if err := appendField(r.field(value, pieces)); err != nil {
				return nil, err
			}
			continue
		}
		for _, match := range matches {
			if err := appendField(Field{Value: match, Span: r.span}); err != nil {
				return nil, err
			}
		}
	}
	return out, nil
}

// glob matches a field whose unquoted text has an active glob character.
// Quoted text is escaped, so it matches literally.
func (r *expansionRun) glob(ctx context.Context, pieces []expansionPiece) ([]string, error) {
	active := false
	var size int64
	for _, piece := range pieces {
		size += int64(len(piece.text))
		active = active || (!piece.quoted && strings.ContainsAny(piece.text, "*?["))
	}
	if !active {
		return nil, nil
	}
	// A missing virtual directory cannot be looked up under the host
	// root. Preserve the literal field and its unset provenance for
	// the owner to classify as a path or ordinary data.
	for _, piece := range pieces {
		if piece.unset != nil && r.expander.files.ReservedFolder(piece.unset.Name) {
			return nil, nil
		}
	}
	if err := r.charge(ctx, 2*size); err != nil {
		return nil, err
	}
	var pattern strings.Builder
	pattern.Grow(int(2 * size))
	for _, piece := range pieces {
		if !piece.quoted {
			pattern.WriteString(piece.text)
			continue
		}
		for i := 0; i < len(piece.text); i++ {
			if strings.IndexByte(`\*?[`, piece.text[i]) >= 0 {
				pattern.WriteByte('\\')
			}
			pattern.WriteByte(piece.text[i])
		}
	}
	if !commandsurface.GlobActive(pattern.String()) {
		return nil, nil
	}
	return r.expander.match(ctx, r, pattern.String())
}

// match walks one pattern against the program's remaining glob budgets. A
// refused place that a person can open asks, and a yes walks the pattern again.
func (e *WordExpander) match(ctx context.Context, r *expansionRun, pattern string) ([]string, error) {
	files := e.files
	matches, err := e.walk(ctx, files, pattern)
	for commandsurface.IsGlobRefusal(err) {
		reviewed, ok := files.(commandsurface.ReviewedGlobFiles)
		if !ok {
			break
		}
		if files, err = reviewed.Reviewed(ctx, err); err != nil {
			break
		}
		matches, err = e.walk(ctx, files, pattern)
	}
	var exceeded *commandsurface.GlobBudgetError
	if errors.As(err, &exceeded) {
		id := "glob_matches"
		if exceeded.Limit == commandsurface.GlobLimitEntries {
			id = "traversal_visits"
		}
		return nil, e.limits.exceeded(id, e.limits.maximum[id]+1, r.span)
	}
	if err != nil {
		return nil, err
	}
	var size int64
	for _, match := range matches {
		size += int64(len(match)) + 16
	}
	if err := r.charge(ctx, size); err != nil {
		return nil, err
	}
	return matches, nil
}

// walk matches one pattern. Walks are serialized so concurrent words cannot
// overdraw the budgets, and no walk waits for a person while it holds them.
func (e *WordExpander) walk(ctx context.Context, files commandsurface.GlobFiles, pattern string) ([]string, error) {
	e.globMu.Lock()
	defer e.globMu.Unlock()
	budget := commandsurface.GlobBudget{Matches: int(e.limits.globMatches - e.globMatches), Visits: int(e.limits.visits - e.globVisits)}
	remaining := budget
	matches, err := commandsurface.MatchGlob(ctx, files, pattern, &budget)
	e.globMatches += int64(remaining.Matches - budget.Matches)
	e.globVisits += int64(remaining.Visits - budget.Visits)
	return matches, err
}
