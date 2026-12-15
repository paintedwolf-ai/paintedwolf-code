package pythonruntime

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"regexp"
)

//go:embed wasi-imports.json
var wasiImports string

// DefaultWASIImportPolicy returns the same function policy used to build the
// image. An invalid embedded declaration leaves every import undeclared.
func DefaultWASIImportPolicy() []WasmImportSpec {
	specs, err := parseWASIImports(wasiImports)
	if err != nil {
		return nil
	}
	return specs
}

var wasiName = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)

// Each row names one required group followed by its imports. Arrays preserve
// duplicates so neither reader can silently overwrite a previous decision.
func parseWASIImports(data string) ([]WasmImportSpec, error) {
	var rows [][]string
	if err := json.Unmarshal([]byte(data), &rows); err != nil {
		return nil, err
	}
	remaining := map[string]WasmImportSpec{
		"runtime":   {Disposition: ImportAllowed, Authority: "runtime"},
		"workspace": {Disposition: ImportMediated, Authority: "workspace_adapter"},
		// wasi-libc links these functions even without any socket preopens.
		"socket": {Disposition: ImportMediated, Authority: "none", FailureMode: "ENOSYS/ENOTSUP (no preopened sockets)"},
		"denied": {Disposition: ImportDenied, Authority: "none", FailureMode: "rejected at module load"},
	}
	seen := make(map[string]bool)
	var specs []WasmImportSpec
	for _, row := range rows {
		if len(row) < 2 {
			return nil, fmt.Errorf("empty WASI import group")
		}
		spec, ok := remaining[row[0]]
		if !ok {
			return nil, fmt.Errorf("invalid or duplicate WASI import group %q", row[0])
		}
		delete(remaining, row[0])
		spec.Module, spec.Kind = "wasi_snapshot_preview1", "func"
		for _, name := range row[1:] {
			if !wasiName.MatchString(name) || seen[name] {
				return nil, fmt.Errorf("invalid or duplicate WASI import %q", name)
			}
			seen[name] = true
			spec.Name = name
			specs = append(specs, spec)
		}
	}
	if len(remaining) != 0 {
		return nil, fmt.Errorf("missing WASI import groups")
	}
	return specs, nil
}
