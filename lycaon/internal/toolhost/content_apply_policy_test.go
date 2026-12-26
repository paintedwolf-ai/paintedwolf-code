package toolhost

import (
	"testing"

	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
)

// A stock workflow that reviews content reviews every operation the catalog
// marks as changing content, and restoring a version.
func TestStockContentReviewCoversEveryContentChange(t *testing.T) {
	manifests, _, err := workflowdef.LoadPackManifestsForCatalog(nil)
	if err != nil {
		t.Fatalf("LoadPackManifestsForCatalog: %v", err)
	}
	operations, err := toolcontract.CommandOperations()
	if err != nil {
		t.Fatalf("CommandOperations: %v", err)
	}
	reviewed := 0
	for key, manifest := range manifests {
		if manifest.Controls.ContentReview == nil {
			continue
		}
		reviewed++
		phase := &PhaseContentReview{Tools: manifest.Controls.ContentReview.Tools, Paths: manifest.Controls.ContentReview.Paths}
		for _, name := range append(operations, "restore_version") {
			if name != "restore_version" && !toolcontract.MutatesContent(name) {
				continue
			}
			if !phaseRequiresReview(phase, []string{name}, "src/app.go") {
				t.Errorf("%s does not review %s", key, name)
			}
		}
	}
	if reviewed == 0 {
		t.Fatal("no stock workflow reviews content")
	}
}

// A workflow phase that lists a retired editor reviews each change of an
// existing file.
func TestPhaseReviewForARetiredEditorHoldsEdits(t *testing.T) {
	for _, name := range toolcontract.RetiredNames() {
		phase := &PhaseContentReview{Tools: []string{name}}
		before := "old"
		edit, creation := tools.ProposedText("src/app.go", &before, "new"), tools.ProposedText("src/app.go", nil, "new")
		if got := phaseRequiresReview(phase, edit.RuleNames("write"), "src/app.go"); got != toolcontract.RetiredEditor(name) {
			t.Errorf("%s holds an edit: %v", name, got)
		}
		if phaseRequiresReview(phase, creation.RuleNames("write"), "src/app.go") {
			t.Errorf("%s holds a new file", name)
		}
	}
}
