package contribution

// ShellVocabulary is the one definition of the shell state names contribution
// conditions and navigate actions may name. codegen-contribution-facts
// generates Den's typed shell state from it
// (lycaon-den/shared/shell-vocabulary.generated.ts), so Den cannot hold a name
// the host refuses. Lists keep their display, cycling or dispatch order.
type ShellVocabulary struct {
	Views                []string
	FocusRegions         []string
	WorkspaceKinds       []string
	LineLayouts          []string
	ContextFeatures      []string
	CommandScopes        []string
	ChordModifiers       []string
	SettingsSections     []string
	NavigateDestinations []string
}

// Shell returns the shell vocabulary.
func Shell() ShellVocabulary {
	return ShellVocabulary{
		Views:           []string{"chat", "files", "context", "settings", "welcome"},
		FocusRegions:    []string{"sidebar", "chat", "context", "composer", "filesTree", "filesTabs", "files", "find", "settings"},
		WorkspaceKinds:  []string{"main", "session", "file", "context"},
		LineLayouts:     []string{"off", "wrap", "pretty"},
		CommandScopes:   []string{"global", "files", "composer", "overlay"},
		ChordModifiers:  []string{"Mod", "Ctrl", "Alt", "Shift", "Super"},
		ContextFeatures: []string{
			"files", "search", "security", "cost", "artifacts", "blueprints", "extensions", "running",
		},
		SettingsSections: []string{
			"general", "providers", "approvals", "edit-review", "tests", "mcp", "scanners",
			"web-research", "extensions", "cost", "debug",
		},
		NavigateDestinations: []string{"home", "chat", "files", "composer", "sidebar", "all_chats"},
	}
}

func nameSet(names []string) map[string]bool {
	out := make(map[string]bool, len(names))
	for _, name := range names {
		out[name] = true
	}
	return out
}

var (
	shellVocabulary           = Shell()
	shellViews                = nameSet(shellVocabulary.Views)
	focusRegions              = nameSet(shellVocabulary.FocusRegions)
	workspaceKinds            = nameSet(shellVocabulary.WorkspaceKinds)
	lineLayouts               = nameSet(shellVocabulary.LineLayouts)
	commandScopes             = nameSet(shellVocabulary.CommandScopes)
	contextFeatures           = nameSet(shellVocabulary.ContextFeatures)
	settingsSections          = nameSet(shellVocabulary.SettingsSections)
	navigateFixedDestinations = nameSet(shellVocabulary.NavigateDestinations)
)
