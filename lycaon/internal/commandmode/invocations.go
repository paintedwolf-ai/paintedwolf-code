package commandmode

import (
	"context"
	"regexp"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// ChildArgv is the command line a dispatching utility runs, read from where
// its catalog entry declares the child. dispatches is false for a command
// that declares no child.
func ChildArgv(binder commandprogram.ArgvBinder, spec toolcontract.CommandSpecification, argv commandprogram.Fields) ([]string, bool) {
	child := spec.Child
	if child == nil {
		return nil, false
	}
	bound, err := binder.Bind(spec, argv)
	if err != nil {
		return nil, child.Source != toolcontract.ChildFromSubcommand
	}
	operands := bound.Operands().Values()
	switch child.Source {
	case toolcontract.ChildFromOperands:
		return operands, true
	case toolcontract.ChildAfterAssignments:
		for i, op := range operands {
			if strings.IndexByte(op, '=') <= 0 {
				return operands[i:], true
			}
		}
		return nil, true
	case toolcontract.ChildFromSubcommand:
		if len(operands) == 0 {
			return nil, false
		}
		return append([]string{argv[0].Value}, operands...), true
	case toolcontract.ChildFromOptionValues:
		if option, ok := bound.Last(child.Option); ok {
			return option.Values.Values(), true
		}
		return nil, true
	}
	return nil, false
}

// PrefixedArgv is the argv that a prefix command such as timeout runs, without
// the prefix's own options and operands.
func PrefixedArgv(name string, bound commandprogram.BoundArgv) commandprogram.Fields {
	operands := bound.Operands()
	switch name {
	case "timeout":
		if len(operands) > 1 {
			return operands[1:]
		}
	case "nohup":
		return operands
	}
	return nil
}

var backtickedSpan = regexp.MustCompile("`([^`\n]+)`")

// MutatingMixedModeInvocationsIn scans backticked command invocations in
// corpus and returns the canonical names of commands with several effect
// modes whose concrete words select a mutating mode on a surface without
// mutation, sorted. The answer describes the text alone, so caller
// cancellation must not shorten it.
func MutatingMixedModeInvocationsIn(corpus string) []string {
	ctx := context.Background()
	seen := map[string]bool{}
	var out []string
	for _, m := range backtickedSpan.FindAllStringSubmatch(corpus, -1) {
		for _, seg := range splitBacktickedStatements(strings.TrimSpace(m[1])) {
			words := tokenizeBacktickedWords(seg)
			if cmd := mutatingMixedModeCommand(ctx, words, 0); cmd != "" && !seen[cmd] {
				seen[cmd] = true
				out = append(out, cmd)
			}
		}
	}
	slices.Sort(out)
	return out
}

const maxScannedChildDepth = 4

func mutatingMixedModeCommand(ctx context.Context, words []string, depth int) string {
	if len(words) < 2 || depth > maxScannedChildDepth {
		return ""
	}
	inv, ok := resolveReadOnly(ctx, words)
	if !ok {
		return ""
	}
	spec := loadCatalogLookup().specs[inv.Command]
	if len(spec.Effects) < 2 {
		return ""
	}
	effect, _ := spec.Effect(inv.Mode)
	if effect.Mutates() {
		return spec.Name
	}
	if !effect.DispatchesChild() {
		return ""
	}
	fields := make(commandprogram.Fields, len(words))
	for i, w := range words {
		fields[i] = commandprogram.Field{Value: w}
	}
	child, _ := ChildArgv(commandprogram.CatalogBinder{}, spec, fields)
	if len(child) == 0 {
		return ""
	}
	if !toolcontract.CommandLanguageReachable(child[0], map[string]bool{"command": true}) {
		return spec.Name
	}
	if mutatingCommand(ctx, child, depth+1) {
		return spec.Name
	}
	return ""
}

// mutatingCommand reports whether words select a mutating mode, through any
// dispatched child.
func mutatingCommand(ctx context.Context, words []string, depth int) bool {
	inv, ok := resolveReadOnly(ctx, words)
	if !ok {
		return false
	}
	spec := loadCatalogLookup().specs[inv.Command]
	effect, _ := spec.Effect(inv.Mode)
	if effect.Mutates() {
		return true
	}
	return len(spec.Effects) > 1 && mutatingMixedModeCommand(ctx, words, depth) != ""
}

// resolveReadOnly resolves words as a surface without mutation runs them:
// an authority-selected mode takes its read-only selection.
func resolveReadOnly(ctx context.Context, words []string) (BoundInvocation, bool) {
	inv, ok := Resolve(ctx, words)
	if ok && inv.ReadOnlyMode != "" {
		inv.Mode = inv.ReadOnlyMode
	}
	return inv, ok
}

func splitBacktickedStatements(span string) []string {
	var out []string
	var cur strings.Builder
	var quote byte
	for i := 0; i < len(span); i++ {
		c := span[i]
		if quote != 0 {
			if c == quote {
				quote = 0
			}
			cur.WriteByte(c)
			continue
		}
		if c == '\'' || c == '"' {
			quote = c
			cur.WriteByte(c)
			continue
		}
		if c == ';' || c == '|' || c == '&' {
			if s := strings.TrimSpace(cur.String()); s != "" {
				out = append(out, s)
			}
			cur.Reset()
			continue
		}
		cur.WriteByte(c)
	}
	if s := strings.TrimSpace(cur.String()); s != "" {
		out = append(out, s)
	}
	return out
}

func tokenizeBacktickedWords(seg string) []string {
	var words []string
	var cur strings.Builder
	var quote byte
	flush := func() {
		if cur.Len() > 0 {
			words = append(words, cur.String())
			cur.Reset()
		}
	}
	for i := 0; i < len(seg); i++ {
		c := seg[i]
		if quote != 0 {
			if c == quote {
				quote = 0
			} else {
				cur.WriteByte(c)
			}
			continue
		}
		switch c {
		case '\'', '"':
			quote = c
		case ' ', '\t':
			flush()
		default:
			cur.WriteByte(c)
		}
	}
	flush()
	return words
}
