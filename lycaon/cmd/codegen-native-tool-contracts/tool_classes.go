package main

import (
	"bytes"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/nativemanifest"
	"github.com/lycaon/lycaon/internal/toolschema"
)

// renderCatalogNames emits one constant per contract owner and control family,
// so host code that reads a catalog value names it from the catalog.
func renderCatalogNames(b *bytes.Buffer, cfg nativemanifest.Config, rows []nativemanifest.ToolContractRow) {
	owners := map[string]struct{}{}
	for _, row := range rows {
		owners[row.Owner] = struct{}{}
	}
	b.WriteString("// Contract owners and control families declared in the catalog.\n")
	b.WriteString("const (\n")
	for _, owner := range slices.Sorted(maps.Keys(owners)) {
		b.WriteString("\tOwner" + camelIdent(owner) + " = " + strconv.Quote(owner) + "\n")
	}
	for _, family := range slices.Sorted(maps.Keys(cfg.Families)) {
		b.WriteString("\tFamily" + camelIdent(family) + " = " + strconv.Quote(family) + "\n")
	}
	b.WriteString(")\n\n")
}

// renderToolNames emits one name constant per contract row, so code keyed on
// one tool's own behaviour names it from the catalog.
func renderToolNames(b *bytes.Buffer, rows []nativemanifest.ToolContractRow) {
	b.WriteString("// Tool names with a compiled contract.\n")
	b.WriteString("const (\n")
	for _, row := range rows {
		b.WriteString("\tTool")
		b.WriteString(camelIdent(row.Tool))
		b.WriteString(" = ")
		b.WriteString(strconv.Quote(row.Tool))
		b.WriteString("\n")
	}
	b.WriteString(")\n\n")
}

// renderToolClasses emits one Class bit per tool_classes entry and each
// contract row's class set, and each class's members in declared order.
func renderToolClasses(b *bytes.Buffer, cfg nativemanifest.Config, rows []nativemanifest.ToolContractRow) {
	classes := cfg.ToolClassNames()
	b.WriteString("// Tool classes declared under tool_classes.\n")
	b.WriteString("const (\n")
	for i, class := range classes {
		b.WriteString("\t")
		b.WriteString(classIdent(class))
		if i == 0 {
			b.WriteString(" Class = 1 << iota")
		}
		b.WriteString("\n")
	}
	b.WriteString(")\n\n")
	b.WriteString("var compiledClasses = map[string]Class{\n")
	for _, row := range rows {
		members := cfg.ToolClassesOf(row.Tool)
		if len(members) == 0 {
			continue
		}
		idents := make([]string, 0, len(members))
		for _, class := range members {
			idents = append(idents, classIdent(class))
		}
		b.WriteString("\t")
		b.WriteString(strconv.Quote(row.Tool))
		b.WriteString(": ")
		b.WriteString(strings.Join(idents, " | "))
		b.WriteString(",\n")
	}
	renderUnlistedClasses(b, cfg.RowOperationClasses, "row operation")
	renderUnlistedClasses(b, cfg.RetiredToolClasses, "retired")
	b.WriteString("}\n\n")
	b.WriteString("var compiledClassMembers = map[Class][]string{\n")
	for _, class := range classes {
		b.WriteString("\t")
		b.WriteString(classIdent(class))
		b.WriteString(": {")
		for i, member := range cfg.ToolClasses[class] {
			if i > 0 {
				b.WriteString(", ")
			}
			b.WriteString(strconv.Quote(strings.TrimSpace(member)))
		}
		b.WriteString("},\n")
	}
	b.WriteString("}\n\n")
}

// renderUnlistedClasses emits the class sets of names that no class lists as a
// member.
func renderUnlistedClasses(b *bytes.Buffer, classes map[string][]string, note string) {
	for _, name := range slices.Sorted(maps.Keys(classes)) {
		idents := make([]string, 0, len(classes[name]))
		for _, class := range slices.Sorted(slices.Values(classes[name])) {
			idents = append(idents, classIdent(class))
		}
		b.WriteString("\t" + strconv.Quote(name) + ": " + strings.Join(idents, " | ") + ", // " + note + "\n")
	}
}

func classIdent(class string) string {
	return "Class" + camelIdent(class)
}

// camelIdent turns a snake_case catalog name into a Go identifier suffix.
func camelIdent(name string) string {
	var out strings.Builder
	for _, part := range strings.Split(name, "_") {
		if part == "" {
			continue
		}
		out.WriteString(strings.ToUpper(part[:1]))
		out.WriteString(part[1:])
	}
	return out.String()
}

// The scan roster is useful for discovery but does not accept scan IDs.
func renderScanInspectionTools(cfg nativemanifest.Config, schemas *toolschema.Config) ([]byte, error) {
	var b bytes.Buffer
	b.WriteString("\n// ScanInspectionTools lists scan drilldowns that accept scan identifiers.\n")
	b.WriteString("func ScanInspectionTools() []string { return []string{")
	for _, name := range cfg.ToolClasses["scan_drilldown"] {
		entry, ok := schemas.Tools[name]
		if !ok {
			return nil, fmt.Errorf("scan drilldown %q has no tool schema", name)
		}
		required, optional := toolschema.ArgFieldSummary(entry.Schema)
		if slices.Contains(required, "scan_ids") || slices.Contains(optional, "scan_ids") {
			b.WriteString(strconv.Quote(name))
			b.WriteString(",")
		}
	}
	b.WriteString("} }\n")
	return b.Bytes(), nil
}
