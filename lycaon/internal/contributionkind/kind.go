// Package contributionkind declares the neutral contribution kind identifiers
// and their pack inventory root mapping shared by pack resolution and
// contribution compilation.
package contributionkind

import "strings"

// RootPrefix namespaces declarative contribution kind roots in pack inventories.
const RootPrefix = "contributions/"

// Neutral contribution kind identifiers in stable order.
const (
	Command        = "commands"
	Menu           = "menus"
	Keybinding     = "keybindings"
	EditorAction   = "editor-actions"
	Configuration  = "configuration"
	MCPRequirement = "mcp-requirements"
	SearchSource   = "search-sources"
	Operation      = "operations"
	Theme          = "themes"
)

var all = []string{
	Command, Menu, Keybinding,
	EditorAction, Configuration, MCPRequirement,
	SearchSource, Operation,
	Theme,
}

// All returns every contribution kind identifier in stable order.
func All() []string {
	return append([]string(nil), all...)
}

// UnitRoot returns the pack inventory root for a contribution kind identifier.
func UnitRoot(kind string) string { return RootPrefix + kind }

// ForUnitRoot maps an inventory root back to its contribution kind identifier.
func ForUnitRoot(root string) (string, bool) {
	name, ok := strings.CutPrefix(root, RootPrefix)
	if !ok {
		return "", false
	}
	for _, k := range all {
		if k == name {
			return k, true
		}
	}
	return "", false
}
