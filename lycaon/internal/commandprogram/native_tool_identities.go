package commandprogram

import (
	"context"
	"slices"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// CatalogNativeProgram pairs one cataloged command form with the tool identity
// it runs as when executed natively.
type CatalogNativeProgram struct {
	Command string
	Tool    string
}

type catalogFormIndex struct {
	byForm map[string]string
	list   []CatalogNativeProgram
}

var catalogFormTools = sync.OnceValues(func() (catalogFormIndex, error) {
	catalog, err := toolcontract.ReadOnlyLanguageV1()
	if err != nil {
		return catalogFormIndex{}, err
	}
	byForm := make(map[string]string, len(catalog.Commands))
	var list []CatalogNativeProgram
	for _, disposition := range catalog.Tools {
		tool := strings.TrimSpace(disposition.Tool)
		if tool == "" {
			continue
		}
		for _, form := range disposition.CommandForms {
			form = strings.TrimSpace(form)
			if form == "" {
				continue
			}
			byForm[form] = tool
			list = append(list, CatalogNativeProgram{Command: form, Tool: tool})
		}
	}
	return catalogFormIndex{byForm: byForm, list: list}, nil
})

// CatalogNativePrograms returns every (command form, tool identity) pair
// declared in the product's command language catalog.
func CatalogNativePrograms() ([]CatalogNativeProgram, error) {
	idx, err := catalogFormTools()
	if err != nil {
		return nil, err
	}
	return slices.Clone(idx.list), nil
}

// NativeToolIdentities resolves a command line using the same parser and
// ResolveCommand lookup that ProgramDispatcher uses, returning the distinct
// native tool identities the program will run as in encounter order.
func NativeToolIdentities(ctx context.Context, commandLine string) []string {
	commandLine = strings.TrimSpace(commandLine)
	if commandLine == "" {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	idx, err := catalogFormTools()
	if err != nil || len(idx.byForm) == 0 {
		return nil
	}
	limits, err := toolcontract.CatalogProgramMemoryLimits()
	if err != nil {
		return nil
	}
	memory, err := toolcontract.NewProgramMemory(limits)
	if err != nil {
		return nil
	}
	parsed, err := commandsurface.ParseAdmitted(ctx, memory, []byte(commandLine), commandsurface.ParseOptions{SourceName: "preflight"})
	if err != nil || parsed == nil {
		return nil
	}
	defer func() { _ = parsed.Close() }()
	snapshot, err := parsed.SnapshotWithMemory(ctx, memory)
	if err != nil || snapshot == nil {
		return nil
	}
	defer func() { _ = snapshot.Close() }()
	var out []string
	seen := map[string]bool{}
	walkStatements(snapshot.Plan.Statements, func(cmd commandsurface.SimpleCommand) {
		fields := staticCommandFields(cmd.Words)
		if len(fields) == 0 {
			return
		}
		spec, ok, err := ResolveCommand(fields)
		if err != nil || !ok || spec.Name == "" || spec.Name == "external" {
			return
		}
		tool := idx.byForm[spec.Name]
		if tool == "" || seen[tool] {
			return
		}
		seen[tool] = true
		out = append(out, tool)
	})
	return out
}

func walkStatements(stmts []commandsurface.Statement, visit func(commandsurface.SimpleCommand)) {
	for _, stmt := range stmts {
		walkCommandNode(stmt.Command, visit)
	}
}

func walkCommandNode(node commandsurface.CommandNode, visit func(commandsurface.SimpleCommand)) {
	switch n := node.(type) {
	case commandsurface.SimpleCommand:
		visit(n)
	case commandsurface.BinaryCommand:
		walkCommandNode(n.Left.Command, visit)
		walkCommandNode(n.Right.Command, visit)
	case commandsurface.StatementGroup:
		walkStatements(n.Statements, visit)
	case commandsurface.Conditional:
		walkStatements(n.Condition, visit)
		walkStatements(n.Then, visit)
		if n.Else != nil {
			walkCommandNode(*n.Else, visit)
		}
	case commandsurface.WhileLoop:
		walkStatements(n.Condition, visit)
		walkStatements(n.Body, visit)
	case commandsurface.CaseStatement:
		for _, item := range n.Items {
			walkStatements(item.Body, visit)
		}
	case commandsurface.ForLoop:
		walkStatements(n.Body, visit)
	case commandsurface.FunctionDeclaration:
		walkCommandNode(n.Body.Command, visit)
	case commandsurface.TrapCommand:
		walkStatements(n.Statements, visit)
	case commandsurface.TimedCommand:
		walkStatements(n.Pipeline, visit)
	}
}

func staticCommandFields(words []commandsurface.DeferredWord) Fields {
	if len(words) == 0 {
		return nil
	}
	out := make(Fields, 0, len(words))
	for _, w := range words {
		text, ok := staticWordText(w)
		if !ok {
			if len(out) == 0 {
				return nil
			}
			break
		}
		out = append(out, Field{Value: text})
	}
	return out
}

func staticWordText(word commandsurface.DeferredWord) (string, bool) {
	if len(word.Parts) == 0 {
		return "", false
	}
	var b strings.Builder
	for _, part := range word.Parts {
		if !appendStaticWordNode(&b, part) {
			return "", false
		}
	}
	return b.String(), true
}

func appendStaticWordNode(b *strings.Builder, node commandsurface.WordNode) bool {
	switch n := node.(type) {
	case commandsurface.LiteralPart:
		b.WriteString(n.Value)
		return true
	case commandsurface.SingleQuotedPart:
		b.WriteString(n.Value)
		return true
	case commandsurface.DoubleQuotedPart:
		for _, inner := range n.Parts {
			if !appendStaticWordNode(b, inner) {
				return false
			}
		}
		return true
	default:
		return false
	}
}
