package query

import (
	"maps"
	"slices"

	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	nativejq "github.com/lycaon/lycaon/internal/tools/native/jq"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

// runJqEdit preserves document formatting and publishes at the captured revision.
// editVarsSlot is the contract's secret_reference_args entry for --arg values.
const editVarsSlot = "vars"

// editVars are the admitted --arg values: the host's resolved copy when it ran,
// otherwise the bound words. The first definition of a name wins, as in jq.
func (inv *invocation) editVars() []nativejq.Variable {
	vars := inv.editValues()
	out := make([]nativejq.Variable, 0, len(vars))
	for _, name := range slices.Sorted(maps.Keys(vars)) {
		out = append(out, nativejq.Variable{Name: name, Value: vars[name]})
	}
	return out
}

func (inv *invocation) editValues() map[string]any {
	if resolution := inv.tc.Effects.Secrets; resolution != nil {
		if resolved, ok := resolution.Arguments[editVarsSlot].(map[string]any); ok {
			return resolved
		}
	}
	vars := map[string]any{}
	for _, item := range inv.argv.Items {
		if option := item.Option; option != nil && option.Key == "--arg" && len(option.Values) == 2 {
			if _, taken := vars[option.Values[0].Value]; !taken {
				vars[option.Values[0].Value] = option.Values[1].Value
			}
		}
	}
	return vars
}

func runJqEdit(inv *invocation) error {
	if operands := inv.argv.Operands().Values(); len(operands) > 0 {
		return inv.usage(operands[0], "no operands")
	}
	pathField, ok := inv.valueField("--path")
	if !ok {
		return inv.usage(inv.name(), "--path PATH")
	}
	path := pathField.Value
	query, ok := inv.value("--query")
	if !ok {
		return inv.usage(inv.name(), "--query QUERY")
	}
	format, _ := inv.value("--format")
	bound, err := inv.paths.Bind(inv.ctx, path, true)
	if err != nil {
		return err
	}
	if bound.Null {
		return inv.usage(path, "a document PATH")
	}
	if _, hasDocs := tools.ProjectDocuments(inv.tc); hasDocs {
		result, err := inv.owners.Write.ApplyStructuredEdit(
			inv.ctx,
			native.StructuredEditInput{
				Operation: inv.publishedOperation(),
				Path:      bound.Resolved.Abs,
				Memory:    inv.owners.Revisions.Memory,
			},
			inv.tc,
			func(resolved projectpaths.Resolved, sourceText string, _ *tools.EditorDocumentText) (string, bool, error) {
				edited, err := inv.jqEdited(resolved.DisplayPath, format, query, sourceText)
				return edited, err == nil && edited != sourceText, err
			},
		)
		inv.published = inv.published || result.Accepted || result.Saved
		return err
	}
	source, err := inv.capture(pathField)
	if err != nil || source == nil {
		return err
	}
	destination, err := inv.owners.Revisions.CaptureDestination(inv.ctx, inv.tc, bound.Resolved.Abs)
	if err != nil {
		return err
	}
	if err := inv.recordPin(destination); err != nil {
		return err
	}
	edited, err := inv.jqEdited(bound.Resolved.DisplayPath, format, query, source.text)
	if err != nil || edited == source.text {
		return err
	}
	return inv.publishEdited(source, destination, edited)
}

// jqEdited is the document's new text, parsed within the command's memory.
func (inv *invocation) jqEdited(displayPath, format, query, text string) (string, error) {
	work := &queryWorking{inv: inv}
	defer work.Close()
	if err := work.resize(2*int64(len(text)) + (64 << 10)); err != nil {
		return "", err
	}
	return nativejq.Edit(inv.ctx, nativejq.EditRequest{Path: displayPath, Format: format, Query: query, Text: text, Variables: inv.editVars(), Quote: inv.tc.Effects.Secrets.QuoteForFile})
}
