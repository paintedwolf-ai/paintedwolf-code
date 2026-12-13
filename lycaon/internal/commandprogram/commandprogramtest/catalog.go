// Package commandprogramtest lists the command language catalog's native
// programs for tests that draw from every cataloged form.
package commandprogramtest

import (
	"strings"

	"github.com/lycaon/lycaon/internal/toolcontract"
)

// NativeProgram pairs one cataloged command form with the tool identity it
// runs as when executed natively.
type NativeProgram struct {
	Command string
	Tool    string
}

// NativePrograms returns every cataloged command form with its tool identity.
func NativePrograms() ([]NativeProgram, error) {
	catalog, err := toolcontract.ReadOnlyLanguageV1()
	if err != nil {
		return nil, err
	}
	var out []NativeProgram
	for _, disposition := range catalog.Tools {
		tool := strings.TrimSpace(disposition.Tool)
		if tool == "" {
			continue
		}
		for _, form := range disposition.CommandForms {
			if form = strings.TrimSpace(form); form != "" {
				out = append(out, NativeProgram{Command: form, Tool: tool})
			}
		}
	}
	return out, nil
}
