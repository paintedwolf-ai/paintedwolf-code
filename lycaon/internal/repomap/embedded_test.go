package repomap

import "testing"

func TestScriptAttributesRejectDynamicLanguage(t *testing.T) {
	var a ScriptAttributes
	a.Add("setup")
	a.Add(`:lang="value"`)
	if a.Language() != "" {
		t.Fatal("resolved dynamic script")
	}
}
